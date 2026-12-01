package api

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"time"

	"github.com/vocdoni/saas-backend/account"
	"github.com/vocdoni/saas-backend/api/apicommon"
	"github.com/vocdoni/saas-backend/db"
	"github.com/vocdoni/saas-backend/errors"
	"github.com/vocdoni/saas-backend/orgtx"
	"github.com/vocdoni/saas-backend/subscriptions"
	"go.mongodb.org/mongo-driver/v2/bson"
	dvoteapi "go.vocdoni.io/dvote/api"
	"go.vocdoni.io/dvote/log"
	"go.vocdoni.io/proto/build/go/models"
)

const (
	// minEndDateLead is how far a new end date must be after the current end date (which must itself
	// still be ahead of now, so the new end also leads now by at least this much): the change takes a
	// couple of blocks to mine, and the chain end can trail the stored end by a mining delay.
	minEndDateLead = 5 * time.Minute
	// endDateSubmitLead is how far the new end date must still be ahead when a question's tx is
	// submitted; the chain refuses a duration that has already passed.
	endDateSubmitLead = 30 * time.Second
	// perQuestionBudget is the lead each extended question adds to how long before its election's end
	// a change must be sent. The batch mines within a couple of blocks, so it is generous.
	perQuestionBudget = time.Minute
)

// setVotingProcessEndDateHandler moves the end date of a published process later.
//
//	@Summary		Extend the end date of a published process
//	@Description	Moves the end date of every open (READY or PAUSED) published question's election to `endDate`
//	@Description	(RFC 3339, any offset; stored in UTC, truncated to seconds), as an async job; closed questions
//	@Description	keep their outcome and are skipped. Admin only (JWT, or an API key with `voting:write` whose
//	@Description	user is Admin); free. Extend only: the new end must be at least 5 minutes after the current end
//	@Description	(the current end itself is accepted as a no-op job) and at most 90 days after the process's start date. Request
//	@Description	the extension at least 5 minutes plus 1 minute per open question before the current end; the one
//	@Description	exception is a repair: an endDate that an open question's election already ends at on chain (left
//	@Description	by a partially failed job) is accepted even after the current end, and finishes the rest:
//	@Description	questions already ended on chain are skipped, and if one is still open but too close to its end
//	@Description	the job fails with nothing sent until it has ended.
//	@Description	Poll GET /jobs/{jobId}: `result.status` is the requested end date (applied
//	@Description	only if the job completed) and `result.questions[]` gives each open question's
//	@Description	`status`/`error`/`noOp`. The stored end date (used by voter
//	@Description	authentication) changes only when every question succeeded; on a partial failure the job
//	@Description	fails with "n of m questions failed; send the same endDate again to finish the rest" and calling
//	@Description	again with the same endDate finishes the rest
//	@Description	(done questions are no-ops). A question found closed on chain is skipped (`noOp`, with the reason
//	@Description	in `error`) and its stored status corrected. The job can also fail before sending anything
//	@Description	("...; nothing was changed"), including "no open question left to extend" when every question is
//	@Description	closed on chain. The transactions go out in one batch; the job completes once they are mined
//	@Description	(normally within two blocks), and a dropped one fails its question after up to about 15 minutes.
//	@Description	A 500 is an internal error or a failed blockchain check of a repair; no job was created, so retrying is safe.
//	@Description	409 (40905): a question has a change not mined yet, retry in a few seconds. 503 (50303): the
//	@Description	organization's transactions stayed busy for 10 s (Retry-After: 10) or it is recovering a dropped one
//	@Description	(Retry-After: 60, for up to 30 min); retry after Retry-After.
//	@Tags			processes
//	@Accept			json
//	@Produce		json
//	@Security		BearerAuth
//	@Param			processId	path		string								true	"Process ID"
//	@Param			request		body		apicommon.SetProcessEndDateRequest	true	"New end date"
//	@Success		202			{object}	apicommon.EnqueuedResponse
//	@Failure		400			{object}	errors.Error	"Bad endDate, over 90 days, unpublished, ended or near its end, no open question"
//	@Failure		401			{object}	errors.Error	"User is not admin of the organization"
//	@Failure		404			{object}	errors.Error	"Process not found"
//	@Failure		500			{object}	errors.Error	"Internal error; no job was created, retry"
//	@Failure		409			{object}	errors.Error	"A question has a change not mined yet (40905); retry in a few seconds"
//	@Failure		503			{object}	errors.Error	"Org transactions busy for 10 s, or recovering a dropped one (50303); retry after Retry-After"
//	@Router			/processes/{processId}/endDate [put]
func (a *API) setVotingProcessEndDateHandler(w http.ResponseWriter, r *http.Request) {
	oid, ok := a.votingProcessID(w, r)
	if !ok {
		return
	}
	var req apicommon.SetProcessEndDateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		errors.ErrMalformedBody.Write(w)
		return
	}
	parsed, err := time.Parse(time.RFC3339, req.EndDate)
	if err != nil {
		errors.ErrMalformedBody.Withf("invalid endDate: %v", err).Write(w)
		return
	}
	newEnd := parsed.Truncate(time.Second).UTC()
	user, ok := apicommon.UserFromContext(r.Context())
	if !ok {
		errors.ErrUnauthorized.Write(w)
		return
	}
	vp, questions, err := a.db.ProcessWithQuestions(oid)
	if err != nil {
		if err == db.ErrNotFound {
			errors.ErrProcessNotFound.Write(w)
			return
		}
		errors.ErrGenericInternalServerError.WithErr(err).Write(w)
		return
	}
	if !user.HasRoleFor(vp.OrgAddress, db.AdminRole) {
		errors.ErrUnauthorized.Withf("user is not admin of the organization").Write(w)
		return
	}
	published, err := endDateTargets(vp, questions, newEnd)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if err := endDateTiming(vp.EndDate, len(published)); err != nil {
		// a repeat of the stored end is refused as before; only a different date can be a repair
		if newEnd.Equal(vp.EndDate.Truncate(time.Second)) {
			writeAPIError(w, err)
			return
		}
		repair, unfinished, readErr := a.isEndDateRepair(published, vp.EndDate, newEnd)
		if readErr != nil {
			errors.ErrVochainRequestFailed.WithErr(readErr).Write(w)
			return
		}
		if !repair {
			// name the date that finishes an unfinished extension: no response exposes a question's chain end
			var apiErr errors.Error
			if !unfinished.IsZero() && errors.As(err, &apiErr) {
				err = apiErr.Withf("a previous extension is unfinished: send endDate %s to finish it",
					unfinished.UTC().Format(time.RFC3339))
			}
			writeAPIError(w, err)
			return
		}
	}
	a.changeEndDate(w, r, endDateRequest{vp: vp, questions: questions, newEnd: newEnd})
}

// endDateTargets validates moving vp's end date to newEnd, except for the time left before the
// current end (endDateTiming), and returns its open (READY or PAUSED) published questions, the only
// ones the job extends.
func endDateTargets(
	vp *db.VotingProcess, questions []db.VotingProcessQuestion, newEnd time.Time,
) ([]db.VotingProcessQuestion, error) {
	if !vp.Published {
		return nil, errors.ErrInvalidData.Withf("process is not published")
	}
	published := openPublishedQuestions(questions)
	if len(published) == 0 {
		return nil, errors.ErrInvalidData.Withf("process has no open (READY or PAUSED) published questions to extend")
	}
	if vp.EndDate.IsZero() {
		return nil, errors.ErrInvalidData.Withf("process has no end date")
	}
	// the current end date itself is an idempotent repeat: its job completes as no-ops
	current := vp.EndDate.Truncate(time.Second)
	if !newEnd.Equal(current) && newEnd.Before(current.Add(minEndDateLead)) {
		return nil, errors.ErrInvalidData.Withf(
			"endDate must be later than the current end date (by at least %s)", minEndDateLead)
	}
	if vp.StartDate.IsZero() {
		return nil, errors.ErrInvalidData.Withf("process has no start date")
	}
	// measured from the stored start (publish persists the real one), not from now as for a
	// draft, so repeated extensions cannot run a process past the cap; the job also bounds each
	// election from its own on-chain start
	if newEnd.Sub(vp.StartDate) > subscriptions.MaxProcessDurationDays*24*time.Hour {
		return nil, errors.ErrInvalidData.Withf(
			"process duration exceeds the limit of %d days", subscriptions.MaxProcessDurationDays)
	}
	return published, nil
}

// openPublishedQuestions returns the published questions still open (READY or PAUSED) in storage.
func openPublishedQuestions(questions []db.VotingProcessQuestion) []db.VotingProcessQuestion {
	open := make([]db.VotingProcessQuestion, 0, len(questions))
	for i := range questions {
		// closed questions (ENDED/CANCELED/RESULTS) keep their outcome; the CSP still refuses them by status
		if len(questions[i].UpstreamID) > 0 && isOpenStatus(questions[i].Status) {
			open = append(open, questions[i])
		}
	}
	return open
}

// endDateTiming refuses a change requested once the stored end has passed, or too close to it for
// every one of the n open questions to be mined before it: the CSP stops signing at the old end
// while the job runs. A repair (isEndDateRepair, a newEnd other than the stored end) is accepted
// despite it.
func endDateTiming(storedEnd time.Time, n int) error {
	current := storedEnd.Truncate(time.Second)
	if !current.After(time.Now()) {
		return errors.ErrInvalidData.Withf(
			"the process already ended at %s; an ended process cannot be extended", current.UTC().Format(time.RFC3339))
	}
	if budget := minEndDateLead + time.Duration(n)*perQuestionBudget; time.Until(current) < budget {
		return errors.ErrInvalidData.Withf(
			"the process ends at %s, less than %d minutes from now; it is too close to its end to be extended safely",
			current.UTC().Format(time.RFC3339), int(budget.Minutes()))
	}
	return nil
}

// isEndDateRepair reports whether newEnd repairs a split left by a partially failed job: some target
// election is still open on chain and already ends exactly at newEnd, so newEnd was validated and
// applied before and moving the stored end there serves that election. It reads every target
// (uncached); a read error is returned. It also returns the latest end of an open target that ends
// at least minEndDateLead after storedEnd (zero if none): the endDate that finishes an unfinished
// extension (a smaller gap is publish mining delay, not an extension).
func (a *API) isEndDateRepair(targets []db.VotingProcessQuestion, storedEnd, newEnd time.Time) (
	repair bool, unfinished time.Time, err error,
) {
	for i := range targets {
		election, err := a.account.Election(targets[i].UpstreamID)
		if err != nil {
			return false, time.Time{}, err
		}
		if !isOpenStatus(election.Status) {
			continue
		}
		if election.EndDate.Unix() == newEnd.Unix() {
			repair = true
		}
		if !election.EndDate.Before(storedEnd.Truncate(time.Second).Add(minEndDateLead)) &&
			election.EndDate.After(unfinished) {
			unfinished = election.EndDate
		}
	}
	return repair, unfinished.Truncate(time.Second), nil
}

// endDateRequest is a request to move a process's questions to a new end.
type endDateRequest struct {
	vp        *db.VotingProcess
	questions []db.VotingProcessQuestion
	newEnd    time.Time
}

// changeEndDate sends one SET_PROCESS_DURATION tx per open question to extend (prepareEndDateChange) as one
// ledger batch, refused when a later end already mined; orgtx.FinishJob stores the new end once they mined.
// A change that fails before sending, or sends nothing, finishes its job here.
func (a *API) changeEndDate(w http.ResponseWriter, r *http.Request, req endDateRequest) {
	vp, newEnd := req.vp, req.newEnd
	org, err := a.db.Organization(vp.OrgAddress)
	if err != nil {
		errors.ErrGenericInternalServerError.WithErr(err).Write(w)
		return
	}
	orgSigner, err := account.OrganizationSigner(a.secret, org.SignerSeedValue(), org.Nonce)
	if err != nil {
		errors.ErrGenericInternalServerError.Withf("could not restore organization signer: %v", err).Write(w)
		return
	}
	jobID, err := apicommon.NewJobID()
	if err != nil {
		errors.ErrGenericInternalServerError.WithErr(err).Write(w)
		return
	}
	change := a.prepareEndDateChange(jobID, req)
	if len(change.txs) > 0 {
		a.submitLedgerJob(w, r, ledgerJob{
			jobID: jobID, jobType: db.JobTypeSetProcessEndDate, org: org.Address, result: change.result,
			batch: orgtx.Batch{
				Org: org.Address, Txs: change.txs, Sign: a.signAt(orgSigner, change.funded),
				BeforeSend: func([]db.OrgTx) error { return a.refuseLaterMinedEnd(change.txs, newEnd) },
			},
		})
		return
	}
	if change.err == nil && !change.repeat {
		change.err = a.storeEndDateWithoutTxs(vp.ID, newEnd, change.result)
	}
	jobStatus, errMsg := db.JobStatusCompleted, ""
	if change.err != nil {
		jobStatus, errMsg = db.JobStatusFailed, change.err.Error()
	}
	if err := a.db.CreateTxJobWithResult(jobID, db.JobTypeSetProcessEndDate, org.Address, change.result); err != nil {
		errors.ErrGenericInternalServerError.WithErr(err).Write(w)
		return
	}
	if err := a.db.SetJobStatus(jobID, jobStatus, change.result, errMsg); err != nil {
		errors.ErrGenericInternalServerError.WithErr(err).Write(w)
		return
	}
	apicommon.HTTPWriteJSONStatus(w, http.StatusAccepted, &apicommon.EnqueuedResponse{JobID: jobID})
}

// refuseLaterMinedEnd refuses, with ErrQuestionChangePending, txs to newEnd when a later end of one
// of their questions mined after the elections were read: the chain would let these shorten them.
func (a *API) refuseLaterMinedEnd(txs []orgtx.PreparedTx, newEnd time.Time) error {
	ids := make([]bson.ObjectID, len(txs))
	for i := range txs {
		ids[i] = txs[i].QuestionID
	}
	later, err := a.db.HasLaterMinedEndDate(ids, newEnd)
	if err != nil {
		return err
	}
	if later {
		return errors.ErrQuestionChangePending
	}
	return nil
}

// endDateChange is a prepared end date change: the job's result, the txs to send with their funded
// bodies, or the error that failed it before anything was sent. repeat marks a repeat of the stored
// end, which completes as no-ops.
type endDateChange struct {
	result *db.JobResult
	txs    []orgtx.PreparedTx
	funded []*models.Tx
	err    error
	repeat bool
}

// prepareEndDateChange plans moving req's open questions to its new end and prepares the txs of job
// jobID. A repeat of the stored end prepares nothing: storing it could undo an extension that ran since.
func (a *API) prepareEndDateChange(jobID string, req endDateRequest) endDateChange {
	vp, newEnd := req.vp, req.newEnd
	targets := openPublishedQuestions(req.questions)
	entries := make([]db.QuestionJobResult, len(targets))
	for i := range targets {
		entries[i] = db.QuestionJobResult{QuestionID: targets[i].ID.Hex(), Status: db.JobStatusCompleted}
	}
	change := endDateChange{result: &db.JobResult{Status: newEnd.Format(time.RFC3339), Questions: entries}}
	// fail every entry: nothing is sent
	failAll := func(err error) endDateChange {
		for i := range entries {
			entries[i].Status, entries[i].Error = db.JobStatusFailed, err.Error()
		}
		change.err = err
		return change
	}
	if vp.EndDate.Truncate(time.Second).Equal(newEnd) {
		for i := range entries {
			entries[i].NoOp = true
		}
		change.repeat = true
		return change
	}
	elections := make([]*dvoteapi.Election, len(targets))
	for i := range targets {
		var err error
		if elections[i], err = a.account.Election(targets[i].UpstreamID); err != nil {
			return failAll(fmt.Errorf("could not read the election of question %s; nothing was changed: %w",
				targets[i].ID.Hex(), err))
		}
	}
	plan, err := planEndDateChange(time.Now(), newEnd, targets, elections)
	if err != nil {
		return failAll(err)
	}
	for i, step := range plan {
		q := &targets[i]
		switch step.action {
		case endDateNoOp:
			entries[i].NoOp = true
		case endDateSkipClosed:
			entries[i].NoOp = true
			entries[i].Error = fmt.Sprintf("skipped: election is %s on chain", step.election.Status)
			// the fresh election says it is closed: correct a stale stored status now, conditional on it
			// being unchanged, so the CSP stops signing for a closed question
			if _, err := a.db.SetQuestionStatusSynced(q.UpstreamID, q.Status, step.election.Status); err != nil {
				log.Warnw("could not correct the stored status of a closed question", "question", q.ID.Hex(), "error", err)
			}
		default: // endDateExtend
			tx, err := a.account.BuildSetProcessDurationTx(q.UpstreamID, step.secs)
			if err == nil {
				tx, _, err = a.account.FundTransactionWith(tx, vp.OrgAddress, step.election)
			}
			if err != nil {
				log.Warnw("could not prepare an end date extension", "question", q.ID.Hex(), "error", err)
				entries[i].Status, entries[i].Error = db.JobStatusFailed, prepareTxFailed
				continue
			}
			entries[i].Status = db.JobStatusPending
			change.funded = append(change.funded, tx)
			change.txs = append(change.txs, orgtx.PreparedTx{
				Kind: db.OrgTxEndDate, JobID: jobID, ProcessID: vp.ID, QuestionID: q.ID, Target: newEnd.Format(time.RFC3339),
			})
		}
	}
	return change
}

// storeEndDateWithoutTxs finishes a change that sends nothing with the job rule of
// orgtx.EndDateOutcome, storing the new end when it allows.
func (a *API) storeEndDateWithoutTxs(processID bson.ObjectID, newEnd time.Time, result *db.JobResult) error {
	if err := orgtx.EndDateOutcome(result.Questions); err != nil {
		return err
	}
	if err := a.db.ExtendVotingProcessEndDate(processID, newEnd); err != nil {
		return fmt.Errorf("could not store the new end date: %w", err)
	}
	return nil
}

// endDateAction is what the job does with one target question.
type endDateAction int

const (
	// endDateExtend sends a SET_PROCESS_DURATION tx
	endDateExtend endDateAction = iota
	// endDateNoOp: the election already ends at the new end
	endDateNoOp
	// endDateSkipClosed: the election is not READY or PAUSED on chain; it keeps its outcome
	endDateSkipClosed
)

// endDateStep is the plan for one target question: its action, its election as read by the job,
// and the new duration (seconds from the election's own start) for an extend.
type endDateStep struct {
	action   endDateAction
	election *dvoteapi.Election
	secs     uint32
}

// endDatePlan is index-aligned with the job's targets.
type endDatePlan []endDateStep

// planEndDateChange decides, before any tx is sent, what to do with each target given its election
// (index-aligned), and refuses the whole change when any tx would be rejected by the chain or could
// race an end: a duration out of range or over MaxProcessDurationDays from the election's on-chain
// start, a shortening, an i-th extend (0-based, in order) whose election ends within
// (i+1)*perQuestionBudget of now, or a newEnd within endDateSubmitLead plus one budget per extend.
func planEndDateChange(
	now, newEnd time.Time, targets []db.VotingProcessQuestion, elections []*dvoteapi.Election,
) (endDatePlan, error) {
	const maxSecs = subscriptions.MaxProcessDurationDays * 24 * 60 * 60
	plan := make(endDatePlan, len(targets))
	var tooSoon, lastTooSoon *dvoteapi.Election
	tooSoonID := ""
	extends := 0
	for i, election := range elections {
		plan[i].election = election
		if !isOpenStatus(election.Status) {
			plan[i].action = endDateSkipClosed
			continue
		}
		if election.EndDate.Unix() == newEnd.Unix() {
			plan[i].action = endDateNoOp
			continue
		}
		id := targets[i].ID.Hex()
		// the chain counts the duration from the election's own start, which can differ per question
		secs := newEnd.Unix() - election.StartDate.Unix()
		if secs <= 0 || secs > math.MaxUint32 || secs > maxSecs {
			return nil, fmt.Errorf("question %s: the new end is out of range for an election started at %s "+
				"(at most %d days); nothing was changed",
				id, election.StartDate.UTC().Format(time.RFC3339), subscriptions.MaxProcessDurationDays)
		}
		if newEnd.Unix() < election.EndDate.Unix() {
			return nil, fmt.Errorf("question %s already ends at %s, after the new end date; nothing was changed",
				id, election.EndDate.UTC().Format(time.RFC3339))
		}
		if !election.EndDate.After(now.Add(time.Duration(extends+1) * perQuestionBudget)) {
			if tooSoon == nil || election.EndDate.Before(tooSoon.EndDate) {
				tooSoon, tooSoonID = election, id
			}
			if lastTooSoon == nil || election.EndDate.After(lastTooSoon.EndDate) {
				lastTooSoon = election
			}
		}
		plan[i].action, plan[i].secs = endDateExtend, uint32(secs)
		extends++
	}
	if tooSoon != nil {
		end := tooSoon.EndDate.UTC().Format(time.RFC3339)
		verb := "ends"
		if !tooSoon.EndDate.After(now) {
			verb = "ended"
		}
		repair := ""
		for _, step := range plan {
			if step.action == endDateNoOp {
				// another election already ends at newEnd: this is the repair of a partial job
				// the retry only works once every too-soon question has ended: the latest one counts
				if !lastTooSoon.EndDate.After(now) {
					repair = "; send the same endDate again in a minute, once the chain marks the too-close " +
						"questions ended, to finish (they will be skipped)"
				} else {
					repair = fmt.Sprintf("; send the same endDate again after %s to finish (questions that have "+
						"ended by then will be skipped as ended)", lastTooSoon.EndDate.UTC().Format(time.RFC3339))
				}
				break
			}
		}
		return nil, fmt.Errorf("question %s %s at %s, too soon to extend safely; nothing was changed%s",
			tooSoonID, verb, end, repair)
	}
	if extends > 0 && !newEnd.After(now.Add(endDateSubmitLead+time.Duration(extends)*perQuestionBudget)) {
		return nil, fmt.Errorf("endDate %s is too soon to extend %d questions safely; nothing was changed",
			newEnd.UTC().Format(time.RFC3339), extends)
	}
	return plan, nil
}
