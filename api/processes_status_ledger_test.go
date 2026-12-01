package api

import (
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/vocdoni/saas-backend/api/apicommon"
	"github.com/vocdoni/saas-backend/db"
	"github.com/vocdoni/saas-backend/internal"
)

// TestStatusChangeThroughLedger checks against the chain that a status change over 3 questions
// goes out as one batch and its job completes once mined, and that a change of a question whose
// previous one is not mined yet answers 409 and sends nothing, then applies when sent again.
func TestStatusChangeThroughLedger(t *testing.T) {
	c := qt.New(t)
	token := testCreateUser(t, "statusledger1234")
	orgAddress := testCreateProvisionedOrganization(t, token)
	ids := memberIDs(postOrgMembers(t, token, orgAddress, newOrgMembers(2)...))
	req := newVotingProcessRequest(orgAddress, ids)
	req.StartDate = "" // start now, so a status change applies
	q3 := req.Questions[0]
	q3.Title = db.MultiLangString{"default": "Q3"}
	req.Questions = append(req.Questions, q3)
	created := requestAndParse[apicommon.CreateVotingProcessResponse](t, http.MethodPost, token, req, processesCreateEndpoint)
	pid := created.ProcessID
	job := enqueueAndPollJob(t, http.MethodPost, token, nil, "processes", pid, "publish")
	c.Assert(job.Status, qt.Equals, db.JobStatusCompleted, qt.Commentf("publish job error: %s", job.Errors))

	pause := requestAndParseWithAssertCode[apicommon.EnqueuedResponse](http.StatusAccepted, t, http.MethodPut, token,
		&apicommon.SetQuestionsStatusRequest{Status: "paused"}, "processes", pid, "questions", "status")
	// one batch: three records at consecutive nonces, all sent at the same height
	recs, err := testDB.OrgTxsByJob(pause.JobID)
	c.Assert(err, qt.IsNil)
	c.Assert(recs, qt.HasLen, 3)
	for i := range recs {
		c.Assert(recs[i].Nonce, qt.Equals, recs[0].Nonce+uint32(i))
		c.Assert(recs[i].SubmittedHeight, qt.Equals, recs[0].SubmittedHeight)
	}

	// the resume cannot go behind the unmined pause: refused before anything is sent
	requestAndAssertCode(http.StatusConflict, t, http.MethodPut, token,
		&apicommon.SetQuestionsStatusRequest{Status: "ready"}, "processes", pid, "questions", "status")
	floor, err := testDB.OrgTxNonceFloor(orgAddress)
	c.Assert(err, qt.IsNil)
	c.Assert(floor, qt.Equals, recs[2].Nonce+1)

	job = pollJob(t, pause.JobID)
	c.Assert(job.Status, qt.Equals, db.JobStatusCompleted, qt.Commentf("job error: %s", job.Errors))
	c.Assert(job.Result.Questions, qt.HasLen, 3)
	for _, entry := range job.Result.Questions {
		c.Assert(entry.Status, qt.Equals, db.JobStatusCompleted)
	}

	job = enqueueAndPollJob(t, http.MethodPut, token,
		&apicommon.SetQuestionsStatusRequest{Status: "ready"}, "processes", pid, "questions", "status")
	c.Assert(job.Status, qt.Equals, db.JobStatusCompleted, qt.Commentf("job error: %s", job.Errors))
	_, questions, err := testDB.ProcessWithQuestions(objectID(c, pid))
	c.Assert(err, qt.IsNil)
	for i := range questions {
		c.Assert(questions[i].Status, qt.Equals, db.QuestionStatusReady)
	}
}

// TestPublishAndEndDateDuringStatusChange: the lookup seam holds a status change of one process live,
// and a publish and an end date change of other processes of the organization are still accepted,
// not answered 503, and complete.
func TestPublishAndEndDateDuringStatusChange(t *testing.T) {
	c := qt.New(t)
	token := testCreateUser(t, "statusinflight12")
	orgAddress := testCreateProvisionedOrganization(t, token)
	ids := memberIDs(postOrgMembers(t, token, orgAddress, newOrgMembers(2)...))
	pausing, _ := publishedProcess(t, token, orgAddress, ids)
	extending, _ := publishedProcess(t, token, orgAddress, ids)
	draft := requestAndParse[apicommon.CreateVotingProcessResponse](
		t, http.MethodPost, token, newVotingProcessRequest(orgAddress, ids), processesCreateEndpoint).ProcessID
	vp, err := testDB.VotingProcess(objectID(c, extending))
	c.Assert(err, qt.IsNil)

	var mu sync.Mutex
	var held map[string]bool // nil: hold every lookup
	hold := func(hash internal.HexBytes) error {
		mu.Lock()
		defer mu.Unlock()
		if held == nil || held[hash.String()] {
			return fmt.Errorf("held by the test")
		}
		return nil
	}
	testAPI.ledgerTxMinedFault.Store(&hold)
	t.Cleanup(func() { testAPI.ledgerTxMinedFault.Store(nil) })

	pause := requestAndParseWithAssertCode[apicommon.EnqueuedResponse](http.StatusAccepted, t, http.MethodPut, token,
		&apicommon.SetQuestionsStatusRequest{Status: "paused"}, "processes", pausing, "questions", "status")
	recs, err := testDB.OrgTxsByJob(pause.JobID)
	c.Assert(err, qt.IsNil)
	mu.Lock()
	held = map[string]bool{}
	for i := range recs {
		for _, h := range recs[i].Hashes {
			held[h.String()] = true
		}
	}
	mu.Unlock()

	var jobs []string
	for _, req := range []struct {
		method string
		body   any
		path   []string
	}{
		{http.MethodPut, endDateBody(vp.EndDate.Add(24 * time.Hour)), []string{"processes", extending, "endDate"}},
		{http.MethodPost, nil, []string{"processes", draft, "publish"}},
	} {
		enq := requestAndParseWithAssertCode[apicommon.EnqueuedResponse](
			http.StatusAccepted, t, req.method, token, req.body, req.path...)
		jobs = append(jobs, enq.JobID)
	}
	for _, id := range jobs {
		job := pollJob(t, id)
		c.Assert(job.Status, qt.Equals, db.JobStatusCompleted, qt.Commentf("job %s error: %s", id, job.Errors))
	}

	// the pause is still in flight while the others completed
	recs, err = testDB.OrgTxsByJob(pause.JobID)
	c.Assert(err, qt.IsNil)
	for i := range recs {
		c.Assert(recs[i].State, qt.Equals, db.OrgTxLive)
	}
	testAPI.ledgerTxMinedFault.Store(nil)
	job := pollJob(t, pause.JobID)
	c.Assert(job.Status, qt.Equals, db.JobStatusCompleted, qt.Commentf("pause job error: %s", job.Errors))
}
