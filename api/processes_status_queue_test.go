package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	qt "github.com/frankban/quicktest"
	"github.com/vocdoni/saas-backend/account"
	"github.com/vocdoni/saas-backend/api/apicommon"
	"github.com/vocdoni/saas-backend/db"
	"github.com/vocdoni/saas-backend/errors"
	"github.com/vocdoni/saas-backend/internal"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.vocdoni.io/proto/build/go/models"
)

// TestStatusChangeSlots pins the caps of pending status changes: up to maxPendingStatusChanges
// per process and maxPendingOrgStatusChanges per organization are taken, one more is refused with
// the cap's error, a no-op change takes at most one extra slot past a full process cap but none past
// the organization's, a release frees exactly the slots it took however often it is called, and
// processes and organizations do not share slots.
func TestStatusChangeSlots(t *testing.T) {
	c := qt.New(t)
	var slots statusChangeSlots
	org, otherOrg := common.Address{1}, common.Address{2}
	pid, other := bson.NewObjectID(), bson.NewObjectID()

	releases := make([]func(), 0, maxPendingOrgStatusChanges)
	for range maxPendingStatusChanges {
		release, _ := slots.acquire(pid, org, false)
		c.Assert(release, qt.Not(qt.IsNil))
		releases = append(releases, release)
	}
	_, refused := slots.acquire(pid, org, false)
	c.Assert(refused, qt.Equals, &errProcessStatusChangesFull)
	otherRelease, _ := slots.acquire(other, otherOrg, false)
	c.Assert(otherRelease, qt.Not(qt.IsNil))
	otherRelease()

	releases[0]()
	releases[0]()
	again, _ := slots.acquire(pid, org, false)
	c.Assert(again, qt.Not(qt.IsNil))
	_, refused = slots.acquire(pid, org, false)
	c.Assert(refused, qt.Equals, &errProcessStatusChangesFull)
	releases[0] = again

	// one no-op change gets past the full process cap, a second one does not
	noOp, _ := slots.acquire(pid, org, true)
	c.Assert(noOp, qt.Not(qt.IsNil))
	c.Assert(slots.pending(pid), qt.Equals, maxPendingStatusChanges+1)
	_, refused = slots.acquire(pid, org, true)
	c.Assert(refused, qt.Equals, &errProcessStatusChangesFull)
	// its release frees the extra slot, not a regular one; a second call frees nothing
	noOp()
	noOp()
	c.Assert(slots.extraNoOp, qt.HasLen, 0)
	c.Assert(slots.inUse[pid], qt.Equals, maxPendingStatusChanges)
	c.Assert(slots.orgInUse[org], qt.Equals, maxPendingStatusChanges)
	noOp, _ = slots.acquire(pid, org, true)
	c.Assert(noOp, qt.Not(qt.IsNil))
	releases = append(releases, noOp)

	// and not past the organization's cap
	for len(releases) < maxPendingOrgStatusChanges {
		release, _ := slots.acquire(other, org, false)
		c.Assert(release, qt.Not(qt.IsNil))
		releases = append(releases, release)
	}
	_, refused = slots.acquire(bson.NewObjectID(), org, false)
	c.Assert(refused, qt.Equals, &errOrgStatusChangesFull)
	// the extra no-op slot is free again, but the organization's cap still refuses it
	noOp()
	release, _ := slots.acquire(other, org, false)
	c.Assert(release, qt.Not(qt.IsNil))
	releases = append(releases, release)
	_, refused = slots.acquire(pid, org, true)
	c.Assert(refused, qt.Equals, &errOrgStatusChangesFull)
	otherRelease, _ = slots.acquire(bson.NewObjectID(), otherOrg, false)
	c.Assert(otherRelease, qt.Not(qt.IsNil))
	otherRelease()

	for _, release := range releases {
		release()
	}
	c.Assert(slots.inUse, qt.HasLen, 0)
	c.Assert(slots.extraNoOp, qt.HasLen, 0)
	c.Assert(slots.orgInUse, qt.HasLen, 0)
}

// TestRetryEnqueue pins that a status change whose turn finds the tx queue full tries again
// statusChangeEnqueueRetries times before giving up, and stops at the first success.
func TestRetryEnqueue(t *testing.T) {
	c := qt.New(t)
	calls := 0
	c.Assert(retryEnqueue(3, time.Millisecond, func() bool { calls++; return calls == 3 }), qt.IsTrue)
	c.Assert(calls, qt.Equals, 3)

	calls = 0
	c.Assert(retryEnqueue(3, time.Millisecond, func() bool { calls++; return false }), qt.IsFalse)
	c.Assert(calls, qt.Equals, statusChangeEnqueueRetries+1)
}

// fakePublishedProcess creates a two-question process and marks its questions published READY
// under random election ids, so status changes are accepted but the chain rejects their txs.
func fakePublishedProcess(
	t *testing.T, token string, orgAddress common.Address, ids []string,
) (bson.ObjectID, []db.VotingProcessQuestion) {
	t.Helper()
	c := qt.New(t)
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
		questions[i].Status = db.QuestionStatusReady
	}
	return oid, questions
}

// TestQueuedStatusChangeLockWaitGivesUp pins that a status change not served within its lock wait
// submits nothing, fails every entry and frees its slots, leaving the lock to its holder.
func TestQueuedStatusChangeLockWaitGivesUp(t *testing.T) {
	c := qt.New(t)
	token := testCreateUser(t, "statuswait12345")
	orgAddress := testCreateOrganization(t, token)
	ids := memberIDs(postOrgMembers(t, token, orgAddress, newOrgMembers(2)...))
	oid, questions := fakePublishedProcess(t, token, orgAddress, ids)
	a := &API{db: testDB, orgTxLocks: newOrgTxMutex(), heldTxJobs: newHeldTxJobs()}
	held := a.orgTxLocks.lock(orgAddress)
	release, _ := a.statusChangeSlots.acquire(oid, orgAddress, false)
	c.Assert(release, qt.Not(qt.IsNil))
	jobID, err := apicommon.NewJobID()
	c.Assert(err, qt.IsNil)
	c.Assert(testDB.CreateTxJob(jobID, db.JobTypeSetProcessStatus, orgAddress), qt.IsNil)
	a.runQueuedStatusChange(&queuedStatusChange{
		jobID: jobID, targets: questions, status: models.ProcessStatus_PAUSED, org: orgAddress,
		waiter: a.orgTxLocks.enqueueStatusChange(orgAddress), release: release, lockWait: 10 * time.Millisecond,
	})
	job := pollJob(t, jobID)
	c.Assert(job.Status, qt.Equals, db.JobStatusFailed)
	c.Assert(job.Result.Questions, qt.HasLen, 2)
	for _, entry := range job.Result.Questions {
		c.Assert(entry.Status, qt.Equals, db.JobStatusFailed)
		c.Assert(entry.Error, qt.Equals, "organization busy for too long, try again")
	}
	a.statusChangeSlots.mu.Lock()
	c.Assert(a.statusChangeSlots.inUse, qt.HasLen, 0)
	c.Assert(a.statusChangeSlots.orgInUse, qt.HasLen, 0)
	a.statusChangeSlots.mu.Unlock()
	c.Assert(a.orgTxLocks.queue(orgAddress).waiters, qt.HasLen, 0)
	held.Unlock()
	l, ok := a.orgTxLocks.tryLock(orgAddress)
	c.Assert(ok, qt.IsTrue)
	l.Unlock()
}

// TestQueuedStatusChangeFreesItsSlot pins that a queued status change frees its process slot and
// the organization's tx lock on every outcome that does not reach the chain (all no-op after the
// wait, a target deleted or terminal meanwhile, a requester without a role anymore, a full tx
// queue) and once a submitted job is recorded.
func TestQueuedStatusChangeFreesItsSlot(t *testing.T) {
	c := qt.New(t)
	token := testCreateUser(t, "statusslots12345")
	orgAddress := testCreateOrganization(t, token)
	ids := memberIDs(postOrgMembers(t, token, orgAddress, newOrgMembers(2)...))
	oid, questions := fakePublishedProcess(t, token, orgAddress, ids)
	org, err := testDB.Organization(orgAddress)
	c.Assert(err, qt.IsNil)
	signer, err := account.OrganizationSigner(testAPI.secret, org.SignerSeedValue(), org.Nonce)
	c.Assert(err, qt.IsNil)
	requester := requestAndParse[apicommon.UserInfo](t, http.MethodGet, token, nil, usersMeEndpoint).ID

	// run drives one accepted status change on an API with its own locks, slots and tx queue,
	// and checks that its slot and the lock are free once it returns
	run := func(q *txQueue, targets []db.VotingProcessQuestion, status models.ProcessStatus) apicommon.JobResponse {
		a := &API{
			db: testDB, account: testAPI.account,
			orgTxLocks: newOrgTxMutex(), heldTxJobs: newHeldTxJobs(), orgTxQueue: q,
		}
		release, _ := a.statusChangeSlots.acquire(oid, orgAddress, false)
		c.Assert(release, qt.Not(qt.IsNil))
		jobID, err := apicommon.NewJobID()
		c.Assert(err, qt.IsNil)
		c.Assert(testDB.CreateTxJob(jobID, db.JobTypeSetProcessStatus, orgAddress), qt.IsNil)
		a.runQueuedStatusChange(&queuedStatusChange{
			jobID: jobID, targets: targets, status: status, statusRequester: statusRequester{userID: requester},
			org: orgAddress, orgSigner: signer,
			waiter: a.orgTxLocks.enqueueStatusChange(orgAddress), release: release, backoff: time.Millisecond, lockWait: time.Minute,
		})
		job := pollJob(t, jobID)
		a.statusChangeSlots.mu.Lock()
		c.Assert(a.statusChangeSlots.inUse, qt.HasLen, 0)
		c.Assert(a.statusChangeSlots.orgInUse, qt.HasLen, 0)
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

	// a target now on another election, or a process gone: those entries fail, nothing is submitted
	moved := slices.Clone(questions)
	moved[0].UpstreamID = internal.HexBytes(randomProcessID())
	job = run(full(), moved, models.ProcessStatus_PAUSED)
	c.Assert(job.Status, qt.Equals, db.JobStatusFailed)
	c.Assert(job.Result.Questions[0].Error, qt.Equals, "question changed")
	c.Assert(job.Result.Questions[1].Error, qt.Equals, "tx queue full")
	orphans := slices.Clone(questions)
	for i := range orphans {
		orphans[i].ProcessID = bson.NewObjectID()
	}
	job = run(full(), orphans, models.ProcessStatus_PAUSED)
	c.Assert(job.Status, qt.Equals, db.JobStatusFailed)
	for _, entry := range job.Result.Questions {
		c.Assert(entry.Error, qt.Equals, "process not found")
	}

	// a requester who is no longer a manager or admin: every entry fails, nothing is submitted
	c.Assert(testDB.UpdateOrganizationUserRole(orgAddress, requester, db.ViewerRole), qt.IsNil)
	job = run(full(), questions, models.ProcessStatus_PAUSED)
	c.Assert(job.Status, qt.Equals, db.JobStatusFailed)
	c.Assert(job.Errors, qt.DeepEquals, []string{"not authorized anymore"})
	c.Assert(job.Result.Questions, qt.HasLen, 2)
	for _, entry := range job.Result.Questions {
		c.Assert(entry.Error, qt.Equals, "not authorized anymore")
	}
	c.Assert(testDB.UpdateOrganizationUserRole(orgAddress, requester, db.AdminRole), qt.IsNil)

	// a tx queue still full after the retries fails the job
	job = run(full(), questions, models.ProcessStatus_PAUSED)
	c.Assert(job.Status, qt.Equals, db.JobStatusFailed)
	c.Assert(job.Errors, qt.DeepEquals, []string{"tx queue full"})
	c.Assert(job.Result.Questions, qt.HasLen, 2)
	for _, entry := range job.Result.Questions {
		c.Assert(entry.Status, qt.Equals, db.JobStatusFailed)
		c.Assert(entry.Error, qt.Equals, "tx queue full")
	}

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
// target became terminal meanwhile records that entry failed, that a fifth pending change of a
// process is refused with 503 50303 and Retry-After, creating no job, and that one whose requester
// lost their role meanwhile fails unsent.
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

	// a requester whose role is revoked while the change waits gets it failed at its turn, unsent
	held = testAPI.orgTxLocks.lock(orgAddress)
	defer held.Unlock()
	revoked := enqueue(q1, "ready")
	requester := requestAndParse[apicommon.UserInfo](t, http.MethodGet, token, nil, usersMeEndpoint).ID
	c.Assert(testDB.UpdateOrganizationUserRole(orgAddress, requester, db.ViewerRole), qt.IsNil)
	held.Unlock()
	job = pollJob(t, revoked)
	c.Assert(job.Status, qt.Equals, db.JobStatusFailed)
	c.Assert(job.Result.Questions, qt.HasLen, 1)
	c.Assert(job.Result.Questions[0].Error, qt.Equals, "not authorized anymore")
	stored, err = testDB.Question(q1.ID)
	c.Assert(err, qt.IsNil)
	c.Assert(stored.Status, qt.Equals, db.QuestionStatusPaused)
	testAPI.statusChangeSlots.mu.Lock()
	c.Assert(testAPI.statusChangeSlots.inUse[objectID(c, pid)], qt.Equals, 0)
	testAPI.statusChangeSlots.mu.Unlock()
}

// TestStatusChangeOrgCap pins the per-organization cap of pending status changes: a no-op change
// of a process at its own cap is still accepted, and once maxPendingOrgStatusChanges of the
// organization are pending, any further queued one, of any process and even a no-op, gets 503 50303.
func TestStatusChangeOrgCap(t *testing.T) {
	c := qt.New(t)
	token := testCreateUser(t, "statusorgcap1234")
	orgAddress := testCreateOrganization(t, token)
	ids := memberIDs(postOrgMembers(t, token, orgAddress, newOrgMembers(2)...))
	pids := make([]bson.ObjectID, 3)
	qs := make([]db.VotingProcessQuestion, 3)
	for i := range pids {
		var questions []db.VotingProcessQuestion
		pids[i], questions = fakePublishedProcess(t, token, orgAddress, ids)
		qs[i] = questions[0]
	}
	path := func(i int) []string {
		return []string{"processes", pids[i].Hex(), "questions", qs[i].ID.Hex(), "status"}
	}
	enqueue := func(i int, status string) string {
		return requestAndParseWithAssertCode[apicommon.EnqueuedResponse](http.StatusAccepted, t, http.MethodPut,
			token, &apicommon.SetProcessStatusRequest{Status: status}, path(i)...).JobID
	}
	refused := func(i int, status, cause string) {
		e := requestAndExpectError(t, http.MethodPut, token, &apicommon.SetProcessStatusRequest{Status: status}, path(i)...)
		c.Assert(e.Code, qt.Equals, errors.ErrOrgTxBusy.Code)
		c.Assert(e.Error(), qt.Contains, cause)
	}

	held := testAPI.orgTxLocks.lock(orgAddress)
	defer held.Unlock()
	jobs := make([]string, 0, maxPendingOrgStatusChanges)
	for range maxPendingStatusChanges {
		jobs = append(jobs, enqueue(0, "paused"))
	}
	refused(0, "paused", "for this process")
	// the question is READY: resuming it is a no-op here, so the full process cap does not refuse it
	jobs = append(jobs, enqueue(0, "ready"))
	for len(jobs) < maxPendingOrgStatusChanges {
		jobs = append(jobs, enqueue(1, "paused"))
	}
	refused(2, "paused", "for this organization")
	// a no-op behind a pending change of its process queues, so it takes an organization slot too
	refused(0, "ready", "for this organization")

	// once released every change runs (the chain rejects the fake elections) and frees its slots
	held.Unlock()
	for _, jobID := range jobs {
		pollJob(t, jobID)
	}
	testAPI.statusChangeSlots.mu.Lock()
	c.Assert(testAPI.statusChangeSlots.orgInUse[orgAddress], qt.Equals, 0)
	for _, pid := range pids {
		c.Assert(testAPI.statusChangeSlots.inUse[pid], qt.Equals, 0)
	}
	testAPI.statusChangeSlots.mu.Unlock()
}

// TestStatusChangeNoOpRereadsStatus pins that a change found all no-op with nothing pending reads
// the stored statuses again before answering it as done: targets read before an earlier change
// wrote its status and freed its slot must not turn a real change into a completed no-op.
func TestStatusChangeNoOpRereadsStatus(t *testing.T) {
	c := qt.New(t)
	token := testCreateUser(t, "statusreread1234")
	orgAddress := testCreateOrganization(t, token)
	ids := memberIDs(postOrgMembers(t, token, orgAddress, newOrgMembers(2)...))
	oid, questions := fakePublishedProcess(t, token, orgAddress, ids)
	vp, _, err := testDB.ProcessWithQuestions(oid)
	c.Assert(err, qt.IsNil)
	requester := requestAndParse[apicommon.UserInfo](t, http.MethodGet, token, nil, usersMeEndpoint).ID
	// read by enqueueStatusChange below, on this goroutine
	backoff := statusChangeEnqueueBackoff
	statusChangeEnqueueBackoff = time.Millisecond
	defer func() { statusChangeEnqueueBackoff = backoff }()

	// the targets as read at request start say PAUSED; the stored status is READY again
	stale := slices.Clone(questions)
	for i := range stale {
		stale[i].Status = db.QuestionStatusPaused
	}
	a := &API{
		db: testDB, account: testAPI.account, secret: testAPI.secret,
		orgTxLocks: newOrgTxMutex(), heldTxJobs: newHeldTxJobs(), orgTxQueue: &txQueue{tasks: make(chan txTask)},
	}
	w := httptest.NewRecorder()
	a.enqueueStatusChange(w, &statusChangeRequest{
		vp: vp, targets: stale, status: models.ProcessStatus_PAUSED, statusRequester: statusRequester{userID: requester},
	})
	c.Assert(w.Code, qt.Equals, http.StatusAccepted)
	var enq apicommon.EnqueuedResponse
	c.Assert(json.Unmarshal(w.Body.Bytes(), &enq), qt.IsNil)

	// it was queued as a real change (the tx queue is full, so it fails), not recorded as no-ops
	job := pollJob(t, enq.JobID)
	c.Assert(job.Status, qt.Equals, db.JobStatusFailed)
	c.Assert(job.Result.Questions, qt.HasLen, 2)
	for _, entry := range job.Result.Questions {
		c.Assert(entry.NoOp, qt.IsFalse)
		c.Assert(entry.Error, qt.Equals, "tx queue full")
	}

	// a no-op whose target or process is gone at the re-read answers 404, recording no job
	ghost := slices.Clone(questions[:1])
	ghost[0].ID = bson.NewObjectID()
	gone := *vp
	gone.ID = bson.NewObjectID()
	for _, tc := range []struct {
		vp      *db.VotingProcess
		targets []db.VotingProcessQuestion
	}{{vp, ghost}, {&gone, questions}} {
		w = httptest.NewRecorder()
		a.enqueueStatusChange(w, &statusChangeRequest{
			vp: tc.vp, targets: tc.targets, status: models.ProcessStatus_READY, statusRequester: statusRequester{userID: requester},
		})
		c.Assert(w.Code, qt.Equals, http.StatusNotFound)
	}
}

// TestStatusChangeAPIKeyRevokedWhileQueued pins that a change requested with an API key fails
// unsent at its turn when the key was revoked while it waited for the organization's tx lock.
func TestStatusChangeAPIKeyRevokedWhileQueued(t *testing.T) {
	c := qt.New(t)
	token := testCreateUser(t, "statuskeyrevoke1")
	orgAddress := testCreateOrganization(t, token)
	org, err := testDB.Organization(orgAddress)
	c.Assert(err, qt.IsNil)
	org.Integrator = true
	c.Assert(testDB.SetOrganization(org), qt.IsNil)
	key := requestAndParse[apicommon.CreateAPIKeyResponse](t, http.MethodPost, token,
		&apicommon.CreateAPIKeyRequest{Label: "status", Scopes: []string{ScopeVotingWrite}},
		"integrator", "organizations", orgAddress.String(), "apikeys")
	ids := memberIDs(postOrgMembers(t, token, orgAddress, newOrgMembers(2)...))
	oid, questions := fakePublishedProcess(t, token, orgAddress, ids)

	held := testAPI.orgTxLocks.lock(orgAddress)
	defer held.Unlock()
	enq := requestAndParseWithAssertCode[apicommon.EnqueuedResponse](http.StatusAccepted, t, http.MethodPut,
		key.Secret, &apicommon.SetProcessStatusRequest{Status: "paused"},
		"processes", oid.Hex(), "questions", questions[0].ID.Hex(), "status")
	c.Assert(testDB.RevokeAPIKey(orgAddress, key.ID), qt.IsNil)
	held.Unlock()

	job := pollJob(t, enq.JobID)
	c.Assert(job.Status, qt.Equals, db.JobStatusFailed)
	c.Assert(job.Result.Questions, qt.HasLen, 1)
	c.Assert(job.Result.Questions[0].Error, qt.Equals, "not authorized anymore")
	stored, err := testDB.Question(questions[0].ID)
	c.Assert(err, qt.IsNil)
	c.Assert(stored.Status, qt.Equals, db.QuestionStatusReady)
}

// TestStatusChangeSessionRevokedWhileQueued pins that a change requested with a JWT session fails
// unsent at its turn when the session was revoked (a password change) while it waited for the lock.
func TestStatusChangeSessionRevokedWhileQueued(t *testing.T) {
	c := qt.New(t)
	token := testCreateUser(t, "statussession123")
	orgAddress := testCreateOrganization(t, token)
	ids := memberIDs(postOrgMembers(t, token, orgAddress, newOrgMembers(2)...))
	oid, questions := fakePublishedProcess(t, token, orgAddress, ids)
	userID := requestAndParse[apicommon.UserInfo](t, http.MethodGet, token, nil, usersMeEndpoint).ID

	held := testAPI.orgTxLocks.lock(orgAddress)
	defer held.Unlock()
	enq := requestAndParseWithAssertCode[apicommon.EnqueuedResponse](http.StatusAccepted, t, http.MethodPut,
		token, &apicommon.SetProcessStatusRequest{Status: "paused"},
		"processes", oid.Hex(), "questions", questions[0].ID.Hex(), "status")
	c.Assert(testDB.UpdateUserPassword(userID, "rotated"), qt.IsNil) // bumps the session version
	held.Unlock()

	job := pollJob(t, enq.JobID)
	c.Assert(job.Status, qt.Equals, db.JobStatusFailed)
	c.Assert(job.Result.Questions, qt.HasLen, 1)
	c.Assert(job.Result.Questions[0].Error, qt.Equals, "not authorized anymore")
	stored, err := testDB.Question(questions[0].ID)
	c.Assert(err, qt.IsNil)
	c.Assert(stored.Status, qt.Equals, db.QuestionStatusReady)
}
