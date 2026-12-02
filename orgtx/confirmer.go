package orgtx

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/vocdoni/saas-backend/account"
	"github.com/vocdoni/saas-backend/db"
	"github.com/vocdoni/saas-backend/errors"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.vocdoni.io/dvote/log"
)

// Vars so tests can shorten them.
var (
	// MempoolTTL is the number of blocks the node keeps a tx in its mempool: vochain's
	// transactionBlocksTTL (dvote vochain/app.go).
	MempoolTTL uint32 = 60
	// PublishExpiryMargin is the number of blocks past MempoolTTL before an unmined publish tx is
	// dead (~30 min in all): declaring a NEW_PROCESS dead early risks a duplicate, paid election.
	PublishExpiryMargin uint32 = 120
	// ExpiryMargin is that margin for the other kinds (~15 min in all): an early death there only
	// fails a job whose change applied later, which statussync corrects.
	ExpiryMargin uint32 = 30
	// stallBlocks is how long the lowest live record may sit unmined at the account's next nonce, or
	// above it, before it is resent (resendStalled) or its organization drains.
	stallBlocks uint32 = 6
)

// maxStallResends is how many times a stalled record is resent before its organization drains.
const maxStallResends = 3

// resendLockWait is how long the confirmer waits for an organization's lock to resend a stalled tx.
const resendLockWait = time.Second

// stallResend is how many times a stalled record was resent, and the height of the last time.
type stallResend struct {
	count  int
	height uint32
}

// NotSentError is the job entry error of a target whose tx was never sent: sending the request again
// may succeed.
const NotSentError = "transaction not sent, retry"

// deadReasonMessages are the job entry errors of dead records, by reason.
var deadReasonMessages = map[db.OrgTxDeadReason]string{
	db.OrgTxNotSent:    NotSentError,
	db.OrgTxRejected:   "rejected by the chain",
	db.OrgTxSuperseded: "not mined: another transaction took its nonce",
	db.OrgTxExpired:    "not mined in time",
	db.OrgTxGap:        "dropped behind another transaction, send the request again",
}

// ledgerJobTypes are the job types whose outcome the ledger writes.
var ledgerJobTypes = []db.JobType{db.JobTypeSetProcessStatus, db.JobTypeSetProcessEndDate, db.JobTypeSetProcessCensus}

// Start takes over what a previous process left: it adopts and holds the jobs of records still live
// or unhandled, and finishes the pending ledger jobs whose records all settled. Call it before the
// tx job sweep first runs, or that sweep fails the adopted jobs.
func (l *Ledger) Start() error {
	live, err := l.cfg.DB.LiveOrgTxs()
	if err != nil {
		return err
	}
	unhandled, err := l.cfg.DB.UnhandledOrgTxs()
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	var ids []string
	for _, rec := range append(live, unhandled...) {
		// a publish job is its worker's, which died with the process
		if rec.Kind != db.OrgTxPublish && rec.JobID != "" && !seen[rec.JobID] {
			seen[rec.JobID] = true
			ids = append(ids, rec.JobID)
		}
	}
	if err := l.cfg.DB.AdoptTxJobs(ids); err != nil {
		return err
	}
	// a crash between settling a job's last record and writing the job leaves it pending
	pending, err := l.cfg.DB.PendingJobIDs(ledgerJobTypes...)
	if err != nil {
		return err
	}
	// held only once every read succeeded: a failed Start is retried, and a hold counts
	for _, id := range ids {
		l.cfg.Hold(id)
	}
	for _, id := range pending {
		if !seen[id] {
			l.finishOrphan(id)
		}
	}
	return nil
}

// finishOrphan finishes a pending job none of whose records is live or unhandled, if it has any.
func (l *Ledger) finishOrphan(jobID string) {
	recs, err := l.cfg.DB.OrgTxsByJob(jobID)
	if err != nil || len(recs) == 0 {
		return // not a ledger job: the old sweep closes it
	}
	l.cfg.Hold(jobID)
	if err := l.FinishJob(jobID); err != nil {
		log.Warnw("could not finish an org tx job, will retry", "jobId", jobID, "error", err)
		l.unfinished[jobID] = true // Start runs before Run, so the confirmer's map is still ours
	}
}

// Run confirms the live records every account.TxPollInterval until ctx ends.
func (l *Ledger) Run(ctx context.Context) {
	for {
		l.safeTick()
		select {
		case <-ctx.Done():
			return
		case <-time.After(account.TxPollInterval):
		}
	}
}

// safeTick is tick, recovering a panic so one bad record cannot take the process down.
func (l *Ledger) safeTick() {
	defer func() {
		if r := recover(); r != nil {
			log.Errorw(fmt.Errorf("org tx confirmer panicked: %v", r), "org tx confirmation pass failed")
		}
	}()
	l.tick()
}

// tick is one confirmation pass: it settles what the chain decided, ends finished drains, runs the
// settle handlers and finishes the jobs they completed.
func (l *Ledger) tick() {
	live, err := l.cfg.DB.LiveOrgTxs()
	if err != nil {
		log.Warnw("could not load live org txs", "error", err)
		return
	}
	alive := map[bson.ObjectID]bool{}
	for _, rec := range live {
		alive[rec.ID] = true
	}
	maps.DeleteFunc(l.notFound, func(id bson.ObjectID, _ bool) bool { return !alive[id] })
	maps.DeleteFunc(l.resends, func(id bson.ObjectID, _ stallResend) bool { return !alive[id] })
	causes, err := l.cfg.DB.OrgTxDrainCauses()
	if err != nil {
		log.Warnw("could not read the org tx drains", "error", err)
		return
	}
	for org, recs := range byOrg(live) {
		l.resolveOrg(org, recs, causes)
	}
	draining, err := l.endDrains()
	if err != nil {
		log.Warnw("could not end org tx drains", "error", err)
		return
	}
	l.handleSettled(draining)
}

// byOrg groups records, kept in nonce order, by organization.
func byOrg(recs []db.OrgTx) map[common.Address][]db.OrgTx {
	m := map[common.Address][]db.OrgTx{}
	for _, rec := range recs {
		m[rec.OrgAddress] = append(m[rec.OrgAddress], rec)
	}
	return m
}

// resolveOrg settles the live records of org, in nonce order, against the chain. causes are the
// drain causes read at the start of the tick.
func (l *Ledger) resolveOrg(org common.Address, recs, causes []db.OrgTx) {
	// the nonce is read before any hash, from the same node: the indexer commits a block before
	// the state, so a nonce past a record's means the block that took it is indexed
	chainNonce, err := l.cfg.Chain.AccountNonce(org)
	if err != nil {
		log.Warnw("could not read the account nonce to confirm org txs", "org", org.Hex(), "error", err)
		return
	}
	cause := drainCauseOf(causes, org)
	height := sync.OnceValues(l.cfg.Chain.ChainHeight)
	for i := range recs {
		rec := recs[i]
		state, reason := l.resolve(rec, chainNonce, height)
		if state == db.OrgTxLive {
			// the lowest live record not mining at or above the account's nonce stalls the rest
			h, err := height()
			if i > 0 || cause != nil || err != nil || rec.Nonce < chainNonce || h < rec.SubmittedHeight+stallBlocks {
				continue
			}
			switch l.resendStalled(&rec, chainNonce, h) {
			case stallWait:
				continue
			case stallRefused:
				state, reason = db.OrgTxDead, db.OrgTxRejected
			default:
				if ok, err := l.cfg.DB.SetOrgTxDrainCause(rec.ID); err != nil || !ok {
					log.Warnw("could not start an org tx drain", "org", org.Hex(), "error", err)
					continue
				}
				log.Warnw("org tx stalled, draining", "org", org.Hex(), "nonce", rec.Nonce)
				cause = &rec
				continue
			}
		}
		switch state {
		case db.OrgTxMined:
			rec.State = db.OrgTxMined
		case db.OrgTxDead:
			rec.State, rec.DeadReason = db.OrgTxDead, reason
			switch {
			case cause != nil && rec.Nonce > cause.Nonce:
				rec.DeadReason = db.OrgTxGap
			case cause == nil && i < len(recs)-1 && reason != db.OrgTxSuperseded:
				// the live records above can never mine past this nonce
				rec.DrainCause = true
			default:
				// the cause, a record with nothing live above it, or a superseded one (its nonce was
				// consumed, so those above can still mine) keeps its own reason
			}
		default:
			continue
		}
		// a record that changed since it was read settles nothing, and so causes no drain
		if l.settle(&rec) && rec.DrainCause {
			log.Warnw("org tx died under live ones, draining", "org", org.Hex(), "nonce", rec.Nonce, "reason", rec.DeadReason)
			cause = &rec
		}
	}
}

// stallAction is what the confirmer does with a stalled record (resendStalled).
type stallAction int

const (
	// stallDrain drains the organization: resending cannot help, or did not.
	stallDrain stallAction = iota + 1
	// stallWait leaves the record as it is: resent, or to resend later.
	stallWait
	// stallRefused kills the record as rejected: the node's CheckTx refused its own bytes.
	stallRefused
)

// resendStalled resends a stalled record's stored bytes unchanged (same nonce and hash: it can
// apply once at most), at most maxStallResends times, stallBlocks apart, outside a maintenance
// window. A tx above the account's nonce waits on a nonce no record holds: resending cannot help.
func (l *Ledger) resendStalled(rec *db.OrgTx, chainNonce, h uint32) stallAction {
	last, resent := l.resends[rec.ID]
	switch {
	case rec.Nonce != chainNonce || len(rec.SignedTx) == 0 || last.count >= maxStallResends:
		return stallDrain
	case l.paused() || (resent && h < last.height+stallBlocks):
		return stallWait
	}
	// under the lock, so a Resubmit's newer version is recorded before these bytes can be refused
	ctx, cancel := context.WithTimeout(context.Background(), resendLockWait)
	defer cancel()
	unlock, err := l.cfg.Lock(ctx, rec.OrgAddress)
	if err != nil {
		return stallWait
	}
	defer unlock()
	l.resends[rec.ID] = stallResend{count: last.count + 1, height: h}
	results, err := l.cfg.Chain.SubmitSignedTxBatch([][]byte{rec.SignedTx})
	switch {
	case err != nil || len(results) != 1:
		// a whole-batch refusal (429, auth) says nothing of the copy sent before either
		log.Warnw("could not resend a stalled org tx", "org", rec.OrgAddress.Hex(), "nonce", rec.Nonce, "error", err)
		return stallWait
	case results[0].Status != account.BatchFailed || results[0].InCache:
		log.Infow("resent a stalled org tx", "org", rec.OrgAddress.Hex(), "nonce", rec.Nonce)
		if _, err := l.cfg.DB.SetOrgTxSent(rec.ID, h, rec.SignedTx); err != nil {
			log.Warnw("could not record a resent org tx", "org", rec.OrgAddress.Hex(), "nonce", rec.Nonce, "error", err)
		}
		return stallWait
	case !checkTxRejected(results[0].Err):
		log.Warnw("node could not take a stalled org tx", "org", rec.OrgAddress.Hex(), "nonce", rec.Nonce,
			"error", results[0].Err)
		return stallWait
	}
	refused := results[0].Err
	// a nonce taken meanwhile is refused too: the hash lookups decide that record next pass
	if n, err := l.cfg.Chain.AccountNonce(rec.OrgAddress); err != nil || n != chainNonce {
		return stallWait
	}
	log.Warnw("node refused a stalled org tx", "org", rec.OrgAddress.Hex(), "nonce", rec.Nonce, "error", refused)
	rec.DeadDetail = refused
	return stallRefused
}

// sendTxFailedPrefix and errorCodePrefix start the batch item errors that carry a CheckTx refusal
// (dvote api ErrVochainSendTxFailed, and ErrVochainReturnedErrorCode on vocone).
const (
	sendTxFailedPrefix = "vochain SendTx failed: "
	errorCodePrefix    = "vochain replied with error code: "
)

// notCheckTx are the cometbft mempool and broadcast errors dvote also reports as SendTx failures:
// the node never judged the tx, so a copy it holds may still mine.
var notCheckTx = []string{
	"mempool is full", "mempool is still rechecking", "already exists in cache", "already in mempool",
	"already received from the same sender", "Tx too large", "tx pre check", "appConn mempool",
	"broadcast confirmation not received", "broadcast error on transaction validation",
	"endpoint is closed while node is catching up", "no result returned from broadcast tx",
	"context deadline exceeded", "context canceled",
}

// checkTxRejected reports whether a batch item error is the node's CheckTx refusing the tx itself;
// any other error (a full mempool, an overloaded or unreachable node) leaves it undecided.
func checkTxRejected(msg string) bool {
	if strings.HasPrefix(msg, errorCodePrefix) {
		return true
	}
	rest, ok := strings.CutPrefix(msg, sendTxFailedPrefix)
	return ok && !slices.ContainsFunc(notCheckTx, func(s string) bool { return strings.Contains(rest, s) })
}

// resolve applies the resolution rules to a live record and returns its new state (live when the
// chain has not decided) and, when dead, why.
func (l *Ledger) resolve(rec db.OrgTx, chainNonce uint32, height func() (uint32, error),
) (db.OrgTxState, db.OrgTxDeadReason) {
	if rec.Nonce >= chainNonce {
		delete(l.notFound, rec.ID)
		h, err := height()
		margin := ExpiryMargin
		if rec.Kind == db.OrgTxPublish {
			margin = PublishExpiryMargin
		}
		if err != nil || h <= rec.SubmittedHeight+MempoolTTL+margin {
			return db.OrgTxLive, ""
		}
		return db.OrgTxDead, db.OrgTxExpired
	}
	// past its nonce: mined if any hash is, superseded once every lookup said not found twice running
	for _, hash := range rec.Hashes {
		mined, err := l.cfg.Chain.TxMined(hash)
		if err != nil || mined {
			delete(l.notFound, rec.ID)
			if mined {
				return db.OrgTxMined, ""
			}
			return db.OrgTxLive, ""
		}
	}
	if !l.notFound[rec.ID] {
		l.notFound[rec.ID] = true
		return db.OrgTxLive, ""
	}
	delete(l.notFound, rec.ID)
	return db.OrgTxDead, db.OrgTxSuperseded
}

// drainCauseOf returns org's drain cause among causes, or nil.
func drainCauseOf(causes []db.OrgTx, org common.Address) *db.OrgTx {
	for i := range causes {
		if causes[i].OrgAddress == org {
			return &causes[i]
		}
	}
	return nil
}

// settle writes rec's new state if it is still live, reporting whether it did; only the winner's
// handler runs, later.
func (l *Ledger) settle(rec *db.OrgTx) bool {
	ok, err := l.cfg.DB.SettleOrgTx(rec)
	if err != nil {
		log.Warnw("could not settle an org tx", "org", rec.OrgAddress.Hex(), "nonce", rec.Nonce, "error", err)
	}
	return ok
}

// endDrains ends the drain of every organization with no live record left, and returns those still
// draining.
func (l *Ledger) endDrains() (map[common.Address]bool, error) {
	causes, err := l.cfg.DB.OrgTxDrainCauses()
	if err != nil || len(causes) == 0 {
		return nil, err
	}
	live, err := l.cfg.DB.LiveOrgTxs()
	if err != nil {
		return nil, err
	}
	liveOrgs := byOrg(live)
	draining := map[common.Address]bool{}
	for _, cause := range causes {
		if len(liveOrgs[cause.OrgAddress]) > 0 {
			draining[cause.OrgAddress] = true
			continue
		}
		if err := l.cfg.DB.ClearOrgTxDrain(cause.OrgAddress); err != nil {
			return nil, err
		}
		log.Infow("org tx drain ended", "org", cause.OrgAddress.Hex())
	}
	return draining, nil
}

// handleSettled runs the settle handler of every settled record that has not had it, in nonce order
// per organization, then finishes the jobs it touched. A failed handler is retried next pass.
func (l *Ledger) handleSettled(draining map[common.Address]bool) {
	recs, err := l.cfg.DB.UnhandledOrgTxs()
	if err != nil {
		log.Warnw("could not load unhandled org txs", "error", err)
		return
	}
	// a failed handler holds back the later ones of its organization: they run in nonce order
	blocked := map[common.Address]bool{}
	for _, rec := range recs {
		if blocked[rec.OrgAddress] {
			continue
		}
		if rec.Kind == db.OrgTxCensusSize && rec.DeadReason == db.OrgTxGap && rec.Attempt < 2 && l.cfg.ResendCensus != nil {
			// no caller retries a resize: it goes again once, after the drain and any maintenance window
			if draining[rec.OrgAddress] || l.paused() {
				continue
			}
			if !l.resendCensus(rec) {
				continue
			}
		} else if err := l.handle(rec); err != nil {
			log.Warnw("could not handle a settled org tx", "jobId", rec.JobID, "error", err)
			blocked[rec.OrgAddress] = true
			continue
		}
		if err := l.cfg.DB.MarkOrgTxHandled(rec.ID); err != nil {
			log.Warnw("could not mark an org tx handled", "jobId", rec.JobID, "error", err)
			blocked[rec.OrgAddress] = true
			continue
		}
		if rec.Kind != db.OrgTxPublish && rec.JobID != "" {
			l.unfinished[rec.JobID] = true
		}
	}
	// a job whose outcome could not be written is tried again every pass
	for jobID := range l.unfinished {
		if err := l.FinishJob(jobID); err != nil {
			log.Warnw("could not finish an org tx job", "jobId", jobID, "error", err)
			continue
		}
		delete(l.unfinished, jobID)
	}
}

// resendCensus sends a census resize dropped behind a gap again, reporting whether rec is handled:
// a busy organization or question is tried next pass, any other failure fails its entry as a gap.
func (l *Ledger) resendCensus(rec db.OrgTx) bool {
	err := l.cfg.ResendCensus(rec)
	if err == nil {
		return true
	}
	if errors.Is(err, errors.ErrOrgTxBusy) || errors.Is(err, errors.ErrQuestionChangePending) {
		return false
	}
	log.Warnw("could not resend a census resize", "jobId", rec.JobID, "error", err)
	if err := l.handle(rec); err != nil {
		log.Warnw("could not handle a settled org tx", "jobId", rec.JobID, "error", err)
		return false
	}
	return true
}

// handle applies a settled record to its job entry and, for a mined status, to the question.
// Idempotent: a crash before MarkOrgTxHandled runs it again.
func (l *Ledger) handle(rec db.OrgTx) error {
	if rec.Kind == db.OrgTxPublish {
		return nil // the publish worker settles its own job; the record only settles the nonce
	}
	entry := db.QuestionJobResult{QuestionID: rec.QuestionID.Hex(), Status: db.JobStatusCompleted}
	if rec.State == db.OrgTxDead {
		if rec.Kind == db.OrgTxStatus {
			l.reconcile(rec.QuestionID)
		}
		entry.Status, entry.Error = db.JobStatusFailed, deadReasonMessages[rec.DeadReason]
		if rec.DeadReason == db.OrgTxRejected && rec.DeadDetail != "" {
			entry.Error += ": " + rec.DeadDetail
		}
	} else if rec.Kind == db.OrgTxStatus {
		q, err := l.cfg.DB.Question(rec.QuestionID)
		switch {
		case errors.Is(err, db.ErrNotFound):
		case err != nil:
			return err
		default:
			if err := l.cfg.DB.SetQuestionStatus(q.ID, rec.Target); err != nil {
				return err
			}
			if l.cfg.Confirm != nil {
				l.cfg.Confirm(q.UpstreamID, rec.Target)
			}
		}
	}
	return l.cfg.DB.SetJobQuestionEntry(rec.JobID, entry)
}

// reconcile asks the status syncer to compare a question's stored status with the chain: a dead
// status tx may still have mined (expiry margin) or the chain may differ. Best effort.
func (l *Ledger) reconcile(questionID bson.ObjectID) {
	if l.cfg.Reconcile == nil {
		return
	}
	if q, err := l.cfg.DB.Question(questionID); err == nil && len(q.UpstreamID) > 0 {
		l.cfg.Reconcile(q.UpstreamID, q.Status)
	}
}

// FinishJob writes a ledger job's outcome (completed unless an entry failed; an end date job stores
// the new end first) and releases it, once no record of it is live or unhandled. A deleted job is
// finished.
func (l *Ledger) FinishJob(jobID string) error {
	recs, err := l.cfg.DB.OrgTxsByJob(jobID)
	if err != nil {
		return err
	}
	for _, rec := range recs {
		if rec.State == db.OrgTxLive || rec.HandledAt.IsZero() {
			return nil
		}
	}
	job, err := l.cfg.DB.Job(jobID)
	if errors.Is(err, db.ErrNotFound) {
		l.cfg.Release(jobID)
		return nil
	}
	if err != nil {
		return err
	}
	if job.Status == db.JobStatusPending {
		status, msg := l.jobOutcome(job, recs)
		if _, err := l.cfg.DB.FinishTxJob(jobID, status, msg); err != nil {
			return err
		}
	}
	l.cfg.Release(jobID)
	return nil
}

// EndDateOutcome is the end date job rule: an error, the job's message, when an entry failed or
// none reached the new end; nil when the new end may be stored.
func EndDateOutcome(entries []db.QuestionJobResult) error {
	failed, reached := 0, false
	for _, e := range entries {
		switch {
		case e.Status == db.JobStatusFailed:
			failed++
		case e.Status == db.JobStatusCompleted && e.Error == "":
			reached = true
		default:
			// a skipped closed question reaches nothing
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d questions failed; send the same endDate again to finish the rest",
			failed, len(entries))
	}
	if !reached {
		return fmt.Errorf("no open question left to extend; nothing was changed")
	}
	return nil
}

// jobOutcome decides a finished ledger job's status and error, storing an end date job's new end.
func (l *Ledger) jobOutcome(job *db.Job, recs []db.OrgTx) (db.JobStatus, string) {
	var entries []db.QuestionJobResult
	if job.Result != nil {
		entries = job.Result.Questions
	}
	var failures []string
	attempted := 0
	for _, e := range entries {
		if !e.NoOp {
			attempted++
		}
		if e.Status == db.JobStatusFailed {
			failures = append(failures, fmt.Sprintf("question %s: %s", e.QuestionID, e.Error))
		}
	}
	switch job.Type {
	case db.JobTypeSetProcessStatus:
		if len(failures) > 0 {
			return db.JobStatusFailed, fmt.Sprintf("%d of %d questions failed to change status", len(failures), len(entries))
		}
	case db.JobTypeSetProcessEndDate:
		if err := EndDateOutcome(entries); err != nil {
			return db.JobStatusFailed, err.Error()
		}
		if len(recs) == 0 {
			return db.JobStatusFailed, "could not store the new end date"
		}
		end, err := time.Parse(time.RFC3339, recs[0].Target)
		if err == nil {
			err = l.cfg.DB.ExtendVotingProcessEndDate(recs[0].ProcessID, end)
		}
		if err != nil {
			log.Warnw("could not store a process end date", "jobId", job.JobID, "error", err)
			return db.JobStatusFailed, "could not store the new end date"
		}
	case db.JobTypeSetProcessCensus:
		if len(failures) > 0 {
			return db.JobStatusFailed, fmt.Sprintf("%d of %d census resizes failed: %s",
				len(failures), attempted, strings.Join(failures, "; "))
		}
		if err := l.cfg.DB.SetJobResultStatus(job.JobID, string(db.JobStatusCompleted)); err != nil {
			log.Warnw("could not set a census job's result status", "jobId", job.JobID, "error", err)
		}
	default:
		// only ledger job types reach here
	}
	return db.JobStatusCompleted, ""
}

// SubmitWhenFree submits org's batch prepare returns, preparing it again after each wait, until it
// is sent, nothing is left to send, or ctx ends: a background caller waits out a busy lock, a drain
// and a question with a live record this way. Nothing is prepared while org drains or Paused holds.
func (l *Ledger) SubmitWhenFree(ctx context.Context, org common.Address, prepare func() (Batch, error),
) ([]Outcome, error) {
	for {
		// in a maintenance window the chain is down on purpose: preparing would only fail the targets
		if draining, derr := l.cfg.DB.OrgTxDraining(org); !l.paused() && (derr != nil || !draining) {
			b, err := prepare()
			if err != nil || len(b.Txs) == 0 {
				return nil, err
			}
			out, err := l.Submit(ctx, b)
			if !errors.Is(err, errors.ErrOrgTxBusy) && !errors.Is(err, errors.ErrQuestionChangePending) {
				return out, err
			}
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(account.TxPollInterval):
		}
	}
}
