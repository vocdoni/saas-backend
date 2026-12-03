package api

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/go-chi/chi/v5"
	"github.com/vocdoni/saas-backend/account"
	"github.com/vocdoni/saas-backend/api/apicommon"
	"github.com/vocdoni/saas-backend/db"
	"github.com/vocdoni/saas-backend/errors"
	"github.com/vocdoni/saas-backend/internal"
	"github.com/vocdoni/saas-backend/orgtx"
	"github.com/vocdoni/saas-backend/pricing"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.vocdoni.io/dvote/crypto/ethereum"
	"go.vocdoni.io/dvote/log"
	"go.vocdoni.io/proto/build/go/models"
)

// maxPublishRounds bounds how many times one publish attempt re-batches the not-yet-confirmed
// questions. Running out is a transient failure: the attempt is retried (publishRetryAttempts),
// keeping the questions already mined.
const maxPublishRounds = 3

// publishRetryAttempts bounds how many times the service retries a publish that failed for a
// transient reason (the chain or the tx queue, never the draft) before it gives up: abandons the
// attempt and credits the payer's wallet back.
const publishRetryAttempts = 5

// publishRetryBackoff is the delay before the first retry; each further retry doubles it (5s, 10s,
// 20s, 40s, 80s: about 2.5 minutes in all). The job stays pending meanwhile. A var so tests can
// shorten it.
//
// The backoff is not the job's whole duration: each of the 6 attempts runs up to maxPublishRounds
// rounds, and a round waits up to 40 s per question (account.WaitTxMined) on a chain that does not
// mine. The worst case is 6 × 3 × 40 s × questions + the backoff: ~15 minutes for one question, over
// 3 hours for MaxQuestionsPerProcess. Not bounded on purpose: the claim is renewed throughout, and
// cutting it short would only turn a slow publish into a failed one.
var publishRetryBackoff = 5 * time.Second

// transientPublishError marks a publish failure that a later attempt may get past: the chain did
// not answer or confirm, or the tx queue was full. Every other failure comes from the draft or the
// server's own state and fails the publish at once.
type transientPublishError struct{ err error }

func (e transientPublishError) Error() string { return e.err.Error() }

func (e transientPublishError) Unwrap() error { return e.err }

// transient marks err as a transientPublishError.
func transient(err error) error { return transientPublishError{err: err} }

// errPublishClaimLost reports that the publishing marker this worker held is gone: released or
// reclaimed as stale. The process is no longer the worker's, so it stops without touching it.
var errPublishClaimLost = fmt.Errorf("publish claim lost")

// electionParamsForQuestion builds the single-election params for one question by combining
// the process's dates with the question's ballot config (translated) and the server-computed
// maxCensusSize. For a process that commits its metadata hash the document carries only the
// question: the process text and media belong to the parent election (electionParamsForParent).
// Without a parent, every question's document carries them.
func electionParamsForQuestion(
	vp *db.VotingProcess, q *db.VotingProcessQuestion, census *db.Census,
) (*db.ElectionParams, error) {
	voteType, err := account.VoteTypeFromQuestion(q)
	if err != nil {
		return nil, err
	}
	maxCensusSize := account.ComputeMaxCensusSize(q.EligibleMemberIDs, census.Size)
	if maxCensusSize == 0 {
		return nil, fmt.Errorf("cannot determine census size for question")
	}
	ep := questionMetadataParams(q)
	ep.StartDate = vp.StartDate
	ep.EndDate = vp.EndDate
	ep.VoteType = voteType
	ep.ElectionType = account.ElectionTypeFromQuestion(q)
	ep.MaxCensusSize = maxCensusSize
	if !vp.CommitMetadataHash {
		ep.Header, ep.StreamURI = vp.Header, vp.StreamURI
		ep.ProcessTitle, ep.ProcessDescription = vp.Title, vp.Description
	}
	return ep, nil
}

// questionMetadataParams returns the part of a question's election params that its
// ElectionMetadata document is built from: the question's text and display info, without ballot
// or census settings.
func questionMetadataParams(q *db.VotingProcessQuestion) *db.ElectionParams {
	questionMeta, choicesMeta := account.QuestionDisplayMeta(q.Metadata)
	return &db.ElectionParams{
		Title:       q.Title,
		Description: q.Description,
		Questions: []db.Question{{
			Title:       q.Title,
			Description: q.Description,
			Choices:     q.Choices,
			Meta:        questionMeta,
			ChoicesMeta: choicesMeta,
		}},
		// unique per question, so its content-addressed metadata URL is too (see db.ElectionParams.Meta)
		Meta: map[string]any{"questionId": q.ID.Hex()},
	}
}

// metadataDoc builds the ElectionMetadata document of ep, committing mediaHashes (the hashes of
// its images, see imageHasher) as meta.mediaHashes, and its SHA-256: the object is served back
// byte for byte, so this is the hash of what its URL serves and the election commits on chain.
// Publish and the metadata edit of a published process both build through here, so an edited
// election serves a document built exactly like the one it was published with, and unchanged
// content yields the very same hash.
func metadataDoc(ep *db.ElectionParams, mediaHashes map[string]string) (doc, hash []byte, err error) {
	ep.MediaHashes = mediaHashes
	doc, err = account.BuildElectionMetadata(ep)
	if err != nil {
		return nil, nil, err
	}
	sum := sha256.Sum256(doc)
	return doc, sum[:], nil
}

// electionParamsForParent builds the params of a process's parent election: a metadata-only
// election carrying the process-level metadata (title, description, media), so the process is
// described by one on-chain document and hash. Each question election is linked to it on chain
// (NewProcessParams.ParentProcessID) and every vote attests its metadata hash. It runs over the
// process's dates and is never voted on: its document has no questions, and it is built
// metadata-only (no vote options, envelope or census), which the chain refuses votes on.
func electionParamsForParent(vp *db.VotingProcess) *db.ElectionParams {
	return &db.ElectionParams{
		Title:        vp.Title,
		Description:  vp.Description,
		Header:       vp.Header,
		StreamURI:    vp.StreamURI,
		StartDate:    vp.StartDate,
		EndDate:      vp.EndDate,
		ElectionType: db.ElectionType{Autostart: true, Interruptible: true},
		// unique per process, so its content-addressed metadata URL names this parent on chain
		Meta: map[string]any{"processId": vp.ID.Hex()},
	}
}

// reconcileStalePublishing clears publishing markers left behind by a crash/restart/deploy
// (processes whose marker is older than db.PublishStaleAfter), resets their questions so they
// can be published again, and credits back the payer's wallet debit for a publish
// that died before mining anything. Run at startup and once more when the markers a restart found
// still fresh have gone stale (see New); the claim path also reclaims stale markers as a second
// line of defense.
func (a *API) reconcileStalePublishing() {
	claims, err := a.db.StaleVotingProcesses()
	if err != nil {
		log.Warnw("could not scan for stale publishing processes", "error", err)
		return
	}
	for _, claim := range claims {
		a.reconcileStaleClaim(claim)
	}
}

// reconcileStaleClaim takes over one stale claim found by StaleVotingProcesses, resets the
// process's unmined questions, credits back what nothing mined and clears the claim.
func (a *API) reconcileStaleClaim(claim db.StalePublishClaim) {
	id := claim.ID
	// take over only the claim the scan found, and only while it is still stale: a sibling
	// replica or a publish may have reclaimed the process since, and its fresh claim must
	// survive. Holding the claim, no publish can start on the process while its questions are
	// reset and its payment reverted.
	owner, reclaimed, e := a.db.ReclaimStalePublishClaim(claim)
	if e != nil {
		log.Warnw("could not reclaim stale publishing marker", "processId", id.Hex(), "error", e)
		return
	}
	if !reclaimed {
		return
	}
	// mined questions keep their election ids: this only resets the unmined ones
	if e := a.db.ResetQuestionsPublish(id); e != nil {
		log.Warnw("could not reset questions of stale publishing process", "processId", id.Hex(), "error", e)
	}
	// the publish it held died with the worker: a final failure, so the wallet debit goes back
	if e := a.reversePublishDebit(id); e != nil {
		log.Errorw(e, "could not credit back the wallet debit of a stale publish; "+
			"it stays paid, or owes the credit to its next publish, checkout or delete")
	}
	if e := a.db.ClearVotingProcessPublishing(id, owner); e != nil {
		log.Warnw("could not release the stale publish reconcile claim", "processId", id.Hex(), "error", e)
	}
	if vp, questions, e := a.db.ProcessWithQuestions(id); e == nil && vp.PublishSubmitted {
		log.Warnw("stale publish left unresolved", "processId", id.Hex(), "txHashes", publishTxHashes(questions))
		return
	}
	log.Infow("reconciled stale publishing process", "processId", id.Hex())
}

// publishTarget is what a publish acts on: the process, its questions and census, and the
// user asking. The preflight and the publish that follows it take the same one.
type publishTarget struct {
	vp        *db.VotingProcess
	questions []db.VotingProcessQuestion
	census    *db.Census
	user      *db.User
	// ceilingCents, when positive, is the most the publish debit may charge (debitProcessWalletUpTo)
	ceilingCents pricing.Cents
}

// publishPreflightProblems returns every reason a process would fail to publish that can be
// determined synchronously (without building/funding a tx or touching the chain): the structural
// checks, plus the role/duration/integrator denials that would otherwise only surface asynchronously
// as an opaque job failure. It is shared by GET .../check (reported as {valid,errors}) and by
// publish (enforced before enqueueing). Funding and chain submission stay async.
//
// questionsMismatch singles out the one problem that is not the caller's request but the server's
// own data state — a stored question set that does not match the process. Publish answers that with
// a 409 rather than a 400; the dry-run ignores the flag and just reports the problem.
//
// denied is the organization's typed refusal (OrgCanPublishProcess: the integrator's own org,
// 40174, or the 90-day duration cap), or 40025 for a certificate census while certificate auth is
// off, also listed in problems. Publish answers it as that error,
// as draft creation does, rather than folding it into a 400.
func (a *API) publishPreflightProblems(t publishTarget) (problems []string, questionsMismatch bool, denied error) {
	vp, questions, census, user := t.vp, t.questions, t.census, t.user
	problems = validateVotingProcessForPublish(vp, questions, census)
	if p := questionSetProblem(vp, questions); p != "" {
		problems = append(problems, p)
		questionsMismatch = true
	}
	if census == nil {
		return problems, questionsMismatch, nil // the checks below need the census
	}
	// a resume must still mint the remaining questions of a partially published anonymous process
	if a.anonymousCensusRefused(census.Anonymous) && !anyMined(questions) {
		problems = append(problems, anonymousVotingUnavailable)
	}
	// a draft created while the feature was on cannot publish once the gateway keys are gone
	if census.CertAuth && !a.csp.CertAuthEnabled() && !anyMined(questions) {
		denied = errCertAuthDisabled()
		problems = append(problems, denied.Error())
	}
	orgDoc, err := a.db.Organization(vp.OrgAddress)
	if err != nil {
		return append(problems, "organization not found"), questionsMismatch, denied
	}
	if !user.HasRoleFor(vp.OrgAddress, db.AdminRole) {
		problems = append(problems, "publishing requires the admin role")
	}
	// the largest per-question census: a process whose every question has no voter cannot publish
	var maxSize uint64
	for i := range questions {
		if s := account.ComputeMaxCensusSize(questions[i].EligibleMemberIDs, census.Size); s > maxSize {
			maxSize = s
		}
	}
	// an auth-only census with no members and no eligibility subsets has no voters; it would pass
	// the checks below but fail in the worker (electionParamsForQuestion). Reject it here.
	if maxSize == 0 {
		problems = append(problems, "census has no members")
		return problems, questionsMismatch, denied
	}
	start := vp.StartDate
	if start.IsZero() || start.Before(time.Now()) {
		start = time.Now()
	}
	var durationSeconds uint32
	if vp.EndDate.After(start) {
		durationSeconds = uint32(vp.EndDate.Sub(start).Seconds())
	}
	if err := a.subscriptions.OrgCanPublishProcess(orgDoc, durationSeconds); err != nil {
		problems = append(problems, err.Error())
		if denied == nil { // the certificate refusal above wins
			denied = err
		}
	}
	return problems, questionsMismatch, denied
}

// preflightError is the refusal publish answers for what publishPreflightProblems found: 409
// (40172) when the stored question set does not match the process, which has to be repaired
// first; then the organization's typed refusal (403 40174, or the duration cap), as at draft
// creation; and a 400 for anything else. Nil when nothing was found.
func preflightError(problems []string, questionsMismatch bool, denied error) error {
	if len(problems) == 0 {
		return nil
	}
	switch {
	case questionsMismatch:
		return errors.ErrProcessQuestionsMismatch.Withf("process is not ready to publish: %s", strings.Join(problems, "; "))
	case denied != nil:
		return denied
	default:
		return errors.ErrMalformedBody.Withf("process is not ready to publish: %s", strings.Join(problems, "; "))
	}
}

// publishVotingProcessHandler godoc
//
//	@Summary		Publish a voting process
//	@Description	Publish a voting process: one on-chain election per question, submitted as a batch.
//	@Description	A process that commits its metadata hash (commitMetadataHash) first gets a parent
//	@Description	election, and each question election is linked to it. The parent is metadata-only:
//	@Description	it carries the process title, description and media and commits the hash of that
//	@Description	document, is never voted on, and is exposed as the process's upstreamId, metadataURL
//	@Description	and metadataHash (each question's parentUpstreamId names it). Without a parent, each
//	@Description	question's document carries the process text and media. The process is published
//	@Description	only once every election is confirmed; a publish that failed part way resumes with
//	@Description	the missing elections when retried. Requires Admin role (or a `voting:write` key).
//	@Description	Returns 202 with a job id; poll GET /jobs/{jobId}. Idempotent once published.
//	@Description	Transient failures (the chain not answering or confirming, a full tx queue) are retried
//	@Description	by the service up to 5 times, with about 2.5 minutes of backoff between attempts; the job
//	@Description	stays pending meanwhile. Each attempt runs up to 3 rounds, each waiting up to 40 s per
//	@Description	question for its election to be mined, so on a stalled chain the job can stay pending for
//	@Description	6 attempts × 3 rounds × 40 s × questions + 2.5 minutes: about 15 minutes for one question,
//	@Description	over 3 hours for 15. Poll GET /jobs/{jobId} until it is completed or failed.
//	@Description	If the publish finally fails before any election is mined, a failed publish credits the
//	@Description	payer's wallet back (a `creditBack` history row) and publishing again charges again.
//	@Description	A publish that failed after submitting its elections is credited back only once the chain
//	@Description	proves none of them can be mined; until then the draft stays paid, and publishing again
//	@Description	adopts any election that did mine instead of creating a second one, at no new charge.
//	@Description	409 (40172) means the stored questions do not match the process and the draft has to be
//	@Description	saved again before it can be published.
//	@Description	400 (40004) "process is not ready to publish: ..." lists every problem found, including
//	@Description	"anonymous voting is temporarily unavailable" for an anonymous process while the service has
//	@Description	anonymous voting off. A process some of whose questions are already on chain still resumes.
//	@Description	409 (40177) while a top-up checkout opened for the draft is still open: pay it, or, when
//	@Description	the draft's price changed since, call POST /processes/{processId}/checkout again to
//	@Description	replace it (or cancel it with DELETE /processes/{processId}/checkout) and publish again.
//	@Description	A priced process is paid from its payer's wallet (the organization's own, or its
//	@Description	integrator's when managed) at publish. 402 (40178) means the organization's wallet does
//	@Description	not cover it: the error data carries the quote, balanceCents and shortfallCents; top it
//	@Description	up via POST /processes/{processId}/checkout, which publishes once paid. A draft that already
//	@Description	paid part of its price (its census grew since) gets the data's paidCents and censusSize
//	@Description	too, and buys the difference with POST /processes/{processId}/census/checkout. For a managed
//	@Description	organization, 402 (40175) means its integrator's wallet does not cover the price (data:
//	@Description	requiredCents, availableCents), and 402 (40183) that the price would take it past the
//	@Description	spend cap its integrator set (data: capCents, spentCents, requiredCents).
//	@Description	409 (40177) also answers while another draft is paying for a once-per-organization add-on
//	@Description	(branding, custom URL) this one selects, and while it selects one its payment does not
//	@Description	include that the organization has not paid for either: deselect it, or publish once
//	@Description	another process pays for it.
//	@Description	422 (40176) means the census is above 50 000 voters: quote-only, no self-service price.
//	@Description	400 (40025) means the census uses certificate authentication (certAuth) while the service
//	@Description	has it disabled.
//	@Description	With commitMetadataHash, every document also commits, in meta.mediaHashes, the SHA-256
//	@Description	of its images by content (the parent's header; each question's choice images, from
//	@Description	metadata.choices[].image), read from this backend's storage (images are imported when
//	@Description	the process is saved, so publishing fetches nothing); the video stream is never
//	@Description	hashed, only its URL is committed. 422 (40186) means an image is not a readable
//	@Description	stored object; the message names its URL.
//	@Tags			processes
//	@Accept			json
//	@Produce		json
//	@Security		BearerAuth
//	@Param			processId	path		string	true	"Process ID"
//	@Success		202			{object}	apicommon.EnqueuedResponse
//	@Success		200			{object}	apicommon.CreateVotingProcessResponse	"Already published"
//	@Failure		400			{object}	errors.Error							"Not ready to publish (lists every problem)"
//	@Failure		403			{object}	errors.Error							"An integrator's own organization cannot own processes (40174)"
//	@Failure		401			{object}	errors.Error
//	@Failure		402			{object}	errors.Error{data=apicommon.ProcessPaymentRequired}	"Wallet short or spend cap reached"
//	@Failure		404			{object}	errors.Error
//	@Failure		409			{object}	errors.Error	"Publish in progress, out of sync, checkout open, add-on held, org being deleted (40901)"
//	@Failure		422			{object}	errors.Error	"Image not stored (40186), or census size requires a custom quote"
//	@Failure		503			{object}	errors.Error	"Busy (50302 wallet or census growth, 50303 org recovering a dropped tx); Retry-After"
//	@Router			/processes/{processId}/publish [post]
func (a *API) publishVotingProcessHandler(w http.ResponseWriter, r *http.Request) {
	oid, ok := a.votingProcessID(w, r)
	if !ok {
		return
	}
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
	if vp.Published {
		apicommon.HTTPWriteJSON(w, apicommon.CreateVotingProcessResponse{ProcessID: oid.Hex()})
		return
	}
	census, err := a.db.Census(vp.CensusID.Hex())
	if err != nil {
		errors.ErrGenericInternalServerError.WithErr(err).Write(w)
		return
	}
	// full synchronous publish-readiness gate (same as GET .../check): structural checks plus
	// admin role, integrator top-level guard and the 90-day duration cap. Anything
	// predictable is rejected here rather than as an opaque async job failure;
	// only funding and chain submission are left to the worker.
	target := publishTarget{vp: vp, questions: questions, census: census, user: user}
	if err := preflightError(a.publishPreflightProblems(target)); err != nil {
		writeAPIError(w, err)
		return
	}

	// payment gate: a priced process publishes only when its payer's wallet covers what is due,
	// and the 402 carries what is missing so the client can go straight to a top-up checkout.
	// The debit itself happens inside startProcessPublish, after the publish claim.
	if err := a.paymentDueForPublish(vp); err != nil {
		writeAPIError(w, err)
		return
	}

	jobID, err := a.startProcessPublish(r.Context(), target)
	if err != nil {
		if errors.Is(err, errProcessAlreadyPublished) {
			apicommon.HTTPWriteJSON(w, apicommon.CreateVotingProcessResponse{ProcessID: oid.Hex()})
			return
		}
		writeAPIError(w, err)
		return
	}
	apicommon.HTTPWriteJSONStatus(w, http.StatusAccepted, &apicommon.EnqueuedResponse{JobID: jobID})
}

// errProcessAlreadyPublished reports that a publish request found the process already on
// chain — success for the caller, just nothing to enqueue.
var errProcessAlreadyPublished = fmt.Errorf("process already published")

// errPublishFailedAfterDebit is a publish request that failed after the payer's wallet paid for
// it and before its job existed: the debit was credited back and the draft stays unpublished.
// Over HTTP it answers as the error it wraps. The top-up webhook records it as the payment's
// refusal and answers 200: Stripe redelivering would find the payment failed and publish nothing.
type errPublishFailedAfterDebit struct{ err error }

func (e errPublishFailedAfterDebit) Error() string {
	return "publish failed after the payment, which was credited back: " + e.err.Error()
}

func (e errPublishFailedAfterDebit) Unwrap() error { return e.err }

// startProcessPublish runs the post-preflight publish pipeline: atomic claim,
// wallet debit, organization signer, census publication, job creation and enqueue.
// The caller is responsible for preflight (publishPreflightProblems) and authorization.
// It exists apart from the HTTP handler so payment fulfillment can trigger publication
// server-side with the same guarantees. Errors are errors.Error values carrying their
// HTTP semantics (write with writeAPIError), plain errors mapping to 500, or
// errProcessAlreadyPublished. ctx bounds only the lock waits below, never the enqueued work.
func (a *API) startProcessPublish(ctx context.Context, t publishTarget) (string, error) {
	vp, user := t.vp, t.user
	oid := vp.ID
	// atomically claim the process for publishing (duplicate-publish guard). The claim is
	// conditional on the process not having been updated since this snapshot was read
	// (vp.UpdatedAt), so a draft edit racing the publish cannot result in an old snapshot
	// going on chain.
	owner, claimed, err := a.db.ClaimVotingProcessForPublish(oid, vp.UpdatedAt)
	if err != nil {
		return "", fmt.Errorf("failed to claim voting process for publish: %w", err)
	}
	if !claimed {
		if cur, e := a.db.VotingProcess(oid); e == nil {
			switch {
			case cur.Published:
				return "", errProcessAlreadyPublished
			case cur.PublishInProgress():
				return "", errors.ErrPublishInProgress
			case !cur.UpdatedAt.Equal(vp.UpdatedAt):
				return "", errors.ErrStaleUpdate.Withf("process changed after it was read; reload it and publish again")
			}
		}
		return "", errors.ErrPublishInProgress
	}
	committed, debited := false, false
	defer func() {
		if committed {
			return
		}
		// a failure after the wallet paid is final for this request: the money goes back, and a
		// publish that is tried again charges again
		if debited {
			if e := a.reversePublishDebit(oid); e != nil {
				log.Errorw(e, "could not credit back the wallet debit of a failed publish; "+
					"it stays paid, or owes the credit to its next publish, checkout or delete")
			}
		}
		if e := a.db.ClearVotingProcessPublishing(oid, owner); e != nil {
			log.Warnw("could not clear voting process publishing state", "error", e)
		}
	}()
	// under the claim: a teardown that started before it refuses the publish here, and one that
	// starts after finds the draft claimed and stops (see deleteManagedOrganizationHandler)
	if err := a.refuseTearingDown(vp.OrgAddress); err != nil {
		return "", err
	}
	// again under the claim, which a delete takes too: one that refunded and failed between
	// the payment gate and here would otherwise go on chain unpaid
	if err := a.refuseRefundedDraft(vp); err != nil {
		return "", err
	}
	// the snapshot's questions were loaded before the claim; a draft edit in that window bumped
	// updatedAt and was caught above, but reload them under the claim anyway so the published
	// elections can only be built from what is stored now.
	questions, err := a.db.QuestionsByProcess(oid)
	if err != nil {
		return "", fmt.Errorf("failed to reload process questions: %w", err)
	}
	if p := questionSetProblem(vp, questions); p != "" {
		return "", errors.ErrProcessQuestionsMismatch.Withf("%s", p)
	}
	// with commitMetadataHash, every election document commits the hash of the images it shows: the
	// parent's the header, each question's its choice images. One that cannot be hashed refuses the
	// publish here, before anything is charged. Elections already on chain have nothing to hash.
	mediaHashes, questionMediaHashes, err := a.publishMediaHashes(vp, questions)
	if err != nil {
		return "", err
	}

	org, err := a.db.Organization(vp.OrgAddress)
	if err != nil {
		return "", fmt.Errorf("failed to get organization: %w", err)
	}

	// the census is read again under the organization's census growth lock, held until it is
	// written back below: that one read is what the debit prices, what is stored and what the job
	// publishes (maxCensusSize), so a member added concurrently is in all three or lands after
	// them. Bounded like the growth paths (503 50302).
	growthLock, err := a.censusGrowthLocks.lockOrBusy(ctx, org.Address)
	if err != nil {
		return "", err
	}
	releaseGrowth := sync.OnceFunc(growthLock.Unlock)
	defer releaseGrowth()
	census, err := a.db.Census(vp.CensusID.Hex())
	if err != nil {
		return "", fmt.Errorf("failed to reload the census: %w", err)
	}
	// an organization recovering a dropped tx refuses new ones for longer than the worker retries:
	// refuse now, with nothing debited, so the caller (or Stripe's redelivery) comes back later
	draining, err := a.db.OrgTxDraining(org.Address)
	if err != nil {
		return "", fmt.Errorf("failed to read the org tx drain: %w", err)
	}
	if draining {
		return "", orgtx.ErrDraining
	}

	// payment: the process is charged to its payer's wallet here — the only debit of a
	// publish — after the claim, so two concurrent publishes cannot both debit. A publish that
	// then fails for good before mining anything — here, or in the worker once its retries run
	// out — credits the payer's wallet back (reversePublishDebit), and publishing again charges
	// again.
	if err := a.debitProcessWalletUpTo(publishDebit{vp: vp, org: org, census: census, ceilingCents: t.ceilingCents}); err != nil {
		return "", err
	}
	debited = true
	// from here on a failure is credited back by the deferred reversal: reported apart, so the
	// top-up webhook records it as the payment's refusal instead of having Stripe redeliver
	afterDebit := func(err error) (string, error) { return "", errPublishFailedAfterDebit{err: err} }
	if a.publishPreJobFault != nil {
		if err := a.publishPreJobFault(); err != nil {
			return afterDebit(err)
		}
	}

	orgSigner, err := account.OrganizationSigner(a.secret, org.SignerSeedValue(), org.Nonce)
	if err != nil {
		return afterDebit(errors.ErrGenericInternalServerError.Withf("could not restore organization signer: %v", err))
	}
	// root = CSP public key; the on-chain census authorization is delegated to the CSP for every
	// question. A blind (anonymous) census publishes the CSP blind public key instead, so the
	// Vochain verifies each ballot's blind ECDSA proof against it under census origin OFF_CHAIN_CA_V2.
	cspPubKey, err := a.csp.PubKey()
	if census.Anonymous {
		cspPubKey, err = a.csp.BlindPubKey()
	}
	if err != nil {
		return afterDebit(errors.ErrGenericInternalServerError.Withf("could not get csp public key: %v", err))
	}
	census.Published = db.PublishedCensus{Root: cspPubKey, URI: a.serverURL, CreatedAt: time.Now()}
	if _, err := a.db.SetCensus(census); err != nil {
		return afterDebit(fmt.Errorf("failed to publish census: %w", err))
	}
	// stored and fixed in the worker's snapshot: a member added from here on is growth of this
	// process, which the growth guard prices once its elections take votes
	releaseGrowth()

	jobID, err := apicommon.NewJobID()
	if err != nil {
		return afterDebit(fmt.Errorf("failed to create job id: %w", err))
	}
	// the job names its process, so GET /jobs finds it and a failure (its errors) is traced to it
	if err := a.db.CreateTxJobWithResult(jobID, db.JobTypePublishVotingProcess, org.Address,
		&db.JobResult{ProcessID: internal.HexBytes(vp.ID[:])}); err != nil {
		return afterDebit(fmt.Errorf("failed to create tx job: %w", err))
	}
	// and the payment names the job: the top-up webhook's publish has no response to return it in
	if err := a.db.SetProcessPaymentPublishJob(vp.ID, jobID); err != nil {
		log.Warnw("could not record the publish job on the process payment", "processId", vp.ID.Hex(),
			"jobId", jobID, "error", err)
	}

	worker := &publishWorker{
		a: a, vp: vp, questions: questions, census: census, org: org, user: user,
		orgSigner: orgSigner, cspPubKey: cspPubKey, jobID: jobID, owner: owner,
		minedUnpersisted: make(map[bson.ObjectID]internal.HexBytes),
		staleAfter:       db.PublishStaleAfter,
		mediaHashes:      mediaHashes, questionMediaHashes: questionMediaHashes,
	}
	// the worker now owns the publishing claim, including through a full queue: that is retried
	// like any transient failure, with the job pending meanwhile.
	committed = true
	// renewed while the first attempt's task waits in the queue, until run takes over
	worker.holdClaim()
	worker.submit()
	return jobID, nil
}

// submit hands one publish attempt to the tx queue. A full queue is a transient failure: finish
// schedules the next attempt.
func (pw *publishWorker) submit() {
	pw.attemptStart = time.Now()
	if pw.a.enqueueTx(txTask{jobID: pw.jobID, run: func() (*db.JobResult, error) {
		pw.attemptStart = time.Now()
		return pw.run()
	}, record: pw.finish}) {
		return
	}
	pw.finish(nil, transient(errors.ErrTxQueueFull))
}

// retry runs the next attempt after its backoff.
func (pw *publishWorker) retry() {
	// the hold finish took for the backoff ends once the attempt is handed over
	defer pw.a.heldTxJobs.release(pw.jobID)
	pw.submit()
}

// finish records one attempt's outcome (it is the attempt's txTask.record, so a panic the worker
// pool recovers lands here too). Success completes the job. A transient failure with attempts
// left schedules the next one, the job staying pending and the claim held; one that touched a
// maintenance window spends no attempt, since the chain was down on purpose, and is retried after
// the window. Anything else, or the last attempt failing, abandons the publish — crediting the
// payer's wallet back — and fails the job; a lost claim only fails it, since the process is
// someone else's now, or, when it went stale under this worker, the stale sweep's (standDown).
func (pw *publishWorker) finish(result *db.JobResult, err error) {
	a := pw.a
	var te transientPublishError
	if err != nil && errors.As(err, &te) {
		now := time.Now()
		if a.maintenance.overlaps(pw.attemptStart, now) {
			pw.scheduleRetry(publishRetryBackoff+max(a.maintenance.Until.Sub(now), 0), err)
			return
		}
		if pw.attempt < publishRetryAttempts {
			pw.attempt++
			pw.scheduleRetry(publishRetryBackoff<<(pw.attempt-1), err)
			return
		}
	}
	// the worker ends here: nothing is left to keep the claim for
	pw.releaseClaimHold()
	if err == nil {
		if e := a.db.SetJobStatus(pw.jobID, db.JobStatusCompleted, result, ""); e != nil {
			log.Warnw("could not record completed job", "jobId", pw.jobID, "error", e)
		}
		return
	}
	if errors.Is(err, errPublishClaimLost) {
		pw.flushOrReportMined()
		pw.standDown()
	} else {
		pw.abandon()
	}
	if e := a.db.SetJobStatus(pw.jobID, db.JobStatusFailed, nil, err.Error()); e != nil {
		log.Warnw("could not record failed job", "jobId", pw.jobID, "error", e)
	}
}

// scheduleRetry runs the next attempt after delay, keeping the job pending and the claim held.
func (pw *publishWorker) scheduleRetry(delay time.Duration, err error) {
	log.Warnw("voting process publish failed, retrying", "processId", pw.vp.ID.Hex(),
		"attempt", pw.attempt, "delay", delay.String(), "error", err)
	// the job stays held through the backoff, so its heartbeat keeps it from being swept
	// as interrupted (superviseTxJobs) while no queue holds it
	pw.a.heldTxJobs.hold(pw.jobID)
	// and the claim stays fresh through the backoff, or the growth paths would stop answering
	// 409 while the next attempt still mines from the census stored before them
	pw.holdClaim()
	time.AfterFunc(delay, pw.retry)
}

// publishWorker carries the state of an async voting-process publish across the batch +
// retry rounds executed on the tx worker pool.
type publishWorker struct {
	a         *API
	vp        *db.VotingProcess
	questions []db.VotingProcessQuestion
	census    *db.Census
	org       *db.Organization
	user      *db.User
	orgSigner *ethereum.SignKeys
	cspPubKey []byte
	jobID     string
	// attempt counts the retries already scheduled (0 on the first attempt)
	attempt int
	// attemptStart is when the current attempt was handed to the queue, then when it started
	// running; finish spends no attempt on one that touched a maintenance window
	attemptStart time.Time
	// owner is the publish-claim token returned by ClaimVotingProcessForPublish: the worker
	// renews the claim with it while it runs and every state write it does on the process
	// (clear, publish) is conditional on still holding it.
	owner string
	// minedUnpersisted maps a question id to the election id the chain confirmed for it when
	// SetQuestionPublished failed afterwards. Those questions are never rebuilt or resubmitted
	// (the election already exists — resubmitting would mint a duplicate); only the DB write is
	// retried, until it succeeds or the attempt is abandoned.
	minedUnpersisted map[bson.ObjectID]internal.HexBytes
	// submitted is set right before any attempt (run) of this worker submits a batch, and stays set
	// across retries: those txs may mine whatever happens to the claim afterwards, even after a later
	// attempt failed, so the worker can no longer tell that nothing went on chain
	submitted bool
	// staleAfter is db.PublishStaleAfter as the worker was created with: its renewals use this
	// window, so changing the package variable never affects a worker already running
	staleAfter time.Duration
	// claimHold stops the renewal that keeps the claim fresh while no attempt runs (holdClaim)
	claimHoldMu sync.Mutex
	claimHold   chan struct{}
	// mediaHashes are the image hashes the parent election's document commits (meta.mediaHashes),
	// computed before the publish was enqueued.
	mediaHashes map[string]string
	// questionMediaHashes are the choice image hashes of each question's document, by question id.
	questionMediaHashes map[bson.ObjectID]map[string]string
}

// holdClaim keeps the publish claim fresh while no attempt runs (its task queued, or a retry's
// backoff). run stops it once its own renewal takes over, and finish stops it for good;
// starting it while it runs is a no-op.
func (pw *publishWorker) holdClaim() {
	pw.claimHoldMu.Lock()
	defer pw.claimHoldMu.Unlock()
	if pw.claimHold == nil {
		pw.claimHold = make(chan struct{})
		go pw.renewClaim(pw.claimHold)
	}
}

// releaseClaimHold stops the renewal holdClaim started, if it runs.
func (pw *publishWorker) releaseClaimHold() {
	pw.claimHoldMu.Lock()
	defer pw.claimHoldMu.Unlock()
	if pw.claimHold != nil {
		close(pw.claimHold)
		pw.claimHold = nil
	}
}

// standDown ends a worker whose claim is no longer its own. When the claim went stale under it and
// the worker knows nothing of its publish is on chain (none of its attempts submitted anything and
// every election it saw mine is recorded: call flushOrReportMined first), it reconciles the claim
// as the stale sweep would (reconcileOwnStaleClaim). Otherwise it credits nothing back: the txs it submitted may mine,
// so the stale claim is left to the startup sweep or the next publish, checkout or delete, which
// can only go by what is stored (the accepted crash limit, #822).
func (pw *publishWorker) standDown() {
	if len(pw.minedUnpersisted) == 0 && !pw.submitted {
		pw.reconcileOwnStaleClaim()
		return
	}
	log.Errorw(fmt.Errorf("publish claim lost with elections possibly on chain"),
		fmt.Sprintf("process %s stood down after its publish submitted or mined elections (submitted: %t, "+
			"unrecorded: %d); nothing is credited back and its stale claim is left to the stale sweep",
			pw.vp.ID.Hex(), pw.submitted, len(pw.minedUnpersisted)))
}

// flushOrReportMined retries the pending writes of elections that mined (flushMinedUnpersisted) and
// logs each one that still could not be recorded: losing the pair means a later resume cannot know
// the election exists and will mint a new one. It returns true when none remain.
func (pw *publishWorker) flushOrReportMined() bool {
	if pw.flushMinedUnpersisted() {
		return true
	}
	for qid, upstreamID := range pw.minedUnpersisted {
		log.Errorw(fmt.Errorf("mined election could not be persisted"),
			fmt.Sprintf("question %s has unrecorded on-chain election %s; a republish will create a duplicate",
				qid.Hex(), upstreamID.String()))
	}
	return false
}

// reconcileOwnStaleClaim hands a claim that went stale under this worker to the stale sweep: no
// renewal could refresh it, so the worker stood down without touching the process, and the sweep
// resets its unmined questions, credits back what nothing mined and clears it. A claim someone
// else holds now, or one already cleared, is left alone.
func (pw *publishWorker) reconcileOwnStaleClaim() {
	claims, err := pw.a.db.StaleVotingProcesses()
	if err != nil {
		log.Warnw("could not scan for the stale publish claim", "processId", pw.vp.ID.Hex(), "error", err)
		return
	}
	for _, claim := range claims {
		if claim.ID == pw.vp.ID && claim.Owner == pw.owner {
			pw.a.reconcileStaleClaim(claim)
		}
	}
}

// renewClaim refreshes the publish claim every PublishStaleAfter/3 until stop is closed, so a
// legitimately long publish (many questions, slow mining rounds) is not treated as stale and
// reclaimed from under the worker. A failed renewal means the claim is already lost; it is
// logged, and the owner-conditional final writes are what actually keep a dispossessed worker
// from overwriting the new claimant's state.
func (pw *publishWorker) renewClaim(stop <-chan struct{}) {
	interval := pw.staleAfter / 3
	if interval < time.Second {
		interval = time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			ok, err := pw.a.db.RenewVotingProcessPublishClaim(pw.vp.ID, pw.owner, pw.staleAfter)
			if err != nil {
				log.Warnw("could not renew publish claim", "processId", pw.vp.ID.Hex(), "error", err)
				continue
			}
			if !ok {
				log.Warnw("publish claim no longer owned, worker results will be discarded",
					"processId", pw.vp.ID.Hex())
				return
			}
		}
	}
}

// persistPublished records a chain-confirmed election id for a question, retrying the write a
// few times. While it stays unpersisted the pair is kept in minedUnpersisted so later rounds
// retry the write instead of resubmitting the (already existing) election.
func (pw *publishWorker) persistPublished(q *db.VotingProcessQuestion, upstreamID internal.HexBytes) bool {
	pw.minedUnpersisted[q.ID] = upstreamID
	initialStatus := publishedQuestionStatus(pw.vp)
	metadataURL, metadataHash := questionMetadataURL(q), q.MetadataHash
	if q.MetadataURL == "" && len(q.PublishTxs) > 0 {
		metadataHash = q.PublishTxs[0].MetadataHash // the in-memory hash did not survive a reload
	}
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt) * 200 * time.Millisecond)
		}
		// flag the process before recording the election id, so no draft edit can replace the
		// questions (and erase the id) once it is stored — whatever an edit in flight read
		// earlier. Without the flag the id is not stored yet: the pair stays pending and both
		// writes are retried.
		if err = pw.a.db.MarkVotingProcessMined(pw.vp.ID); err != nil {
			continue
		}
		if err = pw.a.db.SetQuestionPublished(&db.QuestionPublication{
			ID:               q.ID,
			UpstreamID:       upstreamID,
			MetadataURL:      metadataURL,
			MetadataHash:     metadataHash,
			Status:           initialStatus,
			ParentUpstreamID: pw.vp.UpstreamID,
		}); err == nil {
			q.UpstreamID = upstreamID
			delete(pw.minedUnpersisted, q.ID)
			return true
		}
	}
	log.Warnw("could not persist published question, will retry without resubmitting",
		"questionId", q.ID.Hex(), "error", err)
	return false
}

// questionMetadataURL is q's metadata URL, read from its publish record when the in-memory URL did
// not survive a reload.
func questionMetadataURL(q *db.VotingProcessQuestion) string {
	if q.MetadataURL == "" && len(q.PublishTxs) > 0 {
		return q.PublishTxs[0].MetadataURL
	}
	return q.MetadataURL
}

// isOwnElection reports whether the on-chain election id carries q's metadata URL; an unreadable
// election is not proof.
func (pw *publishWorker) isOwnElection(q *db.VotingProcessQuestion, id internal.HexBytes) bool {
	url := questionMetadataURL(q)
	if len(id) == 0 || url == "" {
		return false
	}
	e, err := pw.a.account.Election(id)
	if err != nil {
		log.Warnw("could not read a mined election to check it, will resolve it next round",
			"processId", pw.vp.ID.Hex(), "questionId", q.ID.Hex(), "electionId", id.String(), "error", err)
		return false
	}
	return e.MetadataURL == url
}

// flushMinedUnpersisted retries the pending SetQuestionPublished writes of questions whose
// election already mined. It returns true when none remain.
func (pw *publishWorker) flushMinedUnpersisted() bool {
	for i := range pw.questions {
		q := &pw.questions[i]
		if upstreamID, ok := pw.minedUnpersisted[q.ID]; ok {
			pw.persistPublished(q, upstreamID)
		}
	}
	return len(pw.minedUnpersisted) == 0
}

// run is one publish attempt: it publishes the process's parent election if it gets one
// (publishParent), then builds and submits one election per question, linked to it, in a single
// batch, confirms them on
// chain, and resubmits the not-yet-confirmed ones up to maxPublishRounds,
// each at the nonce its recorded txs carry (the same-nonce rule) so no question gets two elections.
// On success it marks the process published. A failure is returned,
// marked transient when a later attempt may get past it, and finish decides between retrying and
// abandoning; run itself never abandons.
func (pw *publishWorker) run() (result *db.JobResult, err error) {
	a := pw.a
	// a panic mid-publish must not crash the process: surface it as a permanent failure, which
	// finish abandons like any other.
	defer func() {
		if r := recover(); r != nil {
			result, err = nil, fmt.Errorf("publish worker panicked: %v", r)
		}
	}()
	if a.publishFault != nil {
		if err := a.publishFault(); err != nil {
			return nil, err
		}
	}
	// keep the publish claim fresh for as long as the attempt runs: rounds of building, mining
	// and confirming can legitimately outlast PublishStaleAfter, and losing the claim mid-run
	// would let a concurrent publish mint duplicate elections. This renewal takes over from the
	// one that kept it fresh while the attempt waited (holdClaim).
	pw.releaseClaimHold()
	stopRenew := make(chan struct{})
	go pw.renewClaim(stopRenew)
	defer close(stopRenew)
	// a parent goes first: every question election is created linked to it. Once mined it is
	// kept, so a later attempt resumes with the questions.
	if err := pw.publishParent(); err != nil {
		return nil, err
	}
	confirmed := false
	var lastErr error
	for round := 0; round < maxPublishRounds && !confirmed; round++ {
		// a worker that no longer owns the publish claim must stop before submitting anything:
		// someone else has taken the process over, and both submitting would mint duplicate
		// elections. Renewing doubles as the check, and refreshes the claim on every round.
		if err := pw.refreshClaim(); err != nil {
			return nil, err
		}
		// first retry any chain-confirmed election whose DB write is still pending: it must
		// never be resubmitted, only re-persisted.
		pw.flushMinedUnpersisted()
		// the questions were loaded before this attempt, and each round records the txs it submits.
		// Read them again under the claim just renewed: building from an older read would mint a
		// second election for a question that already has one, or miss the records to resolve.
		if err := pw.reloadQuestions(); err != nil {
			return nil, err
		}
		// then settle what earlier rounds or attempts submitted: a mined tx is adopted, a dead
		// one released, and an unresolved question is resubmitted below at its record's nonce
		if _, err := a.resolvePublishTxs(pw.vp, pw.questions); err != nil {
			return nil, transient(fmt.Errorf("could not resolve submitted publish txs: %w", err))
		}
		pending := pw.pendingQuestions()
		if len(pending) == 0 {
			// everything is on chain; confirmed only once every row is persisted too
			confirmed = pw.flushMinedUnpersisted()
			if confirmed {
				break
			}
			lastErr = fmt.Errorf("could not persist %d mined elections", len(pw.minedUnpersisted))
			continue
		}
		funded, err := pw.buildBatch(pending)
		if err != nil {
			return nil, err
		}
		outcomes, err := pw.send(pending, funded)
		if err != nil {
			return nil, err
		}
		pw.recordBatchOutcome(pending, outcomes)
		results := make([]account.BatchItemResult, len(outcomes))
		for i := range outcomes {
			results[i] = outcomes[i].Result
		}
		if a.publishSubmittedHook != nil {
			a.publishSubmittedHook()
		}
		if a.publishSubmittedFault != nil {
			if err := a.publishSubmittedFault(); err != nil {
				return nil, err
			}
		}
		if err := pw.refreshClaim(); err != nil {
			return nil, err
		}
		var confirmErr error
		confirmed, confirmErr = pw.confirmBatch(pending, results)
		if confirmErr != nil {
			lastErr = confirmErr
		}
		if a.publishMinedFault != nil {
			if err := a.publishMinedFault(); err != nil {
				return nil, err
			}
		}
	}
	if !confirmed {
		return nil, transient(fmt.Errorf("publish did not confirm all questions after %d rounds: %w",
			maxPublishRounds, lastErr))
	}
	if e := a.db.SetVotingProcessPublished(pw.vp.ID, pw.owner, pw.resolveStartDate()); e != nil {
		// every election is already on-chain and its question persisted: the next attempt finds
		// nothing pending and only marks the process published again. The write is conditional
		// on still owning the claim, so a dispossessed worker never touches the new claimant's state;
		// a conflict means the claim is gone, which no retry can win back.
		if errors.Is(e, db.ErrConflict) {
			return nil, errPublishClaimLost
		}
		return nil, transient(e)
	}
	// what it paid beyond its ledger is nothing: the debit charged whatever its price was. The
	// €0 base records that it is published, so its census grows against what it paid (the first
	// growth check records it if this write fails)
	if _, e := a.db.SetProcessPaymentBase(pw.vp.ID, pw.vp.OrgAddress, 0); e != nil {
		log.Warnw("could not record the published process's payment base", "processId", pw.vp.ID.Hex(), "error", e)
	}
	return &db.JobResult{Status: publishedQuestionStatus(pw.vp), ProcessID: internal.HexBytes(pw.vp.ID[:])}, nil
}

// reloadQuestions replaces the worker's questions with what is stored now, refusing a stored
// set that no longer matches the process.
func (pw *publishWorker) reloadQuestions() error {
	questions, err := pw.a.db.QuestionsByProcess(pw.vp.ID)
	if err != nil {
		return fmt.Errorf("failed to reload process questions: %w", err)
	}
	if p := questionSetProblem(pw.vp, questions); p != "" {
		return fmt.Errorf("process questions changed before publishing: %s", p)
	}
	pw.questions = questions
	return nil
}

// pendingQuestions returns the questions still to submit, in batch order: those holding records
// first, ascending by their record nonce (each is resubmitted at it: the same-nonce rule), then the
// fresh ones. A question whose election mined, recorded or not, is left out.
func (pw *publishWorker) pendingQuestions() []*db.VotingProcessQuestion {
	var held, fresh []*db.VotingProcessQuestion
	for i := range pw.questions {
		q := &pw.questions[i]
		if _, mined := pw.minedUnpersisted[q.ID]; mined || len(q.UpstreamID) > 0 {
			continue
		}
		if len(q.PublishTxs) > 0 {
			held = append(held, q)
		} else {
			fresh = append(fresh, q)
		}
	}
	slices.SortFunc(held, func(x, y *db.VotingProcessQuestion) int {
		return cmp.Compare(x.PublishTxs[0].Nonce, y.PublishTxs[0].Nonce)
	})
	return append(held, fresh...)
}

// send sends pending's txs through the ledger: held questions are re-signed at their records' nonce
// (Resubmit: the same-nonce rule), fresh ones take new nonces (Submit), each recorded on its question
// first (recordSubmission). An error means nothing was sent.
func (pw *publishWorker) send(pending []*db.VotingProcessQuestion, funded []*models.Tx) ([]orgtx.Outcome, error) {
	nHeld := 0
	for nHeld < len(pending) && len(pending[nHeld].PublishTxs) > 0 {
		nHeld++
	}
	held, err := pw.heldRecords(pending[:nHeld])
	if err != nil {
		return nil, err
	}
	batch := func(qs []*db.VotingProcessQuestion, txs []*models.Tx) orgtx.Batch {
		prepared := make([]orgtx.PreparedTx, len(qs))
		for i, q := range qs {
			prepared[i] = orgtx.PreparedTx{Kind: db.OrgTxPublish, JobID: pw.jobID, ProcessID: pw.vp.ID, QuestionID: q.ID}
		}
		return orgtx.Batch{
			Org: pw.vp.OrgAddress, Txs: prepared, Sign: pw.a.signAt(pw.orgSigner, txs),
			BeforeSend: func(recs []db.OrgTx) error { return pw.recordSubmission(qs, recs) },
		}
	}
	var recorded []db.OrgTx
	rb := batch(pending[:nHeld], funded[:nHeld])
	record := rb.BeforeSend
	rb.BeforeSend = func(recs []db.OrgTx) error {
		if err := record(recs); err != nil {
			return err
		}
		recorded = recs
		return nil
	}
	out, err := pw.a.ledger.Resubmit(pw.a.ctx, rb, held)
	if err != nil {
		// Resubmit sends nothing on error, so what BeforeSend recorded would block the question until it expires
		pw.dropUnsentPublishTxs(pending[:nHeld], recorded)
		return nil, publishSendError(err)
	}
	fresh, err := pw.a.ledger.Submit(pw.a.ctx, batch(pending[nHeld:], funded[nHeld:]))
	if err != nil {
		if len(out) == 0 || errors.Is(err, errPublishClaimLost) {
			return nil, publishSendError(err)
		}
		log.Warnw("could not send the fresh elections of a publish round, will retry", "processId", pw.vp.ID.Hex(),
			"jobId", pw.jobID, "error", err)
		fresh = make([]orgtx.Outcome, len(pending)-nHeld)
		for i := range fresh {
			fresh[i].Result.Status = account.BatchPending
		}
	}
	return append(out, fresh...), nil
}

// publishSendError is the attempt's error for a round the ledger sent nothing of: transient, unless
// the claim is lost.
func publishSendError(err error) error {
	if errors.Is(err, errPublishClaimLost) {
		return err
	}
	var te transientPublishError
	if errors.As(err, &te) {
		return err
	}
	return transient(fmt.Errorf("could not send the election batch: %w", err))
}

// heldRecords returns, for each held question, the live ledger record at its records' nonce: the
// one Resubmit re-signs. One that settled meanwhile is resolved again by the next attempt; a
// question with none live (sent before the ledger, or its record died) gets one (adoptPublishTxs).
func (pw *publishWorker) heldRecords(held []*db.VotingProcessQuestion) ([]db.OrgTx, error) {
	if len(held) == 0 {
		return nil, nil
	}
	ids := make([]bson.ObjectID, len(held))
	for i, q := range held {
		ids[i] = q.ID
	}
	live, err := pw.a.db.LiveOrgTxsOfQuestions(ids)
	if err != nil {
		return nil, transient(err)
	}
	recs := make([]db.OrgTx, len(held))
	for i, q := range held {
		k := slices.IndexFunc(live, func(r db.OrgTx) bool {
			return r.QuestionID == q.ID && r.Kind == db.OrgTxPublish && r.Nonce == q.PublishTxs[0].Nonce
		})
		if k >= 0 {
			recs[i] = live[k]
			continue
		}
		rec, adopted, err := pw.adoptPublishTxs(q)
		if err != nil {
			return nil, transient(err)
		}
		if !adopted {
			return nil, transient(fmt.Errorf("question %s holds a submitted tx at nonce %d the ledger no longer has live",
				q.ID.Hex(), q.PublishTxs[0].Nonce))
		}
		recs[i] = rec
	}
	return recs, nil
}

// adoptPublishTxs records q's publish txs as a live ledger record at their nonce, reporting whether it
// did: not when q has a live or mined publish record, or another record holds the nonce. A record of
// unknown height (sent before the ledger) counts from the current one, so it does not expire at once.
func (pw *publishWorker) adoptPublishTxs(q *db.VotingProcessQuestion) (db.OrgTx, bool, error) {
	nonce := q.PublishTxs[0].Nonce
	rec := db.OrgTx{
		ID: bson.NewObjectID(), OrgAddress: pw.vp.OrgAddress, Nonce: nonce, Kind: db.OrgTxPublish, JobID: pw.jobID,
		ProcessID: pw.vp.ID, QuestionID: q.ID, State: db.OrgTxLive, Attempt: 1, Adopted: true,
	}
	unknownHeight := false
	for _, tx := range q.PublishTxs {
		if tx.Nonce != nonce {
			continue
		}
		rec.Hashes = append(rec.Hashes, tx.Hash)
		rec.SubmittedHeight = max(rec.SubmittedHeight, tx.SubmittedHeight)
		unknownHeight = unknownHeight || tx.SubmittedHeight == 0
		if tx.SubmittedAt.After(rec.SubmittedAt) {
			rec.SubmittedAt = tx.SubmittedAt
		}
	}
	if unknownHeight {
		height, err := pw.a.account.ChainHeight()
		if err != nil {
			return db.OrgTx{}, false, err
		}
		rec.SubmittedHeight = height
	}
	adopted, err := pw.a.db.AdoptPublishOrgTx(rec)
	if errors.Is(err, db.ErrConflict) {
		return db.OrgTx{}, false, nil
	}
	if err != nil {
		return db.OrgTx{}, false, err
	}
	if adopted {
		log.Infow("adopted a publish tx sent before the org tx ledger", "processId", pw.vp.ID.Hex(),
			"questionId", q.ID.Hex(), "nonce", nonce)
	}
	return rec, adopted, nil
}

// publishRecords builds each question's record of the tx about to be sent for it: its newest hash
// (sha256 of the signed bytes, as the node computes it), its nonce, its metadata URL and hash and
// the chain height it is sent at.
func publishRecords(pending []*db.VotingProcessQuestion, recs []db.OrgTx) []db.PublishTx {
	records := make([]db.PublishTx, len(recs))
	now := time.Now()
	for i, rec := range recs {
		records[i] = db.PublishTx{
			Hash:            rec.Hashes[len(rec.Hashes)-1],
			Nonce:           rec.Nonce,
			MetadataURL:     pending[i].MetadataURL,
			MetadataHash:    pending[i].MetadataHash,
			SubmittedAt:     now,
			SubmittedHeight: rec.SubmittedHeight,
		}
	}
	return records
}

// recordSubmission writes, under the ledger's lock before recs are sent: the process's
// PublishSubmitted flag, under the claim just renewed, then each question's record. Any write that
// fails or matches nothing stops the round before anything is sent.
func (pw *publishWorker) recordSubmission(pending []*db.VotingProcessQuestion, recs []db.OrgTx) error {
	if err := pw.refreshClaim(); err != nil {
		return err
	}
	if err := pw.a.db.SetVotingProcessPublishSubmitted(pw.vp.ID, pw.owner); err != nil {
		if errors.Is(err, db.ErrConflict) {
			return errPublishClaimLost
		}
		return transient(fmt.Errorf("could not flag the process submitted: %w", err))
	}
	pw.vp.PublishSubmitted = true
	// not owner-conditional: the claim just renewed and the org tx lock exclude another publisher,
	// and the nonce filter turns a dispossessed worker's write into a no-op
	records := publishRecords(pending, recs)
	for i, rec := range records {
		if err := pw.a.db.AppendQuestionPublishTx(pw.vp.ID, pending[i].ID, rec); err != nil {
			// nothing is sent after this: drop what was recorded, or its question would hold a tx the
			// ledger no longer has live and could not be resubmitted until it expires
			pw.dropUnsentPublishTxs(pending[:i], recs[:i])
			return transient(fmt.Errorf("could not record the publish tx of question %s: %w", pending[i].ID.Hex(), err))
		}
	}
	pw.submitted = true
	return nil
}

// dropUnsentPublishTxs removes from each question the newest publish tx of its record, never sent.
func (pw *publishWorker) dropUnsentPublishTxs(qs []*db.VotingProcessQuestion, recs []db.OrgTx) {
	for k := range recs {
		if e := pw.a.db.RemoveQuestionPublishTx(qs[k].ID, recs[k].Hashes[len(recs[k].Hashes)-1]); e != nil {
			log.Warnw("could not drop an unsent publish tx record", "questionId", qs[k].ID.Hex(), "error", e)
		}
	}
}

// recordBatchOutcome applies the node's answer to the records, best effort: a submitted item gets the
// predicted election id, one refused or never sent (its ledger record dead) loses its record, and a live one, or
// a batch whose results cannot be bound to its questions, keeps them until the chain settles them.
func (pw *publishWorker) recordBatchOutcome(pending []*db.VotingProcessQuestion, outcomes []orgtx.Outcome) {
	if len(outcomes) != len(pending) {
		return
	}
	for i, o := range outcomes {
		if len(o.Record.Hashes) == 0 {
			continue // never recorded
		}
		q, hash := pending[i], o.Record.Hashes[len(o.Record.Hashes)-1]
		var err error
		switch {
		case o.Result.Status == account.BatchSubmitted:
			if len(o.Result.UpstreamID) > 0 {
				err = pw.a.db.SetQuestionPublishTxUpstreamID(q.ID, hash, o.Result.UpstreamID)
			}
		case o.Result.Status == account.BatchFailed && !o.Result.InCache && account.CheckTxRejected(o.Result.Err):
			// a refused resend's height must not push back the expiry of the versions that may still mine
			err = pw.a.db.RemoveQuestionPublishTx(q.ID, hash)
		case o.Record.State == db.OrgTxLive:
			// the node may hold these very bytes (cached, or an answer lost): they may mine
		default:
			err = pw.a.db.RemoveQuestionPublishTx(q.ID, hash)
		}
		if err != nil {
			log.Warnw("could not record a publish batch outcome", "questionId", q.ID.Hex(),
				"hash", hash.String(), "error", err)
		}
	}
}

// resolveStartDate returns the start date to persist on the process once its elections are
// confirmed. An empty startDate becomes "start at the mined block" (StartTime=0) and a past
// startDate is moved to "now" at build time (see electionStartDuration), so in both cases the
// elections started at the block just mined and "now" is within seconds of the real start; a
// still-future requested date is kept as-is. The N per-question elections may even mine in
// different blocks (retry rounds), so a single exact chain date does not exist anyway.
func (pw *publishWorker) resolveStartDate() time.Time {
	if pw.vp.StartDate.After(time.Now()) {
		return pw.vp.StartDate
	}
	return time.Now()
}

// refreshClaim renews the publish claim, reporting errPublishClaimLost when this worker no
// longer owns it. A failed write is transient: the claim is still ours, just not renewed.
func (pw *publishWorker) refreshClaim() error {
	owned, err := pw.confirmClaim()
	if err != nil {
		return transient(err)
	}
	if !owned {
		return errPublishClaimLost
	}
	return nil
}

// confirmClaim renews the publish claim and reports whether the worker still owns it, retrying
// a storage error a few times so a transient failure is not taken for a lost claim. An error
// that persists is returned.
func (pw *publishWorker) confirmClaim() (bool, error) {
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt) * 500 * time.Millisecond)
		}
		var owned bool
		if owned, err = pw.a.db.RenewVotingProcessPublishClaim(pw.vp.ID, pw.owner, pw.staleAfter); err == nil {
			return owned, nil
		}
	}
	return false, err
}

// abandon rolls back a publish that failed for good: it resets the not-yet-mined questions (so a
// later publish resumes them), credits the payer's wallet debit back when nothing was
// mined, and clears the publishing marker — all only while this worker still owns the claim. A
// credit-back that fails is logged and the marker cleared anyway: the draft then stays paid, the
// state a delete refunds and a publish reuses.
func (pw *publishWorker) abandon() {
	a := pw.a
	// last chance to persist elections that mined but whose DB write kept failing
	allRecorded := pw.flushOrReportMined()
	// only roll back if this worker still owns the publish claim: a stale claim that got
	// reclaimed means another publish is running and these resets would stomp its work.
	if ok, err := pw.confirmClaim(); err != nil || !ok {
		log.Warnw("publish claim not owned at abandon, skipping rollback",
			"processId", pw.vp.ID.Hex(), "error", err)
		if err == nil {
			pw.standDown()
		}
	} else {
		if e := a.db.ResetQuestionsPublish(pw.vp.ID); e != nil {
			log.Warnw("could not reset questions after failed publish", "error", e)
		}
		// an election that mined but could not be recorded is still an election: never credit it back
		if allRecorded {
			if e := a.reversePublishDebit(pw.vp.ID); e != nil {
				log.Errorw(e, "could not credit back the wallet debit of a failed publish; "+
					"it stays paid, or owes the credit to its next publish, checkout or delete")
			}
		}
		if e := a.db.ClearVotingProcessPublishing(pw.vp.ID, pw.owner); e != nil {
			log.Warnw("could not clear publishing state after failed publish", "error", e)
		}
	}
}

// anyMined reports whether any question already has an on-chain election (upstreamId) — i.e. a
// prior publish attempt mined at least one, so this publish is a resume.
func anyMined(questions []db.VotingProcessQuestion) bool {
	for i := range questions {
		if len(questions[i].UpstreamID) > 0 {
			return true
		}
	}
	return false
}

// paidElectionsMined reports whether a question election, which the publish debit pays for, may
// exist: a recorded one, or the process flagged mined with no parent recorded. Once the unbilled
// parent is recorded (upstreamId), the flag alone means only the parent exists; a question that
// mined unrecorded keeps its publishTxs, which resolvePublishTxs adopts or reports unresolved.
func paidElectionsMined(vp *db.VotingProcess, questions []db.VotingProcessQuestion) bool {
	return anyMined(questions) || (vp.HasMinedElections && len(vp.UpstreamID) == 0)
}

// buildBatch builds, funds and permission-checks a NEW_PROCESS tx per pending question, unsigned:
// the ledger hands out the nonces as it signs them. A question that is not permitted fails the
// whole attempt with an error (nothing is partially submitted).
func (pw *publishWorker) buildBatch(pending []*db.VotingProcessQuestion) (funded []*models.Tx, err error) {
	a := pw.a
	funded = make([]*models.Tx, 0, len(pending))
	initialStatus, err := account.ParseInitialStatus(pw.vp.InitialStatus)
	if err != nil {
		return nil, err
	}
	for _, q := range pending {
		ep, err := electionParamsForQuestion(pw.vp, q, pw.census)
		if err != nil {
			return nil, err
		}
		metaBytes, metaHash, err := metadataDoc(ep, pw.questionMediaHashes[q.ID])
		if err != nil {
			return nil, err
		}
		objectName, err := a.objectStorage.PutJSON(metaBytes, pw.user.Email)
		if err != nil {
			return nil, err
		}
		q.MetadataURL = a.objectStorage.LocalURL(objectName)
		q.MetadataHash = nil
		if pw.vp.CommitMetadataHash {
			q.MetadataHash = metaHash
		}
		tx, err := a.account.BuildNewProcessTx(&account.NewProcessParams{
			OrgAddress:      pw.vp.OrgAddress,
			Params:          ep,
			CensusRoot:      pw.cspPubKey,
			CensusURI:       a.serverURL,
			Anonymous:       pw.census.Anonymous,
			MetadataURL:     q.MetadataURL,
			MetadataHash:    q.MetadataHash,
			InitialStatus:   initialStatus,
			ParentProcessID: pw.vp.UpstreamID,
		})
		if err != nil {
			return nil, err
		}
		fundedTx, txType, err := a.account.FundTransaction(tx, pw.orgSigner.Address())
		if err != nil {
			return nil, transient(err) // funding reads the chain and the faucet
		}
		if txType == nil || *txType != models.TxType_NEW_PROCESS {
			return nil, fmt.Errorf("unexpected tx type for publish")
		}
		hasPerm, err := a.subscriptions.HasTxPermission(fundedTx, *txType, pw.org, pw.user)
		if err != nil || !hasPerm {
			log.Warnw("voting process publish not permitted", "processId", pw.vp.ID.Hex(),
				"jobId", pw.jobID, "error", err)
			if err != nil {
				return nil, fmt.Errorf("voting process publish not permitted: %w", err)
			}
			return nil, fmt.Errorf("voting process publish not permitted")
		}
		funded = append(funded, fundedTx)
	}
	return funded, nil
}

// confirmBatch waits for each submitted item to mine and persists the question's on-chain
// id. It returns (true, nil) only when every pending question is confirmed. Otherwise the error
// is the cause of the round's last failure, and an item left unsent keeps the cause of the
// failure before it.
func (pw *publishWorker) confirmBatch(pending []*db.VotingProcessQuestion, results []account.BatchItemResult) (bool, error) {
	a := pw.a
	// results are aligned to pending by position (SubmitSignedTxBatch's fail-fast ordering). If the
	// node ever returns a differently-sized batch, that positional binding is unsafe (it could
	// persist question A's id onto B), so treat the whole round as unconfirmed rather than trust it.
	if len(results) != len(pending) {
		log.Warnw("unexpected batch result count, will retry", "processId", pw.vp.ID.Hex(), "jobId", pw.jobID,
			"pending", len(pending), "results", len(results))
		return false, fmt.Errorf("node returned %d batch results for %d transactions", len(results), len(pending))
	}
	var cause error
	allConfirmed := true
	for i := range pending {
		res := results[i]
		id := pending[i].ID.Hex()
		switch res.Status {
		case account.BatchSubmitted:
		case account.BatchFailed:
			if res.InCache {
				// the node already holds the same tx bytes, so it may still be mined
				log.Warnw("voting process election already pending on the node, will retry",
					"processId", pw.vp.ID.Hex(), "jobId", pw.jobID, "questionId", id, "error", res.Err)
				cause = fmt.Errorf("election for question %s already submitted, awaiting confirmation", id)
			} else if !account.CheckTxRejected(res.Err) {
				// undecided: the tx may still mine
				log.Warnw("voting process election not confirmed by the node yet, will retry",
					"processId", pw.vp.ID.Hex(), "jobId", pw.jobID, "questionId", id, "error", res.Err)
				cause = fmt.Errorf("election for question %s sent, awaiting confirmation", id)
			} else {
				log.Warnw("voting process election rejected by the node, will retry",
					"processId", pw.vp.ID.Hex(), "jobId", pw.jobID, "questionId", id, "error", res.Err)
				cause = fmt.Errorf("chain rejected the election for question %s", id)
			}
			allConfirmed = false
			continue
		default:
			// not sent because an earlier item failed: keep the cause of that failure
			if cause == nil {
				cause = fmt.Errorf("election for question %s was not submitted", id)
			}
			allConfirmed = false
			continue
		}
		if err := a.account.WaitTxMined(res.Hash); err != nil {
			log.Warnw("voting process election not confirmed, will retry", "processId", pw.vp.ID.Hex(),
				"jobId", pw.jobID, "questionId", id, "txHash", res.Hash.String(), "error", err)
			cause = fmt.Errorf("election for question %s not confirmed on chain", id)
			allConfirmed = false
			continue
		}
		// the node predicts the id from mined state plus the item's place in its own batch, wrong while
		// other NEW_PROCESS txs of the org are unmined: trust it only when it is this question's election,
		// else the next round adopts the election by metadata URL (resolvePublishTxs)
		if !pw.isOwnElection(pending[i], res.UpstreamID) {
			cause = fmt.Errorf("election for question %s mined, its id is resolved in the next round", id)
			allConfirmed = false
			continue
		}
		// the election is confirmed on chain: record it in memory first (minedUnpersisted),
		// then persist. If the DB write keeps failing the question is NOT retried as a new
		// submission — the next rounds only retry the write — or every DB hiccup after a
		// mined tx would mint a duplicate election.
		if !pw.persistPublished(pending[i], res.UpstreamID) {
			cause = fmt.Errorf("could not persist election for question %s", id)
			allConfirmed = false
			continue
		}
	}
	return allConfirmed, cause
}

// publishParent publishes the process's metadata-only parent election before any question
// election, through the ledger, up to maxPublishRounds; a parent already on chain is kept. A parent
// record left live by an earlier round or attempt is waited for, never sent again, so a process
// never gets two parents. It is not plan-checked or billed: a metadata-only election has no census,
// so it costs the minimum. Only a process that commits its metadata hash gets one: the chain
// requires a parent to commit a hash and every vote on its questions to attest it.
func (pw *publishWorker) publishParent() error {
	a := pw.a
	if !pw.vp.CommitMetadataHash || len(pw.vp.UpstreamID) > 0 {
		return nil
	}
	// a dispossessed worker must not even upload a document for the parent
	if err := pw.refreshClaim(); err != nil {
		return err
	}
	ep := electionParamsForParent(pw.vp)
	metaBytes, metaHash, err := metadataDoc(ep, pw.mediaHashes)
	if err != nil {
		return err
	}
	objectName, err := a.objectStorage.PutJSON(metaBytes, pw.user.Email)
	if err != nil {
		return err
	}
	metadataURL := a.objectStorage.LocalURL(objectName)
	initialStatus, err := account.ParseInitialStatus(pw.vp.InitialStatus)
	if err != nil {
		return err
	}
	for round := 0; round < maxPublishRounds; round++ {
		// like a question batch, never submit without holding the claim
		if err := pw.refreshClaim(); err != nil {
			return err
		}
		rec, err := a.db.ParentPublishOrgTx(pw.vp.ID)
		if err != nil {
			return transient(err)
		}
		var predicted, upstreamID internal.HexBytes
		if rec == nil {
			if rec, upstreamID, err = pw.minedDeadParent(metadataURL); err != nil {
				return transient(fmt.Errorf("could not look for a dead parent election tx's election: %w", err))
			}
		}
		if rec == nil {
			out, err := pw.sendParent(ep, metadataURL, metaHash, initialStatus)
			if err != nil {
				return err
			}
			if out.Result.Status != account.BatchSubmitted {
				log.Warnw("parent election not accepted, will retry", "processId", pw.vp.ID.Hex(), "result", out.Result)
				continue
			}
			rec, predicted = &out.Record, out.Result.UpstreamID
		}
		// the draft cannot change while its submitted parent is unresolved (resolvePublishTxs)
		if rec.Target != metadataURL {
			return transient(fmt.Errorf("parent election tx at nonce %d carries metadata %s, not %s",
				rec.Nonce, rec.Target, metadataURL))
		}
		if rec.State == db.OrgTxLive {
			if err := a.account.WaitTxMined(rec.Hashes[len(rec.Hashes)-1]); err != nil {
				log.Warnw("parent election not confirmed, will retry", "processId", pw.vp.ID.Hex(), "error", err)
				continue
			}
		}
		if upstreamID == nil {
			if upstreamID, err = a.parentElectionID(pw.vp.OrgAddress, predicted, rec); err != nil {
				return transient(fmt.Errorf("could not find the parent election: %w", err))
			}
		}
		if upstreamID == nil {
			log.Warnw("parent election tx mined but its election is not found yet", "processId", pw.vp.ID.Hex())
			continue
		}
		// flagged mined first, as persistPublished does: no draft edit may replace the process
		// once its parent exists, and a failed publish keeps it paid and resumes from it
		if err := a.db.MarkVotingProcessMined(pw.vp.ID); err != nil {
			return transient(fmt.Errorf("could not flag the process mined: %w", err))
		}
		publication := &db.ProcessParentPublication{
			ID:           pw.vp.ID,
			UpstreamID:   upstreamID,
			MetadataURL:  metadataURL,
			MetadataHash: metaHash,
			Status:       initialStatus.String(),
		}
		if err := a.db.SetVotingProcessParentPublished(publication); err != nil {
			return transient(fmt.Errorf("could not persist parent election %s: %w", upstreamID.String(), err))
		}
		pw.vp.HasMinedElections = true
		pw.vp.UpstreamID = publication.UpstreamID
		pw.vp.MetadataURL = publication.MetadataURL
		pw.vp.MetadataHash = publication.MetadataHash
		pw.vp.UpstreamStatus = publication.Status
		return nil
	}
	return transient(fmt.Errorf("parent election not confirmed after %d rounds", maxPublishRounds))
}

// sendParent sends the parent election's NEW_PROCESS tx through the ledger, flagging the process
// submitted under the claim first, as a question batch does (recordSubmission).
func (pw *publishWorker) sendParent(
	ep *db.ElectionParams, metadataURL string, metaHash []byte, initialStatus models.ProcessStatus,
) (*orgtx.Outcome, error) {
	a := pw.a
	tx, err := a.account.BuildNewProcessTx(&account.NewProcessParams{
		OrgAddress:    pw.vp.OrgAddress,
		Params:        ep,
		MetadataURL:   metadataURL,
		MetadataHash:  metaHash,
		InitialStatus: initialStatus,
		MetadataOnly:  true,
	})
	if err != nil {
		return nil, err
	}
	funded, _, err := a.account.FundTransaction(tx, pw.orgSigner.Address())
	if err != nil {
		return nil, transient(err) // funding reads the chain
	}
	out, err := a.ledger.Submit(a.ctx, orgtx.Batch{
		Org: pw.vp.OrgAddress,
		Txs: []orgtx.PreparedTx{{
			Kind: db.OrgTxParentPublish, JobID: pw.jobID, ProcessID: pw.vp.ID, QuestionID: pw.vp.ID, Target: metadataURL,
		}},
		Sign: a.signAt(pw.orgSigner, []*models.Tx{funded}),
		BeforeSend: func([]db.OrgTx) error {
			if err := pw.refreshClaim(); err != nil {
				return err
			}
			if err := a.db.SetVotingProcessPublishSubmitted(pw.vp.ID, pw.owner); err != nil {
				if errors.Is(err, db.ErrConflict) {
					return errPublishClaimLost
				}
				return transient(fmt.Errorf("could not flag the process submitted: %w", err))
			}
			pw.vp.PublishSubmitted = true
			pw.submitted = true
			return nil
		},
	})
	if err != nil {
		return nil, publishSendError(err)
	}
	if len(out) != 1 {
		return nil, transient(fmt.Errorf("unexpected parent election outcome count %d", len(out)))
	}
	return &out[0], nil
}

// minedDeadParent returns a dead parent election record carrying metadataURL whose election is on
// chain anyway, with that election, or nils: the ledger can expire a tx the indexer has not shown
// mined yet, and sending again would mint a second parent.
func (pw *publishWorker) minedDeadParent(metadataURL string) (*db.OrgTx, internal.HexBytes, error) {
	dead, err := pw.a.db.DeadParentPublishOrgTx(pw.vp.ID, metadataURL)
	if err != nil || dead == nil {
		return nil, nil, err
	}
	id, err := pw.a.parentElectionID(pw.vp.OrgAddress, nil, dead)
	if err != nil || id == nil {
		return nil, nil, err
	}
	log.Infow("adopting the election of a dead parent election tx", "processId", pw.vp.ID.Hex(),
		"electionId", id.String(), "nonce", dead.Nonce)
	return dead, id, nil
}

// parentElectionID finds the election the mined parent tx rec created: predicted, the id the node
// answered, when it carries rec's metadata URL (unique per process), else the newest election of the
// organization that does. The node predicts from mined state, wrong while other NEW_PROCESS txs of
// the organization are unmined. It returns nil, nil when the listing passes rec's submit time.
func (a *API) parentElectionID(org common.Address, predicted internal.HexBytes, rec *db.OrgTx,
) (internal.HexBytes, error) {
	chain := a.publishChain()
	if chain == nil {
		return nil, fmt.Errorf("no chain to look the parent election up")
	}
	if len(predicted) > 0 {
		if e, err := chain.Election(predicted); err == nil && e.MetadataURL == rec.Target {
			return predicted, nil
		}
	}
	cutoff := rec.SubmittedAt.Add(-publishTxClockSkew)
	for page := 0; ; page++ {
		ids, err := chain.OrgElectionIDs(org, page)
		if err != nil {
			return nil, err
		}
		if len(ids) == 0 {
			return nil, nil
		}
		for _, id := range ids {
			e, err := chain.Election(id)
			if err != nil {
				return nil, err
			}
			if e.MetadataURL == rec.Target {
				return id, nil
			}
			if !e.CreationTime.IsZero() && e.CreationTime.Before(cutoff) {
				return nil, nil
			}
		}
	}
}

// setVotingProcessQuestionsStatusHandler changes the on-chain status of many questions.
//
//	@Summary		Change status of many questions
//	@Description	Sends one SET_PROCESS_STATUS transaction per question that is not already in the status, in one
//	@Description	batch, and answers 202 at once. The job completes once they are mined (normally within two blocks);
//	@Description	a dropped transaction fails its entry after up to about 15 minutes, or longer while the organization
//	@Description	recovers one, so keep polling.
//	@Description	An empty question list targets every published question. The process's parent
//	@Description	election follows the process: once every question is at the target status, the
//	@Description	same batch changes the parent too.
//	@Tags			processes
//	@Accept			json
//	@Produce		json
//	@Security		BearerAuth
//	@Param			processId	path		string								true	"Process ID"
//	@Param			request		body		apicommon.SetQuestionsStatusRequest	true	"Target status + questions"
//	@Success		202			{object}	apicommon.EnqueuedResponse
//	@Failure		400			{object}	errors.Error	"Invalid status, or a question in a terminal status cannot change"
//	@Failure		409			{object}	errors.Error	"A previous change of a question is not mined yet (40905); retry in a few seconds"
//	@Failure		503			{object}	errors.Error	"Org txs busy for 10 s, or recovering a dropped one (50303); retry after Retry-After"
//	@Router			/processes/{processId}/questions/status [put]
func (a *API) setVotingProcessQuestionsStatusHandler(w http.ResponseWriter, r *http.Request) {
	oid, ok := a.votingProcessID(w, r)
	if !ok {
		return
	}
	var req apicommon.SetQuestionsStatusRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		errors.ErrMalformedBody.Write(w)
		return
	}
	status, valid := parseProcessStatus(req.Status)
	if !valid {
		errors.ErrMalformedBody.Withf("invalid status").Write(w)
		return
	}
	vp, questions, ok := a.authorizeStatusChange(w, r, oid)
	if !ok {
		return
	}
	targets := selectStatusTargets(questions, req.Questions)
	a.changeQuestionsStatus(w, r, &statusChange{vp: vp, questions: questions, targets: targets, status: status})
}

// setVotingProcessQuestionStatusHandler changes the on-chain status of one question.
//
//	@Summary		Change status of one question
//	@Description	Sends the SET_PROCESS_STATUS transaction and answers 202 at once; the job completes once it is
//	@Description	mined (see the many-questions endpoint).
//	@Description	The process's parent election follows the process: once every question is at the
//	@Description	target status, the same batch changes the parent too.
//	@Tags			processes
//	@Accept			json
//	@Produce		json
//	@Security		BearerAuth
//	@Param			processId	path		string								true	"Process ID"
//	@Param			questionId	path		string								true	"Question ID"
//	@Param			request		body		apicommon.SetProcessStatusRequest	true	"Target status"
//	@Success		202			{object}	apicommon.EnqueuedResponse
//	@Failure		400			{object}	errors.Error	"Invalid status, or a question in a terminal status cannot change"
//	@Failure		409			{object}	errors.Error	"A previous change of the question is not mined yet (40905); retry in a few seconds"
//	@Failure		503			{object}	errors.Error	"Org txs busy for 10 s, or recovering a dropped one (50303); retry after Retry-After"
//	@Router			/processes/{processId}/questions/{questionId}/status [put]
func (a *API) setVotingProcessQuestionStatusHandler(w http.ResponseWriter, r *http.Request) {
	oid, ok := a.votingProcessID(w, r)
	if !ok {
		return
	}
	qid, err := bson.ObjectIDFromHex(chi.URLParam(r, "questionId"))
	if err != nil {
		errors.ErrMalformedURLParam.Withf("invalid question ID").Write(w)
		return
	}
	var req apicommon.SetProcessStatusRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		errors.ErrMalformedBody.Write(w)
		return
	}
	status, valid := parseProcessStatus(req.Status)
	if !valid {
		errors.ErrMalformedBody.Withf("invalid status").Write(w)
		return
	}
	vp, questions, ok := a.authorizeStatusChange(w, r, oid)
	if !ok {
		return
	}
	var targets []db.VotingProcessQuestion
	for i := range questions {
		if questions[i].ID == qid {
			targets = append(targets, questions[i])
		}
	}
	if len(targets) == 0 {
		errors.ErrProcessNotFound.Withf("question not found").Write(w)
		return
	}
	a.changeQuestionsStatus(w, r, &statusChange{vp: vp, questions: questions, targets: targets, status: status})
}

// authorizeStatusChange loads the process + questions and checks the caller's role.
func (a *API) authorizeStatusChange(
	w http.ResponseWriter, r *http.Request, oid bson.ObjectID,
) (*db.VotingProcess, []db.VotingProcessQuestion, bool) {
	user, ok := apicommon.UserFromContext(r.Context())
	if !ok {
		errors.ErrUnauthorized.Write(w)
		return nil, nil, false
	}
	vp, questions, err := a.db.ProcessWithQuestions(oid)
	if err != nil {
		if err == db.ErrNotFound {
			errors.ErrProcessNotFound.Write(w)
			return nil, nil, false
		}
		errors.ErrGenericInternalServerError.WithErr(err).Write(w)
		return nil, nil, false
	}
	if !user.HasRoleFor(vp.OrgAddress, db.ManagerRole) && !user.HasRoleFor(vp.OrgAddress, db.AdminRole) {
		errors.ErrUnauthorized.Write(w)
		return nil, nil, false
	}
	return vp, questions, true
}

// selectStatusTargets returns the published questions matching the requested ids, or every
// published question when no ids are given.
func selectStatusTargets(
	questions []db.VotingProcessQuestion, ids []apicommon.QuestionStatusID,
) []db.VotingProcessQuestion {
	if len(ids) == 0 {
		return questions
	}
	wanted := make(map[string]bool, len(ids))
	for _, id := range ids {
		wanted[id.ID] = true
	}
	var targets []db.VotingProcessQuestion
	for i := range questions {
		if wanted[questions[i].ID.Hex()] {
			targets = append(targets, questions[i])
		}
	}
	return targets
}

// statusChange is a requested on-chain status change of a process: the process, all its
// questions, the questions the request targets and the target status.
type statusChange struct {
	vp        *db.VotingProcess
	questions []db.VotingProcessQuestion
	targets   []db.VotingProcessQuestion
	status    models.ProcessStatus
}

// parentMayFollow reports whether the change may move the process's parent election: it has one,
// not already at the target status.
func (sc *statusChange) parentMayFollow() bool {
	return len(sc.vp.UpstreamID) > 0 && sc.vp.UpstreamStatus != sc.status.String()
}

// parentFollows reports whether the change moves the process's parent election too: the parent
// follows the process, so it moves once every published question is at the target status, either
// because the change targets it or because it already was. fresh are the stored questions.
func (sc *statusChange) parentFollows(published, fresh []db.VotingProcessQuestion) bool {
	if !sc.parentMayFollow() {
		return false
	}
	statusStr := sc.status.String()
	targeted := make(map[bson.ObjectID]bool, len(published))
	for i := range published {
		targeted[published[i].ID] = true
	}
	for i := range fresh {
		q := &fresh[i]
		if len(q.UpstreamID) > 0 && !targeted[q.ID] && q.Status != statusStr {
			return false
		}
	}
	return true
}

// changeQuestionsStatus sends a SET_PROCESS_STATUS tx per published target not already in status
// (a no-op: the chain refuses it), in one ledger batch, and answers 202 with the job. A terminal
// target refuses the request with 400, one with a change still being applied with 409. When that
// leaves every question at the target status, the parent election's tx follows in a second batch,
// sent only once every question's tx was taken.
func (a *API) changeQuestionsStatus(w http.ResponseWriter, r *http.Request, sc *statusChange) {
	vp, targets, status := sc.vp, sc.targets, sc.status
	published := make([]db.VotingProcessQuestion, 0, len(targets))
	for i := range targets {
		if len(targets[i].UpstreamID) > 0 {
			published = append(published, targets[i])
		}
	}
	if len(published) == 0 {
		errors.ErrMalformedBody.Withf("no published questions to update").Write(w)
		return
	}
	// a target with a change still being confirmed has a stored status about to move: refuse before
	// judging no-ops, then judge them on a read made after that check
	ids := make([]bson.ObjectID, len(published))
	for i := range published {
		ids[i] = published[i].ID
	}
	if sc.parentMayFollow() {
		ids = append(ids, vp.ID) // the parent's records are keyed by the process id
	}
	// a drain outranks a pending change, as Submit checks: its cause is often one of these targets
	draining, err := a.db.OrgTxDraining(vp.OrgAddress)
	if err != nil {
		errors.ErrGenericInternalServerError.WithErr(err).Write(w)
		return
	}
	if draining {
		writeAPIError(w, orgtx.ErrDraining)
		return
	}
	busy, err := a.db.HasUnappliedOrgTx(ids, false)
	if err != nil {
		errors.ErrGenericInternalServerError.WithErr(err).Write(w)
		return
	}
	if busy {
		errors.ErrQuestionChangePending.Write(w)
		return
	}
	fresh, err := a.db.QuestionsByProcess(vp.ID)
	if err != nil {
		errors.ErrGenericInternalServerError.WithErr(err).Write(w)
		return
	}
	for i := range published {
		if k := slices.IndexFunc(fresh, func(q db.VotingProcessQuestion) bool { return q.ID == published[i].ID }); k >= 0 {
			published[i].Status = fresh[k].Status
		}
	}
	// stored uppercase to match the vochain (status.String() is already uppercase).
	statusStr := status.String()
	entries, toSubmit, ok := classifyStatusTargets(w, published, statusStr)
	if !ok {
		return
	}
	moveParent := sc.parentFollows(published, fresh)
	org, err := a.db.Organization(vp.OrgAddress)
	if err != nil {
		errors.ErrGenericInternalServerError.WithErr(err).Write(w)
		return
	}
	jobID, err := apicommon.NewJobID()
	if err != nil {
		errors.ErrGenericInternalServerError.WithErr(err).Write(w)
		return
	}
	result := &db.JobResult{Status: statusStr, Questions: entries}
	if len(toSubmit) == 0 && !moveParent {
		// everything is already in the requested status: an empty batch, which FinishJob completes
		a.submitLedgerJob(w, r, ledgerJob{
			jobID: jobID, jobType: db.JobTypeSetProcessStatus, org: org.Address,
			result: result, batch: orgtx.Batch{Org: org.Address},
		})
		return
	}
	orgSigner, err := account.OrganizationSigner(a.secret, org.SignerSeedValue(), org.Nonce)
	if err != nil {
		errors.ErrGenericInternalServerError.Withf("could not restore organization signer: %v", err).Write(w)
		return
	}
	// prepared before the ledger's lock: building and funding read the chain
	var txs []orgtx.PreparedTx
	var funded []*models.Tx
	prepareFailed := false
	for _, i := range toSubmit {
		q := &published[i]
		tx, err := a.account.BuildSetProcessStatusTx(q.UpstreamID, status)
		if err == nil {
			tx, _, err = a.account.FundTransaction(tx, org.Address)
		}
		if err != nil {
			log.Warnw("could not prepare a status change", "question", q.ID.Hex(), "error", err)
			entries[i].Status, entries[i].Error = db.JobStatusFailed, prepareTxFailed
			prepareFailed = true
			continue
		}
		funded = append(funded, tx)
		txs = append(txs, orgtx.PreparedTx{
			Kind: db.OrgTxStatus, JobID: jobID, ProcessID: vp.ID, QuestionID: q.ID, Target: statusStr,
		})
	}
	job := ledgerJob{
		jobID: jobID, jobType: db.JobTypeSetProcessStatus, org: org.Address, result: result,
		batch: orgtx.Batch{Org: org.Address, Txs: txs, Sign: a.signAt(orgSigner, funded)},
	}
	if moveParent {
		result.Parent = &db.QuestionJobResult{Status: db.JobStatusPending}
		parentTx, err := a.account.BuildSetProcessStatusTx(vp.UpstreamID, status)
		if err == nil {
			parentTx, _, err = a.account.FundTransaction(parentTx, org.Address)
		}
		switch {
		case err != nil:
			log.Warnw("could not prepare the parent election's status change", "processId", vp.ID.Hex(), "error", err)
			result.Parent.Status, result.Parent.Error = db.JobStatusFailed, prepareTxFailed
		case prepareFailed:
			result.Parent.Status, result.Parent.Error = db.JobStatusFailed, parentNotFollowing
		default:
			job.then = func(out []orgtx.Outcome) (*orgtx.Batch, string) {
				for _, o := range out {
					if o.Result.Status != account.BatchSubmitted {
						return nil, parentNotFollowing
					}
				}
				return &orgtx.Batch{
					Org: org.Address,
					Txs: []orgtx.PreparedTx{{
						Kind: db.OrgTxParentStatus, JobID: jobID, ProcessID: vp.ID, QuestionID: vp.ID, Target: statusStr,
					}},
					Sign: a.signAt(orgSigner, []*models.Tx{parentTx}),
				}, ""
			}
		}
	}
	a.submitLedgerJob(w, r, job)
}

// classifyStatusTargets validates every transition before anything is submitted and sets aside
// the no-ops, returning the job entries and the indexes to submit. It answers 400 and reports
// false when a target in a terminal status is asked for a different one.
func classifyStatusTargets(
	w http.ResponseWriter, published []db.VotingProcessQuestion, statusStr string,
) (entries []db.QuestionJobResult, toSubmit []int, ok bool) {
	entries = make([]db.QuestionJobResult, len(published))
	toSubmit = make([]int, 0, len(published))
	for i := range published {
		q := &published[i]
		entries[i] = db.QuestionJobResult{QuestionID: q.ID.Hex()}
		switch q.Status {
		case statusStr:
			// already there: the chain rejects a transition to the current status, so a
			// retry of a partially applied batch must treat it as already done.
			entries[i].Status = db.JobStatusCompleted
			entries[i].NoOp = true
		case db.QuestionStatusEnded, db.QuestionStatusCanceled, db.QuestionStatusResults:
			errors.ErrMalformedBody.Withf(
				"question %s is %s and cannot change to %s", q.ID.Hex(), q.Status, statusStr,
			).Write(w)
			return nil, nil, false
		default:
			entries[i].Status = db.JobStatusPending
			toSubmit = append(toSubmit, i)
		}
	}
	return entries, toSubmit, true
}

// parseProcessStatus maps a status string to the on-chain enum. Input is accepted case-insensitively
// (upper-cased to match the uppercase QuestionStatus* constants).
func parseProcessStatus(s string) (models.ProcessStatus, bool) {
	switch strings.ToUpper(s) {
	case db.QuestionStatusReady:
		return models.ProcessStatus_READY, true
	case db.QuestionStatusPaused:
		return models.ProcessStatus_PAUSED, true
	case db.QuestionStatusEnded:
		return models.ProcessStatus_ENDED, true
	case db.QuestionStatusCanceled:
		return models.ProcessStatus_CANCELED, true
	default:
		return 0, false
	}
}
