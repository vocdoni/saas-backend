package api

import (
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/vocdoni/saas-backend/api/apicommon"
	"github.com/vocdoni/saas-backend/db"
)

// TestPublishResubmitsAtSameNonceAfterLostSubmit: after a lost batch answer, the next round re-signs
// each question at its record's nonce (one send each): one election per question, and the nonce
// moves by exactly one tx per question.
func TestPublishResubmitsAtSameNonceAfterLostSubmit(t *testing.T) {
	c := qt.New(t)
	token := testCreateUser(t, "publishlostsubmit")
	orgAddress := testCreateProvisionedOrganization(t, token)
	members := postOrgMembers(t, token, orgAddress, newOrgMembers(2)...)
	created := requestAndParse[apicommon.CreateVotingProcessResponse](
		t, http.MethodPost, token, newVotingProcessRequest(orgAddress, memberIDs(members)), processesCreateEndpoint)
	oid := objectID(c, created.ProcessID)
	startNonce, err := testAPI.account.AccountNonce(orgAddress)
	c.Assert(err, qt.IsNil)

	var submits atomic.Int32
	fault := func() error {
		if submits.Add(1) == 1 {
			return fmt.Errorf("read tcp: connection reset by peer")
		}
		return nil
	}
	testAPI.publishSubmitFault.Store(&fault)
	t.Cleanup(func() { testAPI.publishSubmitFault.Store(nil) })

	job := enqueueAndPollJob(t, http.MethodPost, token, nil, "processes", created.ProcessID, "publish")
	c.Assert(job.Status, qt.Equals, db.JobStatusCompleted, qt.Commentf("publish job error: %s", job.Errors))
	vp, questions, err := testDB.ProcessWithQuestions(oid)
	c.Assert(err, qt.IsNil)
	c.Assert(submits.Load(), qt.Equals, int32(1+len(questions)))
	c.Assert(vp.Published, qt.IsTrue)
	c.Assert(vp.PublishSubmitted, qt.IsFalse)
	for i := range questions {
		c.Assert(questions[i].UpstreamID, qt.Not(qt.HasLen), 0)
		c.Assert(questions[i].PublishTxs, qt.HasLen, 0)
	}
	nonce, err := testAPI.account.AccountNonce(orgAddress)
	c.Assert(err, qt.IsNil)
	c.Assert(nonce, qt.Equals, startNonce+uint32(len(questions)))
	elections, err := testAPI.account.OrgElectionIDs(orgAddress, 0)
	c.Assert(err, qt.IsNil)
	c.Assert(elections, qt.HasLen, len(questions))
}

// TestConcurrentPublishesKeepTheirElections: two publishes of one organization in flight at once
// (each batch sent before either confirms) store, on every question, the election carrying that
// question's metadata URL, never the id the node predicted for another question.
func TestConcurrentPublishesKeepTheirElections(t *testing.T) {
	c := qt.New(t)
	token := testCreateUser(t, "publishconcurrent")
	orgAddress := testCreateProvisionedOrganization(t, token)
	members := postOrgMembers(t, token, orgAddress, newOrgMembers(2)...)
	pids := make([]string, 2)
	for i := range pids {
		pids[i] = requestAndParse[apicommon.CreateVotingProcessResponse](
			t, http.MethodPost, token, newVotingProcessRequest(orgAddress, memberIDs(members)), processesCreateEndpoint).ProcessID
	}

	var sent atomic.Int32
	var timedOut atomic.Bool
	both := make(chan struct{})
	testAPI.publishSubmittedHook = func() {
		if sent.Add(1) == 2 {
			close(both)
		}
		select {
		case <-both:
		case <-time.After(10 * time.Second):
			timedOut.Store(true)
		}
	}
	t.Cleanup(func() { testAPI.publishSubmittedHook = nil })

	jobs := make([]string, len(pids))
	for i, pid := range pids {
		jobs[i] = requestAndParseWithAssertCode[apicommon.EnqueuedResponse](
			http.StatusAccepted, t, http.MethodPost, token, nil, "processes", pid, "publish").JobID
	}
	total := 0
	for i, pid := range pids {
		job := pollJob(t, jobs[i])
		c.Assert(job.Status, qt.Equals, db.JobStatusCompleted, qt.Commentf("publish job error: %s", job.Errors))
		_, questions, err := testDB.ProcessWithQuestions(objectID(c, pid))
		c.Assert(err, qt.IsNil)
		for _, q := range questions {
			c.Assert(q.UpstreamID, qt.Not(qt.HasLen), 0)
			e, err := testAPI.account.Election(q.UpstreamID)
			c.Assert(err, qt.IsNil)
			c.Assert(e.MetadataURL, qt.Equals, q.MetadataURL, qt.Commentf("question %s", q.ID.Hex()))
		}
		total += len(questions)
	}
	c.Assert(timedOut.Load(), qt.IsFalse, qt.Commentf("the two publish batches were not in flight at once"))
	elections, err := testAPI.account.OrgElectionIDs(orgAddress, 0)
	c.Assert(err, qt.IsNil)
	c.Assert(elections, qt.HasLen, total)
}
