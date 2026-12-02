package api

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"path"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	qt "github.com/frankban/quicktest"
	"github.com/vocdoni/saas-backend/api/apicommon"
	"github.com/vocdoni/saas-backend/csp/handlers"
	"github.com/vocdoni/saas-backend/db"
	"github.com/vocdoni/saas-backend/errors"
	"github.com/vocdoni/saas-backend/internal"
	"github.com/vocdoni/saas-backend/pricing"
	"go.mongodb.org/mongo-driver/v2/bson"
	dvoteapi "go.vocdoni.io/dvote/api"
	"go.vocdoni.io/dvote/crypto/ethereum"
	"go.vocdoni.io/proto/build/go/models"
)

// parentProcessFixture is a published two-question process whose parent election is under test.
type parentProcessFixture struct {
	token      string
	orgAddress common.Address
	req        *apicommon.CreateVotingProcessRequest
	members    []apicommon.OrgMember
	pid        string
	elections  []internal.HexBytes // question elections, in question order
}

// setupParentProcess publishes a two-question process that commits its metadata hash, with a
// description and an external stream, so its parent election's document has every process-level
// field to carry.
func setupParentProcess(t *testing.T) *parentProcessFixture {
	t.Helper()
	token := testCreateUser(t, "parentpassword123")
	orgAddress := testCreateProvisionedOrganization(t, token)
	members := postOrgMembers(t, token, orgAddress, newOrgMembers(1)...)

	req := minimalVotingProcessRequest(orgAddress)
	req.StartDate = ""
	req.Description = db.MultiLangString{"default": "Yearly assembly", "es": "Asamblea general"}
	req.StreamURI = "https://www.youtube.com/watch?v=dQw4w9WgXcQ"
	req.CommitMetadataHash = true
	req.Census = apicommon.CensusSpec{
		TwoFaFields: db.OrgMemberTwoFaFields{db.OrgMemberTwoFaFieldEmail},
		MemberIDs:   memberIDs(members),
	}
	second := req.Questions[0]
	second.Title = db.MultiLangString{"default": "Q2"}
	req.Questions = append(req.Questions, second)
	// display info of the first question and its first choice, which its document must carry
	req.Questions[0].Metadata = map[string]any{
		"note": "first question",
		"choices": []any{map[string]any{
			"value": 0, "description": map[string]any{"default": "The yes option"}, "extra": "kept verbatim",
		}},
	}
	pid, elections := publishProcessRequest(t, token, req)
	return &parentProcessFixture{
		token: token, orgAddress: orgAddress, req: req, members: members, pid: pid, elections: elections,
	}
}

// assertParentElection checks the parent election of a published process: its document carries
// the process text and media with no questions, its hash is the SHA-256 of the served bytes, the
// chain commits both on a metadata-only election (no census), and every question election is
// linked to it on chain.
func assertParentElection(t *testing.T, f *parentProcessFixture, got *apicommon.VotingProcessResponse) {
	t.Helper()
	c := qt.New(t)
	c.Assert(got.UpstreamID, qt.Not(qt.HasLen), 0)
	for i, q := range got.Questions {
		c.Assert(q.UpstreamID, qt.Not(qt.DeepEquals), got.UpstreamID, qt.Commentf("question %d", i))
		c.Assert(q.ParentUpstreamID, qt.DeepEquals, got.UpstreamID, qt.Commentf("question %d", i))
	}
	c.Assert(got.MetadataURL, qt.Not(qt.Equals), "")
	served, code := testRequest(t, http.MethodGet, "", nil, "storage", path.Base(got.MetadataURL))
	c.Assert(code, qt.Equals, http.StatusOK)
	sum := sha256.Sum256(served)
	c.Assert([]byte(got.MetadataHash), qt.DeepEquals, sum[:])

	var raw map[string]any
	c.Assert(json.Unmarshal(served, &raw), qt.IsNil)
	c.Assert(raw["questions"], qt.DeepEquals, []any{})
	var doc dvoteapi.ElectionMetadata
	c.Assert(json.Unmarshal(served, &doc), qt.IsNil)
	c.Assert(doc.Title, qt.DeepEquals, dvoteapi.LanguageString(f.req.Title))
	c.Assert(doc.Description, qt.DeepEquals, dvoteapi.LanguageString(f.req.Description))
	c.Assert(doc.Media, qt.Equals, dvoteapi.ProcessMedia{StreamURI: f.req.StreamURI})
	c.Assert(doc.Meta, qt.DeepEquals, map[string]any{"processId": got.ID})

	client := testNewVocdoniClient(t)
	election, err := client.Election(got.UpstreamID.Bytes())
	c.Assert(err, qt.IsNil)
	c.Assert(election.MetadataURL, qt.Equals, got.MetadataURL)
	c.Assert([]byte(election.MetadataHash), qt.DeepEquals, sum[:])
	c.Assert([]byte(election.OrganizationID), qt.DeepEquals, f.orgAddress.Bytes())
	c.Assert(election.MetadataOnly, qt.IsTrue)
	c.Assert(election.Census, qt.IsNil)
	c.Assert(election.ParentElectionID, qt.HasLen, 0)
	for i, q := range got.Questions {
		questionElection, err := client.Election(q.UpstreamID.Bytes())
		c.Assert(err, qt.IsNil, qt.Commentf("question %d", i))
		c.Assert(questionElection.MetadataOnly, qt.IsFalse, qt.Commentf("question %d", i))
		c.Assert([]byte(questionElection.ParentElectionID), qt.DeepEquals, got.UpstreamID.Bytes(), qt.Commentf("question %d", i))
	}
}

// TestProcessParentElection checks that publishing a process creates one election per question
// plus its parent election, that the process reads expose the parent's id, metadata URL and hash,
// and that the relay refuses a vote on the parent, which is not a question.
func TestProcessParentElection(t *testing.T) {
	c := qt.New(t)
	f := setupParentProcess(t)

	got := requestAndParse[apicommon.VotingProcessResponse](t, http.MethodGet, f.token, nil, "processes", f.pid)
	c.Assert(got.Questions, qt.HasLen, 2)
	assertParentElection(t, f, &got)

	public := requestAndParse[apicommon.VotingProcessResponse](t, http.MethodGet, "", nil, "processes", f.pid)
	c.Assert(public.UpstreamID, qt.DeepEquals, got.UpstreamID)
	c.Assert(public.MetadataURL, qt.Equals, got.MetadataURL)
	c.Assert(public.MetadataHash, qt.DeepEquals, got.MetadataHash)

	t.Run("question documents carry only the question", func(t *testing.T) {
		for i, q := range got.Questions {
			comment := qt.Commentf("question %d", i)
			served, code := testRequest(t, http.MethodGet, "", nil, "storage", path.Base(q.MetadataURL))
			qt.Assert(t, code, qt.Equals, http.StatusOK, comment)
			var doc dvoteapi.ElectionMetadata
			qt.Assert(t, json.Unmarshal(served, &doc), qt.IsNil, comment)
			qt.Assert(t, doc.Title, qt.DeepEquals, dvoteapi.LanguageString(f.req.Questions[i].Title), comment)
			qt.Assert(t, doc.Media, qt.Equals, dvoteapi.ProcessMedia{}, comment)
			qt.Assert(t, doc.Meta, qt.DeepEquals, map[string]any{"questionId": q.ID.Hex()}, comment)
			qt.Assert(t, doc.Questions, qt.HasLen, 1, comment)
			if i == 0 {
				qt.Assert(t, doc.Questions[0].Meta, qt.DeepEquals, map[string]any{"note": "first question"})
				qt.Assert(t, doc.Questions[0].Choices[0].Meta, qt.DeepEquals, map[string]any{
					"description": map[string]any{"default": "The yes option"}, "extra": "kept verbatim",
				})
				qt.Assert(t, doc.Questions[0].Choices[1].Meta, qt.IsNil)
			} else {
				qt.Assert(t, doc.Questions[0].Meta, qt.IsNil, comment)
			}
		}
	})

	t.Run("vote on the parent election is refused", func(t *testing.T) {
		voter := &ethereum.SignKeys{}
		qt.Assert(t, voter.Generate(), qt.IsNil)
		requestAndAssertError(errors.ErrProcessNotFound, t, http.MethodPost, "",
			&apicommon.RelayVoteRequest{
				TxPayload: testSignVoteTx(t, voter, got.UpstreamID, nil, []byte("[\"1\"]"), nil),
			}, "vote")
	})

	t.Run("ending every question ends the parent election", func(t *testing.T) {
		job := enqueueAndPollJob(t, http.MethodPut, f.token,
			&apicommon.SetQuestionsStatusRequest{Status: db.QuestionStatusEnded}, "processes", f.pid, "questions", "status")
		qt.Assert(t, job.Status, qt.Equals, db.JobStatusCompleted, qt.Commentf("job error: %s", job.Errors))
		waitForElectionStatus(t, got.UpstreamID, "ENDED", "RESULTS")
		for _, election := range f.elections {
			waitForElectionStatus(t, election, "ENDED", "RESULTS")
		}
	})
}

// TestProcessPublishResumesAfterParent puts a process in the state a publish leaves when the parent
// election was mined but the question step failed: the process is not published, so it is hidden
// from the public and the CSP refuses to authenticate voters against it. Publishing again keeps the
// parent, mints only the question elections, linked to it, and only then marks it published.
func TestProcessPublishResumesAfterParent(t *testing.T) {
	c := qt.New(t)
	f := setupParentProcess(t)
	first := requestAndParse[apicommon.VotingProcessResponse](t, http.MethodGet, f.token, nil, "processes", f.pid)

	oid, err := bson.ObjectIDFromHex(f.pid)
	c.Assert(err, qt.IsNil)
	database := testDB.DBClient.Database(testDBName)
	_, err = database.Collection("votingProcesses").UpdateOne(context.Background(),
		bson.M{"_id": oid}, bson.M{"$set": bson.M{"published": false}})
	c.Assert(err, qt.IsNil)
	_, err = database.Collection("processesQuestions").UpdateMany(context.Background(),
		bson.M{"processId": oid}, bson.M{"$unset": bson.M{
			"upstreamId": "", "parentUpstreamId": "", "metadataURL": "", "metadataHash": "", "status": "",
		}})
	c.Assert(err, qt.IsNil)

	requestAndAssertCode(http.StatusNotFound, t, http.MethodGet, "", nil, "processes", f.pid)
	authErr := postProcessAuth0AndExpectError(t, f.pid, &handlers.AuthRequest{Email: f.members[0].Email})
	c.Assert(authErr.Code, qt.Equals, errors.ErrUnauthorized.Code)

	job := enqueueAndPollJob(t, http.MethodPost, f.token, nil, "processes", f.pid, "publish")
	c.Assert(job.Status, qt.Equals, db.JobStatusCompleted, qt.Commentf("job error: %s", job.Errors))

	got := requestAndParse[apicommon.VotingProcessResponse](t, http.MethodGet, "", nil, "processes", f.pid)
	c.Assert(got.Published, qt.IsTrue)
	c.Assert(got.UpstreamID, qt.DeepEquals, first.UpstreamID)
	c.Assert(got.MetadataHash, qt.DeepEquals, first.MetadataHash)
	c.Assert(got.Questions, qt.HasLen, len(f.elections))
	for i, q := range got.Questions {
		c.Assert(q.UpstreamID, qt.Not(qt.HasLen), 0, qt.Commentf("question %d", i))
		c.Assert(q.UpstreamID, qt.Not(qt.DeepEquals), f.elections[i], qt.Commentf("question %d", i))
	}
	assertParentElection(t, f, &got)
}

// TestVoteParentMetadataHash checks that a vote on a question election must attest, as
// parentMetadataHash, the metadata hash its process's parent election commits to: the relay
// refuses a stale or missing one up front, the chain also rejects it when the relay is bypassed, a
// vote attesting the current one is accepted, and the chain refuses any vote on the parent.
func TestVoteParentMetadataHash(t *testing.T) {
	c := qt.New(t)
	f := setupRelayVotingWith(t, 1, optInMetadataHash)
	processID := f.processIDs[0]
	stored := testStoredVoteHashes(t, processID)
	c.Assert(stored.parent, qt.Not(qt.HasLen), 0)
	c.Assert(stored.parent, qt.DeepEquals, testElectionParentMetadataHash(t, f.client, processID))
	// one proof serves every attempt: a vote the chain rejects consumes nothing
	proof := f.proofFor(t, processID)
	vote := []byte("[\"1\"]")

	stale := testVoteHashes{metadata: stored.metadata, parent: internal.RandomBytes(sha256.Size)}
	missing := testVoteHashes{metadata: stored.metadata}
	for name, hashes := range map[string]testVoteHashes{"stale": stale, "missing": missing} {
		t.Run(name+" parent hash is refused by the relay", func(t *testing.T) {
			requestAndAssertError(errors.ErrVoteMetadataChanged, t, http.MethodPost, "",
				&apicommon.RelayVoteRequest{
					TxPayload: testSignVoteTxWithHashes(t, f.voter, processID, proof, vote, nil, hashes),
				}, "vote")
		})
		t.Run(name+" parent hash is rejected by the chain", func(t *testing.T) {
			_, _, err := f.client.SendTx(testSignVoteTxWithHashes(t, f.voter, processID, proof, vote, nil, hashes))
			qt.Assert(t, err, qt.ErrorMatches, `(?s).*parent metadata hash.*`)
		})
	}
	count, err := f.client.ElectionVoteCount(processID.Bytes())
	c.Assert(err, qt.IsNil)
	c.Assert(count, qt.Equals, uint32(0))

	t.Run("a vote on the parent election is rejected by the chain", func(t *testing.T) {
		got := requestAndParse[apicommon.VotingProcessResponse](t, http.MethodGet, f.token, nil, "processes", f.pid)
		_, _, err := f.client.SendTx(testSignVoteTxWithHashes(t, f.voter, got.UpstreamID, proof, vote, nil,
			testVoteHashes{metadata: got.MetadataHash}))
		qt.Assert(t, err, qt.ErrorMatches, `(?s).*metadata-only.*`)
	})

	// the current hashes are accepted
	testRelayVoteRequest(t, f.voter, processID, proof, vote, nil)
}

// TestParentOnlyPublishRefunds: a failed publish whose only election on chain is the unbilled
// parent credits the payer back, while one with a recorded question election keeps the debit.
func TestParentOnlyPublishRefunds(t *testing.T) {
	installFakePaymentGW(t)
	// one user per case: each gets its own integrator wallet
	paidDraftWithParent := func(c *qt.C, user, key string) (common.Address, bson.ObjectID) {
		integratorAddr, _, oid := newFundedManagedDraft(t, testCreateUser(t, user), key)
		vp, err := testDB.VotingProcess(oid)
		c.Assert(err, qt.IsNil)
		org, err := testDB.Organization(vp.OrgAddress)
		c.Assert(err, qt.IsNil)
		owner, claimed, err := testDB.ClaimVotingProcessForPublish(oid, time.Time{})
		c.Assert(err, qt.IsNil)
		c.Assert(claimed, qt.IsTrue)
		c.Assert(testAPI.debitProcessWallet(vp, org, nil), qt.IsNil)
		c.Assert(testDB.MarkVotingProcessMined(oid), qt.IsNil)
		c.Assert(testDB.SetVotingProcessParentPublished(&db.ProcessParentPublication{
			ID: oid, UpstreamID: internal.RandomBytes(32), MetadataURL: "https://saas.test/storage/p.json",
			MetadataHash: internal.RandomBytes(sha256.Size), Status: "READY",
		}), qt.IsNil)
		c.Assert(testDB.ClearVotingProcessPublishing(oid, owner), qt.IsNil)
		c.Assert(walletBalance(c, integratorAddr), qt.Equals, pricing.Cents(100_000-integratorProcessCents))
		return integratorAddr, oid
	}
	reverse := func(c *qt.C, oid bson.ObjectID) {
		owner, claimed, err := testDB.ClaimVotingProcessForPublish(oid, time.Time{})
		c.Assert(err, qt.IsNil)
		c.Assert(claimed, qt.IsTrue)
		c.Assert(testAPI.reversePublishDebit(oid), qt.IsNil)
		c.Assert(testDB.ClearVotingProcessPublishing(oid, owner), qt.IsNil)
	}

	t.Run("parent only", func(t *testing.T) {
		c := qt.New(t)
		integratorAddr, oid := paidDraftWithParent(c, "parentonlyrefund", "prod_test_parent_only_refund")
		reverse(c, oid)
		c.Assert(walletBalance(c, integratorAddr), qt.Equals, pricing.Cents(100_000))
	})

	t.Run("a question election recorded", func(t *testing.T) {
		c := qt.New(t)
		integratorAddr, oid := paidDraftWithParent(c, "parentquestionkept", "prod_test_parent_question_kept")
		questions, err := testDB.QuestionsByProcess(oid)
		c.Assert(err, qt.IsNil)
		_, err = testDB.DBClient.Database(testDBName).Collection("processesQuestions").UpdateOne(context.Background(),
			bson.M{"_id": questions[0].ID}, bson.M{"$set": bson.M{"upstreamId": internal.HexBytes(internal.RandomBytes(32))}})
		c.Assert(err, qt.IsNil)
		reverse(c, oid)
		c.Assert(walletBalance(c, integratorAddr), qt.Equals, pricing.Cents(100_000-integratorProcessCents))
	})
}

// TestProcessPublishAdoptsExpiredParent: a parent election tx the ledger settled expired while it
// mined anyway is adopted by the next publish, which never sends a second parent.
func TestProcessPublishAdoptsExpiredParent(t *testing.T) {
	c := qt.New(t)
	f := setupParentProcess(t)
	first := requestAndParse[apicommon.VotingProcessResponse](t, http.MethodGet, f.token, nil, "processes", f.pid)

	oid, err := bson.ObjectIDFromHex(f.pid)
	c.Assert(err, qt.IsNil)
	database := testDB.DBClient.Database(testDBName)
	parentRecords := bson.M{"questionId": oid, "kind": db.OrgTxParentPublish}
	res, err := database.Collection("orgTxs").UpdateMany(context.Background(), parentRecords,
		bson.M{"$set": bson.M{"state": db.OrgTxDead, "deadReason": db.OrgTxExpired}})
	c.Assert(err, qt.IsNil)
	c.Assert(res.ModifiedCount, qt.Equals, int64(1))
	_, err = database.Collection("votingProcesses").UpdateOne(context.Background(),
		bson.M{"_id": oid}, bson.M{
			"$set":   bson.M{"published": false},
			"$unset": bson.M{"upstreamId": "", "metadataURL": "", "metadataHash": "", "upstreamStatus": ""},
		})
	c.Assert(err, qt.IsNil)
	_, err = database.Collection("processesQuestions").UpdateMany(context.Background(),
		bson.M{"processId": oid}, bson.M{"$unset": bson.M{
			"upstreamId": "", "parentUpstreamId": "", "metadataURL": "", "metadataHash": "", "status": "",
		}})
	c.Assert(err, qt.IsNil)

	job := enqueueAndPollJob(t, http.MethodPost, f.token, nil, "processes", f.pid, "publish")
	c.Assert(job.Status, qt.Equals, db.JobStatusCompleted, qt.Commentf("job error: %s", job.Errors))
	got := requestAndParse[apicommon.VotingProcessResponse](t, http.MethodGet, "", nil, "processes", f.pid)
	c.Assert(got.UpstreamID, qt.DeepEquals, first.UpstreamID)
	n, err := database.Collection("orgTxs").CountDocuments(context.Background(), parentRecords)
	c.Assert(err, qt.IsNil)
	c.Assert(n, qt.Equals, int64(1))
	assertParentElection(t, f, &got)
}

// TestCheckParentMetadataCachesProcess: the votes of one batch read their process once; a cached
// process answers without a database read (this one is not stored at all).
func TestCheckParentMetadataCachesProcess(t *testing.T) {
	c := qt.New(t)
	hash := internal.HexBytes(internal.RandomBytes(sha256.Size))
	vp := &db.VotingProcess{ID: bson.NewObjectID(), MetadataHash: hash}
	q := &db.VotingProcessQuestion{ProcessID: vp.ID, ParentUpstreamID: internal.RandomBytes(32)}
	processes := map[bson.ObjectID]*db.VotingProcess{vp.ID: vp}
	// checkParentMetadata returns a *errors.Error: a nil one must not reach qt.IsNil as a typed nil
	check := func(attested []byte, cache map[bson.ObjectID]*db.VotingProcess) error {
		apiErr := testAPI.checkParentMetadata(q, &models.VoteEnvelope{ParentMetadataHash: attested}, cache)
		if apiErr == nil {
			return nil
		}
		return apiErr
	}
	c.Assert(check(hash, processes), qt.IsNil)
	apiErr := testAPI.checkParentMetadata(q, &models.VoteEnvelope{ParentMetadataHash: []byte{1}}, processes)
	c.Assert(apiErr, qt.Not(qt.IsNil))
	c.Assert(apiErr.Code, qt.Equals, errors.ErrVoteMetadataChanged.Code)
	// without the cache the process is read, and it does not exist
	c.Assert(check(hash, nil), qt.Not(qt.IsNil))
	c.Assert(processes, qt.HasLen, 1)
}

// TestResolveAdoptsMinedParent: a parent election whose tx mined but was never recorded on the
// process is adopted by the resolution a delete or a credit-back runs, not only by a publish.
func TestResolveAdoptsMinedParent(t *testing.T) {
	c := qt.New(t)
	f := setupParentProcess(t)
	first := requestAndParse[apicommon.VotingProcessResponse](t, http.MethodGet, f.token, nil, "processes", f.pid)
	oid, err := bson.ObjectIDFromHex(f.pid)
	c.Assert(err, qt.IsNil)
	_, err = testDB.DBClient.Database(testDBName).Collection("votingProcesses").UpdateOne(context.Background(),
		bson.M{"_id": oid}, bson.M{
			"$set":   bson.M{"published": false, "publishSubmitted": true},
			"$unset": bson.M{"upstreamId": "", "metadataURL": "", "metadataHash": "", "upstreamStatus": ""},
		})
	c.Assert(err, qt.IsNil)

	vp, questions, err := testDB.ProcessWithQuestions(oid)
	c.Assert(err, qt.IsNil)
	res, err := testAPI.resolvePublishTxs(vp, questions)
	c.Assert(err, qt.IsNil)
	c.Assert(res.unresolved, qt.IsFalse)
	stored, err := testDB.VotingProcess(oid)
	c.Assert(err, qt.IsNil)
	c.Assert(stored.UpstreamID, qt.DeepEquals, first.UpstreamID)
	c.Assert(stored.MetadataURL, qt.Equals, first.MetadataURL)
	c.Assert(stored.MetadataHash, qt.DeepEquals, first.MetadataHash)
}
