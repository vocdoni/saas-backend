package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"testing"

	qt "github.com/frankban/quicktest"
	"github.com/vocdoni/saas-backend/account"
	"github.com/vocdoni/saas-backend/api/apicommon"
	"github.com/vocdoni/saas-backend/db"
	"github.com/vocdoni/saas-backend/errors"
	"github.com/vocdoni/saas-backend/internal"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.vocdoni.io/proto/build/go/models"
)

// TestStatusChangeSlots pins the per-process cap of pending status changes: up to
// maxPendingStatusChanges are taken, one more is refused, a release frees exactly one slot however
// often it is called, and processes do not share slots.
func TestStatusChangeSlots(t *testing.T) {
	c := qt.New(t)
	var slots statusChangeSlots
	pid, other := bson.NewObjectID(), bson.NewObjectID()

	releases := make([]func(), 0, maxPendingStatusChanges)
	for range maxPendingStatusChanges {
		release, ok := slots.acquire(pid)
		c.Assert(ok, qt.IsTrue)
		releases = append(releases, release)
	}
	_, ok := slots.acquire(pid)
	c.Assert(ok, qt.IsFalse)
	otherRelease, ok := slots.acquire(other)
	c.Assert(ok, qt.IsTrue)
	otherRelease()

	releases[0]()
	releases[0]()
	again, ok := slots.acquire(pid)
	c.Assert(ok, qt.IsTrue)
	_, ok = slots.acquire(pid)
	c.Assert(ok, qt.IsFalse)

	again()
	for _, release := range releases[1:] {
		release()
	}
	c.Assert(slots.inUse, qt.HasLen, 0)
}

// TestQueuedStatusChangeFreesItsSlot pins that a queued status change frees its process slot and
// the organization's tx lock on every outcome that does not reach the chain (all no-op after the
// wait, a target deleted or terminal meanwhile, a full tx queue) and once a submitted job is
// recorded.
func TestQueuedStatusChangeFreesItsSlot(t *testing.T) {
	c := qt.New(t)
	token := testCreateUser(t, "statusslots12345")
	orgAddress := testCreateOrganization(t, token)
	ids := memberIDs(postOrgMembers(t, token, orgAddress, newOrgMembers(2)...))
	created := requestAndParse[apicommon.CreateVotingProcessResponse](
		t, http.MethodPost, token, newVotingProcessRequest(orgAddress, ids), processesCreateEndpoint,
	)
	oid := objectID(c, created.ProcessID)
	_, questions, err := testDB.ProcessWithQuestions(oid)
	c.Assert(err, qt.IsNil)
	c.Assert(questions, qt.HasLen, 2)
	for i := range questions {
		c.Assert(testDB.SetQuestionPublished(
			questions[i].ID, internal.HexBytes(randomProcessID()), "url", db.QuestionStatusReady,
		), qt.IsNil)
	}
	org, err := testDB.Organization(orgAddress)
	c.Assert(err, qt.IsNil)
	signer, err := account.OrganizationSigner(testAPI.secret, org.SignerSeedValue(), org.Nonce)
	c.Assert(err, qt.IsNil)

	// run drives one accepted status change on an API with its own locks, slots and tx queue,
	// and checks that its slot and the lock are free once it returns
	run := func(q *txQueue, targets []db.VotingProcessQuestion, status models.ProcessStatus) apicommon.JobResponse {
		a := &API{
			db: testDB, account: testAPI.account,
			orgTxLocks: newOrgTxMutex(), heldTxJobs: newHeldTxJobs(), orgTxQueue: q,
		}
		release, ok := a.statusChangeSlots.acquire(oid)
		c.Assert(ok, qt.IsTrue)
		jobID, err := apicommon.NewJobID()
		c.Assert(err, qt.IsNil)
		c.Assert(testDB.CreateTxJob(jobID, db.JobTypeSetProcessStatus, orgAddress), qt.IsNil)
		a.runQueuedStatusChange(&queuedStatusChange{
			jobID: jobID, targets: targets, status: status, orgSigner: signer,
			waiter: a.orgTxLocks.enqueue(orgAddress), release: release,
		})
		job := pollJob(t, jobID)
		a.statusChangeSlots.mu.Lock()
		c.Assert(a.statusChangeSlots.inUse, qt.HasLen, 0)
		a.statusChangeSlots.mu.Unlock()
		l, ok := a.orgTxLocks.tryLock(orgAddress)
		c.Assert(ok, qt.IsTrue)
		l.Unlock()
		return job
	}
	full := func() *txQueue { return &txQueue{tasks: make(chan txTask)} }

	// everything already in the requested status: a completed job of no-ops, queue untouched
	job := run(full(), questions, models.ProcessStatus_READY)
	c.Assert(job.Status, qt.Equals, db.JobStatusCompleted)
	c.Assert(job.Result.Questions, qt.HasLen, 2)
	for _, entry := range job.Result.Questions {
		c.Assert(entry.NoOp, qt.IsTrue)
	}

	// a target deleted and one now terminal: both entries fail, nothing is submitted
	c.Assert(testDB.SetQuestionStatus(questions[1].ID, db.QuestionStatusEnded), qt.IsNil)
	ghost := questions[0]
	ghost.ID = bson.NewObjectID()
	job = run(full(), []db.VotingProcessQuestion{ghost, questions[1]}, models.ProcessStatus_PAUSED)
	c.Assert(job.Status, qt.Equals, db.JobStatusFailed)
	c.Assert(job.Result.Questions, qt.HasLen, 2)
	c.Assert(job.Result.Questions[0].Error, qt.Equals, "question not found")
	c.Assert(job.Result.Questions[1].Error, qt.Equals, "question is ENDED and cannot change to PAUSED")
	c.Assert(testDB.SetQuestionStatus(questions[1].ID, db.QuestionStatusReady), qt.IsNil)

	// a full tx queue fails the job
	job = run(full(), questions, models.ProcessStatus_PAUSED)
	c.Assert(job.Status, qt.Equals, db.JobStatusFailed)
	c.Assert(job.Errors, qt.DeepEquals, []string{"tx queue full"})

	// a submitted job (rejected by the chain: the election ids are fake) is recorded through the
	// task, and only then is its slot free
	q := &txQueue{tasks: make(chan txTask, 1)}
	go testAPI.txWorker(q)
	defer close(q.tasks)
	job = run(q, questions, models.ProcessStatus_PAUSED)
	c.Assert(job.Status, qt.Equals, db.JobStatusFailed)
	c.Assert(job.Result.Questions, qt.HasLen, 2)
}

// TestStatusChangesQueueForTheOrgLock pins that status changes sent while the organization's tx
// lock is held are accepted (202) and applied in request order once it is released, that one whose
// target became terminal meanwhile records that entry failed, and that a fifth pending change of a
// process is refused with 503 50303 and Retry-After, creating no job.
func TestStatusChangesQueueForTheOrgLock(t *testing.T) {
	c := qt.New(t)
	token := testCreateUser(t, "statusqueue12345")
	orgAddress := testCreateProvisionedOrganization(t, token)
	ids := memberIDs(postOrgMembers(t, token, orgAddress, newOrgMembers(2)...))
	pid, got := publishedProcess(t, token, orgAddress, ids)
	c.Assert(got.Questions, qt.HasLen, 2)
	q0, q1 := got.Questions[0], got.Questions[1]

	enqueue := func(q db.VotingProcessQuestion, status string) string {
		enq := requestAndParseWithAssertCode[apicommon.EnqueuedResponse](http.StatusAccepted, t, http.MethodPut,
			token, &apicommon.SetProcessStatusRequest{Status: status}, "processes", pid, "questions", q.ID.Hex(), "status")
		return enq.JobID
	}
	assertPending := func(jobID string) {
		js := requestAndParse[apicommon.JobResponse](t, http.MethodGet, "", nil, "jobs", jobID)
		c.Assert(js.Status, qt.Equals, db.JobStatusPending)
	}

	// two changes sent while the lock is held both wait; ending first would leave the pause failed
	// on a terminal question, so both completing proves request order
	held := testAPI.orgTxLocks.lock(orgAddress)
	defer held.Unlock()
	pause := enqueue(q0, "paused")
	end := enqueue(q0, "ended")
	assertPending(pause)
	assertPending(end)
	held.Unlock()
	for _, jobID := range []string{pause, end} {
		job := pollJob(t, jobID)
		c.Assert(job.Status, qt.Equals, db.JobStatusCompleted, qt.Commentf("job errors: %v", job.Errors))
	}

	// a target that became terminal while the change waited is re-validated at its turn
	held = testAPI.orgTxLocks.lock(orgAddress)
	defer held.Unlock()
	stale := enqueue(q1, "paused")
	c.Assert(testDB.SetQuestionStatus(q1.ID, db.QuestionStatusEnded), qt.IsNil)
	held.Unlock()
	job := pollJob(t, stale)
	c.Assert(job.Status, qt.Equals, db.JobStatusFailed)
	c.Assert(job.Result.Questions, qt.HasLen, 1)
	c.Assert(job.Result.Questions[0].Error, qt.Equals, "question is ENDED and cannot change to PAUSED")
	// nothing was sent: the election is still READY on chain
	c.Assert(testDB.SetQuestionStatus(q1.ID, db.QuestionStatusReady), qt.IsNil)

	// a fifth pending change of the process is refused with nothing created
	held = testAPI.orgTxLocks.lock(orgAddress)
	defer held.Unlock()
	pending := make([]string, 0, maxPendingStatusChanges)
	for range maxPendingStatusChanges {
		pending = append(pending, enqueue(q1, "paused"))
	}
	before, _, err := testDB.Jobs(orgAddress, 1, 1, nil)
	c.Assert(err, qt.IsNil)
	body, err := json.Marshal(&apicommon.SetProcessStatusRequest{Status: "paused"})
	c.Assert(err, qt.IsNil)
	req, err := http.NewRequest(http.MethodPut,
		testURL("/processes/"+pid+"/questions/"+q1.ID.Hex()+"/status"), bytes.NewReader(body))
	c.Assert(err, qt.IsNil)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	c.Assert(err, qt.IsNil)
	defer func() { _ = resp.Body.Close() }()
	c.Assert(resp.StatusCode, qt.Equals, http.StatusServiceUnavailable)
	c.Assert(resp.Header.Get("Retry-After"), qt.Equals, "10")
	var refused errors.Error
	c.Assert(json.NewDecoder(resp.Body).Decode(&refused), qt.IsNil)
	c.Assert(refused.Code, qt.Equals, errors.ErrOrgTxBusy.Code)
	after, _, err := testDB.Jobs(orgAddress, 1, 1, nil)
	c.Assert(err, qt.IsNil)
	c.Assert(after, qt.Equals, before)

	// once released the first pauses the question and the rest find it paused: every slot is free
	held.Unlock()
	for i, jobID := range pending {
		job := pollJob(t, jobID)
		c.Assert(job.Status, qt.Equals, db.JobStatusCompleted, qt.Commentf("job errors: %v", job.Errors))
		c.Assert(job.Result.Questions[0].NoOp, qt.Equals, i > 0)
	}

	// a change that matches the stored status still queues behind a pending one that is about to
	// move it: resume then pause must end paused, not be answered as a no-op and then resumed
	held = testAPI.orgTxLocks.lock(orgAddress)
	defer held.Unlock()
	resume := enqueue(q1, "ready")
	repause := enqueue(q1, "paused")
	assertPending(repause)
	held.Unlock()
	for _, jobID := range []string{resume, repause} {
		job := pollJob(t, jobID)
		c.Assert(job.Status, qt.Equals, db.JobStatusCompleted, qt.Commentf("job errors: %v", job.Errors))
		c.Assert(job.Result.Questions[0].NoOp, qt.IsFalse)
	}
	stored, err := testDB.Question(q1.ID)
	c.Assert(err, qt.IsNil)
	c.Assert(stored.Status, qt.Equals, db.QuestionStatusPaused)
	testAPI.statusChangeSlots.mu.Lock()
	c.Assert(testAPI.statusChangeSlots.inUse[objectID(c, pid)], qt.Equals, 0)
	testAPI.statusChangeSlots.mu.Unlock()
}
