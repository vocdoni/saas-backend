package api

import (
	"encoding/hex"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	qt "github.com/frankban/quicktest"
	"github.com/vocdoni/saas-backend/api/apicommon"
	"github.com/vocdoni/saas-backend/csp/handlers"
	"github.com/vocdoni/saas-backend/csp/signers/electionkey"
	"github.com/vocdoni/saas-backend/db"
	"github.com/vocdoni/saas-backend/errors"
	"github.com/vocdoni/saas-backend/internal"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.vocdoni.io/dvote/apiclient"
	"go.vocdoni.io/dvote/crypto/ethereum"
	"go.vocdoni.io/dvote/types"
	"go.vocdoni.io/dvote/util"
	"go.vocdoni.io/proto/build/go/models"
)

// twoQuestionCSPRequest returns a draft request over every member of the organization, with an
// email-OTP census authenticated by name and surname and two yes/no questions open to everyone.
func twoQuestionCSPRequest(orgAddress common.Address, members []apicommon.OrgMember,
) *apicommon.CreateVotingProcessRequest {
	req := newVotingProcessRequest(orgAddress, memberIDs(members))
	req.StartDate = ""
	req.Census.AuthFields = db.OrgMemberAuthFields{db.OrgMemberAuthFieldsName, db.OrgMemberAuthFieldsSurname}
	second := req.Questions[0]
	second.Title = db.MultiLangString{"default": "Q2"}
	req.Questions = []apicommon.VotingProcessQuestionRequest{req.Questions[0], second}
	return req
}

// loadProcess returns a voting process, its questions and its census as stored.
func loadProcess(c *qt.C, pid string) (*db.VotingProcess, []db.VotingProcessQuestion, *db.Census) {
	oid, err := bson.ObjectIDFromHex(pid)
	c.Assert(err, qt.IsNil)
	vp, questions, err := testDB.ProcessWithQuestions(oid)
	c.Assert(err, qt.IsNil)
	census, err := testDB.Census(vp.CensusID.Hex())
	c.Assert(err, qt.IsNil)
	return vp, questions, census
}

// orgElectionIndex returns the number of elections the organization has created on chain.
func orgElectionIndex(c *qt.C, vc *apiclient.HTTPclient, orgAddress common.Address) uint32 {
	acc, err := vc.Account(orgAddress.String())
	c.Assert(err, qt.IsNil)
	return acc.ElectionIndex
}

// TestCSPKeyPerElectionPublish publishes a two-question ECDSA CSP process and checks that each
// question's election uses OFF_CHAIN_CA_V3_ECDSA with its own census root, that the question
// records both, and that ballots signed in one batch carry the ECDSA proof type and vote.
func TestCSPKeyPerElectionPublish(t *testing.T) {
	c := qt.New(t)
	token := testCreateUser(t, "adminpassword123")
	orgAddress := testCreateProvisionedOrganization(t, token)
	members := postOrgMembers(t, token, orgAddress, newOrgMembers(1)...)

	pid, elections := publishProcessRequest(t, token, twoQuestionCSPRequest(orgAddress, members))
	_, questions, census := loadProcess(c, pid)
	c.Assert(questions, qt.HasLen, 2)
	// the census is published without a root: each question's election has its own
	c.Assert(census.Published.CreatedAt.IsZero(), qt.IsFalse)
	c.Assert(census.Published.Root, qt.HasLen, 0)

	vc := testNewVocdoniClient(t)
	c.Assert(orgElectionIndex(c, vc, orgAddress), qt.Equals, uint32(2))
	for i := range questions {
		q := &questions[i]
		_, wantRoot, err := testCSP.ElectionCensus(q.ID, false)
		c.Assert(err, qt.IsNil)
		c.Assert(q.UpstreamID, qt.DeepEquals, elections[i])
		c.Assert(q.CensusOrigin, qt.Equals, electionkey.OriginECDSAName)
		c.Assert(q.CensusRoot, qt.DeepEquals, wantRoot)

		onchain, err := vc.Election(types.HexBytes(q.UpstreamID))
		c.Assert(err, qt.IsNil)
		c.Assert(onchain.Census, qt.Not(qt.IsNil))
		c.Assert(onchain.Census.CensusOrigin, qt.Equals, electionkey.OriginECDSAName)
		c.Assert([]byte(onchain.Census.CensusRoot), qt.DeepEquals, []byte(wantRoot))
	}
	c.Assert(questions[0].CensusRoot, qt.Not(qt.DeepEquals), questions[1].CensusRoot)

	// one batch signs both ballots with each election's key, and both votes are accepted
	tok := authProcessCSP(t, pid, &handlers.AuthRequest{
		Name: members[0].Name, Surname: members[0].Surname, Email: members[0].Email,
	})
	voter := ethereum.SignKeys{}
	c.Assert(voter.Generate(), qt.IsNil)
	address := internal.HexBytes(voter.Address().Bytes())
	batch := requestAndParse[handlers.SignBatchResponse](t, http.MethodPost, "", &handlers.SignBatchRequest{
		ProofTypes: testProofTypes, AuthToken: tok, Ballots: []handlers.SignBatchBallot{
			{UpstreamID: elections[0], Address: address},
			{UpstreamID: elections[1], Address: address},
		},
	}, "processes", pid, "sign-batch")
	c.Assert(batch.Signatures, qt.HasLen, 2)
	for i, res := range batch.Signatures {
		c.Assert(res.Code, qt.Equals, "", qt.Commentf("sign error: %s", res.Error))
		c.Assert(res.ProofType, qt.Equals, models.ProofCA_ECDSA.String())
		c.Assert(res.WeightCertificate, qt.HasLen, 0)
		proof := testGenerateVoteProof(elections[i], address, res.Signature, 1)
		testCastVote(t, vc, &voter, elections[i], proof, []byte(`{"votes":[0]}`))
		count, err := electionVoteCount(vc, elections[i])
		c.Assert(err, qt.IsNil)
		c.Assert(count, qt.Equals, uint64(1))
	}
}

// TestPublishAdoptsSubmittedElectionCensus fails a publish right after its batch was submitted, so
// no question records its election, then publishes again: the adopted elections are recorded with
// the census origin and root they were published with, and sign with their own keys.
func TestPublishAdoptsSubmittedElectionCensus(t *testing.T) {
	c := qt.New(t)
	token := testCreateUser(t, "adminpassword123")
	orgAddress := testCreateProvisionedOrganization(t, token)
	members := postOrgMembers(t, token, orgAddress, newOrgMembers(1)...)
	pid := requestAndParse[apicommon.CreateVotingProcessResponse](t, http.MethodPost, token,
		twoQuestionCSPRequest(orgAddress, members), processesCreateEndpoint).ProcessID
	oid, err := bson.ObjectIDFromHex(pid)
	c.Assert(err, qt.IsNil)
	payIfPriced(t, token, pid)
	testAPI.publishSubmittedFault = func() error { return fmt.Errorf("permanent failure after submit") }
	t.Cleanup(func() { testAPI.publishSubmittedFault = nil })

	job := enqueueAndPollJob(t, http.MethodPost, token, nil, "processes", pid, "publish")
	c.Assert(job.Status, qt.Equals, db.JobStatusFailed)
	predicted, err := waitPublishTxsMined(oid)
	c.Assert(err, qt.IsNil)
	testAPI.publishSubmittedFault = nil
	job = enqueueAndPollJob(t, http.MethodPost, token, nil, "processes", pid, "publish")
	c.Assert(job.Status, qt.Equals, db.JobStatusCompleted, qt.Commentf("job error: %s", job.Errors))
	assertAdopted(c, oid, predicted)

	_, questions, _ := loadProcess(c, pid)
	for i := range questions {
		_, wantRoot, err := testCSP.ElectionCensus(questions[i].ID, false)
		c.Assert(err, qt.IsNil)
		c.Assert(questions[i].CensusOrigin, qt.Equals, electionkey.OriginECDSAName)
		c.Assert(questions[i].CensusRoot, qt.DeepEquals, wantRoot)
	}
	tok := authProcessCSP(t, pid, &handlers.AuthRequest{
		Name: members[0].Name, Surname: members[0].Surname, Email: members[0].Email,
	})
	voter := ethereum.SignKeys{}
	c.Assert(voter.Generate(), qt.IsNil)
	address := internal.HexBytes(voter.Address().Bytes())
	election := questions[0].UpstreamID
	signature := testCSPSign(t, pid, tok, election, address)
	vc := testNewVocdoniClient(t)
	testCastVote(t, vc, &voter, election, testGenerateVoteProof(election, address, signature, 1),
		[]byte(`{"votes":[0]}`))
	count, err := electionVoteCount(vc, election)
	c.Assert(err, qt.IsNil)
	c.Assert(count, qt.Equals, uint64(1))
}

// TestCSPNewQuestionsPublishV3 publishes an ECDSA and an anonymous two-question CSP process and
// checks that every question gets a per-election census origin, OFF_CHAIN_CA_V3_ECDSA or
// OFF_CHAIN_CA_V3_BLIND, although the chain still accepts processes on the legacy CSP origins.
func TestCSPNewQuestionsPublishV3(t *testing.T) {
	c := qt.New(t)
	token := testCreateUser(t, "adminpassword123")
	orgAddress := testCreateProvisionedOrganization(t, token)
	members := postOrgMembers(t, token, orgAddress, newOrgMembers(1)...)
	vc := testNewVocdoniClient(t)
	for anonymous, origin := range map[bool]string{
		false: electionkey.OriginECDSAName,
		true:  electionkey.OriginBlindName,
	} {
		req := twoQuestionCSPRequest(orgAddress, members)
		req.Census.Anonymous = anonymous
		pid, elections := publishProcessRequest(t, token, req)
		_, questions, _ := loadProcess(c, pid)
		c.Assert(questions, qt.HasLen, 2)
		for i := range questions {
			q := &questions[i]
			_, wantRoot, err := testCSP.ElectionCensus(q.ID, anonymous)
			c.Assert(err, qt.IsNil)
			c.Assert(q.UpstreamID, qt.DeepEquals, elections[i])
			c.Assert(q.CensusOrigin, qt.Equals, origin)
			c.Assert(q.CensusRoot, qt.DeepEquals, wantRoot)

			onchain, err := vc.Election(types.HexBytes(q.UpstreamID))
			c.Assert(err, qt.IsNil)
			c.Assert(onchain.Census, qt.Not(qt.IsNil))
			c.Assert(onchain.Census.CensusOrigin, qt.Equals, origin)
			c.Assert([]byte(onchain.Census.CensusRoot), qt.DeepEquals, []byte(wantRoot))
		}
	}
}

// markLegacyPublished records a single-question draft process as published on election, with the
// empty census origin of a question published on a legacy CSP origin.
func markLegacyPublished(c *qt.C, pid string, election internal.HexBytes) {
	vp, questions, _ := loadProcess(c, pid)
	c.Assert(questions, qt.HasLen, 1)
	c.Assert(testDB.MarkVotingProcessMined(vp.ID), qt.IsNil)
	c.Assert(testDB.SetQuestionPublished(db.QuestionPublishedParams{
		ID: questions[0].ID, UpstreamID: election, Status: db.QuestionStatusReady,
	}), qt.IsNil)
	c.Assert(testDB.SetVotingProcessPublished(vp.ID, "", time.Now()), qt.IsNil)
}

// TestCSPLegacyQuestionsSign covers the questions published on a legacy CSP origin, stored with an
// empty census origin: without declaring proofTypes, an ECDSA question signs with the OFF_CHAIN_CA
// salted proof type and a blind one with the OFF_CHAIN_CA_V2 one. test/sequencer/legacycsp checks
// that these signatures verify with the vocdoni-sequencer verifiers of those origins.
func TestCSPLegacyQuestionsSign(t *testing.T) {
	c := qt.New(t)
	token := testCreateUser(t, "adminpassword123")
	orgAddress := testCreateProvisionedOrganization(t, token)
	members := postOrgMembers(t, token, orgAddress, newOrgMembers(1)...)
	draft := func(anonymous bool) string {
		req := twoQuestionCSPRequest(orgAddress, members)
		req.Questions = req.Questions[:1]
		req.Census.Anonymous = anonymous
		return requestAndParse[apicommon.CreateVotingProcessResponse](
			t, http.MethodPost, token, req, processesCreateEndpoint).ProcessID
	}
	ecdsaPid, blindPid := draft(false), draft(true)
	ecdsaElection := internal.HexBytes(util.RandomBytes(types.ProcessIDsize))
	blindElection := internal.HexBytes(util.RandomBytes(types.ProcessIDsize))
	markLegacyPublished(c, ecdsaPid, ecdsaElection)
	markLegacyPublished(c, blindPid, blindElection)

	voter := ethereum.SignKeys{}
	c.Assert(voter.Generate(), qt.IsNil)
	address := internal.HexBytes(voter.Address().Bytes())
	authReq := &handlers.AuthRequest{Name: members[0].Name, Surname: members[0].Surname, Email: members[0].Email}

	ecdsaTok := authProcessCSP(t, ecdsaPid, authReq)
	signature := testCSPSignProof(t, ecdsaPid, &handlers.SignRequest{
		AuthToken: ecdsaTok, ProcessID: ecdsaElection, Payload: hex.EncodeToString(address),
	}, models.ProofCA_ECDSA_PIDSALTED)
	c.Assert(signature, qt.HasLen, 65)

	blindTok := authProcessCSP(t, blindPid, authReq)
	// testBlindSignProof also checks that the response carries no weight certificate
	blindProof := testBlindSignProof(t, blindPid, blindTok, blindElection, address, models.ProofCA_ECDSA_BLIND_PIDSALTED)
	c.Assert(blindProof.GetCa().GetSignature(), qt.Not(qt.HasLen), 0)
}

// TestCSPMisconfiguredElectionRefused records a V3 question whose census root is not its election
// key's: sign and sign-batch refuse it as election_misconfigured without spending the slot, so the
// voter signs once the root is corrected.
func TestCSPMisconfiguredElectionRefused(t *testing.T) {
	c := qt.New(t)
	token := testCreateUser(t, "adminpassword123")
	orgAddress := testCreateProvisionedOrganization(t, token)
	members := postOrgMembers(t, token, orgAddress, newOrgMembers(1)...)
	req := twoQuestionCSPRequest(orgAddress, members)
	req.Questions = req.Questions[:1]
	pid := requestAndParse[apicommon.CreateVotingProcessResponse](
		t, http.MethodPost, token, req, processesCreateEndpoint).ProcessID
	vp, questions, _ := loadProcess(c, pid)
	c.Assert(questions, qt.HasLen, 1)
	election := internal.HexBytes(util.RandomBytes(types.ProcessIDsize))
	_, wrongRoot, err := testCSP.ElectionCensus(bson.NewObjectID(), false)
	c.Assert(err, qt.IsNil)
	setRoot := func(root internal.HexBytes) {
		c.Assert(testDB.SetQuestionPublished(db.QuestionPublishedParams{
			ID: questions[0].ID, UpstreamID: election, Status: db.QuestionStatusReady,
			CensusOrigin: electionkey.OriginECDSAName, CensusRoot: root,
		}), qt.IsNil)
	}
	c.Assert(testDB.MarkVotingProcessMined(vp.ID), qt.IsNil)
	setRoot(wrongRoot)
	c.Assert(testDB.SetVotingProcessPublished(vp.ID, "", time.Now()), qt.IsNil)

	tok := authProcessCSP(t, pid, &handlers.AuthRequest{
		Name: members[0].Name, Surname: members[0].Surname, Email: members[0].Email,
	})
	address := internal.HexBytes(util.RandomBytes(common.AddressLength))
	signReq := &handlers.SignRequest{
		ProofTypes: testProofTypes, AuthToken: tok, ProcessID: election, Payload: hex.EncodeToString(address),
	}
	requestAndAssertError(errors.ErrCSPElectionMisconfigured, t, http.MethodPost, "", signReq, "processes", pid, "sign")
	batch := requestAndParse[handlers.SignBatchResponse](t, http.MethodPost, "", &handlers.SignBatchRequest{
		ProofTypes: testProofTypes, AuthToken: tok,
		Ballots: []handlers.SignBatchBallot{{UpstreamID: election, Address: address}},
	}, "processes", pid, "sign-batch")
	c.Assert(batch.Signatures, qt.HasLen, 1)
	c.Assert(batch.Signatures[0].Code, qt.Equals, "election_misconfigured")

	_, root, err := testCSP.ElectionCensus(questions[0].ID, false)
	c.Assert(err, qt.IsNil)
	setRoot(root)
	signature := testCSPSignProof(t, pid, signReq, models.ProofCA_ECDSA)
	c.Assert(signature, qt.HasLen, 65)
}
