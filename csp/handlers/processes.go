package handlers

import (
	"bytes"
	"encoding/json"
	stderrors "errors"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/go-chi/chi/v5"
	"github.com/vocdoni/saas-backend/api/apicommon"
	"github.com/vocdoni/saas-backend/csp"
	"github.com/vocdoni/saas-backend/db"
	"github.com/vocdoni/saas-backend/errors"
	"github.com/vocdoni/saas-backend/internal"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.vocdoni.io/dvote/log"
	"go.vocdoni.io/dvote/vochain/state"
)

// parseProcessID parses the {processId} URL param (a voting-process Mongo ObjectID) and
// returns both the ObjectID and its bytes, which are used as the CSP token anchor.
func parseProcessID(w http.ResponseWriter, r *http.Request) (bson.ObjectID, internal.HexBytes, bool) {
	oid, err := bson.ObjectIDFromHex(chi.URLParam(r, "processId"))
	if err != nil {
		errors.ErrMalformedURLParam.Withf("invalid process ID").Write(w)
		return bson.NilObjectID, nil, false
	}
	return oid, internal.HexBytes(oid[:]), true
}

// getVotingProcess loads a voting process by id, writing the proper error on failure.
func (c *CSPHandlers) getVotingProcess(w http.ResponseWriter, oid bson.ObjectID) (*db.VotingProcess, bool) {
	vp, err := c.mainDB.VotingProcess(oid)
	if err != nil {
		if err == db.ErrNotFound {
			errors.ErrMalformedURLParam.Withf("process not found").Write(w)
			return nil, false
		}
		errors.ErrGenericInternalServerError.WithErr(err).Write(w)
		return nil, false
	}
	return vp, true
}

// memberEligibleForQuestion reports whether a member may sign a question. An empty
// eligibility subset means every census member is eligible.
func memberEligibleForQuestion(q *db.VotingProcessQuestion, memberID string) bool {
	if len(q.EligibleMemberIDs) == 0 {
		return true
	}
	for _, id := range q.EligibleMemberIDs {
		if id == memberID {
			return true
		}
	}
	return false
}

// startGrace keeps a voter arriving right on the start boundary from being turned away. The
// comparison below is this host's clock against a stored date, and neither of them is the chain, so
// it has to err toward letting a real voter through.
const startGrace = time.Minute

// processEnded reports whether the process is past its end (plus db.EndGrace), when it has one. A
// signature issued in that grace can still be cast, and one issued after the chain closed is only
// wasted: it carries no right the chain would honour.
func processEnded(vp *db.VotingProcess, now time.Time) bool {
	return !vp.TakesVotes(now)
}

// processNotStarted reports whether the process start (minus startGrace) is still ahead.
func processNotStarted(vp *db.VotingProcess, now time.Time) bool {
	// publish always persists a StartDate, while EndDate is optional.
	return !vp.StartDate.IsZero() && now.Add(startGrace).Before(vp.StartDate)
}

// knownQuestionStatus reports whether status is one electionStateReason decides on purpose.
func knownQuestionStatus(status string) bool {
	switch status {
	case db.QuestionStatusReady, db.QuestionStatusPaused, db.QuestionStatusEnded,
		db.QuestionStatusCanceled, db.QuestionStatusResults:
		return true
	}
	return false
}

// electionStateReason is the single rule for whether a question's election accepts a signature
// at now, shared by signing and /check. It returns "" when it does.
func electionStateReason(vp *db.VotingProcess, q *db.VotingProcessQuestion, now time.Time) VoteReason {
	switch {
	case q.Status == db.QuestionStatusCanceled:
		return VoteReasonCanceled
	case q.Status == db.QuestionStatusEnded, q.Status == db.QuestionStatusResults, processEnded(vp, now):
		return VoteReasonClosed
	case processNotStarted(vp, now):
		return VoteReasonNotStarted
	case q.Status != db.QuestionStatusReady:
		return VoteReasonPaused
	}
	return ""
}

// unvotableElection returns the 401 to write when the question's election does not currently
// accept a signature, or nil when it does.
//
// The CSP is the only place that can refuse on election state: the signature it issues carries no
// expiry, so a voter could otherwise bank one against a paused election and spend it the moment the
// chain opens.
func unvotableElection(vp *db.VotingProcess, q *db.VotingProcessQuestion, now time.Time) *errors.Error {
	if electionStateReason(vp, q, now) == "" {
		return nil
	}
	// messages follow status, start, end order, not /check's precedence, so signing
	// responses stay unchanged
	switch {
	case q.Status != db.QuestionStatusReady:
		return errors.Ptr(errors.ErrUnauthorized.Withf("question is not open for voting"))
	case processNotStarted(vp, now):
		return errors.Ptr(errors.ErrUnauthorized.Withf("process has not started yet"))
	default:
		return errors.Ptr(errors.ErrUnauthorized.Withf("process has ended"))
	}
}

// signatureBudgetSpent reports whether the voter has no signature left for the question: a blind
// census grants exactly one, an ECDSA one db.MaxCSPSignaturesPerElection.
func signatureBudgetSpent(row *db.CSPProcess, anonymous bool) bool { //nolint:revive // census mode, not a control flag
	if row == nil {
		return false
	}
	if anonymous {
		return row.Used
	}
	return row.TimesVoted >= db.MaxCSPSignaturesPerElection
}

// voteReasonInput is what /check knows about one question for one voter.
type voteReasonInput struct {
	inCensus     bool
	eligible     bool
	processEnded bool
	zeroWeight   bool
	published    bool
	state        VoteReason // from electionStateReason
	budgetSpent  bool
	unavailable  bool
}

// canVote is /check's canVote. It shares voteReason's first three rules, so whenever it is
// false the reason explains it: not_in_census, not_eligible or closed.
func canVote(in voteReasonInput) bool {
	return in.inCensus && in.eligible && !in.processEnded
}

// voteReason applies /check's precedence: permanent reasons before temporary ones.
func voteReason(in voteReasonInput) VoteReason {
	switch {
	case !in.inCensus:
		return VoteReasonNotInCensus
	case !in.eligible:
		return VoteReasonNotEligible
	case in.processEnded:
		return VoteReasonClosed
	case in.zeroWeight:
		return VoteReasonZeroWeight
	case !in.published:
		return VoteReasonNotPublished
	case in.state == VoteReasonCanceled, in.state == VoteReasonClosed:
		return in.state
	case in.budgetSpent:
		return VoteReasonSignatureLimitReached
	case in.state != "":
		return in.state
	case in.unavailable:
		return VoteReasonUnavailable
	}
	return ""
}

// ProcessAuthHandler godoc
//
//	@Summary		Authenticate a voter for a voting process
//	@Description	Two-step voter authentication for a multi-question voting process (the /processes
//	@Description	replacement of the bundle auth flow); the issued token is anchored to the process.
//	@Description	- Step 0: handlers.AuthRequest — member identification fields (name, surname,
//	@Description	memberNumber, nationalId, birthDate, email, phone, password); which are required depends
//	@Description	on the census auth configuration. If valid, a challenge is sent and a token returned.
//	@Description	`password` is the member password's client hash (64 lowercase hex characters, see
//	@Description	handlers.AuthRequest); a wrong one answers exactly like an unknown participant (40802)
//	@Description	and spends the same failed-attempt budget. When the server's password-hashing capacity
//	@Description	is exhausted, it answers 503, code 50302: retry later (this spends no budget).
//	@Description	- Step 1: handlers.AuthChallengeRequest — { authToken, authData: [challenge solution] }.
//	@Description	If valid the token is marked verified and returned. Auth-only censuses may not require
//	@Description	a challenge solution.
//	@Description	Step 0 returns the same error (40802) whether the login data matches no census participant
//	@Description	or the contact data does not match an existing one. Failed attempts are capped per UTC hour
//	@Description	on the process for each submitted set of login and contact fields, and, ten times higher,
//	@Description	for each set of login fields across all contacts tried. Once either is exhausted, step 0
//	@Description	answers 40017 until the hour ends (the voter cap even with the right contact data);
//	@Description	data.retryAfter gives the seconds left.
//	@Description	A member's challenge sends (new tokens + resends) are capped per UTC day, also answering
//	@Description	40017 with data.retryAfter.
//	@Description	Step 0 for an anonymous census is refused (400, 40037, "anonymous voting is temporarily
//	@Description	unavailable") while the service has anonymous voting off.
//	@Description	For a census with certAuth, step 0 takes certCode and codeVerifier (plus the email or phone when
//	@Description	the census has 2FA) and no typed login field, else 40005; an unknown, expired, used or foreign
//	@Description	code, or a wrong verifier, answers 40802 and the code is spent, as it is by a wrong contact or a
//	@Description	zero weight; a 40017 or a 2FA cooldown (40103) refusal leaves it redeemable. The answer carries
//	@Description	voterRef. A certCode sent to any other census answers 40005.
//	@Tags			processes
//	@Accept			json
//	@Produce		json
//	@Param			processId	path		string					true	"Process ID"
//	@Param			step		path		string					true	"Authentication step (0 or 1)"
//	@Param			request		body		handlers.AuthRequest	true	"Step 0 body; step 1 uses AuthChallengeRequest (see description)"
//	@Success		200			{object}	handlers.AuthResponse
//	@Failure		400			{object}	errors.Error	"Bad input, send limit (40017), no anonymous voting, or no SMS/email provider (40025)"
//	@Failure		401			{object}	errors.Error	"Unpublished or canceled process, bad auth data, cooldown not reached, or bad challenge"
//	@Failure		404			{object}	errors.Error	"Process, census, or organization not found"
//	@Failure		500			{object}	errors.Error	"Internal server error"
//	@Failure		503			{object}	errors.Error	"Password- or phone-hashing capacity exhausted, retry later (50302)"
//	@Router			/processes/{processId}/auth/{step} [post]
func (c *CSPHandlers) ProcessAuthHandler(w http.ResponseWriter, r *http.Request) {
	oid, anchor, ok := parseProcessID(w, r)
	if !ok {
		return
	}
	step, ok := parseAuthStep(w, r)
	if !ok {
		return
	}
	vp, ok := c.getVotingProcess(w, oid)
	if !ok {
		return
	}
	// a draft has no election to vote: authenticating against it would only mint a token that can
	// never be signed, and would burn the voter's email/SMS allowance doing so.
	if !vp.Published {
		errors.ErrUnauthorized.Withf("process is not published").Write(w)
		return
	}
	if c.refuseCanceledProcess(w, vp) {
		return
	}
	c.handleAuthStep(w, r, step, anchor, vp.CensusID.Hex())
}

// refuseCanceledProcess writes a 401 and returns true when every question of the process is
// canceled: no election can open again, so a challenge would only burn the voter's email/SMS allowance.
func (c *CSPHandlers) refuseCanceledProcess(w http.ResponseWriter, vp *db.VotingProcess) bool {
	questions, err := c.mainDB.QuestionsByProcess(vp.ID)
	if err != nil {
		errors.ErrGenericInternalServerError.WithErr(err).Write(w)
		return true
	}
	if len(questions) == 0 {
		return false
	}
	for i := range questions {
		if questions[i].Status != db.QuestionStatusCanceled {
			return false
		}
	}
	errors.ErrUnauthorized.Withf("process is canceled").Write(w)
	return true
}

// ProcessAuthResendHandler godoc
//
//	@Summary		Resend a voting process auth challenge
//	@Description	Resend the challenge for an existing (non-verified) authentication token of a voting
//	@Description	process. The request must include the auth token and a valid contact method for the
//	@Description	census type (email/phone). The same token is returned if the challenge is queued.
//	@Description	A token can be resent at most 3 times, and a contact that does not match the member spends
//	@Description	one of them too. For an anonymous census it is refused (400, 40037, "anonymous voting is
//	@Description	temporarily unavailable") while the service has anonymous voting off.
//	@Tags			processes
//	@Accept			json
//	@Produce		json
//	@Param			processId	path		string						true	"Process ID"
//	@Param			request		body		handlers.AuthResendRequest	true	"Resend request with auth token and contact data"
//	@Success		200			{object}	handlers.AuthResponse
//	@Failure		400			{object}	errors.Error	"Bad body/token/contact, verified token, limit (40017), or no SMS/email provider (40025)"
//	@Failure		401			{object}	errors.Error	"Canceled process, invalid/expired token, token of another process, or contact mismatch"
//	@Failure		404			{object}	errors.Error	"Census or organization not found"
//	@Failure		500			{object}	errors.Error	"Internal server error"
//	@Failure		503			{object}	errors.Error	"Phone-hashing capacity exhausted, retry later (50302)"
//	@Router			/processes/{processId}/auth/resend [post]
func (c *CSPHandlers) ProcessAuthResendHandler(w http.ResponseWriter, r *http.Request) {
	oid, anchor, ok := parseProcessID(w, r)
	if !ok {
		return
	}
	vp, ok := c.getVotingProcess(w, oid)
	if !ok {
		return
	}
	if c.refuseCanceledProcess(w, vp) {
		return
	}
	var req AuthResendRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		errors.ErrMalformedBody.Write(w)
		return
	}
	if len(req.AuthToken) == 0 {
		errors.ErrInvalidData.Withf("missing auth token").Write(w)
		return
	}
	auth, ok := c.getAuthInfo(w, req.AuthToken)
	if !ok {
		return
	}
	if !bytes.Equal(anchor, auth.AnchorID) {
		errors.ErrUnauthorized.Withf("token does not belong to the process").Write(w)
		return
	}
	census, err := c.mainDB.Census(vp.CensusID.Hex())
	if err != nil {
		errors.ErrCensusNotFound.WithErr(err).Write(w)
		return
	}
	// before a resend is claimed or sent: the token could not be blind-signed anyway
	if c.anonymousCensusRefused(census) {
		errors.ErrInvalidData.With(csp.AnonymousVotingUnavailable).Write(w)
		return
	}
	org, err := c.mainDB.Organization(vp.OrgAddress)
	if err != nil {
		errors.ErrOrganizationNotFound.WithErr(err).Write(w)
		return
	}
	member, ok := c.orgMemberFromAuth(w, vp.OrgAddress, auth)
	if !ok {
		return
	}
	lang := apicommon.NotificationLang(r.Context(), org)
	var phone *voterPhone
	if census.TwoFaFields.Contains(db.OrgMemberTwoFaFieldPhone) {
		// parsed before a resend is claimed, so a busy answer spends none of the token's resends
		if phone, err = parseVoterPhone(r.Context(), req.Phone, org); err != nil {
			phoneParseFailed(err).Write(w)
			return
		}
	}
	// spend one of the token's resends before checking the contact, so that guessing a member's
	// contact through resends is bounded like the resends themselves
	if err := c.csp.ClaimChallengeResend(req.AuthToken); err != nil {
		writeResendError(w, err)
		return
	}
	toDestination, challengeType, err := determineContactMethod(
		census, &AuthRequest{Email: req.Email, Phone: req.Phone}, phone, member,
	)
	if err != nil {
		var apiErr errors.Error
		if errors.As(err, &apiErr) {
			apiErr.Write(w)
		} else {
			errors.ErrUnauthorized.WithErr(err).Write(w)
		}
		return
	}
	name, logo := orgNameAndLogo(org)
	if err := c.csp.ResendChallenge(req.AuthToken, toDestination, challengeType, lang, name, logo, org.Address); err != nil {
		writeResendError(w, err)
		return
	}
	apicommon.HTTPWriteJSON(w, &AuthResponse{AuthToken: req.AuthToken})
}

// ProcessSignHandler godoc
//
//	@Summary		Sign a ballot for a voting process question
//	@Description	Sign a voter's ballot for one question's on-chain election. Requires a verified token
//	@Description	bound to the process; authorizes the member against the question's eligibility subset
//	@Description	and consumes the per-election signing slot (a question cannot be signed twice).
//	@Description	Body: authToken, electionId (the question's on-chain election id), payload (the voter
//	@Description	address) and proofTypes (the ProofCA types the client builds). tokenR is unused.
//	@Description	A question on OFF_CHAIN_CA_V3_ECDSA is signed only when proofTypes lists ECDSA; otherwise
//	@Description	the request is refused (400, code 40803) before anything is consumed. Legacy questions
//	@Description	need no proofTypes. A weight the election cannot carry is refused with 422 (code 40804).
//	@Description	An election the server cannot sign (misconfigured census) is refused with 500 (code 50009)
//	@Description	before anything is consumed; do not retry.
//	@Description	The machine-readable cause is the reason (data.reason, data.ballots[].reason); the error message is for humans.
//	@Description	data (handlers.SignRefusalData) is present only when the ballot is refused (401, data.ballots)
//	@Description	or the voter is (401/404 not_in_census, 401 zero_weight, data.reason).
//	@Tags			processes
//	@Accept			json
//	@Produce		json
//	@Param			processId	path		string					true	"Process ID"
//	@Param			request		body		handlers.SignRequest	true	"Sign request (see description for fields)"
//	@Success		200			{object}	handlers.AuthResponse
//	@Failure		400			{object}	errors.Error								"Invalid input data"
//	@Failure		401			{object}	errors.Error{data=handlers.SignRefusalData}	"Unauthorized, unverified token, or ballot refused"
//	@Failure		404			{object}	errors.Error{data=handlers.SignRefusalData}	"Process, census, or user not found"
//	@Failure		422			{object}	errors.Error								"Voter weight cannot be signed for this election"
//	@Failure		500			{object}	errors.Error								"Internal server error"
//	@Router			/processes/{processId}/sign [post]
func (c *CSPHandlers) ProcessSignHandler(w http.ResponseWriter, r *http.Request) {
	oid, _, ok := parseProcessID(w, r)
	if !ok {
		return
	}
	req, ok := parseSignRequest(w, r)
	if !ok {
		return
	}
	sc, ok := c.resolveSignContext(w, oid, req.AuthToken)
	if !ok {
		return
	}
	if sc.anonymous {
		errors.ErrMalformedBody.Withf("process uses a blind (anonymous) census; use the blind-point/blind-sign endpoints").Write(w)
		return
	}
	election, reason, sErr := c.authorizeQuestion(sc, req.ProcessID, time.Now())
	if sErr != nil {
		if reason != "" {
			sErr.WithData(SignRefusalData{Ballots: []SignRefusal{{Index: 0, UpstreamID: req.ProcessID, Reason: reason}}}).Write(w)
			return
		}
		sErr.Write(w)
		return
	}
	if required := unsupportedProofType(req.ProofTypes, election); required != "" {
		errors.ErrCSPProofTypeUnsupported.With(proofTypeMessage(required)).Write(w)
		return
	}
	address, ok := parseAddress(w, req.Payload)
	if !ok {
		return
	}
	c.signAndRespond(w, &csp.BallotRequest{
		Token: req.AuthToken, Address: *address, Weight: sc.weight, Election: election,
	})
}

// signContext is the part of a ballot signing request that is resolved once per call, from
// the process named in the path and the auth token in the body: the voting process, the
// member behind the token and their census weight. A batch signs every ballot under one of
// these, which is the whole point of the batch endpoint.
type signContext struct {
	process  *db.VotingProcess
	memberID string
	weight   internal.HexBytes
	// anonymous is the census mode: true for a blind census (OFF_CHAIN_CA_V3_BLIND, or
	// OFF_CHAIN_CA_V2 on legacy questions), served by the two-round blind-point/blind-sign endpoints.
	anonymous bool
}

// resolveSignContext runs the per-request half of a ballot signing request: load the voting
// process, check the auth token is verified and anchored to it, resolve the org member behind
// it and compute their census weight. It writes the proper error and returns false on failure.
func (c *CSPHandlers) resolveSignContext(
	w http.ResponseWriter, oid bson.ObjectID, authToken internal.HexBytes,
) (*signContext, bool) {
	vp, ok := c.getVotingProcess(w, oid)
	if !ok {
		return nil, false
	}
	auth, ok := c.getAuthInfo(w, authToken)
	if !ok {
		return nil, false
	}
	if !auth.Verified {
		errors.ErrUnauthorized.WithErr(csp.ErrAuthTokenNotVerified).Write(w)
		return nil, false
	}
	if !bytes.Equal(oid[:], auth.AnchorID) {
		errors.ErrUnauthorized.Withf("token does not belong to the process").Write(w)
		return nil, false
	}
	// Re-check census participation. The token was minted when the voter was in the census, and it
	// never expires, so without this a member removed from the census (or from the group that
	// backs it) would keep being signed for forever — this check is what makes the revocation
	// cascade actually revoke.
	if _, err := c.mainDB.CensusParticipant(vp.CensusID.Hex(), auth.UserID.String()); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			errors.ErrUnauthorized.Withf("member is no longer part of the census").
				WithData(SignRefusalData{Reason: VoteReasonNotInCensus}).Write(w)
			return nil, false
		}
		errors.ErrGenericInternalServerError.WithErr(err).Write(w)
		return nil, false
	}
	member, err := c.orgMember(vp.OrgAddress, auth)
	if err != nil {
		// only a member that is really gone is labelled; a transient lookup failure keeps no reason
		sErr := errors.ErrUserNotFound.WithErr(err)
		if errors.Is(err, db.ErrNotFound) || errors.Is(err, db.ErrInvalidData) {
			sErr = sErr.WithData(SignRefusalData{Reason: VoteReasonNotInCensus})
		}
		sErr.Write(w)
		return nil, false
	}
	census, err := c.mainDB.Census(vp.CensusID.Hex())
	if err != nil {
		errors.ErrCensusNotFound.WithErr(err).Write(w)
		return nil, false
	}
	weight := uint64(1)
	if census.Weighted {
		if member.Weight == 0 {
			errors.ErrZeroWeightVoter.WithData(SignRefusalData{Reason: VoteReasonZeroWeight}).Write(w)
			return nil, false
		}
		weight = member.Weight
	}
	return &signContext{
		process:   vp,
		memberID:  auth.UserID.String(),
		weight:    weightBytes(weight),
		anonymous: census.Anonymous,
	}, true
}

// authorizeQuestion is authorizeLoadedQuestion for the single-sign endpoint: it loads the question by
// its on-chain election id first. An empty id is a 400 and a failed lookup a 500, both without a reason.
func (c *CSPHandlers) authorizeQuestion(
	sc *signContext, electionID internal.HexBytes, now time.Time,
) (csp.Election, VoteReason, *errors.Error) {
	// an empty id cannot name an election, and db.QuestionByUpstreamID reports it as
	// ErrInvalidData, which the branch below would surface to the client as a 500. The message is
	// field-neutral because the single-sign endpoint sends this same id as "electionId".
	if len(electionID) == 0 {
		return csp.Election{}, "", errors.Ptr(errors.ErrMalformedBody.With("missing election id"))
	}
	question, err := c.mainDB.QuestionByUpstreamID(electionID)
	if err != nil && !errors.Is(err, db.ErrNotFound) {
		return csp.Election{}, "", errors.Ptr(errors.ErrGenericInternalServerError.WithErr(err))
	}
	if err != nil {
		question = nil // not found: authorizeLoadedQuestion folds it into the same 401
	}
	return authorizeLoadedQuestion(sc, question, now)
}

// authorizeLoadedQuestion authorizes one loaded question (nil: the id named nothing), returning its
// election or the refusal reason and error, always set together. Not-found and wrong-process share
// one 401 so a caller learns nothing outside this process; messages keep the not-found, state, eligibility order.
func authorizeLoadedQuestion(
	sc *signContext, question *db.VotingProcessQuestion, now time.Time,
) (csp.Election, VoteReason, *errors.Error) {
	reason := ballotRefusal(sc, question, now)
	if reason == "" {
		return csp.ElectionOf(question), "", nil
	}
	if question == nil || question.ProcessID != sc.process.ID {
		return csp.Election{}, reason, errors.Ptr(errors.ErrUnauthorized.Withf("election not found in process"))
	}
	if sErr := unvotableElection(sc.process, question, now); sErr != nil {
		return csp.Election{}, reason, sErr
	}
	return csp.Election{}, reason, errors.Ptr(errors.ErrUnauthorized.Withf("member not eligible for this question"))
}

// ballotRefusal is why the ballot for question cannot be signed at now, or "" when it can. It
// reuses /check's precedence, so a refusal names the same reason /check would.
func ballotRefusal(sc *signContext, question *db.VotingProcessQuestion, now time.Time) VoteReason {
	if question == nil || question.ProcessID != sc.process.ID {
		return VoteReasonUnknownElection
	}
	return voteReason(voteReasonInput{
		inCensus:     true,
		eligible:     memberEligibleForQuestion(question, sc.memberID),
		processEnded: processEnded(sc.process, now),
		published:    true,
		state:        electionStateReason(sc.process, question, now),
	})
}

// ballotPass is the authorization pass of sign-batch, blind-point and blind-sign: the first failing
// ballot decides the answer and nothing is signed; after a refusal it only collects the other
// refused ballots, skipping malformed ones so a 400 never hides an earlier refusal.
type ballotPass struct {
	sc         *signContext
	byUpstream map[string]*db.VotingProcessQuestion
	now        time.Time
	repeats    string                    // duplicate-election message, formatted with (index, first index)
	check      func(i int) *errors.Error // ballot i's own fields once authorized; nil when there are none
}

// authorize returns the authorized elections in request order, or the error to write: a
// malformed ballot's 400, or the first refusal with every refused ballot in data.ballots.
func (p ballotPass) authorize(ids []internal.HexBytes) ([]csp.Election, *errors.Error) {
	elections := make([]csp.Election, len(ids))
	seen := make(map[string]int, len(ids))
	var refusals []SignRefusal
	var firstErr *errors.Error
	for i, id := range ids {
		// a repeated election would contend with itself on the per-(user, election) signer lock
		if first, dup := seen[string(id)]; dup {
			if firstErr == nil {
				return nil, errors.Ptr(errors.ErrMalformedBody.Withf(p.repeats, i, first))
			}
			continue
		}
		seen[string(id)] = i
		// checked before the map so an empty id gets its 400 rather than the map-miss 401
		if len(id) == 0 {
			if firstErr == nil {
				return nil, errors.Ptr(errors.ErrMalformedBody.With("missing election id").Withf("at index %d", i))
			}
			continue
		}
		election, reason, sErr := authorizeLoadedQuestion(p.sc, p.byUpstream[string(id)], p.now)
		if sErr != nil {
			refusals = append(refusals, SignRefusal{Index: i, UpstreamID: id, Reason: reason})
			if firstErr == nil {
				firstErr = errors.Ptr(sErr.Withf("at index %d", i))
			}
			continue
		}
		if firstErr == nil && p.check != nil {
			if sErr := p.check(i); sErr != nil {
				return nil, errors.Ptr(sErr.Withf("at index %d", i))
			}
		}
		elections[i] = election
	}
	if firstErr != nil {
		return nil, errors.Ptr(firstErr.WithData(SignRefusalData{Ballots: refusals}))
	}
	return elections, nil
}

// maxSignBatchBodyBytes bounds a POST /processes/{processId}/sign-batch body. One ballot is an
// election id plus a voter address, ~200 characters of JSON once hex-encoded and quoted, so 512
// bytes each leaves ample headroom. The cap tracks db.MaxBallotsPerBatch (a voter holds at
// most one ballot per question); like the relay endpoints this one is public, so the body has to
// be bounded before it is buffered.
const maxSignBatchBodyBytes = db.MaxBallotsPerBatch*512 + 4*internal.KiB

// authorizedBallot is one item of a sign batch that survived the authorization pass: the
// question's election, resolved from the request, and the voter address.
type authorizedBallot struct {
	election csp.Election
	address  internal.HexBytes
}

// ProcessSignBatchHandler godoc
//
//	@Summary		Sign every question's ballot of a voting process in one call
//	@Description	Batch form of POST /processes/{processId}/sign. A multi-question voting process is
//	@Description	one on-chain election per question, so a voter holds one ballot per question and
//	@Description	signing them one by one costs a round trip each. This signs them all under a single
//	@Description	verified auth token. Public endpoint: the token authenticates the voter.
//	@Description	Each ballot names a question by its on-chain election id (upstreamId, as returned by
//	@Description	the check and sign-info endpoints) and the voter address to sign for it.
//	@Description	The batch is authorized as a unit and signs nothing on failure — every ballot must
//	@Description	name an election of this process (else 401) the member is eligible for (else 401),
//	@Description	carry a 20-byte voter address (else 400), and no election may be repeated (else
//	@Description	400). Authorization strictly precedes the first signature, so a rejected batch
//	@Description	consumes nothing.
//	@Description	Once authorized, every ballot is signed and the response is always 200 with one
//	@Description	entry per request item, in order — even if every ballot fails (the request was
//	@Description	honored; the outcome is per item). Each entry carries a signature and weight, or a
//	@Description	stable machine-readable code plus a message: already_consumed (that election's
//	@Description	signing slot is spent; not retryable), already_signing (a concurrent request holds
//	@Description	it; retry), auth_invalid (the token was invalidated mid-batch and every remaining
//	@Description	entry is stamped with it; authenticate again), address_mismatch (that election was
//	@Description	already signed for a different address; re-send with the address sign-info
//	@Description	reports), proof_type_unsupported (the election needs a proof type proofTypes does not
//	@Description	list, ECDSA on OFF_CHAIN_CA_V3_ECDSA; nothing was consumed; upgrade the client),
//	@Description	invalid_weight (the voter's weight cannot be signed; not retryable), election_misconfigured
//	@Description	(the server cannot sign this election; nothing was consumed; not retryable) or sign_failed
//	@Description	(internal failure; retry). Retry ONLY the entries that
//	@Description	carry a retryable code: re-sending the whole batch re-signs the ballots that
//	@Description	already succeeded, and every signature, re-signs included, counts toward the election's
//	@Description	limit (MaxCSPSignaturesPerElection, 10 in total) — past it the election is permanently
//	@Description	locked for the voter.
//	@Description	The machine-readable cause is the reason (data.reason, data.ballots[].reason); the error message is for humans.
//	@Description	data (handlers.SignRefusalData) is present only when ballots are refused (401, data.ballots lists
//	@Description	every refused one) or the voter is (401/404 not_in_census, 401 zero_weight, data.reason).
//	@Tags			processes
//	@Accept			json
//	@Produce		json
//	@Param			processId	path		string						true	"Process ID"
//	@Param			request		body		handlers.SignBatchRequest	true	"Auth token and one ballot per question"
//	@Success		200			{object}	handlers.SignBatchResponse
//	@Failure		400			{object}	errors.Error								"Invalid input data"
//	@Failure		401			{object}	errors.Error{data=handlers.SignRefusalData}	"Unauthorized, unverified token, or ballot refused"
//	@Failure		404			{object}	errors.Error{data=handlers.SignRefusalData}	"Census or user not found"
//	@Failure		413			{object}	errors.Error								"Request body too large"
//	@Failure		500			{object}	errors.Error								"Internal server error"
//	@Router			/processes/{processId}/sign-batch [post]
func (c *CSPHandlers) ProcessSignBatchHandler(w http.ResponseWriter, r *http.Request) {
	oid, _, ok := parseProcessID(w, r)
	if !ok {
		return
	}
	req, ok := parseSignBatchRequest(w, r)
	if !ok {
		return
	}
	// the size checks need only the parsed body, so they run before the four DB lookups of
	// resolveSignContext — an empty or oversized batch never touches the database. The cap is the
	// shared question limit, not the per-process QuestionIDs count: that field is empty for
	// processes predating it (see questionSetProblem), which would otherwise make this endpoint
	// reject every batch for them, including a single ballot.
	switch {
	case len(req.Ballots) == 0:
		errors.ErrVoteBatchEmpty.Write(w)
		return
	case len(req.Ballots) > db.MaxBallotsPerBatch:
		errors.ErrVoteBatchTooLarge.Withf("%d ballots, the maximum is %d",
			len(req.Ballots), db.MaxBallotsPerBatch).Write(w)
		return
	}
	sc, ok := c.resolveSignContext(w, oid, req.AuthToken)
	if !ok {
		return
	}
	if sc.anonymous {
		errors.ErrMalformedBody.Withf("process uses a blind (anonymous) census; use the blind-point/blind-sign endpoints").Write(w)
		return
	}

	// authorize the whole batch before signing anything: signing consumes a per-election slot
	// that cannot be given back, so a rejected batch must leave the voter with nothing signed
	// rather than with a signed prefix. Every ballot must name a question of this process, so
	// all of them are loaded in one query and each ballot resolved against the map — a
	// per-ballot QuestionByUpstreamID would cost up to db.MaxBallotsPerBatch sequential
	// round trips on a public endpoint.
	questions, err := c.mainDB.QuestionsByProcess(oid)
	if err != nil {
		errors.ErrGenericInternalServerError.WithErr(err).Write(w)
		return
	}
	byUpstream := make(map[string]*db.VotingProcessQuestion, len(questions))
	for i := range questions {
		byUpstream[string(questions[i].UpstreamID)] = &questions[i]
	}
	ids := make([]internal.HexBytes, len(req.Ballots))
	for i, item := range req.Ballots {
		ids[i] = item.UpstreamID
	}
	elections, sErr := ballotPass{
		sc: sc, byUpstream: byUpstream, now: time.Now(),
		repeats: "the ballot at index %d repeats the election of index %d",
		check:   func(i int) *errors.Error { return validateVoterAddress(req.Ballots[i].Address) },
	}.authorize(ids)
	if sErr != nil {
		sErr.Write(w)
		return
	}
	ballots := make([]authorizedBallot, len(req.Ballots))
	for i, election := range elections {
		ballots[i] = authorizedBallot{election: election, address: req.Ballots[i].Address}
	}

	// ponytail: signed sequentially. db.ConsumeCSPProcess takes the storage write lock, so a
	// parallel fan-out inside one request would serialize on it anyway; revisit only if that
	// lock stops being the bottleneck.
	resp := &SignBatchResponse{Signatures: make([]SignBatchResult, len(ballots))}
	for i, b := range ballots {
		res := &resp.Signatures[i]
		res.UpstreamID = b.election.ID
		if required := unsupportedProofType(req.ProofTypes, b.election); required != "" {
			res.Code, res.Error = signCodeProofTypeUnsupported, proofTypeMessage(required)
			continue
		}
		signed, err := c.csp.SignBallot(&csp.BallotRequest{
			Token: req.AuthToken, Address: b.address, Weight: sc.weight, Election: b.election,
		})
		if err != nil {
			// usually per-ballot: this election's signing slot is spent, or a concurrent
			// request holds its lock. Map it to a stable code + sanitized message for the
			// response; the raw error stays in the log.
			res.Code, res.Error = signOutcome(err)
			logSignFailure(oid, sc.memberID, b.election.ID, err)
			// an invalid token dooms every remaining ballot too (the token was valid when
			// resolveSignContext ran, so it was deleted or unverified mid-batch): stamp the
			// rest with the same outcome instead of issuing one doomed Sign each.
			if res.Code == signCodeAuthInvalid {
				for j := i + 1; j < len(ballots); j++ {
					resp.Signatures[j].UpstreamID = ballots[j].election.ID
					resp.Signatures[j].Code, resp.Signatures[j].Error = res.Code, res.Error
				}
				break
			}
			continue
		}
		res.setSignature(signed)
	}
	apicommon.HTTPWriteJSON(w, resp)
}

// blindBallotAuth is one item of a blind round-2 batch that survived the authorization pass: the
// question's election and the blinded message to sign for it.
type blindBallotAuth struct {
	election       csp.Election
	blindedMessage internal.HexBytes
}

// ProcessBlindPointHandler godoc
//
//	@Summary		Issue blind points for a blind (anonymous) voting process (round 1)
//	@Description	Round 1 of the two-round blind CSP signing flow, for a process whose census is
//	@Description	anonymous (OFF_CHAIN_CA_V3_BLIND, or OFF_CHAIN_CA_V2 on legacy questions). For each
//	@Description	requested on-chain election id the CSP returns a fresh blind point R (tokenR) the client
//	@Description	uses to blind its CA bundle before calling blind-sign, plus the CSP-authorized weight the
//	@Description	client must carry in that bundle. The batch is authorized as a unit (each election must
//	@Description	belong to the process and the member be eligible, else 401); per-election issuance
//	@Description	failures are reported inline with a code. An OFF_CHAIN_CA_V3_BLIND election gets a point
//	@Description	only when proofTypes lists ECDSA_BLIND; otherwise its entry carries proof_type_unsupported
//	@Description	and no nonce is armed. Legacy (OFF_CHAIN_CA_V2) questions need no proofTypes. An election
//	@Description	the server cannot sign carries election_misconfigured (not retryable), with no nonce armed.
//	@Description	Public endpoint: the verified auth token authenticates the voter. Rejected (400) for a
//	@Description	non-anonymous process — use the sign endpoints there. Refused (400, "anonymous voting is
//	@Description	temporarily unavailable") while the service has anonymous voting off.
//	@Description	The machine-readable cause is the reason (data.reason, data.ballots[].reason); the error message is for humans.
//	@Description	data (handlers.SignRefusalData) is present only when elections are refused (401, data.ballots lists
//	@Description	every refused one), the voter is (401/404 not_in_census, 401 zero_weight) or the switch is off
//	@Description	(400 unavailable), as data.reason.
//	@Tags			processes
//	@Accept			json
//	@Produce		json
//	@Param			processId	path		string						true	"Process ID"
//	@Param			request		body		handlers.BlindPointRequest	true	"Auth token and one election id per question"
//	@Success		200			{object}	handlers.BlindPointResponse
//	@Failure		400			{object}	errors.Error{data=handlers.SignRefusalData}	"Invalid input, not anonymous, or anonymous voting off"
//	@Failure		401			{object}	errors.Error{data=handlers.SignRefusalData}	"Unauthorized, unverified token, or ballot refused"
//	@Failure		404			{object}	errors.Error{data=handlers.SignRefusalData}	"Census or user not found"
//	@Failure		413			{object}	errors.Error								"Request body too large"
//	@Failure		500			{object}	errors.Error								"Internal server error"
//	@Router			/processes/{processId}/blind-point [post]
func (c *CSPHandlers) ProcessBlindPointHandler(w http.ResponseWriter, r *http.Request) {
	if c.blindCSPRefused(w) {
		return
	}
	oid, _, ok := parseProcessID(w, r)
	if !ok {
		return
	}
	var req BlindPointRequest
	if apiErr := apicommon.DecodeCappedJSON(w, r, &req, maxSignBatchBodyBytes); apiErr != nil {
		apiErr.Write(w)
		return
	}
	if req.AuthToken == nil {
		errors.ErrUnauthorized.Withf("missing auth token").Write(w)
		return
	}
	switch {
	case len(req.Elections) == 0:
		errors.ErrVoteBatchEmpty.Write(w)
		return
	case len(req.Elections) > db.MaxBallotsPerBatch:
		errors.ErrVoteBatchTooLarge.Withf("%d elections, the maximum is %d",
			len(req.Elections), db.MaxBallotsPerBatch).Write(w)
		return
	}
	sc, ok := c.resolveSignContext(w, oid, req.AuthToken)
	if !ok {
		return
	}
	if !sc.anonymous {
		errors.ErrMalformedBody.Withf("process is not anonymous; use the sign endpoints").Write(w)
		return
	}
	byUpstream, ok := c.questionsByUpstream(w, oid)
	if !ok {
		return
	}
	// authorize the whole batch before issuing any point, mirroring sign-batch: an ineligible or
	// out-of-process election fails the request rather than issuing a partial set.
	elections, sErr := ballotPass{
		sc: sc, byUpstream: byUpstream, now: time.Now(), repeats: "the election at index %d repeats index %d",
	}.authorize(req.Elections)
	if sErr != nil {
		sErr.Write(w)
		return
	}

	resp := &BlindPointResponse{Points: make([]BlindPointResult, len(elections))}
	for i, election := range elections {
		res := &resp.Points[i]
		res.UpstreamID = election.ID
		if required := unsupportedProofType(req.ProofTypes, election); required != "" {
			res.Code, res.Error = signCodeProofTypeUnsupported, proofTypeMessage(required)
			continue
		}
		tokenR, pinnedWeight, err := c.csp.NewBlindBallotRequest(req.AuthToken, election, sc.weight)
		if err != nil {
			res.Code, res.Error = signOutcome(err)
			logSignFailure(oid, sc.memberID, election.ID, err)
			if res.Code == signCodeAuthInvalid {
				for j := i + 1; j < len(elections); j++ {
					resp.Points[j].UpstreamID = elections[j].ID
					resp.Points[j].Code, resp.Points[j].Error = res.Code, res.Error
				}
				break
			}
			continue
		}
		res.TokenR = tokenR
		// report the PINNED weight (idempotent across a re-arm), not the live sc.weight, so the
		// (R, weight) pair the client blinds always matches what round 2 salts with.
		res.Weight = pinnedWeight
	}
	apicommon.HTTPWriteJSON(w, resp)
}

// ProcessBlindSignHandler godoc
//
//	@Summary		Blind-sign every ballot of a blind (anonymous) voting process (round 2)
//	@Description	Round 2 of the two-round blind CSP signing flow. For each election the client sends
//	@Description	the CA-bundle hash already blinded with the round-1 blind point; the CSP blind-signs it
//	@Description	without ever seeing the voter address, which is what keeps the ballot unlinkable. The
//	@Description	batch is authorized as a unit (same rules as sign-batch) and then each ballot is signed,
//	@Description	consuming that election's slot; the response is always 200 with one entry per item, in
//	@Description	order, carrying the raw blind-signature scalar or a stable code (blind_request_missing if
//	@Description	no round-1 point was issued; proof_type_unsupported, without consuming anything, for an
//	@Description	OFF_CHAIN_CA_V3_BLIND election when proofTypes does not list ECDSA_BLIND;
//	@Description	election_misconfigured, without consuming anything and not retryable, when the server
//	@Description	cannot sign the election; the other signing codes as usual). Public endpoint. Rejected
//	@Description	(400) for a non-anonymous process — use the sign endpoints there. Refused (400, "anonymous
//	@Description	voting is temporarily unavailable") while the service has anonymous voting off.
//	@Description	The machine-readable cause is the reason (data.reason, data.ballots[].reason); the error message is for humans.
//	@Description	data (handlers.SignRefusalData) is present only when ballots are refused (401, data.ballots lists
//	@Description	every refused one), the voter is (401/404 not_in_census, 401 zero_weight) or the switch is off
//	@Description	(400 unavailable), as data.reason.
//	@Tags			processes
//	@Accept			json
//	@Produce		json
//	@Param			processId	path		string						true	"Process ID"
//	@Param			request		body		handlers.BlindSignRequest	true	"Auth token and one blinded ballot per question"
//	@Success		200			{object}	handlers.BlindSignResponse
//	@Failure		400			{object}	errors.Error{data=handlers.SignRefusalData}	"Invalid input, not anonymous, or anonymous voting off"
//	@Failure		401			{object}	errors.Error{data=handlers.SignRefusalData}	"Unauthorized, unverified token, or ballot refused"
//	@Failure		404			{object}	errors.Error{data=handlers.SignRefusalData}	"Census or user not found"
//	@Failure		413			{object}	errors.Error								"Request body too large"
//	@Failure		500			{object}	errors.Error								"Internal server error"
//	@Router			/processes/{processId}/blind-sign [post]
func (c *CSPHandlers) ProcessBlindSignHandler(w http.ResponseWriter, r *http.Request) {
	if c.blindCSPRefused(w) {
		return
	}
	oid, _, ok := parseProcessID(w, r)
	if !ok {
		return
	}
	var req BlindSignRequest
	if apiErr := apicommon.DecodeCappedJSON(w, r, &req, maxSignBatchBodyBytes); apiErr != nil {
		apiErr.Write(w)
		return
	}
	if req.AuthToken == nil {
		errors.ErrUnauthorized.Withf("missing auth token").Write(w)
		return
	}
	switch {
	case len(req.Ballots) == 0:
		errors.ErrVoteBatchEmpty.Write(w)
		return
	case len(req.Ballots) > db.MaxBallotsPerBatch:
		errors.ErrVoteBatchTooLarge.Withf("%d ballots, the maximum is %d",
			len(req.Ballots), db.MaxBallotsPerBatch).Write(w)
		return
	}
	sc, ok := c.resolveSignContext(w, oid, req.AuthToken)
	if !ok {
		return
	}
	if !sc.anonymous {
		errors.ErrMalformedBody.Withf("process is not anonymous; use the sign endpoints").Write(w)
		return
	}
	byUpstream, ok := c.questionsByUpstream(w, oid)
	if !ok {
		return
	}
	ids := make([]internal.HexBytes, len(req.Ballots))
	for i, item := range req.Ballots {
		ids[i] = item.UpstreamID
	}
	elections, sErr := ballotPass{
		sc: sc, byUpstream: byUpstream, now: time.Now(),
		repeats: "the ballot at index %d repeats the election of index %d",
		check: func(i int) *errors.Error {
			if len(req.Ballots[i].BlindedMessage) == 0 {
				return errors.Ptr(errors.ErrMalformedBody.With("missing blinded message"))
			}
			return nil
		},
	}.authorize(ids)
	if sErr != nil {
		sErr.Write(w)
		return
	}
	ballots := make([]blindBallotAuth, len(req.Ballots))
	for i, election := range elections {
		ballots[i] = blindBallotAuth{election: election, blindedMessage: req.Ballots[i].BlindedMessage}
	}

	resp := &BlindSignResponse{Signatures: make([]SignBatchResult, len(ballots))}
	for i, b := range ballots {
		res := &resp.Signatures[i]
		res.UpstreamID = b.election.ID
		if required := unsupportedProofType(req.ProofTypes, b.election); required != "" {
			res.Code, res.Error = signCodeProofTypeUnsupported, proofTypeMessage(required)
			continue
		}
		signed, err := c.csp.BlindSignBallot(req.AuthToken, b.election, b.blindedMessage)
		if err != nil {
			res.Code, res.Error = signOutcome(err)
			logSignFailure(oid, sc.memberID, b.election.ID, err)
			if res.Code == signCodeAuthInvalid {
				for j := i + 1; j < len(ballots); j++ {
					resp.Signatures[j].UpstreamID = ballots[j].election.ID
					resp.Signatures[j].Code, resp.Signatures[j].Error = res.Code, res.Error
				}
				break
			}
			continue
		}
		// the weight reported is the one actually signed (the pinned round-1 weight), matching
		// SignBatchResult's contract — not the live sc.weight, which may have drifted since round 1.
		res.setSignature(signed)
	}
	apicommon.HTTPWriteJSON(w, resp)
}

// blindCSPRefused writes the refusal and returns true while anonymous voting is temporarily off.
// It runs first in both blind rounds, so nothing is read, stored or signed for a refused request.
func (c *CSPHandlers) blindCSPRefused(w http.ResponseWriter) bool {
	if !c.csp.BlindCSPDisabled() {
		return false
	}
	errors.ErrInvalidData.With(csp.AnonymousVotingUnavailable).WithData(SignRefusalData{Reason: VoteReasonUnavailable}).Write(w)
	return true
}

// anonymousCensusRefused reports whether a voter of an anonymous census must be refused a challenge
// because anonymous voting is temporarily off.
func (c *CSPHandlers) anonymousCensusRefused(census *db.Census) bool {
	return census.Anonymous && c.csp.BlindCSPDisabled()
}

// setSignature fills the success fields of r from a CSP ballot signature.
func (r *SignBatchResult) setSignature(s *csp.BallotSignature) {
	r.Signature = s.Signature
	r.Weight = s.Weight
	r.ProofType = s.ProofType
	r.WeightKey = s.WeightKey
	r.WeightCertificate = s.WeightCertificate
}

// questionsByUpstream loads a process's questions indexed by their on-chain election id, writing
// the proper error and returning false on failure. Shared by the blind round-1 and round-2 handlers.
func (c *CSPHandlers) questionsByUpstream(
	w http.ResponseWriter, oid bson.ObjectID,
) (map[string]*db.VotingProcessQuestion, bool) {
	questions, err := c.mainDB.QuestionsByProcess(oid)
	if err != nil {
		errors.ErrGenericInternalServerError.WithErr(err).Write(w)
		return nil, false
	}
	byUpstream := make(map[string]*db.VotingProcessQuestion, len(questions))
	for i := range questions {
		byUpstream[string(questions[i].UpstreamID)] = &questions[i]
	}
	return byUpstream, true
}

// Stable, machine-readable outcomes of a failed csp.Sign, as returned by signOutcome.
const (
	// signCodeAlreadyConsumed: the election's signing slot is spent; retrying cannot succeed.
	signCodeAlreadyConsumed = "already_consumed"
	// signCodeAlreadySigning: a concurrent request holds this election's signing lock; retry.
	signCodeAlreadySigning = "already_signing"
	// signCodeAuthInvalid: the auth token is gone or no longer verified; the voter must
	// authenticate again — retrying with the same token cannot succeed, for ANY ballot.
	signCodeAuthInvalid = "auth_invalid"
	// signCodeAddressMismatch: the election was already signed for a different address; the
	// retry that succeeds re-sends with the pinned address, which sign-info reports.
	signCodeAddressMismatch = "address_mismatch"
	// signCodeFailed: an internal signer or storage failure; retrying may succeed.
	signCodeFailed = "sign_failed"
	// signCodeBlindRequestMissing: no round-1 blind point was issued for this election (or it was
	// already consumed); the client must call blind-point again before blind-sign.
	signCodeBlindRequestMissing = "blind_request_missing"
	// signCodeProofTypeUnsupported: the request's proofTypes does not list the proof type of the
	// election's census origin (requiredProofType); nothing was consumed, the client must upgrade.
	signCodeProofTypeUnsupported = "proof_type_unsupported"
	// signCodeInvalidWeight: the voter's weight is zero or wider than 32 bytes, which a
	// per-election signature cannot carry; retrying cannot succeed.
	signCodeInvalidWeight = "invalid_weight"
	// signCodeInvalidBlindedMessage: the blinded message was not a valid blind-signature input
	// (~1/256 leading-zero case). The nonce is NOT consumed, so the client re-blinds against the
	// same R (from blind-point, which is idempotent) and retries.
	signCodeInvalidBlindedMessage = "invalid_blinded_message"
	// signCodeElectionMisconfigured: the election's stored census configuration cannot be signed
	// for; nothing was consumed, but retrying cannot succeed until the server is fixed.
	signCodeElectionMisconfigured = "election_misconfigured"
)

// signOutcome maps a signing error to a stable, machine-readable code and a message safe for
// the public response body. The raw error (which for signer failures is errors.Join(ErrSign,
// <internal detail>)) is kept out of the response and logged instead.
func signOutcome(err error) (code, message string) {
	switch {
	case errors.Is(err, csp.ErrProcessAlreadyConsumed):
		return signCodeAlreadyConsumed, "this election's signing slot is already consumed"
	case errors.Is(err, csp.ErrUserAlreadySigning):
		return signCodeAlreadySigning, "a concurrent request is signing this election"
	case errors.Is(err, csp.ErrInvalidAuthToken), errors.Is(err, csp.ErrAuthTokenNotVerified):
		return signCodeAuthInvalid, "the auth token is no longer valid; authenticate again"
	case errors.Is(err, csp.ErrAddressMismatch):
		return signCodeAddressMismatch,
			"this election was already signed for a different address; re-send using the address reported by sign-info"
	case errors.Is(err, csp.ErrBlindRequestNotFound):
		return signCodeBlindRequestMissing, "no blind point issued for this election; request one via blind-point first"
	case errors.Is(err, csp.ErrInvalidWeight):
		return signCodeInvalidWeight, "the voter's weight cannot be signed for this election"
	case errors.Is(err, csp.ErrElectionMisconfigured):
		return signCodeElectionMisconfigured, "this election cannot be signed; do not retry, contact the organizer"
	case errors.Is(err, csp.ErrInvalidBlindedMessage):
		return signCodeInvalidBlindedMessage, "the blinded message is invalid; re-blind against the same blind point and retry"
	default:
		return signCodeFailed, "could not sign the ballot"
	}
}

// logSignFailure records why one ballot of a batch could not be signed. A spent signing slot and
// a concurrent request for the same election are the normal outcomes of a voter retrying or of
// two tabs racing, and the caller is told about them in the response anyway, so they are debug —
// a warn per occurrence would bury the storage and signer failures that do need attention. The
// member and process ids make a warn attributable during an incident.
func logSignFailure(oid bson.ObjectID, memberID string, upstreamID internal.HexBytes, err error) {
	if errors.Is(err, csp.ErrProcessAlreadyConsumed) || errors.Is(err, csp.ErrUserAlreadySigning) ||
		errors.Is(err, csp.ErrAddressMismatch) || errors.Is(err, csp.ErrInvalidWeight) {
		log.Debugw("skipped a batch ballot", "procId", oid.Hex(), "member", memberID,
			"electionId", upstreamID, "reason", err)
		return
	}
	log.Warnw("could not sign a batch ballot", "procId", oid.Hex(), "member", memberID,
		"electionId", upstreamID, "error", err)
}

// parseSignBatchRequest decodes a capped sign-batch body and checks it carries an auth token,
// writing the proper error and returning false on failure.
func parseSignBatchRequest(w http.ResponseWriter, r *http.Request) (*SignBatchRequest, bool) {
	var req SignBatchRequest
	if apiErr := apicommon.DecodeCappedJSON(w, r, &req, maxSignBatchBodyBytes); apiErr != nil {
		apiErr.Write(w)
		return nil, false
	}
	if req.AuthToken == nil {
		errors.ErrUnauthorized.Withf("missing auth token").Write(w)
		return nil, false
	}
	return &req, true
}

// ProcessWeightHandler godoc
//
//	@Summary		Get a voter's weight for a voting process
//	@Description	Return the voter's weight for a voting process. Requires a verified token bound to the
//	@Description	process.
//	@Tags			processes
//	@Accept			json
//	@Produce		json
//	@Param			processId	path		string						true	"Process ID"
//	@Param			request		body		handlers.UserWeightRequest	true	"Request with auth token"
//	@Success		200			{object}	handlers.UserWeightResponse
//	@Failure		400			{object}	errors.Error	"Invalid input data"
//	@Failure		401			{object}	errors.Error	"Invalid token, token not verified, or token not belonging to the process"
//	@Failure		404			{object}	errors.Error	"Process, user, or census not found"
//	@Failure		500			{object}	errors.Error	"Internal server error"
//	@Router			/processes/{processId}/weight [post]
func (c *CSPHandlers) ProcessWeightHandler(w http.ResponseWriter, r *http.Request) {
	oid, anchor, ok := parseProcessID(w, r)
	if !ok {
		return
	}
	vp, ok := c.getVotingProcess(w, oid)
	if !ok {
		return
	}
	var req UserWeightRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		errors.ErrMalformedBody.Write(w)
		return
	}
	auth, ok := c.getAuthInfo(w, req.AuthToken)
	if !ok {
		return
	}
	if !bytes.Equal(anchor, auth.AnchorID) {
		errors.ErrUnauthorized.Withf("token does not belong to the process").Write(w)
		return
	}
	if !auth.Verified {
		errors.ErrUnauthorized.WithErr(csp.ErrAuthTokenNotVerified).Write(w)
		return
	}
	member, ok := c.orgMemberFromAuth(w, vp.OrgAddress, auth)
	if !ok {
		return
	}
	census, err := c.mainDB.Census(vp.CensusID.Hex())
	if err != nil {
		errors.ErrCensusNotFound.WithErr(err).Write(w)
		return
	}
	weight := uint64(1)
	if census.Weighted {
		weight = member.Weight
	}
	apicommon.HTTPWriteJSON(w, &UserWeightResponse{Weight: weightBytes(weight)})
}

// ProcessCheckHandler godoc
//
//	@Summary		Check a voter's status for a voting process
//	@Description	Report the voter's status for a voting process: census membership, weight, and per
//	@Description	question eligibility and vote status. The voter is identified solely by the auth token
//	@Description	(the only voter data the client stores); the token must be verified and issued for this
//	@Description	process. Ineligibility is reported as belongsToProcess=false with HTTP 200, not an error.
//	@Description	Per question, hasSigned reports that the CSP signed the voter's ballot (the vote may not be
//	@Description	on chain), and hasVoted that the vote is on chain. In an anonymous (blind) census hasVoted
//	@Description	is always false, since the CSP never learns the voting address: hasSigned is the only
//	@Description	signal. When the chain cannot be asked about a signed question the call fails with 500
//	@Description	rather than report the vote as missing.
//	@Description	Per question, canVote means eligible: in the census, in the question's eligibility list,
//	@Description	and the process has not ended; it ignores pause, start date, weight and signature budget.
//	@Description	votableNow is true when a sign request made now with this token would pass every
//	@Description	authorization check; otherwise reason says why. Show a generic message for a reason you do
//	@Description	not know, and treat an absent votableNow (older backend) as unknown, not false.
//	@Description	reason is never unknown_election, which only sign refusals report.
//	@Description	Sign through sign-batch, or blind-point for an anonymous census. A sign
//	@Description	attempt can still fail for per-attempt outcomes (already_signing, address_mismatch,
//	@Description	auth_invalid, blind-round errors).
//	@Tags			processes
//	@Accept			json
//	@Produce		json
//	@Param			processId	path		string							true	"Process ID"
//	@Param			request		body		handlers.CheckMembershipRequest	true	"Request with auth token"
//	@Success		200			{object}	handlers.ProcessCheckResponse
//	@Failure		400			{object}	errors.Error	"Malformed body or missing auth token"
//	@Failure		401			{object}	errors.Error	"Auth token not verified or not issued for this process"
//	@Failure		404			{object}	errors.Error	"Process or census not found"
//	@Failure		500			{object}	errors.Error	"Internal server error or blockchain request failed"
//	@Router			/processes/{processId}/check [post]
func (c *CSPHandlers) ProcessCheckHandler(w http.ResponseWriter, r *http.Request) {
	oid, anchor, ok := parseProcessID(w, r)
	if !ok {
		return
	}
	vp, ok := c.getVotingProcess(w, oid)
	if !ok {
		return
	}
	var req CheckMembershipRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		errors.ErrMalformedBody.Write(w)
		return
	}
	auth, ok := c.getAuthInfo(w, req.AuthToken)
	if !ok {
		return
	}
	if !bytes.Equal(anchor, auth.AnchorID) {
		errors.ErrUnauthorized.Withf("token does not belong to the process").Write(w)
		return
	}
	// an unverified token only proves knowledge of the member's census fields, not control of their
	// contact, so it must not reveal their weight or which questions they have voted
	if !auth.Verified {
		errors.ErrUnauthorized.WithErr(csp.ErrAuthTokenNotVerified).Write(w)
		return
	}
	now := time.Now()
	memberID := auth.UserID.String()
	resp := &ProcessCheckResponse{}
	if _, err := c.mainDB.CensusParticipant(vp.CensusID.Hex(), memberID); err == nil {
		resp.BelongsToProcess = true
	} else if err != db.ErrNotFound {
		errors.ErrGenericInternalServerError.WithErr(err).Write(w)
		return
	}
	member, mErr := c.orgMember(vp.OrgAddress, auth)
	memberFound := mErr == nil
	if mErr != nil && !errors.Is(mErr, db.ErrNotFound) && !errors.Is(mErr, db.ErrInvalidData) {
		errors.ErrGenericInternalServerError.WithErr(mErr).Write(w)
		return
	}
	var zeroWeight, anonymous, unavailable bool
	if memberFound {
		census, cErr := c.mainDB.Census(vp.CensusID.Hex())
		switch {
		case errors.Is(cErr, db.ErrNotFound), errors.Is(cErr, db.ErrInvalidData):
			errors.ErrCensusNotFound.WithErr(cErr).Write(w)
			return
		case cErr != nil:
			// a DB hiccup is not "no census": clients must retry, not give up
			errors.ErrGenericInternalServerError.WithErr(cErr).Write(w)
			return
		}
		weight := uint64(1)
		if census.Weighted {
			weight = member.Weight
		}
		resp.Weight = weightBytes(weight)
		zeroWeight = census.Weighted && member.Weight == 0
		anonymous = census.Anonymous
		unavailable = c.anonymousCensusRefused(census)
	}
	questions, err := c.mainDB.QuestionsByProcess(oid)
	if err != nil {
		errors.ErrGenericInternalServerError.WithErr(err).Write(w)
		return
	}
	resp.Questions = make([]ProcessQuestionStatus, len(questions))
	rows := make([]*db.CSPProcess, len(questions))
	for i := range questions {
		q := &questions[i]
		resp.Questions[i] = ProcessQuestionStatus{QuestionID: q.ID.Hex(), UpstreamID: q.UpstreamID}
		if len(q.UpstreamID) == 0 {
			continue // question not yet on chain
		}
		row, err := c.mainDB.CSPProcessByUserAndProcess(auth.UserID, q.UpstreamID)
		switch {
		case err == nil:
			rows[i] = row
		case errors.Is(err, db.ErrTokenNotFound):
			// the CSP never signed this question for the voter
		default:
			errors.ErrGenericInternalServerError.WithErr(err).Write(w)
			return
		}
	}
	// an unknown status reads as paused below; warn once per call so it gets noticed
	if i := slices.IndexFunc(questions, func(q db.VotingProcessQuestion) bool {
		return len(q.UpstreamID) > 0 && !knownQuestionStatus(q.Status)
	}); i >= 0 {
		log.Warnw("unexpected question status", "processId", oid.Hex(),
			"questionId", questions[i].ID.Hex(), "status", questions[i].Status)
	}
	for i := range questions {
		q := &questions[i]
		in := voteReasonInput{
			inCensus:     resp.BelongsToProcess && memberFound,
			eligible:     memberEligibleForQuestion(q, memberID),
			processEnded: processEnded(vp, now),
			zeroWeight:   zeroWeight,
			published:    len(q.UpstreamID) > 0,
			state:        electionStateReason(vp, q, now),
			budgetSpent:  signatureBudgetSpent(rows[i], anonymous),
			unavailable:  unavailable,
		}
		resp.Questions[i].CanVote = canVote(in)
		resp.Questions[i].Reason = voteReason(in)
		resp.Questions[i].VotableNow = resp.Questions[i].Reason == ""
	}
	// one goroutine per signed question (at most db.MaxBallotsPerBatch); only uncached,
	// non-blind rows reach the chain, and the lookup bounds node reads across requests. Each
	// goroutine writes only its own index.
	resolver := VoteStatusResolver{Store: c.mainDB, Lookup: c.voteOnChain}
	errs := make([]error, len(rows))
	var wg sync.WaitGroup
	for i, row := range rows {
		if row == nil {
			continue
		}
		wg.Go(func() {
			var st VoteStatus
			st, errs[i] = resolver.Resolve(r.Context(), row)
			resp.Questions[i].HasSigned, resp.Questions[i].HasVoted = st.Signed, st.Voted
		})
	}
	wg.Wait()
	// a vote the chain could not be asked about is not a hasVoted=false (same policy as
	// POST /votes/verify): a voter told "not voted" by mistake would vote again. The raw node
	// error goes to the log, not to the voter.
	if err := stderrors.Join(errs...); err != nil {
		// the voter gave up waiting: nobody is left to read an answer, and it is no node failure
		if r.Context().Err() != nil {
			return
		}
		log.Warnw("vote status lookup failed", "processId", oid.Hex(), "error", err)
		errors.ErrVochainRequestFailed.Write(w)
		return
	}
	apicommon.HTTPWriteJSON(w, resp)
}

// orgMemberFromAuth resolves the org member referenced by an auth token, writing the
// proper error on failure.
func (c *CSPHandlers) orgMemberFromAuth(
	w http.ResponseWriter, orgAddress common.Address, auth *db.CSPAuth,
) (*db.OrgMember, bool) {
	member, err := c.orgMember(orgAddress, auth)
	if err != nil {
		errors.ErrUserNotFound.WithErr(err).Write(w)
		return nil, false
	}
	return member, true
}

// orgMember resolves the org member referenced by an auth token (member ObjectID hex).
func (c *CSPHandlers) orgMember(orgAddress common.Address, auth *db.CSPAuth) (*db.OrgMember, error) {
	return c.mainDB.OrgMember(orgAddress, auth.UserID.String())
}

// orgNameAndLogo returns the organization display name and logo, falling back to defaults.
func orgNameAndLogo(org *db.Organization) (name, logo string) {
	name, logo = DefaultOrgName, DefaultOrgLogo
	if n := org.DisplayName(); n != "" {
		name = n
		if l := org.LogoURL(); l != "" {
			logo = l
		}
	}
	return name, logo
}

// writeResendError maps a ResendChallenge error to the proper HTTP error.
func writeResendError(w http.ResponseWriter, err error) {
	var apiErr errors.Error
	if errors.As(err, &apiErr) {
		apiErr.Write(w)
		return
	}
	switch err {
	case csp.ErrInvalidAuthToken, csp.ErrTokenExpired:
		errors.ErrUnauthorized.WithErr(err).Write(w)
	case csp.ErrStorageFailure:
		errors.ErrInternalStorageError.WithErr(err).Write(w)
	default:
		errors.ErrGenericInternalServerError.WithErr(err).Write(w)
	}
}

// ProcessSignInfoHandler godoc
//
//	@Summary		Get a voter's consumed sign info for a voting process
//	@Description	Per-question consumed address, nullifier and timestamp for the voter identified
//	@Description	by a verified CSP auth token. Only questions the voter has already voted are
//	@Description	returned. This is the /processes replacement of the single-election sign-info.
//	@Description	Public endpoint (the token authenticates the voter).
//	@Tags			processes
//	@Accept			json
//	@Produce		json
//	@Param			processId	path		string							true	"Process ID"
//	@Param			request		body		handlers.ConsumedAddressRequest	true	"Auth token"
//	@Success		200			{object}	handlers.ProcessSignInfoResponse
//	@Failure		400			{object}	errors.Error	"Invalid input data"
//	@Failure		401			{object}	errors.Error	"Unauthorized"
//	@Failure		404			{object}	errors.Error	"Process not found"
//	@Failure		500			{object}	errors.Error	"Internal server error"
//	@Router			/processes/{processId}/sign-info [post]
func (c *CSPHandlers) ProcessSignInfoHandler(w http.ResponseWriter, r *http.Request) {
	oid, anchor, ok := parseProcessID(w, r)
	if !ok {
		return
	}
	if _, ok := c.getVotingProcess(w, oid); !ok {
		return
	}
	var req ConsumedAddressRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		errors.ErrMalformedBody.Write(w)
		return
	}
	auth, ok := c.getAuthInfo(w, req.AuthToken)
	if !ok {
		return
	}
	if !bytes.Equal(anchor, auth.AnchorID) {
		errors.ErrUnauthorized.Withf("token does not belong to the process").Write(w)
		return
	}
	if !auth.Verified {
		errors.ErrUnauthorized.WithErr(csp.ErrAuthTokenNotVerified).Write(w)
		return
	}
	questions, err := c.mainDB.QuestionsByProcess(oid)
	if err != nil {
		errors.ErrGenericInternalServerError.WithErr(err).Write(w)
		return
	}
	resp := &ProcessSignInfoResponse{Consumed: []QuestionConsumedAddress{}}
	for i := range questions {
		q := &questions[i]
		if len(q.UpstreamID) == 0 {
			continue // question not yet on chain
		}
		cspProc, err := c.mainDB.CSPProcessByUserAndProcess(auth.UserID, q.UpstreamID)
		if err != nil {
			if errors.Is(err, db.ErrTokenNotFound) {
				continue // this voter has not consumed this question
			}
			errors.ErrGenericInternalServerError.WithErr(err).Write(w)
			return
		}
		if !cspProc.Used {
			continue // authenticated for this question but not consumed
		}
		entry := QuestionConsumedAddress{
			QuestionID: q.ID.Hex(),
			UpstreamID: q.UpstreamID,
			At:         cspProc.UsedAt,
		}
		// a blind (anonymous) consumption pins no address — the CSP never learned it — so there is
		// no server-side nullifier to report either; the voter derives its own from its address.
		if cspProc.UsedAddress != nil {
			entry.Address = cspProc.UsedAddress
			entry.Nullifier = state.GenerateNullifier(common.BytesToAddress(cspProc.UsedAddress), q.UpstreamID)
		}
		resp.Consumed = append(resp.Consumed, entry)
	}
	apicommon.HTTPWriteJSON(w, resp)
}
