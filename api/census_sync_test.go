package api

import (
	"context"
	"encoding/hex"
	"net/http"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"

	qt "github.com/frankban/quicktest"
	"github.com/vocdoni/saas-backend/account"
	"github.com/vocdoni/saas-backend/api/apicommon"
	"github.com/vocdoni/saas-backend/csp/handlers"
	"github.com/vocdoni/saas-backend/db"
	"github.com/vocdoni/saas-backend/errors"
	"github.com/vocdoni/saas-backend/internal"
	"github.com/vocdoni/saas-backend/orgtx"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.vocdoni.io/dvote/crypto/ethereum"
	"go.vocdoni.io/proto/build/go/models"
)

// publishedProcess creates and publishes a process over the given member ids and returns its id
// together with its hydrated read response. Question 1 is whole-census, question 2 is restricted to
// the first member (see newVotingProcessRequest).
func publishedProcess(
	t *testing.T, token string, orgAddress common.Address, ids []string,
) (string, apicommon.VotingProcessResponse) {
	t.Helper()
	c := qt.New(t)
	req := newVotingProcessRequest(orgAddress, ids)
	req.StartDate = "" // start immediately, so the CSP will sign
	req.Census.AuthFields = db.OrgMemberAuthFields{db.OrgMemberAuthFieldsName, db.OrgMemberAuthFieldsSurname}
	created := requestAndParse[apicommon.CreateVotingProcessResponse](
		t, http.MethodPost, token, req, processesCreateEndpoint,
	)
	job := enqueueAndPollJob(t, http.MethodPost, token, nil, "processes", created.ProcessID, "publish")
	c.Assert(job.Status, qt.Equals, db.JobStatusCompleted, qt.Commentf("publish job error: %s", job.Errors))

	got := requestAndParse[apicommon.VotingProcessResponse](
		t, http.MethodGet, token, nil, "processes", created.ProcessID,
	)
	return created.ProcessID, got
}

// signAs drives a member through CSP auth and sign for one election, returning the HTTP status.
func signAs(t *testing.T, pid string, member apicommon.OrgMember, election internal.HexBytes) int {
	t.Helper()
	voter := ethereum.SignKeys{}
	qt.Assert(t, voter.Generate(), qt.IsNil)
	tok := authProcessCSP(t, pid, &handlers.AuthRequest{
		Name: member.Name, Surname: member.Surname, Email: member.Email,
	})
	_, code := testRequest(t, http.MethodPost, "", &handlers.SignRequest{
		ProofTypes: testProofTypes, AuthToken: tok, ProcessID: election, Payload: hex.EncodeToString(voter.Address().Bytes()),
	}, "processes", pid, "sign")
	return code
}

// TestProcessCSPElectionStateGates pins the three refusals that decide whether a voter can obtain a
// signature at all. The CSP is the only place that can enforce them: the signature it issues carries
// no expiry, so a voter could otherwise bank one against a closed election and spend it when the
// chain opens. They are also the refusals most likely to turn away a legitimate voter, which is why
// each is asserted rather than left to the happy path.
//
// The gates read the stored question status and start date, so the status is set directly here — a
// status change driven through the API would be testing the status endpoint instead.
func TestProcessCSPElectionStateGates(t *testing.T) {
	c := qt.New(t)
	token := testCreateUser(t, "adminpassword123")
	orgAddress := testCreateProvisionedOrganization(t, token)
	members := postOrgMembers(t, token, orgAddress, newOrgMembers(2)...)
	ids := memberIDs(members)
	authFields := db.OrgMemberAuthFields{db.OrgMemberAuthFieldsName, db.OrgMemberAuthFieldsSurname}

	// a draft mints no token: it would outlive the draft and be spendable the moment it publishes,
	// and issuing it would burn the voter's email allowance for nothing
	draftReq := newVotingProcessRequest(orgAddress, ids)
	draftReq.Census.AuthFields = authFields
	draft := requestAndParse[apicommon.CreateVotingProcessResponse](
		t, http.MethodPost, token, draftReq, processesCreateEndpoint,
	)
	_, code := testRequest(t, http.MethodPost, "", &handlers.AuthRequest{
		Name: members[0].Name, Surname: members[0].Surname, Email: members[0].Email,
	}, "processes", draft.ProcessID, "auth", "0")
	c.Assert(code, qt.Equals, http.StatusUnauthorized,
		qt.Commentf("an unpublished process must not authenticate a voter"))

	// a published process that has not opened yet authenticates but does not sign
	futureReq := newVotingProcessRequest(orgAddress, ids) // its StartDate defaults to an hour out
	futureReq.Census.AuthFields = authFields
	future := requestAndParse[apicommon.CreateVotingProcessResponse](
		t, http.MethodPost, token, futureReq, processesCreateEndpoint,
	)
	job := enqueueAndPollJob(t, http.MethodPost, token, nil, "processes", future.ProcessID, "publish")
	c.Assert(job.Status, qt.Equals, db.JobStatusCompleted, qt.Commentf("publish job error: %s", job.Errors))
	futureGot := requestAndParse[apicommon.VotingProcessResponse](
		t, http.MethodGet, token, nil, "processes", future.ProcessID)
	c.Assert(signAs(t, future.ProcessID, members[0], futureGot.Questions[0].UpstreamID),
		qt.Equals, http.StatusUnauthorized,
		qt.Commentf("no signature may be obtainable before the process opens"))

	// a question that is not READY does not sign either
	pid, got := publishedProcess(t, token, orgAddress, ids)
	open := got.Questions[0]
	c.Assert(signAs(t, pid, members[0], open.UpstreamID), qt.Equals, http.StatusOK,
		qt.Commentf("the same request must work while the question is READY"))

	c.Assert(testDB.SetQuestionStatus(open.ID, db.QuestionStatusPaused), qt.IsNil)
	// a second member, so the refusal is the pause and not the one-address-per-member rule
	c.Assert(signAs(t, pid, members[1], open.UpstreamID), qt.Equals, http.StatusUnauthorized,
		qt.Commentf("a paused question must not be signed for"))
}

// TestUpdateQuestionCensusReopen is the sharpest case of the #611 endpoint: reopening a restricted
// question adds nobody by name yet multiplies its electorate, while ComputeMaxCensusSize stamped its
// election at exactly the old subset size. Without the resize the CSP signs and the chain rejects.
func TestUpdateQuestionCensusReopen(t *testing.T) {
	c := qt.New(t)
	token := testCreateUser(t, "adminpassword123")
	orgAddress := testCreateProvisionedOrganization(t, token)
	members := postOrgMembers(t, token, orgAddress, newOrgMembers(3)...)
	ids := memberIDs(members)

	pid, got := publishedProcess(t, token, orgAddress, ids)
	c.Assert(got.Census.Size, qt.Equals, int64(3))

	// question 2 is restricted to the first member, so its election was sized for exactly one voter
	restricted := got.Questions[1]
	c.Assert(restricted.EligibleMemberIDs, qt.DeepEquals, []string{ids[0]})
	elec, err := testAPI.account.Election(restricted.UpstreamID)
	c.Assert(err, qt.IsNil)
	c.Assert(elec.Census.MaxCensusSize, qt.Equals, uint64(1))

	// a member outside the subset cannot be signed for it
	c.Assert(signAs(t, pid, members[1], restricted.UpstreamID), qt.Equals, http.StatusUnauthorized)

	// reopen it to the whole census: an empty list is "no restriction", not "nobody"
	upd := requestAndParseWithAssertCode[apicommon.UpdateQuestionCensusResponse](
		http.StatusAccepted, t, http.MethodPut, token,
		&apicommon.UpdateQuestionCensusRequest{MemberIDs: []string{}},
		"processes", pid, "questions", restricted.ID.Hex(), "census",
	)
	c.Assert(upd.Eligible, qt.Equals, uint32(0))
	c.Assert(upd.Added, qt.Equals, uint32(0))
	c.Assert(upd.Removed, qt.Equals, uint32(1))
	c.Assert(upd.JobID, qt.Not(qt.Equals), "")

	job := pollJob(t, upd.JobID)
	c.Assert(job.Status, qt.Equals, db.JobStatusCompleted, qt.Commentf("resize job error: %s", job.Errors))
	c.Assert(job.Result, qt.Not(qt.IsNil))
	c.Assert(job.Result.Status, qt.Equals, string(db.JobStatusCompleted))

	// the election now holds the whole census...
	elec, err = testAPI.account.Election(restricted.UpstreamID)
	c.Assert(err, qt.IsNil)
	c.Assert(elec.Census.MaxCensusSize, qt.Equals, uint64(3),
		qt.Commentf("reopening must resize the election, not just the stored list"))

	// ...and the previously excluded member is really signed for it
	c.Assert(signAs(t, pid, members[1], restricted.UpstreamID), qt.Equals, http.StatusOK)
}

// TestUpdateQuestionCensusRetriesAnUnenqueuedResize pins that the endpoint is idempotent on what is
// left to do, not on the diff against the stored list.
//
// The list is committed before the resize is enqueued, so an enqueue that fails — a full tx queue
// answers 503 — leaves them disagreeing. Nothing sweeps failed SetProcessCensus jobs, so the retry
// is the whole recovery; a replay that short-circuits on the empty diff makes the state permanent,
// with the CSP signing for voters the election has no room for.
//
// The interrupted request is reproduced by writing the list exactly as the handler does and never
// enqueueing, which is the state it leaves behind.
func TestUpdateQuestionCensusRetriesAnUnenqueuedResize(t *testing.T) {
	c := qt.New(t)
	token := testCreateUser(t, "adminpassword123")
	orgAddress := testCreateProvisionedOrganization(t, token)
	members := postOrgMembers(t, token, orgAddress, newOrgMembers(3)...)
	ids := memberIDs(members)

	pid, got := publishedProcess(t, token, orgAddress, ids)
	restricted := got.Questions[1]
	c.Assert(restricted.EligibleMemberIDs, qt.DeepEquals, []string{ids[0]})

	elec, err := testAPI.account.Election(restricted.UpstreamID)
	c.Assert(err, qt.IsNil)
	c.Assert(elec.Census.MaxCensusSize, qt.Equals, uint64(1))

	// the write half of a request whose enqueue then failed
	widened := []string{ids[0], ids[1]}
	won, err := testDB.SetQuestionEligibleMemberIDs(restricted.ID, []string{ids[0]}, widened)
	c.Assert(err, qt.IsNil)
	c.Assert(won, qt.IsTrue)

	// replaying it diffs to nothing, and must still enqueue the resize
	upd := requestAndParseWithAssertCode[apicommon.UpdateQuestionCensusResponse](
		http.StatusAccepted, t, http.MethodPut, token,
		&apicommon.UpdateQuestionCensusRequest{MemberIDs: widened},
		"processes", pid, "questions", restricted.ID.Hex(), "census",
	)
	c.Assert(upd.Eligible, qt.Equals, uint32(2))
	c.Assert(upd.Added, qt.Equals, uint32(0), qt.Commentf("the replay adds nobody by name"))
	c.Assert(upd.Removed, qt.Equals, uint32(0))
	c.Assert(upd.JobID, qt.Not(qt.Equals), "")

	job := pollJob(t, upd.JobID)
	c.Assert(job.Status, qt.Equals, db.JobStatusCompleted, qt.Commentf("resize job error: %s", job.Errors))

	elec, err = testAPI.account.Election(restricted.UpstreamID)
	c.Assert(err, qt.IsNil)
	c.Assert(elec.Census.MaxCensusSize, qt.Equals, uint64(2),
		qt.Commentf("the retry must resize the election the first attempt never did"))

	// and once there is genuinely nothing left, the replay is a plain 200
	same := requestAndParse[apicommon.UpdateQuestionCensusResponse](t, http.MethodPut, token,
		&apicommon.UpdateQuestionCensusRequest{MemberIDs: widened},
		"processes", pid, "questions", restricted.ID.Hex(), "census")
	c.Assert(same.Eligible, qt.Equals, uint32(2))
	c.Assert(same.JobID, qt.Equals, "")
}

// TestUpdateQuestionCensusRefusesStrippingASignedVoter is the case a diff against the stored list
// cannot see. A question open to the whole census names nobody, so restricting it reports nobody as
// removed — yet every member left out loses the vote, including one already holding a signature the
// chain will accept. The guard therefore asks who has been signed for, not who was named before.
func TestUpdateQuestionCensusRefusesStrippingASignedVoter(t *testing.T) {
	c := qt.New(t)
	token := testCreateUser(t, "adminpassword123")
	orgAddress := testCreateProvisionedOrganization(t, token)
	members := postOrgMembers(t, token, orgAddress, newOrgMembers(3)...)
	ids := memberIDs(members)

	pid, got := publishedProcess(t, token, orgAddress, ids)
	open := got.Questions[0] // whole census: EligibleMemberIDs is empty
	c.Assert(open.EligibleMemberIDs, qt.HasLen, 0)

	// members[2] is signed for while the question is open to everyone
	c.Assert(signAs(t, pid, members[2], open.UpstreamID), qt.Equals, http.StatusOK)

	// restricting the question to the other two takes the vote from them
	errResp := requestAndExpectError(t, http.MethodPut, token,
		&apicommon.UpdateQuestionCensusRequest{MemberIDs: []string{ids[0], ids[1]}},
		"processes", pid, "questions", open.ID.Hex(), "census")
	c.Assert(errResp.Code, qt.Equals, errors.ErrCensusMemberAlreadySignedFor.Code)
	data, ok := errResp.Data.(map[string]any)
	c.Assert(ok, qt.IsTrue, qt.Commentf("data: %#v", errResp.Data))
	c.Assert(data["signedMemberIds"], qt.DeepEquals, []any{ids[2]})

	// and the question is still open to the whole census: the refusal happened before the write
	readBack := requestAndParse[apicommon.VotingProcessResponse](t, http.MethodGet, token, nil, "processes", pid)
	c.Assert(readBack.Questions[0].EligibleMemberIDs, qt.HasLen, 0)

	// a restriction that keeps the signed member is fine
	upd := requestAndParseWithAssertCode[apicommon.UpdateQuestionCensusResponse](
		http.StatusOK, t, http.MethodPut, token,
		&apicommon.UpdateQuestionCensusRequest{MemberIDs: []string{ids[0], ids[2]}},
		"processes", pid, "questions", open.ID.Hex(), "census",
	)
	c.Assert(upd.Eligible, qt.Equals, uint32(2))

	// once the question is terminal it holds nobody, so the same strip goes through
	c.Assert(testDB.SetQuestionStatus(open.ID, db.QuestionStatusEnded), qt.IsNil)
	upd = requestAndParseWithAssertCode[apicommon.UpdateQuestionCensusResponse](
		http.StatusOK, t, http.MethodPut, token,
		&apicommon.UpdateQuestionCensusRequest{MemberIDs: []string{ids[0], ids[1]}},
		"processes", pid, "questions", open.ID.Hex(), "census",
	)
	c.Assert(upd.Removed, qt.Equals, uint32(1))
}

// TestUpdateQuestionCensusNarrowAndValidate covers the rest of the endpoint's contract: the list is
// the complete desired set, ids must already be census participants, and the write is idempotent.
func TestUpdateQuestionCensusNarrowAndValidate(t *testing.T) {
	c := qt.New(t)
	token := testCreateUser(t, "adminpassword123")
	orgAddress := testCreateProvisionedOrganization(t, token)
	members := postOrgMembers(t, token, orgAddress, newOrgMembers(3)...)
	ids := memberIDs(members)

	pid, got := publishedProcess(t, token, orgAddress, ids)
	open := got.Questions[0] // whole census

	// narrowing a whole-census question needs no resize: the election already holds everyone
	upd := requestAndParseWithAssertCode[apicommon.UpdateQuestionCensusResponse](
		http.StatusOK, t, http.MethodPut, token,
		&apicommon.UpdateQuestionCensusRequest{MemberIDs: []string{ids[1], ids[0]}},
		"processes", pid, "questions", open.ID.Hex(), "census",
	)
	c.Assert(upd.Eligible, qt.Equals, uint32(2))
	c.Assert(upd.JobID, qt.Equals, "")

	// input order is preserved, so a client can diff what it read against its next request
	readBack := requestAndParse[apicommon.VotingProcessResponse](t, http.MethodGet, token, nil, "processes", pid)
	c.Assert(readBack.Questions[0].EligibleMemberIDs, qt.DeepEquals, []string{ids[1], ids[0]})

	// resending the same list is a no-op, not an error
	upd = requestAndParseWithAssertCode[apicommon.UpdateQuestionCensusResponse](
		http.StatusOK, t, http.MethodPut, token,
		&apicommon.UpdateQuestionCensusRequest{MemberIDs: []string{ids[1], ids[0]}},
		"processes", pid, "questions", open.ID.Hex(), "census",
	)
	c.Assert(upd.Added, qt.Equals, uint32(0))
	c.Assert(upd.Removed, qt.Equals, uint32(0))

	// duplicates collapse
	upd = requestAndParseWithAssertCode[apicommon.UpdateQuestionCensusResponse](
		http.StatusOK, t, http.MethodPut, token,
		&apicommon.UpdateQuestionCensusRequest{MemberIDs: []string{ids[1], ids[1], ids[0]}},
		"processes", pid, "questions", open.ID.Hex(), "census",
	)
	c.Assert(upd.Eligible, qt.Equals, uint32(2))

	// an id that is not a census participant is a 400, not a silent drop
	outsider := postOrgMembers(t, token, orgAddress, apicommon.OrgMember{
		MemberNumber: "outsider", Name: "Out", Surname: "Sider", Email: "outsider@example.com",
	})
	var outsiderID string
	for _, m := range outsider {
		if m.Email == "outsider@example.com" {
			outsiderID = m.ID
		}
	}
	c.Assert(outsiderID, qt.Not(qt.Equals), "")
	_, code := testRequest(t, http.MethodPut, token,
		&apicommon.UpdateQuestionCensusRequest{MemberIDs: []string{ids[0], outsiderID}},
		"processes", pid, "questions", open.ID.Hex(), "census")
	c.Assert(code, qt.Equals, http.StatusBadRequest)
}

// TestRemoveProcessCensusContract covers DELETE /processes/{processId}/census beyond the happy path
// the revocation tests already drive: what it refuses, what it reports, and the one thing it must
// never do on chain.
func TestRemoveProcessCensusContract(t *testing.T) {
	c := qt.New(t)
	token := testCreateUser(t, "adminpassword123")
	orgAddress := testCreateProvisionedOrganization(t, token)
	members := postOrgMembers(t, token, orgAddress, newOrgMembers(2)...)
	ids := memberIDs(members)

	// a draft is rebuilt wholesale by PUT /processes, so this endpoint refuses it
	draftReq := newVotingProcessRequest(orgAddress, ids)
	draft := requestAndParse[apicommon.CreateVotingProcessResponse](
		t, http.MethodPost, token, draftReq, processesCreateEndpoint,
	)
	requestAndAssertError(errors.ErrDuplicateConflict, t, http.MethodDelete, token,
		&apicommon.AddCensusParticipantsRequest{MemberIDs: ids[:1]}, "processes", draft.ProcessID, "census")

	pid, got := publishedProcess(t, token, orgAddress, ids)
	election := got.Questions[0].UpstreamID
	c.Assert(got.Census.Size, qt.Equals, int64(2))
	before, err := testAPI.account.Election(election)
	c.Assert(err, qt.IsNil)
	c.Assert(before.Census.MaxCensusSize, qt.Equals, uint64(2))

	// an empty list is a no-op, and says so rather than omitting the field
	noop := requestAndParse[apicommon.RemoveProcessCensusResponse](t, http.MethodDelete, token,
		&apicommon.AddCensusParticipantsRequest{MemberIDs: nil}, "processes", pid, "census")
	c.Assert(noop.Removed, qt.Equals, uint32(0))

	// an id that names no participant is reported as what it is: nothing removed
	unknown := requestAndParse[apicommon.RemoveProcessCensusResponse](t, http.MethodDelete, token,
		&apicommon.AddCensusParticipantsRequest{MemberIDs: []string{bson.NewObjectID().Hex()}},
		"processes", pid, "census")
	c.Assert(unknown.Removed, qt.Equals, uint32(0),
		qt.Commentf("the count must be the rows deleted, not the ids submitted"))

	// removing a real participant shrinks the stored census...
	removed := requestAndParse[apicommon.RemoveProcessCensusResponse](t, http.MethodDelete, token,
		&apicommon.AddCensusParticipantsRequest{MemberIDs: []string{ids[1], ids[1]}},
		"processes", pid, "census")
	c.Assert(removed.Removed, qt.Equals, uint32(1), qt.Commentf("the same id twice is one removal"))
	readBack := requestAndParse[apicommon.VotingProcessResponse](t, http.MethodGet, token, nil, "processes", pid)
	c.Assert(readBack.Census.Size, qt.Equals, int64(1))

	// ...and leaves the election alone: the chain only accepts growth, so a removal never resizes
	after, err := testAPI.account.Election(election)
	c.Assert(err, qt.IsNil)
	c.Assert(after.Census.MaxCensusSize, qt.Equals, uint64(2),
		qt.Commentf("a removal must never resize the election"))

	// the body is bounded
	tooMany := make([]string, maxCensusRemoval+1)
	for i := range tooMany {
		tooMany[i] = bson.NewObjectID().Hex()
	}
	requestAndAssertError(errors.ErrInvalidData, t, http.MethodDelete, token,
		&apicommon.AddCensusParticipantsRequest{MemberIDs: tooMany}, "processes", pid, "census")

	// and the caller must manage the organization
	requestAndAssertError(errors.ErrUnauthorized, t, http.MethodDelete, testCreateUser(t, "otherpassword123"),
		&apicommon.AddCensusParticipantsRequest{MemberIDs: ids[:1]}, "processes", pid, "census")
}

// TestResizeEmptiedQuestionsReportsFailures pins that a resize that could not even be planned comes
// back as an error, not as an empty job id. The revocation the resize follows has already
// committed and nothing sweeps a resize that was never enqueued, so an empty id alone would make a
// lost resize read exactly like "no resize was needed" — the handlers put these errors in the
// response body.
func TestResizeEmptiedQuestionsReportsFailures(t *testing.T) {
	c := qt.New(t)
	emptied := []db.VotingProcessQuestion{{
		ID:         bson.NewObjectID(),
		ProcessID:  bson.NewObjectID(), // names no process, as after a failed load mid-cascade
		UpstreamID: internal.HexBytes{0xde, 0xad},
	}}
	jobID, errs := testAPI.resizeEmptiedQuestions(common.Address{0x01}, emptied)
	c.Assert(jobID, qt.Equals, "")
	c.Assert(errs, qt.HasLen, 1)
	c.Assert(errs[0], qt.Contains, emptied[0].ID.Hex())
}

// TestProcessCSPRevocation proves the revocation actually revokes: the sign handler re-checks census
// participation, so a member removed from the census stops being signed for even though their token
// is still valid. It also pins the ceiling — a signature already issued is not recalled.
func TestProcessCSPRevocation(t *testing.T) {
	c := qt.New(t)
	token := testCreateUser(t, "adminpassword123")
	orgAddress := testCreateProvisionedOrganization(t, token)
	members := postOrgMembers(t, token, orgAddress, newOrgMembers(3)...)
	ids := memberIDs(members)

	pid, got := publishedProcess(t, token, orgAddress, ids)
	open := got.Questions[0]

	// members[2] signs while still a participant
	c.Assert(signAs(t, pid, members[2], open.UpstreamID), qt.Equals, http.StatusOK)

	// members[1] is removed from the census before signing
	requestAndParseWithAssertCode[apicommon.UpdateProcessCensusResponse](
		http.StatusOK, t, http.MethodDelete, token,
		&apicommon.AddCensusParticipantsRequest{MemberIDs: []string{ids[1]}},
		"processes", pid, "census",
	)
	// they are no longer able to authenticate at all: they are out of the census
	_, code := testRequest(t, http.MethodPost, "", &handlers.AuthRequest{
		Name: members[1].Name, Surname: members[1].Surname, Email: members[1].Email,
	}, "processes", pid, "auth", "0")
	c.Assert(code, qt.Not(qt.Equals), http.StatusOK)

	// members[0] holds a live verified token, and only then loses their participant row — which is
	// what a group edit does underneath a voter. The sign-time re-check is the only thing that can
	// catch this.
	voter := ethereum.SignKeys{}
	c.Assert(voter.Generate(), qt.IsNil)
	tok := authProcessCSP(t, pid, &handlers.AuthRequest{
		Name: members[0].Name, Surname: members[0].Surname, Email: members[0].Email,
	})
	vp, err := testDB.VotingProcess(objectID(c, pid))
	c.Assert(err, qt.IsNil)
	_, _, err = testDB.RevokeMembersFromCensuses([]string{vp.CensusID.Hex()}, []string{ids[0]})
	c.Assert(err, qt.IsNil)
	_, code = testRequest(t, http.MethodPost, "", &handlers.SignRequest{
		ProofTypes: testProofTypes, AuthToken: tok, ProcessID: open.UpstreamID, Payload: hex.EncodeToString(voter.Address().Bytes()),
	}, "processes", pid, "sign")
	c.Assert(code, qt.Equals, http.StatusUnauthorized,
		qt.Commentf("a token minted before removal must not keep signing"))

	// the ceiling: members[2]'s consumption survives their removal, because deleting it would let
	// them be signed for a second address and vote twice.
	_, _, err = testDB.RevokeMembersFromCensuses([]string{vp.CensusID.Hex()}, []string{ids[2]})
	c.Assert(err, qt.IsNil)
	consumed, err := testDB.MembersWithUsedCSPProcesses(
		[]internal.HexBytes{open.UpstreamID}, []string{ids[2]},
	)
	c.Assert(err, qt.IsNil)
	c.Assert(consumed, qt.DeepEquals, []string{ids[2]},
		qt.Commentf("the consumption row must survive revocation"))
}

// TestReAddedMemberCannotSignForASecondAddress drives the reason revocation never deletes
// cspTokensStatus: the consumption row pins the one address a member was ever signed for, so a
// member revoked and then re-added cannot be signed for a fresh address — a second address would be
// a second nullifier, a double vote the chain accepts. Re-signing for the original address stays
// allowed, which is the documented vote-overwrite budget.
func TestReAddedMemberCannotSignForASecondAddress(t *testing.T) {
	c := qt.New(t)
	token := testCreateUser(t, "adminpassword123")
	orgAddress := testCreateProvisionedOrganization(t, token)
	members := postOrgMembers(t, token, orgAddress, newOrgMembers(2)...)
	ids := memberIDs(members)

	pid, got := publishedProcess(t, token, orgAddress, ids)
	open := got.Questions[0]

	// members[1] is signed for address A while a participant
	addressA := ethereum.SignKeys{}
	c.Assert(addressA.Generate(), qt.IsNil)
	tok := authProcessCSP(t, pid, &handlers.AuthRequest{
		Name: members[1].Name, Surname: members[1].Surname, Email: members[1].Email,
	})
	_, code := testRequest(t, http.MethodPost, "", &handlers.SignRequest{
		ProofTypes: testProofTypes, AuthToken: tok, ProcessID: open.UpstreamID, Payload: hex.EncodeToString(addressA.Address().Bytes()),
	}, "processes", pid, "sign")
	c.Assert(code, qt.Equals, http.StatusOK)

	// revoked underneath their signature — the DB call models the release the guard cannot see,
	// exactly as TestProcessCSPRevocation does — then re-added through the census PUT
	vp, err := testDB.VotingProcess(objectID(c, pid))
	c.Assert(err, qt.IsNil)
	_, _, err = testDB.RevokeMembersFromCensuses([]string{vp.CensusID.Hex()}, []string{ids[1]})
	c.Assert(err, qt.IsNil)
	readd := requestAndParse[apicommon.UpdateProcessCensusResponse](t, http.MethodPut, token,
		&apicommon.AddCensusParticipantsRequest{MemberIDs: []string{ids[1]}}, "processes", pid, "census")
	c.Assert(readd.Added, qt.Equals, uint32(1))

	// the revocation dropped their session, so they authenticate afresh — and the consumption row
	// that survived it refuses a signature for any address but the pinned one
	tok = authProcessCSP(t, pid, &handlers.AuthRequest{
		Name: members[1].Name, Surname: members[1].Surname, Email: members[1].Email,
	})
	addressB := ethereum.SignKeys{}
	c.Assert(addressB.Generate(), qt.IsNil)
	_, code = testRequest(t, http.MethodPost, "", &handlers.SignRequest{
		ProofTypes: testProofTypes, AuthToken: tok, ProcessID: open.UpstreamID, Payload: hex.EncodeToString(addressB.Address().Bytes()),
	}, "processes", pid, "sign")
	c.Assert(code, qt.Equals, http.StatusUnauthorized,
		qt.Commentf("a re-added member must not be signed for a second address"))

	// the original address is still signable: that is the vote-overwrite budget, not a new vote
	_, code = testRequest(t, http.MethodPost, "", &handlers.SignRequest{
		ProofTypes: testProofTypes, AuthToken: tok, ProcessID: open.UpstreamID, Payload: hex.EncodeToString(addressA.Address().Bytes()),
	}, "processes", pid, "sign")
	c.Assert(code, qt.Equals, http.StatusOK)
}

// TestMemberDeletionRefusedForVoter covers the §3 rule and its release: a member the CSP has signed
// for cannot be deleted while the election is running, but can once it has ended.
func TestMemberDeletionRefusedForVoter(t *testing.T) {
	c := qt.New(t)
	token := testCreateUser(t, "adminpassword123")
	orgAddress := testCreateProvisionedOrganization(t, token)
	members := postOrgMembers(t, token, orgAddress, newOrgMembers(2)...)
	ids := memberIDs(members)

	pid, got := publishedProcess(t, token, orgAddress, ids)
	open := got.Questions[0]
	c.Assert(signAs(t, pid, members[0], open.UpstreamID), qt.Equals, http.StatusOK)

	// refused while the question is still READY
	_, code := testRequest(t, http.MethodDelete, token,
		&apicommon.DeleteMembersRequest{IDs: []string{ids[0]}},
		"organizations", orgAddress.String(), "members")
	c.Assert(code, qt.Equals, http.StatusConflict)

	// and nothing happened: the member is still there, and still in the census
	member, err := testDB.OrgMember(orgAddress, ids[0])
	c.Assert(err, qt.IsNil)
	c.Assert(member.ID.Hex(), qt.Equals, ids[0])
	vp, err := testDB.VotingProcess(objectID(c, pid))
	c.Assert(err, qt.IsNil)
	_, err = testDB.CensusParticipant(vp.CensusID.Hex(), ids[0])
	c.Assert(err, qt.IsNil)

	// once every question of the process is terminal the member is released
	for _, q := range got.Questions {
		c.Assert(testDB.SetQuestionStatus(q.ID, db.QuestionStatusEnded), qt.IsNil)
	}
	del := requestAndParse[apicommon.DeleteMembersResponse](t, http.MethodDelete, token,
		&apicommon.DeleteMembersRequest{IDs: []string{ids[0]}},
		"organizations", orgAddress.String(), "members")
	c.Assert(del.Count, qt.Equals, 1)
	_, err = testDB.CensusParticipant(vp.CensusID.Hex(), ids[0])
	c.Assert(err, qt.Equals, db.ErrNotFound)
}

// TestUpdatedMemberDoesNotRejoinRevokedCensus pins that propagation happens on create only.
// AddCensusParticipantsByMemberIDs re-adds anything missing, so running it on an ordinary edit
// would silently undo every revocation.
func TestUpdatedMemberDoesNotRejoinRevokedCensus(t *testing.T) {
	c := qt.New(t)
	token := testCreateUser(t, "adminpassword123")
	orgAddress := testCreateProvisionedOrganization(t, token)
	members := postOrgMembers(t, token, orgAddress, newOrgMembers(2)...)
	ids := memberIDs(members)

	pid, _ := publishedProcess(t, token, orgAddress, ids)

	requestAndParseWithAssertCode[apicommon.UpdateProcessCensusResponse](
		http.StatusOK, t, http.MethodDelete, token,
		&apicommon.AddCensusParticipantsRequest{MemberIDs: []string{ids[1]}},
		"processes", pid, "census",
	)

	// edit the revoked member: this must not put them back in the census
	requestAndParse[apicommon.UpsertOrgMemberResponse](t, http.MethodPut, token, &apicommon.OrgMember{
		ID: ids[1], Name: members[1].Name, Surname: members[1].Surname, Email: members[1].Email,
		MemberNumber: members[1].MemberNumber, Weight: "5",
	}, "organizations", orgAddress.String(), "members")

	vp, err := testDB.VotingProcess(objectID(c, pid))
	c.Assert(err, qt.IsNil)
	_, err = testDB.CensusParticipant(vp.CensusID.Hex(), ids[1])
	c.Assert(err, qt.Equals, db.ErrNotFound, qt.Commentf("an edit must not undo a revocation"))

	// and they stay unsignable: the CSP will not even authenticate a non-participant
	_, code := testRequest(t, http.MethodPost, "", &handlers.AuthRequest{
		Name: members[1].Name, Surname: members[1].Surname, Email: members[1].Email,
	}, "processes", pid, "auth", "0")
	c.Assert(code, qt.Not(qt.Equals), http.StatusOK)
}

// TestGroupReAddDoesNotUndoRevocation is the group-update sibling of the test above. A member
// revoked from a process census stays in group.MemberIDs (the cascade is census-scoped), so a later
// group PUT whose AddMembers includes them must not re-propagate them: AddCensusParticipantsByMemberIDs
// re-adds anything missing, which would silently undo the revocation. A genuinely-new member in the
// same request still joins, so the additive path is untouched.
func TestGroupReAddDoesNotUndoRevocation(t *testing.T) {
	c := qt.New(t)
	token := testCreateUser(t, "adminpassword123")
	orgAddress := testCreateProvisionedOrganization(t, token)
	members := postOrgMembers(t, token, orgAddress, newOrgMembers(3)...)
	ids := memberIDs(members)

	// a group holding the first two members, and a published process built from its census
	group := requestAndParse[apicommon.OrganizationMemberGroupInfo](
		t, http.MethodPost, token, &apicommon.CreateOrganizationMemberGroupRequest{
			Title: "voters", Description: "group census", MemberIDs: ids[:2],
		}, "organizations", orgAddress.String(), "groups",
	)
	req := newVotingProcessRequest(orgAddress, ids[:2])
	req.StartDate = ""
	req.Census = apicommon.CensusSpec{
		TwoFaFields: db.OrgMemberTwoFaFields{db.OrgMemberTwoFaFieldEmail},
		AuthFields:  db.OrgMemberAuthFields{db.OrgMemberAuthFieldsName, db.OrgMemberAuthFieldsSurname},
		GroupID:     group.ID,
	}
	req.Questions = req.Questions[:1]
	created := requestAndParse[apicommon.CreateVotingProcessResponse](
		t, http.MethodPost, token, req, processesCreateEndpoint)
	pid := created.ProcessID
	job := enqueueAndPollJob(t, http.MethodPost, token, nil, "processes", pid, "publish")
	c.Assert(job.Status, qt.Equals, db.JobStatusCompleted, qt.Commentf("publish job error: %s", job.Errors))

	// revoke ids[1] from the live census
	requestAndParseWithAssertCode[apicommon.UpdateProcessCensusResponse](
		http.StatusOK, t, http.MethodDelete, token,
		&apicommon.AddCensusParticipantsRequest{MemberIDs: []string{ids[1]}},
		"processes", pid, "census")

	// a group PUT resending ids[1] (still in the group) alongside a genuinely-new third member.
	// Under the bug ids[1] is re-propagated and re-added; the fix propagates only the members new
	// to the group, so ids[1] stays revoked while ids[2] joins. The PUT answers a bare OK: the
	// prior revoke left the election sized for two, so growing the census back to two enqueues no
	// resize, and the response carries nothing to parse.
	requestAndAssertCode(http.StatusOK, t, http.MethodPut, token,
		&apicommon.UpdateOrganizationMemberGroupsRequest{
			AddMembers: []string{ids[1], ids[2]},
		}, "organizations", orgAddress.String(), "groups", group.ID)

	vp, err := testDB.VotingProcess(objectID(c, pid))
	c.Assert(err, qt.IsNil)
	_, err = testDB.CensusParticipant(vp.CensusID.Hex(), ids[1])
	c.Assert(err, qt.Equals, db.ErrNotFound,
		qt.Commentf("a group re-add must not undo a revocation"))
	_, err = testDB.CensusParticipant(vp.CensusID.Hex(), ids[2])
	c.Assert(err, qt.IsNil, qt.Commentf("a genuinely-new member still joins the census"))

	// ids[1] stays unsignable: the CSP will not even authenticate a non-participant
	_, code := testRequest(t, http.MethodPost, "", &handlers.AuthRequest{
		Name: members[1].Name, Surname: members[1].Surname, Email: members[1].Email,
	}, "processes", pid, "auth", "0")
	c.Assert(code, qt.Not(qt.Equals), http.StatusOK)
}

// TestAutoGroupCensusesReportsLookupFailures pins the two ways the auto-group lookup can come back
// empty. They must not be conflated: ErrNotFound is the legitimate "nothing to propagate to" and
// returns no error, while a real lookup failure is returned so the caller aborts before writing the
// member. Swallowing the second — as this did before — created a silent non-voter behind a 200: no
// quota consumed, no propagation, and only a log line to say so.
func TestAutoGroupCensusesReportsLookupFailures(t *testing.T) {
	c := qt.New(t)
	token := testCreateUser(t, "adminpassword123")
	orgAddress := testCreateOrganization(t, token)

	// an organization with an auto group resolves without error (a fresh one is group-backed by
	// nothing yet, so the list is legitimately empty)
	_, err := testAPI.autoGroupCensuses(orgAddress)
	c.Assert(err, qt.IsNil)

	// an organization without one is not an error either: there is simply nothing to propagate to
	censuses, err := testAPI.autoGroupCensuses(common.Address{0x62, 0x9})
	c.Assert(err, qt.IsNil)
	c.Assert(censuses, qt.HasLen, 0)

	// a real lookup failure is reported rather than read as "no censuses". The zero address is the
	// one such failure reachable without breaking the database under a live server.
	censuses, err = testAPI.autoGroupCensuses(common.Address{})
	c.Assert(err, qt.Not(qt.IsNil))
	c.Assert(censuses, qt.HasLen, 0)
}

// TestVotingProcessMutationsRefusedWhilePublishing covers the publish-window guard: while a worker
// holds the process every "is this a draft?" check reads true, so an edit or delete taken on that
// basis lands on a process being put on chain.
func TestVotingProcessMutationsRefusedWhilePublishing(t *testing.T) {
	c := qt.New(t)
	token := testCreateUser(t, "adminpassword123")
	orgAddress := testCreateOrganization(t, token)
	members := postOrgMembers(t, token, orgAddress, newOrgMembers(2)...)
	ids := memberIDs(members)

	created := requestAndParse[apicommon.CreateVotingProcessResponse](
		t, http.MethodPost, token, newVotingProcessRequest(orgAddress, ids), processesCreateEndpoint,
	)
	pid := created.ProcessID
	oid := objectID(c, pid)

	// claim it directly: no chain work needed to reproduce the window
	_, won, err := testDB.ClaimVotingProcessForPublish(oid, time.Time{})
	c.Assert(err, qt.IsNil)
	c.Assert(won, qt.IsTrue)

	before := requestAndParse[apicommon.VotingProcessResponse](t, http.MethodGet, token, nil, "processes", pid)

	edit := newVotingProcessRequest(orgAddress, ids)
	edit.Title = db.MultiLangString{"default": "edited while publishing"}
	_, code := testRequest(t, http.MethodPut, token, edit, "processes", pid)
	c.Assert(code, qt.Equals, http.StatusConflict)

	_, code = testRequest(t, http.MethodDelete, token, nil, "processes", pid)
	c.Assert(code, qt.Equals, http.StatusConflict)

	_, code = testRequest(t, http.MethodPut, token,
		&apicommon.UpdateQuestionCensusRequest{MemberIDs: []string{ids[0]}},
		"processes", pid, "questions", before.Questions[0].ID.Hex(), "census")
	c.Assert(code, qt.Equals, http.StatusConflict)

	// nothing changed
	after := requestAndParse[apicommon.VotingProcessResponse](t, http.MethodGet, token, nil, "processes", pid)
	c.Assert(after.Title, qt.DeepEquals, before.Title)
	c.Assert(after.Questions[0].ID, qt.Equals, before.Questions[0].ID)

	// releasing the claim lets the same requests through
	c.Assert(testDB.ClearVotingProcessPublishing(oid, ""), qt.IsNil)
	_, code = testRequest(t, http.MethodPut, token, edit, "processes", pid)
	c.Assert(code, qt.Equals, http.StatusOK)

	// the eligibility update takes the publish claim itself and gives it back when done
	edited := requestAndParse[apicommon.VotingProcessResponse](t, http.MethodGet, token, nil, "processes", pid)
	_, code = testRequest(t, http.MethodPut, token,
		&apicommon.UpdateQuestionCensusRequest{MemberIDs: []string{ids[0]}},
		"processes", pid, "questions", edited.Questions[0].ID.Hex(), "census")
	c.Assert(code, qt.Equals, http.StatusOK)
	_, won, err = testDB.ClaimVotingProcessForPublish(oid, time.Time{})
	c.Assert(err, qt.IsNil)
	c.Assert(won, qt.IsTrue)
	c.Assert(testDB.ClearVotingProcessPublishing(oid, ""), qt.IsNil)

	// a draft flagged as having mined an election cannot be deleted, even with no stored election id
	c.Assert(testDB.MarkVotingProcessMined(oid), qt.IsNil)
	requestAndAssertError(errors.ErrProcessPartiallyPublished, t, http.MethodDelete, token, nil, "processes", pid)
}

func objectID(c *qt.C, hexID string) bson.ObjectID {
	oid, err := bson.ObjectIDFromHex(hexID)
	c.Assert(err, qt.IsNil)
	return oid
}

// TestGroupAdditionGrowsPublishedCensus proves the additive half end to end: a member added to the
// group behind a published census becomes a real voter, election headroom included.
func TestGroupAdditionGrowsPublishedCensus(t *testing.T) {
	c := qt.New(t)
	token := testCreateUser(t, "adminpassword123")
	orgAddress := testCreateProvisionedOrganization(t, token)
	members := postOrgMembers(t, token, orgAddress, newOrgMembers(3)...)
	ids := memberIDs(members)

	// a group holding the first two members, and a process whose census is built from it
	group := requestAndParse[apicommon.OrganizationMemberGroupInfo](
		t, http.MethodPost, token, &apicommon.CreateOrganizationMemberGroupRequest{
			Title: "voters", Description: "group census", MemberIDs: ids[:2],
		}, "organizations", orgAddress.String(), "groups",
	)

	req := newVotingProcessRequest(orgAddress, ids[:2])
	req.StartDate = ""
	req.Census = apicommon.CensusSpec{
		TwoFaFields: db.OrgMemberTwoFaFields{db.OrgMemberTwoFaFieldEmail},
		AuthFields:  db.OrgMemberAuthFields{db.OrgMemberAuthFieldsName, db.OrgMemberAuthFieldsSurname},
		GroupID:     group.ID,
	}
	req.Questions = req.Questions[:1] // one whole-census question is enough here
	created := requestAndParse[apicommon.CreateVotingProcessResponse](
		t, http.MethodPost, token, req, processesCreateEndpoint,
	)
	pid := created.ProcessID
	job := enqueueAndPollJob(t, http.MethodPost, token, nil, "processes", pid, "publish")
	c.Assert(job.Status, qt.Equals, db.JobStatusCompleted, qt.Commentf("publish job error: %s", job.Errors))

	got := requestAndParse[apicommon.VotingProcessResponse](t, http.MethodGet, token, nil, "processes", pid)
	election := got.Questions[0].UpstreamID
	elec, err := testAPI.account.Election(election)
	c.Assert(err, qt.IsNil)
	c.Assert(elec.Census.MaxCensusSize, qt.Equals, uint64(2))

	// the third member cannot vote yet
	_, code := testRequest(t, http.MethodPost, "", &handlers.AuthRequest{
		Name: members[2].Name, Surname: members[2].Surname, Email: members[2].Email,
	}, "processes", pid, "auth", "0")
	c.Assert(code, qt.Not(qt.Equals), http.StatusOK)

	// adding them to the group must reach the live census
	upd := requestAndParse[apicommon.UpdateOrganizationMemberGroupResponse](
		t, http.MethodPut, token, &apicommon.UpdateOrganizationMemberGroupsRequest{
			AddMembers: []string{ids[2]},
		}, "organizations", orgAddress.String(), "groups", group.ID,
	)
	c.Assert(upd.Errors, qt.HasLen, 0)
	c.Assert(upd.CensusJobIDs, qt.HasLen, 1)

	resize := pollJob(t, upd.CensusJobIDs[0])
	c.Assert(resize.Status, qt.Equals, db.JobStatusCompleted, qt.Commentf("resize job error: %s", resize.Errors))

	elec, err = testAPI.account.Election(election)
	c.Assert(err, qt.IsNil)
	c.Assert(elec.Census.MaxCensusSize, qt.Equals, uint64(3))

	// and the added member is really signed for by the CSP
	c.Assert(signAs(t, pid, members[2], election), qt.Equals, http.StatusOK)
}

// TestGroupAdditionFailsJobOnlyForTheBrokenTarget covers a target the chain refuses while another live
// target is fine: the job fails and its error names the broken question, but the healthy election is
// still resized and its outcome is kept on the job.
func TestGroupAdditionFailsJobOnlyForTheBrokenTarget(t *testing.T) {
	c := qt.New(t)
	token := testCreateUser(t, "adminpassword123")
	orgAddress := testCreateProvisionedOrganization(t, token)
	members := postOrgMembers(t, token, orgAddress, newOrgMembers(3)...)
	ids := memberIDs(members)

	group := requestAndParse[apicommon.OrganizationMemberGroupInfo](
		t, http.MethodPost, token, &apicommon.CreateOrganizationMemberGroupRequest{
			Title: "voters", Description: "group census", MemberIDs: ids[:2],
		}, "organizations", orgAddress.String(), "groups",
	)

	req := newVotingProcessRequest(orgAddress, ids[:2])
	req.StartDate = ""
	req.Census = apicommon.CensusSpec{
		TwoFaFields: db.OrgMemberTwoFaFields{db.OrgMemberTwoFaFieldEmail},
		AuthFields:  db.OrgMemberAuthFields{db.OrgMemberAuthFieldsName, db.OrgMemberAuthFieldsSurname},
		GroupID:     group.ID,
	}
	req.Questions[1].Eligibility = nil // both questions open to the whole census
	created := requestAndParse[apicommon.CreateVotingProcessResponse](
		t, http.MethodPost, token, req, processesCreateEndpoint,
	)
	job := enqueueAndPollJob(t, http.MethodPost, token, nil, "processes", created.ProcessID, "publish")
	c.Assert(job.Status, qt.Equals, db.JobStatusCompleted, qt.Commentf("publish job error: %s", job.Errors))

	got := requestAndParse[apicommon.VotingProcessResponse](
		t, http.MethodGet, token, nil, "processes", created.ProcessID,
	)
	healthy, broken := got.Questions[0], got.Questions[1]

	// the broken question points at an election the chain does not know, so its resize is refused
	missing := make(internal.HexBytes, 32)
	c.Assert(testDB.SetQuestionPublished(db.QuestionPublishedParams{
		ID: broken.ID, UpstreamID: missing, MetadataURL: "", Status: db.QuestionStatusReady,
	}), qt.IsNil)

	upd := requestAndParse[apicommon.UpdateOrganizationMemberGroupResponse](
		t, http.MethodPut, token, &apicommon.UpdateOrganizationMemberGroupsRequest{
			AddMembers: []string{ids[2]},
		}, "organizations", orgAddress.String(), "groups", group.ID,
	)
	c.Assert(upd.Errors, qt.HasLen, 0)
	c.Assert(upd.CensusJobIDs, qt.HasLen, 1)

	resize := pollJob(t, upd.CensusJobIDs[0])
	c.Assert(resize.Status, qt.Equals, db.JobStatusFailed)
	c.Assert(resize.Errors, qt.HasLen, 1)
	c.Assert(resize.Errors[0], qt.Contains, broken.ID.Hex())

	c.Assert(resize.Result, qt.Not(qt.IsNil))
	outcomes := make(map[string]db.QuestionJobResult, len(resize.Result.Questions))
	for _, q := range resize.Result.Questions {
		outcomes[q.QuestionID] = q
	}
	c.Assert(outcomes, qt.HasLen, 2)
	c.Assert(outcomes[healthy.ID.Hex()].Status, qt.Equals, db.JobStatusCompleted)
	c.Assert(outcomes[broken.ID.Hex()].Status, qt.Equals, db.JobStatusFailed)
	c.Assert(outcomes[broken.ID.Hex()].Error, qt.Not(qt.Equals), "")

	elec, err := testAPI.account.Election(healthy.UpstreamID)
	c.Assert(err, qt.IsNil)
	c.Assert(elec.Census.MaxCensusSize, qt.Equals, uint64(3), qt.Commentf("the healthy election must still be resized"))
}

// TestResizeSkipsElectionEndedWhileQueued covers an election that is still READY when the resize is
// planned and ends on chain while the job waits for the organization lock. The job must record it as
// a no-op instead of submitting a resize the chain would refuse.
func TestResizeSkipsElectionEndedWhileQueued(t *testing.T) {
	c := qt.New(t)
	token := testCreateUser(t, "adminpassword123")
	orgAddress := testCreateProvisionedOrganization(t, token)
	members := postOrgMembers(t, token, orgAddress, newOrgMembers(3)...)
	ids := memberIDs(members)

	group := requestAndParse[apicommon.OrganizationMemberGroupInfo](
		t, http.MethodPost, token, &apicommon.CreateOrganizationMemberGroupRequest{
			Title: "voters", Description: "group census", MemberIDs: ids[:2],
		}, "organizations", orgAddress.String(), "groups",
	)

	req := newVotingProcessRequest(orgAddress, ids[:2])
	req.StartDate = ""
	req.Census = apicommon.CensusSpec{
		TwoFaFields: db.OrgMemberTwoFaFields{db.OrgMemberTwoFaFieldEmail},
		AuthFields:  db.OrgMemberAuthFields{db.OrgMemberAuthFieldsName, db.OrgMemberAuthFieldsSurname},
		GroupID:     group.ID,
	}
	req.Questions[1].Eligibility = nil // both questions open to the whole census
	created := requestAndParse[apicommon.CreateVotingProcessResponse](
		t, http.MethodPost, token, req, processesCreateEndpoint,
	)
	job := enqueueAndPollJob(t, http.MethodPost, token, nil, "processes", created.ProcessID, "publish")
	c.Assert(job.Status, qt.Equals, db.JobStatusCompleted, qt.Commentf("publish job error: %s", job.Errors))

	got := requestAndParse[apicommon.VotingProcessResponse](
		t, http.MethodGet, token, nil, "processes", created.ProcessID,
	)
	ended, live := got.Questions[0], got.Questions[1]

	// hold the organization lock so the resize is queued behind it
	restore := orgTxLockTimeout
	orgTxLockTimeout = 50 * time.Millisecond
	defer func() { orgTxLockTimeout = restore }()
	held := testAPI.orgTxLocks.lock(orgAddress)
	released := false
	defer func() {
		if !released {
			held.Unlock()
		}
	}()

	upd := requestAndParse[apicommon.UpdateOrganizationMemberGroupResponse](
		t, http.MethodPut, token, &apicommon.UpdateOrganizationMemberGroupsRequest{
			AddMembers: []string{ids[2]},
		}, "organizations", orgAddress.String(), "groups", group.ID,
	)
	c.Assert(upd.Errors, qt.HasLen, 0)
	c.Assert(upd.CensusJobIDs, qt.HasLen, 1)

	// the first election ends on chain while the job waits: the planning read saw it READY
	setSyncTestElectionStatus(t, orgAddress, ended.UpstreamID, models.ProcessStatus_ENDED)
	waitForElectionStatus(t, ended.UpstreamID, "ENDED", "RESULTS")

	held.Unlock()
	released = true
	resize := pollJob(t, upd.CensusJobIDs[0])
	c.Assert(resize.Status, qt.Equals, db.JobStatusCompleted, qt.Commentf("resize job error: %s", resize.Errors))
	c.Assert(resize.Result, qt.Not(qt.IsNil))
	outcomes := make(map[string]db.QuestionJobResult, len(resize.Result.Questions))
	for _, q := range resize.Result.Questions {
		outcomes[q.QuestionID] = q
	}
	c.Assert(outcomes[ended.ID.Hex()].NoOp, qt.IsTrue)
	c.Assert(outcomes[live.ID.Hex()].NoOp, qt.IsFalse)

	elec, err := testAPI.account.Election(live.UpstreamID)
	c.Assert(err, qt.IsNil)
	c.Assert(elec.Census.MaxCensusSize, qt.Equals, uint64(3))

	endedElec, err := testAPI.account.Election(ended.UpstreamID)
	c.Assert(err, qt.IsNil)
	c.Assert(endedElec.Census.MaxCensusSize, qt.Equals, uint64(2), qt.Commentf("an ended election must not be resized"))
}

// TestGroupAdditionSkipsEndedElectionOnSharedCensus covers a stale stored status: two whole-census
// questions share one census, the first election ends on chain while its stored status still reads
// READY, and a member joins the group. The resize must skip the ended election instead of letting
// the chain's refusal abort the job, and still raise the live one.
func TestGroupAdditionSkipsEndedElectionOnSharedCensus(t *testing.T) {
	c := qt.New(t)
	token := testCreateUser(t, "adminpassword123")
	orgAddress := testCreateProvisionedOrganization(t, token)
	members := postOrgMembers(t, token, orgAddress, newOrgMembers(3)...)
	ids := memberIDs(members)

	group := requestAndParse[apicommon.OrganizationMemberGroupInfo](
		t, http.MethodPost, token, &apicommon.CreateOrganizationMemberGroupRequest{
			Title: "voters", Description: "group census", MemberIDs: ids[:2],
		}, "organizations", orgAddress.String(), "groups",
	)

	req := newVotingProcessRequest(orgAddress, ids[:2])
	req.StartDate = ""
	req.Census = apicommon.CensusSpec{
		TwoFaFields: db.OrgMemberTwoFaFields{db.OrgMemberTwoFaFieldEmail},
		AuthFields:  db.OrgMemberAuthFields{db.OrgMemberAuthFieldsName, db.OrgMemberAuthFieldsSurname},
		GroupID:     group.ID,
	}
	req.Questions[1].Eligibility = nil // both questions open to the whole census
	created := requestAndParse[apicommon.CreateVotingProcessResponse](
		t, http.MethodPost, token, req, processesCreateEndpoint,
	)
	job := enqueueAndPollJob(t, http.MethodPost, token, nil, "processes", created.ProcessID, "publish")
	c.Assert(job.Status, qt.Equals, db.JobStatusCompleted, qt.Commentf("publish job error: %s", job.Errors))

	got := requestAndParse[apicommon.VotingProcessResponse](
		t, http.MethodGet, token, nil, "processes", created.ProcessID,
	)
	ended, live := got.Questions[0], got.Questions[1]

	// the first election ends on chain; nothing reconciles the stored status in this test, so it
	// keeps reading READY
	setSyncTestElectionStatus(t, orgAddress, ended.UpstreamID, models.ProcessStatus_ENDED)
	waitForElectionStatus(t, ended.UpstreamID, "ENDED", "RESULTS")
	stored, err := testDB.Question(ended.ID)
	c.Assert(err, qt.IsNil)
	c.Assert(stored.Status, qt.Equals, db.QuestionStatusReady)

	upd := requestAndParse[apicommon.UpdateOrganizationMemberGroupResponse](
		t, http.MethodPut, token, &apicommon.UpdateOrganizationMemberGroupsRequest{
			AddMembers: []string{ids[2]},
		}, "organizations", orgAddress.String(), "groups", group.ID,
	)
	c.Assert(upd.Errors, qt.HasLen, 0)
	c.Assert(upd.CensusJobIDs, qt.HasLen, 1)

	resize := pollJob(t, upd.CensusJobIDs[0])
	c.Assert(resize.Status, qt.Equals, db.JobStatusCompleted, qt.Commentf("resize job error: %s", resize.Errors))

	elec, err := testAPI.account.Election(live.UpstreamID)
	c.Assert(err, qt.IsNil)
	c.Assert(elec.Census.MaxCensusSize, qt.Equals, uint64(3))

	endedElec, err := testAPI.account.Election(ended.UpstreamID)
	c.Assert(err, qt.IsNil)
	c.Assert(endedElec.Census.MaxCensusSize, qt.Equals, uint64(2), qt.Commentf("an ended election must not be resized"))
}

// TestGroupCensusGuards pins the ordering of the removal guard: a refused removal must leave the
// member in the group *and* in the census. Refusing after the group write is the failure mode this
// whole cascade exists to remove.
func TestGroupCensusGuards(t *testing.T) {
	c := qt.New(t)
	token := testCreateUser(t, "adminpassword123")
	orgAddress := testCreateProvisionedOrganization(t, token)
	members := postOrgMembers(t, token, orgAddress, newOrgMembers(2)...)
	ids := memberIDs(members)

	group := requestAndParse[apicommon.OrganizationMemberGroupInfo](
		t, http.MethodPost, token, &apicommon.CreateOrganizationMemberGroupRequest{
			Title: "voters", Description: "group census", MemberIDs: ids,
		}, "organizations", orgAddress.String(), "groups",
	)

	req := newVotingProcessRequest(orgAddress, ids)
	req.StartDate = ""
	req.Census = apicommon.CensusSpec{
		TwoFaFields: db.OrgMemberTwoFaFields{db.OrgMemberTwoFaFieldEmail},
		AuthFields:  db.OrgMemberAuthFields{db.OrgMemberAuthFieldsName, db.OrgMemberAuthFieldsSurname},
		GroupID:     group.ID,
	}
	req.Questions = req.Questions[:1]
	created := requestAndParse[apicommon.CreateVotingProcessResponse](
		t, http.MethodPost, token, req, processesCreateEndpoint,
	)
	pid := created.ProcessID
	job := enqueueAndPollJob(t, http.MethodPost, token, nil, "processes", pid, "publish")
	c.Assert(job.Status, qt.Equals, db.JobStatusCompleted, qt.Commentf("publish job error: %s", job.Errors))

	got := requestAndParse[apicommon.VotingProcessResponse](t, http.MethodGet, token, nil, "processes", pid)
	c.Assert(signAs(t, pid, members[0], got.Questions[0].UpstreamID), qt.Equals, http.StatusOK)

	// removing that member from the group is refused...
	_, code := testRequest(t, http.MethodPut, token, &apicommon.UpdateOrganizationMemberGroupsRequest{
		RemoveMembers: []string{ids[0]},
	}, "organizations", orgAddress.String(), "groups", group.ID)
	c.Assert(code, qt.Equals, http.StatusConflict)

	// ...and left them in the group AND in the census
	stored, err := testDB.OrganizationMemberGroup(group.ID, orgAddress)
	c.Assert(err, qt.IsNil)
	c.Assert(stored.MemberIDs, qt.Contains, ids[0])
	vp, err := testDB.VotingProcess(objectID(c, pid))
	c.Assert(err, qt.IsNil)
	_, err = testDB.CensusParticipant(vp.CensusID.Hex(), ids[0])
	c.Assert(err, qt.IsNil)

	// deleting the whole group is refused for the same reason
	_, code = testRequest(t, http.MethodDelete, token, nil,
		"organizations", orgAddress.String(), "groups", group.ID)
	c.Assert(code, qt.Equals, http.StatusConflict)
	_, err = testDB.OrganizationMemberGroup(group.ID, orgAddress)
	c.Assert(err, qt.IsNil)
}

// TestMemberDeletionReleasedByStaleSignature pins the #630 narrowing on the member-delete door: a
// consumed signature only blocks a member while they still participate in the census it belongs
// to. The stale state — signed for an ongoing election, yet out of its census — is exactly what
// the guard/CSP race documented on refuseBlockedVoters leaves behind, modelled here with the same
// direct RevokeMembersFromCensuses call as TestProcessCSPRevocation. Before the narrowing this
// deletion answered 409 naming members[0], because members[1] kept the census in the request's
// census union.
func TestMemberDeletionReleasedByStaleSignature(t *testing.T) {
	c := qt.New(t)
	token := testCreateUser(t, "adminpassword123")
	orgAddress := testCreateProvisionedOrganization(t, token)
	members := postOrgMembers(t, token, orgAddress, newOrgMembers(2)...)
	ids := memberIDs(members)

	pid, got := publishedProcess(t, token, orgAddress, ids)
	c.Assert(signAs(t, pid, members[0], got.Questions[0].UpstreamID), qt.Equals, http.StatusOK)

	// revoked underneath their signature; the consumption row survives by design
	vp, err := testDB.VotingProcess(objectID(c, pid))
	c.Assert(err, qt.IsNil)
	_, _, err = testDB.RevokeMembersFromCensuses([]string{vp.CensusID.Hex()}, []string{ids[0]})
	c.Assert(err, qt.IsNil)

	// deleting both members succeeds: members[0]'s signature belongs to a census they already
	// left, and members[1] has signed nothing
	del := requestAndParse[apicommon.DeleteMembersResponse](t, http.MethodDelete, token,
		&apicommon.DeleteMembersRequest{IDs: ids},
		"organizations", orgAddress.String(), "members")
	c.Assert(del.Count, qt.Equals, 2)
	_, err = testDB.CensusParticipant(vp.CensusID.Hex(), ids[1])
	c.Assert(err, qt.Equals, db.ErrNotFound)
}

// TestGroupRemovalReleasedForNonParticipant is TestMemberDeletionReleasedByStaleSignature for the
// group door: a group member already revoked from the group's census can leave the group even
// though the CSP once signed for them on its still-ongoing election.
func TestGroupRemovalReleasedForNonParticipant(t *testing.T) {
	c := qt.New(t)
	token := testCreateUser(t, "adminpassword123")
	orgAddress := testCreateProvisionedOrganization(t, token)
	members := postOrgMembers(t, token, orgAddress, newOrgMembers(2)...)
	ids := memberIDs(members)

	group := requestAndParse[apicommon.OrganizationMemberGroupInfo](
		t, http.MethodPost, token, &apicommon.CreateOrganizationMemberGroupRequest{
			Title: "voters", Description: "group census", MemberIDs: ids,
		}, "organizations", orgAddress.String(), "groups",
	)
	req := newVotingProcessRequest(orgAddress, ids)
	req.StartDate = ""
	req.Census = apicommon.CensusSpec{
		TwoFaFields: db.OrgMemberTwoFaFields{db.OrgMemberTwoFaFieldEmail},
		AuthFields:  db.OrgMemberAuthFields{db.OrgMemberAuthFieldsName, db.OrgMemberAuthFieldsSurname},
		GroupID:     group.ID,
	}
	req.Questions = req.Questions[:1]
	created := requestAndParse[apicommon.CreateVotingProcessResponse](
		t, http.MethodPost, token, req, processesCreateEndpoint,
	)
	pid := created.ProcessID
	job := enqueueAndPollJob(t, http.MethodPost, token, nil, "processes", pid, "publish")
	c.Assert(job.Status, qt.Equals, db.JobStatusCompleted, qt.Commentf("publish job error: %s", job.Errors))

	got := requestAndParse[apicommon.VotingProcessResponse](t, http.MethodGet, token, nil, "processes", pid)
	c.Assert(signAs(t, pid, members[0], got.Questions[0].UpstreamID), qt.Equals, http.StatusOK)

	// out of the census, still in the group, signature consumed for an election still READY
	vp, err := testDB.VotingProcess(objectID(c, pid))
	c.Assert(err, qt.IsNil)
	_, _, err = testDB.RevokeMembersFromCensuses([]string{vp.CensusID.Hex()}, []string{ids[0]})
	c.Assert(err, qt.IsNil)

	// removing them from the group succeeds now: it strips them from no election they are in
	_, code := testRequest(t, http.MethodPut, token, &apicommon.UpdateOrganizationMemberGroupsRequest{
		RemoveMembers: []string{ids[0]},
	}, "organizations", orgAddress.String(), "groups", group.ID)
	c.Assert(code, qt.Equals, http.StatusOK)
	stored, err := testDB.OrganizationMemberGroup(group.ID, orgAddress)
	c.Assert(err, qt.IsNil)
	c.Assert(stored.MemberIDs, qt.Not(qt.Contains), ids[0])
}

// TestBlockedVotersScopedAndDeduped exercises the guard predicate directly: blocked means signed
// for an ongoing election of a census the member still participates in, answered once per member
// in the caller's order however many censuses block them or however often the caller repeats them.
func TestBlockedVotersScopedAndDeduped(t *testing.T) {
	c := qt.New(t)
	token := testCreateUser(t, "adminpassword123")
	orgAddress := testCreateProvisionedOrganization(t, token)
	members := postOrgMembers(t, token, orgAddress, newOrgMembers(2)...)
	ids := memberIDs(members)

	// two processes, each with its own census over the same members; members[0] signs on both
	pid1, got1 := publishedProcess(t, token, orgAddress, ids)
	pid2, got2 := publishedProcess(t, token, orgAddress, ids)
	c.Assert(signAs(t, pid1, members[0], got1.Questions[0].UpstreamID), qt.Equals, http.StatusOK)
	c.Assert(signAs(t, pid2, members[0], got2.Questions[0].UpstreamID), qt.Equals, http.StatusOK)
	vp1, err := testDB.VotingProcess(objectID(c, pid1))
	c.Assert(err, qt.IsNil)
	vp2, err := testDB.VotingProcess(objectID(c, pid2))
	c.Assert(err, qt.IsNil)
	census1, census2 := vp1.CensusID.Hex(), vp2.CensusID.Hex()

	// blocked by both censuses and repeated by the caller, yet answered once, in caller order
	blocked, err := testAPI.blockedVoters([]string{census1, census2}, []string{ids[1], ids[0], ids[0]})
	c.Assert(err, qt.IsNil)
	c.Assert(blocked, qt.DeepEquals, []string{ids[0]})

	// out of census1, their signature there stops blocking — while census2 still does
	_, _, err = testDB.RevokeMembersFromCensuses([]string{census1}, []string{ids[0]})
	c.Assert(err, qt.IsNil)
	blocked, err = testAPI.blockedVoters([]string{census1}, []string{ids[0]})
	c.Assert(err, qt.IsNil)
	c.Assert(blocked, qt.HasLen, 0)
	blocked, err = testAPI.blockedVoters([]string{census1, census2}, []string{ids[0]})
	c.Assert(err, qt.IsNil)
	c.Assert(blocked, qt.DeepEquals, []string{ids[0]})
}

// TestDeleteMembersIsOrgScoped pins that the member ids a caller submits are scoped to their own
// organization before anything acts on them. The delete is org-scoped already, but the guard and
// the revocation cascade resolve censuses from the ids alone: unscoped, an admin of one
// organization could revoke the voters of another, and would be answered 409 naming a member they
// cannot even see.
func TestDeleteMembersIsOrgScoped(t *testing.T) {
	c := qt.New(t)
	token := testCreateUser(t, "adminpassword123")

	// the organization under attack: a published process whose first member has been signed for
	victim := testCreateProvisionedOrganization(t, token)
	members := postOrgMembers(t, token, victim, newOrgMembers(3)...)
	ids := memberIDs(members)
	pid, got := publishedProcess(t, token, victim, ids)
	open := got.Questions[0]
	c.Assert(signAs(t, pid, members[0], open.UpstreamID), qt.Equals, http.StatusOK)

	// a second organization, of the same user, asks to delete the first one's members
	attacker := testCreateOrganization(t, token)

	del := requestAndParse[apicommon.DeleteMembersResponse](t, http.MethodDelete, token,
		&apicommon.DeleteMembersRequest{IDs: ids},
		"organizations", attacker.String(), "members")
	c.Assert(del.Count, qt.Equals, 0,
		qt.Commentf("foreign ids delete nothing, and must not be answered 409 either"))

	// the victim's census is untouched, member by member
	vp, err := testDB.VotingProcess(objectID(c, pid))
	c.Assert(err, qt.IsNil)
	for _, id := range ids {
		_, err := testDB.CensusParticipant(vp.CensusID.Hex(), id)
		c.Assert(err, qt.IsNil, qt.Commentf("member %s was revoked by another organization", id))
	}
	census, err := testDB.Census(vp.CensusID.Hex())
	c.Assert(err, qt.IsNil)
	c.Assert(census.Size, qt.Equals, int64(3))

	// and its voters are still signed for
	c.Assert(signAs(t, pid, members[1], open.UpstreamID), qt.Equals, http.StatusOK)
}

// TestRemoveProcessCensusIsOrgScoped is TestDeleteMembersIsOrgScoped for the other door into the
// same cascade. DELETE /processes/{processId}/census reaches RevokeMembersFromCensuses directly
// rather than through DeleteOrgMembers, so it does not inherit the scoping that lives there.
//
// Two of the three revocation writes are census-scoped, which makes a foreign id inert in them and
// hides the hole. The third deletes CSP auth sessions by userid alone, so an unscoped id logs a
// voter of another organization out mid-election — asserted here on an already-issued auth token,
// since a fresh auth would silently paper over the deletion.
func TestRemoveProcessCensusIsOrgScoped(t *testing.T) {
	c := qt.New(t)
	token := testCreateUser(t, "adminpassword123")

	victim := testCreateProvisionedOrganization(t, token)
	members := postOrgMembers(t, token, victim, newOrgMembers(2)...)
	ids := memberIDs(members)
	victimPID, victimGot := publishedProcess(t, token, victim, ids)
	open := victimGot.Questions[0]

	// the victim's voter authenticates but has not spent the token yet
	victimToken := authProcessCSP(t, victimPID, &handlers.AuthRequest{
		Name: members[0].Name, Surname: members[0].Surname, Email: members[0].Email,
	})

	// the attacker owns a published process of their own, so they are a legitimate caller of this
	// endpoint — they simply name ids that are not theirs
	attacker := testCreateProvisionedOrganization(t, token)
	attackerMembers := postOrgMembers(t, token, attacker, newOrgMembers(2)...)
	attackerPID, _ := publishedProcess(t, token, attacker, memberIDs(attackerMembers))

	removed := requestAndParse[apicommon.RemoveProcessCensusResponse](t, http.MethodDelete, token,
		&apicommon.AddCensusParticipantsRequest{MemberIDs: ids},
		"processes", attackerPID, "census")
	c.Assert(removed.Removed, qt.Equals, uint32(0),
		qt.Commentf("foreign ids remove nothing, and must not be answered 409 either"))

	// the victim's census is untouched, member by member
	vp, err := testDB.VotingProcess(objectID(c, victimPID))
	c.Assert(err, qt.IsNil)
	for _, id := range ids {
		_, err := testDB.CensusParticipant(vp.CensusID.Hex(), id)
		c.Assert(err, qt.IsNil, qt.Commentf("member %s was revoked by another organization", id))
	}

	// and the token issued before the attack still signs: the auth session survived
	voter := ethereum.SignKeys{}
	c.Assert(voter.Generate(), qt.IsNil)
	_, code := testRequest(t, http.MethodPost, "", &handlers.SignRequest{
		AuthToken: victimToken, ProcessID: open.UpstreamID, Payload: hex.EncodeToString(voter.Address().Bytes()),
		ProofTypes: testProofTypes,
	}, "processes", victimPID, "sign")
	c.Assert(code, qt.Equals, http.StatusOK,
		qt.Commentf("another organization deleted this voter's CSP auth session"))
}

// TestResizeWaitsForBusyOrgLock pins that a census resize is not dropped while the organization
// has a tx in flight: a publish holds the org lock through every mining round, so the resize job
// is created at once, stays pending while the lock is held, and runs once it is released.
func TestResizeWaitsForBusyOrgLock(t *testing.T) {
	c := qt.New(t)
	token := testCreateUser(t, "adminpassword123")
	orgAddress := testCreateProvisionedOrganization(t, token)
	members := postOrgMembers(t, token, orgAddress, newOrgMembers(3)...)
	ids := memberIDs(members)

	pid, got := publishedProcess(t, token, orgAddress, ids)
	restricted := got.Questions[1]

	restore := orgTxLockTimeout
	orgTxLockTimeout = 50 * time.Millisecond
	defer func() { orgTxLockTimeout = restore }()
	held := testAPI.orgTxLocks.lock(orgAddress)
	released := false
	defer func() {
		if !released {
			held.Unlock()
		}
	}()

	upd := requestAndParseWithAssertCode[apicommon.UpdateQuestionCensusResponse](
		http.StatusAccepted, t, http.MethodPut, token,
		&apicommon.UpdateQuestionCensusRequest{MemberIDs: []string{}},
		"processes", pid, "questions", restricted.ID.Hex(), "census",
	)
	c.Assert(upd.JobID, qt.Not(qt.Equals), "")

	// well past the bounded wait, the job is still pending rather than dropped
	time.Sleep(10 * orgTxLockTimeout)
	pending, err := testDB.Job(upd.JobID)
	c.Assert(err, qt.IsNil)
	c.Assert(pending.Status, qt.Equals, db.JobStatusPending)

	held.Unlock()
	released = true
	job := pollJob(t, upd.JobID)
	c.Assert(job.Status, qt.Equals, db.JobStatusCompleted, qt.Commentf("resize job error: %s", job.Errors))

	elec, err := testAPI.account.Election(restricted.UpstreamID)
	c.Assert(err, qt.IsNil)
	c.Assert(elec.Census.MaxCensusSize, qt.Equals, uint64(3))
}

// TestResizeRecordsAlreadyLargeElectionAsNoOp covers a resize overtaken while it waited: the election
// already holds the target size, so no tx is sent and the target still gets a no-op outcome.
func TestResizeRecordsAlreadyLargeElectionAsNoOp(t *testing.T) {
	c := qt.New(t)
	token := testCreateUser(t, "adminpassword123")
	orgAddress := testCreateProvisionedOrganization(t, token)
	members := postOrgMembers(t, token, orgAddress, newOrgMembers(2)...)

	_, got := publishedProcess(t, token, orgAddress, memberIDs(members))
	question := got.Questions[0]

	org, err := testDB.Organization(orgAddress)
	c.Assert(err, qt.IsNil)
	orgSigner, err := account.OrganizationSigner(testSecret, org.SignerSeedValue(), org.Nonce)
	c.Assert(err, qt.IsNil)

	jobID := "noop-resize-" + question.ID.Hex()
	c.Assert(testDB.CreateTxJobWithResult(jobID, db.JobTypeSetProcessCensus, orgAddress, &db.JobResult{
		Questions: []db.QuestionJobResult{{QuestionID: question.ID.Hex(), Status: db.JobStatusPending}},
	}), qt.IsNil)
	batch := testAPI.prepareCensusResize(censusResize{
		jobID: jobID, org: orgAddress, signer: orgSigner, attempt: 1,
		targets: []censusSizeTarget{{question: question, size: 1}},
	})
	c.Assert(batch.Txs, qt.HasLen, 0)
	job, err := testDB.Job(jobID)
	c.Assert(err, qt.IsNil)
	c.Assert(job.Result.Questions, qt.DeepEquals, []db.QuestionJobResult{
		{QuestionID: question.ID.Hex(), Status: db.JobStatusCompleted, NoOp: true},
	})
}

// TestResizeEndedBeforePreparingFails: a census resize whose wait ends while its organization drains
// prepared nothing; its job fails every target instead of completing with nothing sent.
func TestResizeEndedBeforePreparingFails(t *testing.T) {
	c := qt.New(t)
	token := testCreateUser(t, "adminpassword123")
	orgAddress := testCreateProvisionedOrganization(t, token)
	members := postOrgMembers(t, token, orgAddress, newOrgMembers(2)...)
	_, got := publishedProcess(t, token, orgAddress, memberIDs(members))
	question := got.Questions[0]

	org, err := testDB.Organization(orgAddress)
	c.Assert(err, qt.IsNil)
	orgSigner, err := account.OrganizationSigner(testSecret, org.SignerSeedValue(), org.Nonce)
	c.Assert(err, qt.IsNil)
	jobID := "drained-resize-" + question.ID.Hex()
	c.Assert(testDB.CreateTxJobWithResult(jobID, db.JobTypeSetProcessCensus, orgAddress, &db.JobResult{
		Questions: []db.QuestionJobResult{{QuestionID: question.ID.Hex(), Status: db.JobStatusPending}},
	}), qt.IsNil)

	endDrain := drainOrgTxs(t, orgAddress)
	defer endDrain()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	testAPI.heldTxJobs.hold(jobID)
	testAPI.runCensusResize(ctx, censusResize{
		jobID: jobID, org: orgAddress, signer: orgSigner, attempt: 1,
		targets: []censusSizeTarget{{question: question, size: 10}},
	})
	job, err := testDB.Job(jobID)
	c.Assert(err, qt.IsNil)
	c.Assert(job.Status, qt.Equals, db.JobStatusFailed)
	c.Assert(job.Result.Questions, qt.DeepEquals, []db.QuestionJobResult{
		{QuestionID: question.ID.Hex(), Status: db.JobStatusFailed, Error: orgtx.NotSentError},
	})
}
