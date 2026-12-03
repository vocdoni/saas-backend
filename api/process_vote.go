package api

import (
	"bytes"
	"context"
	stderrors "errors"
	"net/http"

	"github.com/ethereum/go-ethereum/common"
	"github.com/vocdoni/saas-backend/account"
	"github.com/vocdoni/saas-backend/api/apicommon"
	"github.com/vocdoni/saas-backend/db"
	"github.com/vocdoni/saas-backend/errors"
	"github.com/vocdoni/saas-backend/internal"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.vocdoni.io/dvote/api"
	"go.vocdoni.io/dvote/crypto/ethereum"
	"go.vocdoni.io/dvote/log"
	"go.vocdoni.io/dvote/vochain/state"
	"go.vocdoni.io/proto/build/go/models"
	"google.golang.org/protobuf/proto"
)

// relayVoteHandler godoc
//
//	@Summary		Relay an already-signed vote to the Vochain
//	@Description	Relays a voter transaction that has already been signed by the voter to the
//	@Description	Vochain. The body carries a marshaled models.SignedTx whose inner Tx is a Vote
//	@Description	envelope; the target process is taken from that envelope, so no process id is
//	@Description	passed in the path. Public endpoint: no authentication is required. The request is
//	@Description	checked synchronously — the body must decode to a Vote envelope (else 400) for a
//	@Description	question election the backend knows (else 404) attesting either the stored metadata
//	@Description	hash of that question or the hash of its pending metadata edit, whose tx may already
//	@Description	have changed what the election commits to, and likewise, as parentMetadataHash, the
//	@Description	stored or pending metadata hash of its process's parent election if it has one
//	@Description	(else 409; among those the chain decides) — then enqueued for submission on a
//	@Description	background
//	@Description	worker; the call returns 202 with a job id. The chain's acceptance or rejection of
//	@Description	the vote (proof, nullifier, election state) is decided when the worker submits it and
//	@Description	reported on the job: poll GET /jobs/{jobId} for the voteID on success, or a failure.
//	@Tags			vote
//	@Accept			json
//	@Produce		json
//	@Param			request	body		apicommon.RelayVoteRequest	true	"Signed vote transaction payload"
//	@Success		202		{object}	apicommon.EnqueuedResponse	"Job accepted; poll GET /jobs/{jobId}"
//	@Failure		400		{object}	errors.Error				"Invalid input data"
//	@Failure		404		{object}	errors.Error				"Process not found"
//	@Failure		409		{object}	errors.Error				"Ballot metadata changed: reload the process and vote again"
//	@Failure		413		{object}	errors.Error				"Request body too large"
//	@Failure		500		{object}	errors.Error				"Internal server error"
//	@Failure		503		{object}	errors.Error				"Transaction queue is full"
//	@Router			/vote [post]
func (a *API) relayVoteHandler(w http.ResponseWriter, r *http.Request) {
	var req apicommon.RelayVoteRequest
	if err := apicommon.DecodeCappedJSON(w, r, &req, maxVoteBodyBytes); err != nil {
		err.Write(w)
		return
	}

	vote, apiErr := a.parseRelayVote(req.TxPayload, nil)
	if apiErr != nil {
		apiErr.Write(w)
		return
	}

	// submit + confirm on the worker pool; the vote nullifier (voteID) is recorded on the
	// job. The structural checks above ran synchronously (a malformed vote got a 400, an
	// unknown process a 404); the chain's acceptance of the vote is decided here, async, and
	// surfaced on the job.
	jobID, err := apicommon.NewJobID()
	if err != nil {
		errors.ErrGenericInternalServerError.WithErr(err).Write(w)
		return
	}
	// seed the job with what is already known about the envelope, so a caller polling a
	// pending — or ultimately failed — job still learns which vote it is waiting on.
	seed := &db.JobResult{ProcessID: vote.processID, Nullifier: vote.nullifier}
	if err := a.db.CreateTxJobWithResult(jobID, db.JobTypeRelayVote, vote.org, seed); err != nil {
		errors.ErrGenericInternalServerError.WithErr(err).Write(w)
		return
	}
	if !a.enqueueRelayTx(txTask{jobID: jobID, run: a.submitRelayVote(vote)}) {
		// full queue: mark the job failed so it is not orphaned pending.
		if e := a.db.SetJobStatus(jobID, db.JobStatusFailed, nil, "tx queue full"); e != nil {
			log.Warnw("could not mark job failed after full queue", "error", e)
		}
		errors.ErrTxQueueFull.Write(w)
		return
	}

	apicommon.HTTPWriteJSONStatus(w, http.StatusAccepted, &apicommon.EnqueuedResponse{JobID: jobID})
}

// A POST /votes call is bounded by db.MaxBallotsPerBatch, used directly rather than through a
// local alias so the api package names the cap one way. A voter casts one vote per question, and new
// processes hold at most db.MaxQuestionsPerProcess (15) of them; the cap stays at 100, the former
// question limit, only so processes published before that limit was lowered remain votable in one
// batch (see db.MaxBallotsPerBatch). Raising it means raising the vochain batch transaction
// endpoint's limit first. It is deliberately NOT tied to
// relayTxQueueSize — the queue is sized to hold several full batches (see api/jobqueue.go), because
// a batch rejected for lack of queue room sends the client back to relaying one vote at a time,
// which is the half-voted window this endpoint exists to close.
//
// On the denial-of-service trade-off: one request can occupy up to this many worker slots, each
// blocked until its transaction is mined, and the endpoint is public and unauthenticated. That
// amortizes the existing relay surface, it does not enlarge it — the same client can reach the
// same state with as many sequential POST /vote calls, and the all-or-nothing 503 here
// is strictly better behaved than relaying a prefix and stopping. Rate limiting is intentionally
// out of scope for this endpoint; it belongs with the API-wide throttling applied to every route
// in initRouter (api/api.go).
const (
	// maxVoteBodyBytes bounds the request body of a single relayed envelope. A CSP-signed vote
	// envelope marshals to ~300 bytes, ~600 characters once hex-encoded into the JSON field, so
	// this leaves an order of magnitude of headroom for larger proofs while keeping these public,
	// unauthenticated endpoints from reading an unbounded body.
	maxVoteBodyBytes = 8 * internal.KiB
	// maxVotesBodyBytes bounds a whole batch: one envelope allowance each, plus slack for the
	// JSON framing around them.
	maxVotesBodyBytes = db.MaxBallotsPerBatch*maxVoteBodyBytes + 4*internal.KiB
)

// relayVotesHandler godoc
//
//	@Summary		Relay a batch of already-signed votes to the Vochain
//	@Description	Relays several voter transactions, already signed by the voter, in one call. A
//	@Description	multi-question voting process is one vochain process per question, so a voter casts
//	@Description	one vote transaction per question; relaying them one by one leaves a window in which
//	@Description	some are on chain and the rest are not, and the voter ends up half-voted. This
//	@Description	endpoint closes that window. Public endpoint: no authentication is required.
//	@Description	The whole batch is checked synchronously and is accepted or rejected as a unit —
//	@Description	every payload must decode to a Vote envelope (else 400) for a process the backend
//	@Description	knows as a question election (else 404), each must attest either the stored metadata
//	@Description	hash of its question or the hash of a pending metadata edit of it, and likewise, as
//	@Description	parentMetadataHash, the stored or pending one of its process's parent election if it
//	@Description	has one (else 409: the ballot changed and the voter must reload it; among those the
//	@Description	chain decides), all of them must
//	@Description	belong to the same organization (else 400), and the queue must have room for all of
//	@Description	them (else 503). A rejected batch enqueues nothing. At most 100 votes per call.
//	@Description	The call returns 202 with a single job id covering the batch. Poll
//	@Description	GET /jobs/{jobId}: its result carries one entry per vote, index-aligned with the
//	@Description	request, each with the process id and the nullifier — both known before submission,
//	@Description	so they are readable while the job is pending — plus the chain-assigned voteID once
//	@Description	that vote is accepted, or the reason it failed.
//	@Tags			vote
//	@Accept			json
//	@Produce		json
//	@Param			request	body		apicommon.RelayVotesRequest	true	"Signed vote transaction payloads"
//	@Success		202		{object}	apicommon.EnqueuedResponse	"Job accepted; poll GET /jobs/{jobId}"
//	@Failure		400		{object}	errors.Error				"Invalid input data"
//	@Failure		404		{object}	errors.Error				"Process not found"
//	@Failure		409		{object}	errors.Error				"Ballot metadata changed: reload the process and vote again"
//	@Failure		413		{object}	errors.Error				"Request body too large"
//	@Failure		500		{object}	errors.Error				"Internal server error"
//	@Failure		503		{object}	errors.Error				"Transaction queue is full"
//	@Router			/votes [post]
func (a *API) relayVotesHandler(w http.ResponseWriter, r *http.Request) {
	var req apicommon.RelayVotesRequest
	if err := apicommon.DecodeCappedJSON(w, r, &req, maxVotesBodyBytes); err != nil {
		err.Write(w)
		return
	}
	switch {
	case len(req.Votes) == 0:
		errors.ErrVoteBatchEmpty.Write(w)
		return
	case len(req.Votes) > db.MaxBallotsPerBatch:
		errors.ErrVoteBatchTooLarge.Withf("%d votes, the maximum is %d", len(req.Votes), db.MaxBallotsPerBatch).Write(w)
		return
	}

	// validate the whole batch before enqueuing anything: one bad envelope rejects the
	// batch and leaves the voter with nothing relayed, which is recoverable, rather than
	// with a relayed prefix, which is not.
	votes := make([]*parsedVote, len(req.Votes))
	seenNullifier := make(map[string]int, len(req.Votes))
	processes := map[bson.ObjectID]*db.VotingProcess{}
	for i, item := range req.Votes {
		vote, apiErr := a.parseRelayVote(item.TxPayload, processes)
		if apiErr != nil {
			apiErr.Withf("at vote index %d", i).Write(w)
			return
		}
		// every vote is metered against, and the job belongs to, a single organization.
		// The questions of a voting process share one, so a mixed batch is a client bug.
		if i > 0 && vote.org != votes[0].org {
			errors.ErrVoteBatchMixedOrganizations.Withf(
				"vote index %d targets %s, vote index 0 targets %s", i, vote.org, votes[0].org,
			).Write(w)
			return
		}
		if len(vote.nullifier) > 0 {
			if first, dup := seenNullifier[vote.nullifier.String()]; dup {
				errors.ErrInvalidTxFormat.Withf(
					"vote index %d repeats the nullifier of vote index %d", i, first,
				).Write(w)
				return
			}
			seenNullifier[vote.nullifier.String()] = i
		}
		votes[i] = vote
	}

	jobID, err := apicommon.NewJobID()
	if err != nil {
		errors.ErrGenericInternalServerError.WithErr(err).Write(w)
		return
	}
	seed := make([]db.VoteJobResult, len(votes))
	tasks := make([]txTask, len(votes))
	for i, vote := range votes {
		seed[i] = db.VoteJobResult{
			ProcessID: vote.processID,
			Nullifier: vote.nullifier,
			Status:    db.JobStatusPending,
		}
		tasks[i] = txTask{
			jobID:  jobID,
			run:    a.submitRelayVote(vote),
			record: a.recordBatchVote(jobID, i),
		}
	}
	if err := a.db.CreateVoteBatchJob(jobID, votes[0].org, seed); err != nil {
		errors.ErrGenericInternalServerError.WithErr(err).Write(w)
		return
	}
	// one task per envelope rather than one task submitting them all: each submit blocks
	// its worker until the tx is mined, so a single task would serialize the batch and hold
	// one worker for the whole of it. enqueueRelayTxBatch takes all the slots or none.
	if !a.enqueueRelayTxBatch(tasks) {
		if e := a.db.SetJobStatus(jobID, db.JobStatusFailed, nil, "tx queue full"); e != nil {
			log.Warnw("could not mark job failed after full queue", "error", e)
		}
		errors.ErrTxQueueFull.Write(w)
		return
	}

	apicommon.HTTPWriteJSONStatus(w, http.StatusAccepted, &apicommon.EnqueuedResponse{JobID: jobID})
}

const (
	// nullifierSize is the maximum length of a vote nullifier. Regular nullifiers are
	// 32-byte hashes (see state.GenerateNullifier), but anonymous (ZK) ones are the minimal
	// big-endian bytes of a field element (zk.Proof.Nullifier), so shorter values are valid
	// too — only empty or longer than 32 bytes cannot name a vote.
	nullifierSize = 32
	// maxVerifyVotesBodyBytes bounds a POST /votes/verify body: a hex nullifier is 64
	// characters, so 80 leaves room for the JSON quoting and separator around each, plus
	// slack for the framing. Like the relay endpoints this one is public, so the body has
	// to be bounded before it is buffered.
	maxVerifyVotesBodyBytes = db.MaxBallotsPerBatch*80 + 4*internal.KiB
)

// verifyLookupSem bounds concurrent node reads across every POST /votes/verify request, and
// every vote lookup of POST /processes/{id}/check and the admin participants list (see
// lookupVoteOnChain). Each request fans out on its own, so without a shared ceiling the node
// load scales with request concurrency on a public endpoint (the global middleware.Throttle
// admits 100 requests → up to 800 concurrent reads). 32 lets four fully-fanned batches run
// against the node; the typical single-nullifier request never notices it.
var verifyLookupSem = make(chan struct{}, 32)

// chainVote reads the vote with this nullifier from the node, holding a verifyLookupSem slot for
// the read: account.ErrVoteNotFound when the chain has none, ctx.Err() if the caller gives up
// waiting for a slot. Every vote lookup of a request handler goes through it, so the slot policy
// lives in one place.
func (a *API) chainVote(ctx context.Context, nullifier []byte) (*api.Vote, error) {
	select {
	case verifyLookupSem <- struct{}{}:
		defer func() { <-verifyLookupSem }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return a.account.VoteByNullifier(nullifier)
}

// lookupVoteOnChain is the production handlers.VoteOnChainLookup (see chainVote).
func (a *API) lookupVoteOnChain(ctx context.Context, nullifier []byte) (bool, error) {
	_, err := a.chainVote(ctx, nullifier)
	if stderrors.Is(err, account.ErrVoteNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// verifyVotesHandler godoc
//
//	@Summary		Verify vote nullifiers against the Vochain
//	@Description	Checks whether the Vochain has a vote for each of the given nullifiers, so a voter
//	@Description	can confirm that the ballots relayed on their behalf are registered on chain. Public
//	@Description	endpoint: no authentication is required, and it exposes only data that is already
//	@Description	public on chain. Several nullifiers are accepted in one call because a multi-question
//	@Description	voting process is one on-chain election per question, so a voter holds one nullifier
//	@Description	per question. The response has one entry per requested nullifier, in the same order;
//	@Description	a repeated nullifier is looked up only once and every copy gets the same answer.
//	@Description	An unknown nullifier is reported as verified=false rather than as an error, while a
//	@Description	chain that cannot be reached fails the whole call so a voter is never told their vote
//	@Description	is missing when it merely could not be looked up.
//	@Tags			vote
//	@Accept			json
//	@Produce		json
//	@Param			request	body		apicommon.VerifyVotesRequest	true	"Vote nullifiers to verify"
//	@Success		200		{object}	apicommon.VerifyVotesResponse	"Verification outcome per nullifier"
//	@Failure		400		{object}	errors.Error					"Invalid input data"
//	@Failure		413		{object}	errors.Error					"Request body too large"
//	@Failure		500		{object}	errors.Error					"Blockchain request failed"
//	@Router			/votes/verify [post]
func (a *API) verifyVotesHandler(w http.ResponseWriter, r *http.Request) {
	var req apicommon.VerifyVotesRequest
	if err := apicommon.DecodeCappedJSON(w, r, &req, maxVerifyVotesBodyBytes); err != nil {
		err.Write(w)
		return
	}
	switch {
	case len(req.Nullifiers) == 0:
		errors.ErrVoteBatchEmpty.Write(w)
		return
	case len(req.Nullifiers) > db.MaxBallotsPerBatch:
		errors.ErrVoteBatchTooLarge.Withf("%d nullifiers, the maximum is %d",
			len(req.Nullifiers), db.MaxBallotsPerBatch).Write(w)
		return
	}
	for i, nullifier := range req.Nullifiers {
		if len(nullifier) == 0 || len(nullifier) > nullifierSize {
			errors.ErrMalformedBody.Withf("the nullifier at index %d is %d bytes, expected 1..%d",
				i, len(nullifier), nullifierSize).Write(w)
			return
		}
	}

	// a repeated nullifier is asked to the chain only once: the endpoint is public, so a
	// caller must not be able to multiply chain reads by repeating one value. firstOf maps
	// each nullifier to the index of its first occurrence, and after the fan-out every
	// duplicate copies that occurrence's answer.
	firstOf := make(map[string]int, len(req.Nullifiers))
	var distinct []int
	for i, nullifier := range req.Nullifiers {
		if _, seen := firstOf[string(nullifier)]; !seen {
			firstOf[string(nullifier)] = i
			distinct = append(distinct, i)
		}
	}

	// one chain read per distinct nullifier, fanned out with the same bounded pool the
	// per-question resolvers use: a vote lookup costs ~250ms against a remote node, so at
	// the batch cap a sequential loop would be a ~25s request. Each callback writes only
	// its own index, so the result slices need no locking.
	votes := make([]apicommon.VerifiedVote, len(req.Nullifiers))
	errs := make([]error, len(distinct))
	parallelForEach(len(distinct), func(d int) {
		i := distinct[d]
		votes[i].Nullifier = req.Nullifiers[i]
		vote, err := a.chainVote(r.Context(), req.Nullifiers[i])
		if stderrors.Is(err, account.ErrVoteNotFound) {
			return
		}
		if err != nil {
			errs[d] = err
			return
		}
		votes[i].Verified = true
		votes[i].ProcessID = internal.HexBytes(vote.ElectionID)
		votes[i].TxHash = internal.HexBytes(vote.TxHash)
		votes[i].BlockHeight = vote.BlockHeight
		votes[i].Date = vote.Date
	})
	// a nullifier the chain could not be asked about is not a verified=false: nothing is
	// known about that vote, and reporting it as missing would be a lie to the voter. The
	// per-nullifier detail carries raw node responses, so it goes to the log, not to the
	// unauthenticated caller.
	if err := stderrors.Join(errs...); err != nil {
		log.Warnw("vote verification failed", "error", err)
		errors.ErrVochainRequestFailed.Write(w)
		return
	}
	// fan the answers back out to the duplicates (self-assignment for first occurrences).
	for i, nullifier := range req.Nullifiers {
		votes[i] = votes[firstOf[string(nullifier)]]
	}

	apicommon.HTTPWriteJSON(w, &apicommon.VerifyVotesResponse{Votes: votes})
}

// parsedVote is one validated vote envelope: the payload to relay plus everything the
// job needs to describe it before the chain has said anything about it.
type parsedVote struct {
	payload   internal.HexBytes
	processID internal.HexBytes
	org       common.Address
	nullifier internal.HexBytes
	// voter is the address that signed the envelope, when it could be recovered (not for an
	// anonymous vote, which carries its own nullifier)
	voter internal.HexBytes
}

// parseRelayVote runs the synchronous checks of a vote relay: the payload must decode to
// a vote envelope naming a process this backend manages. It returns the resolved vote or
// the API error to write back, never both. processes, when given, caches the voting processes read
// across a batch.
func (a *API) parseRelayVote(payload internal.HexBytes, processes map[bson.ObjectID]*db.VotingProcess,
) (*parsedVote, *errors.Error) {
	if len(payload) == 0 {
		return nil, errors.Ptr(errors.ErrMalformedBody.Withf("missing txPayload"))
	}

	signedTx := &models.SignedTx{}
	if err := proto.Unmarshal(payload, signedTx); err != nil {
		return nil, errors.Ptr(errors.ErrInvalidTxFormat.Withf("could not decode signed tx: %v", err))
	}
	innerTx := &models.Tx{}
	if err := proto.Unmarshal(signedTx.Tx, innerTx); err != nil {
		return nil, errors.Ptr(errors.ErrInvalidTxFormat.Withf("could not decode tx: %v", err))
	}

	vote := innerTx.GetVote()
	if vote == nil {
		return nil, errors.Ptr(errors.ErrInvalidTxFormat.With("not a vote tx"))
	}
	// the target process is the one named in the signed vote envelope.
	pid := internal.HexBytes(vote.ProcessId)
	if len(pid) == 0 {
		return nil, errors.Ptr(errors.ErrInvalidTxFormat.With("vote has no process id"))
	}

	// ensure we manage this election, resolving its owning organization. Legacy elections
	// live in the processes collection; new multi-question elections are questions of a
	// voting process, resolved by their on-chain (upstream) id.
	// TODO: remove the legacy processes lookup once /processes is the only path.
	var orgAddress common.Address
	process, err := a.db.ProcessByAddress(pid)
	switch err {
	case nil:
		orgAddress = process.OrgAddress
	case db.ErrNotFound:
		question, qErr := a.db.QuestionByUpstreamID(pid)
		switch qErr {
		case nil:
			orgAddress = question.OrgAddress
			// the chain rejects a vote that does not attest the metadata the election currently
			// commits to; catching it here keeps a batch from relaying a prefix and tells the
			// voter to reload the ballot instead of surfacing a chain error on the job.
			if !voteMetadataCurrent(question, vote.MetadataHash) {
				return nil, errors.Ptr(errors.ErrVoteMetadataChanged.Withf(
					"vote attests metadata hash %x, the election commits to %x", vote.MetadataHash, []byte(question.MetadataHash),
				))
			}
			if apiErr := a.checkParentMetadata(question, vote, processes); apiErr != nil {
				return nil, apiErr
			}
		case db.ErrNotFound:
			return nil, errors.Ptr(errors.ErrProcessNotFound)
		default:
			return nil, errors.Ptr(errors.ErrGenericInternalServerError.WithErr(qErr))
		}
	default:
		return nil, errors.Ptr(errors.ErrGenericInternalServerError.WithErr(err))
	}

	nullifier, voter := voteNullifier(signedTx, vote, pid, a.account.ChainID())
	return &parsedVote{
		payload:   payload,
		processID: pid,
		org:       orgAddress,
		nullifier: nullifier,
		voter:     voter,
	}, nil
}

// voteMetadataCurrent reports whether a vote attesting the given metadata hash may be relayed to
// the question's election: the hash is the stored one, or that of a metadata edit whose tx is not
// final yet, which the election may already commit to (the chain decides). Any other hash is a
// version the voter must not vote on any more; a question published without a hash accepts any.
func voteMetadataCurrent(q *db.VotingProcessQuestion, attested []byte) bool {
	if len(q.MetadataHash) == 0 || bytes.Equal(attested, q.MetadataHash) {
		return true
	}
	return q.PendingMetadata != nil && bytes.Equal(attested, q.PendingMetadata.MetadataHash)
}

// checkParentMetadata rejects up front a vote on a question election that does not attest the
// metadata its parent election commits to (VoteEnvelope.parentMetadataHash), as the chain would. A
// question published without a parent is not checked here: the chain requires its votes to attest
// no parent hash.
func (a *API) checkParentMetadata(q *db.VotingProcessQuestion, vote *models.VoteEnvelope,
	processes map[bson.ObjectID]*db.VotingProcess,
) *errors.Error {
	if len(q.ParentUpstreamID) == 0 {
		return nil
	}
	vp := processes[q.ProcessID]
	if vp == nil {
		var err error
		if vp, err = a.db.VotingProcess(q.ProcessID); err != nil {
			return errors.Ptr(errors.ErrGenericInternalServerError.WithErr(err))
		}
		if processes != nil {
			processes[q.ProcessID] = vp
		}
	}
	if !parentMetadataCurrent(vp, vote.ParentMetadataHash) {
		return errors.Ptr(errors.ErrVoteMetadataChanged.Withf(
			"vote attests parent metadata hash %x, the parent election commits to %x",
			vote.ParentMetadataHash, []byte(vp.MetadataHash),
		))
	}
	return nil
}

// parentMetadataCurrent reports whether a vote attesting the given parent metadata hash may be
// relayed: it is the hash the process's parent election commits to, or that of a pending process
// metadata edit whose tx is not final yet (same rule as voteMetadataCurrent).
func parentMetadataCurrent(vp *db.VotingProcess, attested []byte) bool {
	if len(vp.MetadataHash) == 0 || bytes.Equal(attested, vp.MetadataHash) {
		return true
	}
	return vp.PendingMetadata != nil && bytes.Equal(attested, vp.PendingMetadata.MetadataHash)
}

// voteNullifier works out the nullifier of an envelope without submitting it, so a vote
// can be identified while its job is still pending and after it failed, along with the voter
// address it derives from. A signed vote (every CSP origin) is hash(voter address + process id):
// the chain recomputes it from the signature and ignores the envelope's Nullifier field, which
// the client controls, so that field is never trusted for one. Only an unsigned (anonymous, ZK)
// vote is identified by the nullifier it carries, with no address. Best effort: an envelope we
// cannot recover a signer from yields neither and is relayed anyway — the chain, not this
// backend, decides whether a signature is valid.
func voteNullifier(signedTx *models.SignedTx, vote *models.VoteEnvelope, pid internal.HexBytes,
	chainID string,
) (nullifier, voter internal.HexBytes) {
	if len(signedTx.Signature) == 0 {
		if len(vote.Nullifier) > 0 {
			return internal.HexBytes(vote.Nullifier), nil
		}
		return nil, nil
	}
	msg, _, err := ethereum.BuildVocdoniTransaction(signedTx.Tx, chainID)
	if err != nil {
		log.Debugw("could not build vote tx message to derive its nullifier", "error", err)
		return nil, nil
	}
	addr, err := ethereum.AddrFromSignature(msg, signedTx.Signature)
	if err != nil {
		log.Debugw("could not recover the voter address to derive its nullifier", "error", err)
		return nil, nil
	}
	return internal.HexBytes(state.GenerateNullifier(addr, pid)), internal.HexBytes(addr.Bytes())
}

// submitRelayVote builds the worker closure that relays one envelope: submit (retrying
// transient transport errors), wait for it to be mined, and meter it. The returned voteID is
// the vote nullifier as assigned on chain.
func (a *API) submitRelayVote(vote *parsedVote) func() (*db.JobResult, error) {
	return func() (*db.JobResult, error) {
		voteID, err := a.account.SubmitVote(context.Background(), vote.payload, vote.nullifier)
		if err != nil {
			return nil, err
		}
		// meter the relayed vote for billing/quota; best-effort, never fail the relay on a
		// counter error. The quota itself is enforced at election publish, not here. A vote is
		// metered once per nullifier, i.e. once per voter and election, whoever relays it: neither
		// an overwrite nor a re-relay of a vote already cast (its bytes are public on chain) is
		// metered again. The node's vote id is the nullifier, for an envelope we could not derive
		// it from.
		meterKey := vote.nullifier
		if len(meterKey) == 0 {
			meterKey = internal.HexBytes(voteID)
		}
		if len(meterKey) > 0 {
			if _, err := a.db.MeterRelayedVote(vote.org, meterKey); err != nil {
				log.Errorw(err, "failed to meter relayed vote")
			}
		}
		// the vote is on chain: cache it on the voter's CSP row, so /check and the participants
		// list need no node read for it. Best-effort, as a miss only costs that read; a blind
		// census row carries no address and matches nothing.
		if len(vote.voter) > 0 {
			if err := a.db.MarkCSPProcessVotedOnChainByAddress(vote.processID, vote.voter); err != nil {
				log.Warnw("could not cache relayed vote on chain", "processId", vote.processID.String(), "error", err)
			}
		}
		return &db.JobResult{
			ProcessID: vote.processID,
			Nullifier: vote.nullifier,
			VoteID:    internal.HexBytes(voteID),
		}, nil
	}
}

// recordBatchVote builds the outcome recorder for one envelope of a batch job: it writes
// that envelope's entry instead of closing the shared job, which only the last envelope
// to report does.
func (a *API) recordBatchVote(jobID string, index int) func(*db.JobResult, error) {
	return func(result *db.JobResult, runErr error) {
		var voteID internal.HexBytes
		var errMsg string
		if runErr != nil {
			errMsg = runErr.Error()
		} else if result != nil {
			voteID = result.VoteID
		}
		if err := a.db.RecordBatchVoteOutcome(jobID, index, voteID, errMsg); err != nil {
			log.Warnw("could not record batch vote outcome", "jobId", jobID, "index", index, "error", err)
		}
	}
}
