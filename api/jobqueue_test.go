package api

import (
	"context"
	stderrors "errors"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	qt "github.com/frankban/quicktest"
	"github.com/vocdoni/saas-backend/db"
	"github.com/vocdoni/saas-backend/errors"
	"github.com/vocdoni/saas-backend/internal"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// TestOrgTxLockBoundedWait pins that a request waiting on a held organization tx lock gives up
// with ErrOrgTxBusy instead of parking indefinitely: a worker legitimately holds the lock through
// tx mining, so a caller must get a prompt 503 (bounded by orgTxLockTimeout and by its own
// context), and acquire immediately once the lock is free.
func TestOrgTxLockBoundedWait(t *testing.T) {
	c := qt.New(t)
	locks := newOrgTxMutex()
	addr := common.Address{0xaa}

	restore := orgTxLockTimeout
	orgTxLockTimeout = 50 * time.Millisecond
	defer func() { orgTxLockTimeout = restore }()

	held := locks.lock(addr)

	// the bounded wait runs out while the worker holds the lock
	start := time.Now()
	_, err := locks.lockCtx(context.Background(), addr)
	c.Assert(err, qt.Not(qt.IsNil))
	var apiErr errors.Error
	c.Assert(stderrors.As(err, &apiErr), qt.IsTrue)
	c.Assert(apiErr.Code, qt.Equals, errors.ErrOrgTxBusy.Code)
	c.Assert(time.Since(start) < 5*time.Second, qt.IsTrue)

	// a caller whose request context is already gone is refused without waiting
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = locks.lockCtx(ctx, addr)
	c.Assert(stderrors.As(err, &apiErr), qt.IsTrue)
	c.Assert(apiErr.Code, qt.Equals, errors.ErrOrgTxBusy.Code)

	// once the holder releases, acquisition succeeds at once
	held.Unlock()
	got, err := locks.lockCtx(context.Background(), addr)
	c.Assert(err, qt.IsNil)
	got.Unlock()

	// a second Unlock of the same hold is a no-op: it must not free the lock of the next holder
	got.Unlock()
	next, err := locks.lockCtx(context.Background(), addr)
	c.Assert(err, qt.IsNil)
	held.Unlock()
	_, err = locks.lockCtx(context.Background(), addr)
	c.Assert(stderrors.As(err, &apiErr), qt.IsTrue)
	c.Assert(apiErr.Code, qt.Equals, errors.ErrOrgTxBusy.Code)
	next.Unlock()

	// a different organization is never blocked by this one
	other, err := locks.lockCtx(context.Background(), common.Address{0xbb})
	c.Assert(err, qt.IsNil)
	other.Unlock()
}

// TestLockOrBusy pins that a request waiting on a held check-and-write lock (draft, writer, census
// growth, wallet, managed organizations) answers ErrServerBusy promptly instead of parking for as
// long as the holder runs.
func TestLockOrBusy(t *testing.T) {
	c := qt.New(t)
	locks := newOrgTxMutex()
	addr := common.Address{0xcc}
	held := locks.lock(addr)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	_, err := locks.lockOrBusy(ctx, addr)
	c.Assert(err, qt.ErrorIs, errors.ErrServerBusy)
	c.Assert(time.Since(start) < time.Second, qt.IsTrue)

	held.Unlock()
	got, err := locks.lockOrBusy(context.Background(), addr)
	c.Assert(err, qt.IsNil)
	got.Unlock()
}

// TestTxQueueBatchAllOrNothing pins the admission contract of a bounded tx queue: a batch that
// does not fit is refused whole (no partial enqueue), and the service runs two independent
// queues so vote relays and organization txs cannot exhaust each other's slots.
func TestTxQueueBatchAllOrNothing(t *testing.T) {
	c := qt.New(t)
	q := &txQueue{tasks: make(chan txTask, 2)}

	// too big for the queue: refused with nothing enqueued
	c.Assert(q.enqueueBatch(make([]txTask, 3)), qt.IsFalse)
	c.Assert(q.tasks, qt.HasLen, 0)

	// exactly fits
	c.Assert(q.enqueueBatch(make([]txTask, 2)), qt.IsTrue)
	c.Assert(q.tasks, qt.HasLen, 2)

	// full: even a single task is refused
	c.Assert(q.enqueueBatch([]txTask{{}}), qt.IsFalse)

	// the service keeps vote relays and organization txs on separate queues
	c.Assert(testAPI.orgTxQueue == testAPI.relayTxQueue, qt.IsFalse)
	c.Assert(cap(testAPI.orgTxQueue.tasks), qt.Equals, orgTxQueueSize)
	c.Assert(cap(testAPI.relayTxQueue.tasks), qt.Equals, relayTxQueueSize)
}

// TestPublishWorkerKeepsMinedUnpersisted pins the duplicate-election guard of the publish worker:
// when the chain confirms an election but the SetQuestionPublished write fails, the pair is kept
// in minedUnpersisted so later rounds retry only the DB write — the question is never offered for
// resubmission — and a later flush with the DB healthy persists the original election id.
func TestPublishWorkerKeepsMinedUnpersisted(t *testing.T) {
	c := qt.New(t)
	token := testCreateUser(t, "minedunpersist12")
	orgAddress := testCreateOrganization(t, token)
	oid, err := testDB.SetVotingProcess(&db.VotingProcess{
		OrgAddress: orgAddress, Title: db.MultiLangString{"default": "mined unpersisted"},
	})
	c.Assert(err, qt.IsNil)

	// a question id that does not exist yet: SetQuestionPublished fails like a DB outage would
	q := db.VotingProcessQuestion{ID: bson.NewObjectID(), ProcessID: oid}
	pw := &publishWorker{
		a:                &API{db: testDB},
		vp:               &db.VotingProcess{ID: oid, OrgAddress: orgAddress, InitialStatus: db.QuestionStatusReady},
		questions:        []db.VotingProcessQuestion{q},
		minedUnpersisted: make(map[bson.ObjectID]internal.HexBytes),
	}
	upstream := internal.HexBytes(randomProcessID())

	// the write fails, the pair is retained and the question stays out of the resubmit set
	c.Assert(pw.persistPublished(&pw.questions[0], upstream), qt.IsFalse)
	c.Assert(pw.minedUnpersisted, qt.HasLen, 1)
	c.Assert(pw.flushMinedUnpersisted(), qt.IsFalse)
	c.Assert(pw.questions[0].UpstreamID, qt.HasLen, 0)

	// the DB recovers (the row now exists): the flush persists the original election id
	stored := q
	_, err = testDB.SetQuestion(&stored)
	c.Assert(err, qt.IsNil)
	c.Assert(pw.flushMinedUnpersisted(), qt.IsTrue)
	c.Assert(pw.minedUnpersisted, qt.HasLen, 0)
	got, err := testDB.Question(q.ID)
	c.Assert(err, qt.IsNil)
	c.Assert(got.UpstreamID.String(), qt.Equals, upstream.String())
	c.Assert(pw.questions[0].UpstreamID.String(), qt.Equals, upstream.String())

	// the process was flagged before the election id was stored
	vp, err := testDB.VotingProcess(oid)
	c.Assert(err, qt.IsNil)
	c.Assert(vp.HasMinedElections, qt.IsTrue)
}

// TestPublishWorkerStopsWithoutClaim pins that a publish worker that no longer owns the publish
// claim stops before submitting anything: another publish has taken the process over, and both
// submitting would mint duplicate elections. Its rollback must leave the new owner's claim alone.
func TestPublishWorkerStopsWithoutClaim(t *testing.T) {
	c := qt.New(t)
	token := testCreateUser(t, "claimlostworker1")
	orgAddress := testCreateOrganization(t, token)
	oid, err := testDB.SetVotingProcess(&db.VotingProcess{
		OrgAddress: orgAddress, Title: db.MultiLangString{"default": "claim lost"},
	})
	c.Assert(err, qt.IsNil)

	// another publish holds the claim now
	_, claimed, err := testDB.ClaimVotingProcessForPublish(oid, time.Time{})
	c.Assert(err, qt.IsNil)
	c.Assert(claimed, qt.IsTrue)

	// the dispossessed worker has no chain client: reaching the submit path would panic, so a
	// plain error proves it stopped first
	pw := &publishWorker{
		a:                &API{db: testDB},
		vp:               &db.VotingProcess{ID: oid, OrgAddress: orgAddress},
		owner:            "a-claim-that-was-reclaimed",
		minedUnpersisted: make(map[bson.ObjectID]internal.HexBytes),
	}
	_, err = pw.run()
	c.Assert(err, qt.ErrorMatches, "publish claim lost.*")

	// the current owner's claim survived the dispossessed worker's rollback
	vp, err := testDB.VotingProcess(oid)
	c.Assert(err, qt.IsNil)
	c.Assert(vp.PublishInProgress(), qt.IsTrue)
	c.Assert(vp.Published, qt.IsFalse)
}

// queuedWaiters returns how many waiters addr's tx lock has.
func queuedWaiters(o *orgTxMutex, addr common.Address) int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.queue(addr).waiters)
}

// awaitQueuedWaiters blocks until addr's tx lock has n waiters, so a test knows a goroutine has
// taken its place in line before it goes on.
func awaitQueuedWaiters(t *testing.T, o *orgTxMutex, addr common.Address, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for queuedWaiters(o, addr) != n {
		if time.Now().After(deadline) {
			t.Fatalf("got %d waiters, want %d", queuedWaiters(o, addr), n)
		}
		time.Sleep(time.Millisecond)
	}
}

// TestOrgTxMutexFIFO pins that, with no status change queued, an organization's tx lock is granted
// in arrival order across lock, lockCtx and enqueue waiters, and that tryLock never overtakes one.
func TestOrgTxMutexFIFO(t *testing.T) {
	c := qt.New(t)
	locks := newOrgTxMutex()
	addr := common.Address{0xdd}

	restore := orgTxLockTimeout
	orgTxLockTimeout = time.Minute
	defer func() { orgTxLockTimeout = restore }()

	held := locks.lock(addr)
	order := make(chan string, 3)
	go func() {
		l := locks.lock(addr)
		order <- "lock"
		l.Unlock()
	}()
	awaitQueuedWaiters(t, locks, addr, 1)
	go func() {
		l, err := locks.lockCtx(context.Background(), addr)
		if err != nil {
			order <- err.Error()
			return
		}
		order <- "lockCtx"
		l.Unlock()
	}()
	awaitQueuedWaiters(t, locks, addr, 2)
	// the place is fixed by enqueue, before anyone waits on it
	third := locks.enqueue(addr)
	_, ok := locks.tryLock(addr)
	c.Assert(ok, qt.IsFalse)

	held.Unlock()
	c.Assert(<-order, qt.Equals, "lock")
	c.Assert(<-order, qt.Equals, "lockCtx")
	l := third.wait()
	_, ok = locks.tryLock(addr)
	c.Assert(ok, qt.IsFalse)
	l.Unlock()
	got, ok := locks.tryLock(addr)
	c.Assert(ok, qt.IsTrue)
	got.Unlock()
}

// TestOrgTxMutexGiveUp pins that a waiter that gives up leaves the line without consuming a grant,
// that one granted while giving up keeps the lock, and that a second Unlock grants nobody else.
func TestOrgTxMutexGiveUp(t *testing.T) {
	c := qt.New(t)
	locks := newOrgTxMutex()
	addr := common.Address{0xee}

	restore := orgTxLockTimeout
	orgTxLockTimeout = 20 * time.Millisecond
	defer func() { orgTxLockTimeout = restore }()

	// a timed-out lockCtx is removed, and the next release goes to the waiter behind it
	held := locks.lock(addr)
	_, err := locks.lockCtx(context.Background(), addr)
	c.Assert(err, qt.ErrorIs, errors.ErrOrgTxBusy)
	c.Assert(queuedWaiters(locks, addr), qt.Equals, 0)
	next := locks.enqueue(addr)
	held.Unlock()
	l, err := next.waitCtx(context.Background(), 5*time.Second)
	c.Assert(err, qt.IsNil)

	// a second Unlock of the same hold grants only the first waiter
	first := locks.enqueue(addr)
	second := locks.enqueue(addr)
	l.Unlock()
	l.Unlock()
	<-first.granted
	select {
	case <-second.granted:
		c.Fatal("a second Unlock granted the lock to another waiter")
	default:
	}
	first.wait().Unlock()
	second.wait().Unlock()

	// a waiter granted while it gives up keeps the lock. The test holds mu, so the waiter's
	// canceled context makes it give up and block on mu, and the grant (held's Unlock, done here
	// under mu) lands before it can leave the line; either way it must end up holding the lock.
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	for range 100 {
		held := locks.lock(addr)
		w := locks.enqueue(addr)
		res := make(chan *orgTxLock, 1)
		locks.mu.Lock()
		go func() {
			l, err := w.waitCtx(canceled, time.Hour)
			if err != nil {
				l = nil
			}
			res <- l
		}()
		runtime.Gosched()
		held.once.Do(locks.queue(addr).handOff)
		locks.mu.Unlock()
		got := <-res
		c.Assert(got, qt.Not(qt.IsNil))
		_, ok := locks.tryLock(addr)
		c.Assert(ok, qt.IsFalse)
		got.Unlock()
		free, ok := locks.tryLock(addr)
		c.Assert(ok, qt.IsTrue)
		free.Unlock()
	}
}

// TestOrgTxWaiterAbandoned pins that a waiter whose owner exits before waiting does not strand the
// lock once the owner takes and frees it, as runQueuedStatusChange's cleanup does.
func TestOrgTxWaiterAbandoned(t *testing.T) {
	c := qt.New(t)
	locks := newOrgTxMutex()
	addr := common.Address{0xee}

	held := locks.lock(addr)
	abandoned := locks.enqueue(addr)
	done := make(chan struct{})
	go func() {
		abandoned.wait().Unlock()
		close(done)
	}()
	awaitQueuedWaiters(t, locks, addr, 1)
	held.Unlock()
	<-done
	l, ok := locks.tryLock(addr)
	c.Assert(ok, qt.IsTrue)
	l.Unlock()
}

// TestOrgTxMutexPriority pins that deadline waiters (lockCtx) go ahead of queued status changes
// only, each at most once: never ahead of a plain or deadline waiter already queued, and one timing
// out leaves the line intact.
func TestOrgTxMutexPriority(t *testing.T) {
	c := qt.New(t)
	locks := newOrgTxMutex()
	addr := common.Address{0xef}

	held := locks.lock(addr)
	plain := locks.enqueue(addr)
	s1, s2 := locks.enqueueStatusChange(addr), locks.enqueueStatusChange(addr)
	d1, d2 := locks.join(addr, waiterDeadline), locks.join(addr, waiterDeadline)
	late := locks.enqueue(addr)
	want := []*orgTxWaiter{plain, d1, s1, s2, d2, late}
	c.Assert(slices.Equal(locks.queue(addr).waiters, want), qt.IsTrue)

	// a deadline waiter goes after the last plain or deadline waiter and every status change passed once
	for _, tc := range []struct {
		name  string
		kinds []orgTxWaiterKind
		want  []int // indexes into the waiters, the new deadline waiter being -1
	}{
		{"status changes only", []orgTxWaiterKind{waiterStatusChange, waiterStatusChange}, []int{-1, 0, 1}},
		{"plain then status change", []orgTxWaiterKind{waiterPlain, waiterStatusChange}, []int{0, -1, 1}},
		{"plain behind a status change", []orgTxWaiterKind{waiterStatusChange, waiterPlain, waiterStatusChange}, []int{0, 1, -1, 2}},
		{"status changes passed", []orgTxWaiterKind{waiterStatusChange, waiterStatusChange, waiterDeadline}, []int{2, 0, 1, -1}},
	} {
		l := newOrgTxMutex()
		a := common.Address{0xee}
		l.lock(a)
		var ws []*orgTxWaiter
		for _, k := range tc.kinds {
			ws = append(ws, l.join(a, k))
		}
		d := l.join(a, waiterDeadline)
		var exp []*orgTxWaiter
		for _, i := range tc.want {
			if i < 0 {
				exp = append(exp, d)
			} else {
				exp = append(exp, ws[i])
			}
		}
		c.Assert(slices.Equal(l.queue(a).waiters, exp), qt.IsTrue, qt.Commentf(tc.name))
	}

	// a deadline waiter that times out is removed and the rest keep their order
	_, err := locks.join(addr, waiterDeadline).waitCtx(context.Background(), 10*time.Millisecond)
	c.Assert(err, qt.ErrorIs, errors.ErrOrgTxBusy)
	c.Assert(slices.Equal(locks.queue(addr).waiters, want), qt.IsTrue)

	held.Unlock()
	for _, w := range want {
		l, err := w.waitCtx(context.Background(), 5*time.Second)
		c.Assert(err, qt.IsNil)
		l.Unlock()
	}
	free, ok := locks.tryLock(addr)
	c.Assert(ok, qt.IsTrue)
	free.Unlock()

	// a deadline waiter that gives up unmarks the status changes it passed, so a later one can go ahead
	held = locks.lock(addr)
	s1, s2 = locks.enqueueStatusChange(addr), locks.enqueueStatusChange(addr)
	_, err = locks.join(addr, waiterDeadline).waitCtx(context.Background(), 10*time.Millisecond)
	c.Assert(err, qt.ErrorIs, errors.ErrOrgTxBusy)
	d2 = locks.join(addr, waiterDeadline)
	c.Assert(slices.Equal(locks.queue(addr).waiters, []*orgTxWaiter{d2, s1, s2}), qt.IsTrue)
	held.Unlock()
	for _, w := range []*orgTxWaiter{d2, s1, s2} {
		w.wait().Unlock()
	}

	// a deadline waiter queued behind status changes another one unmarked by giving up passes them
	held = locks.lock(addr)
	s := locks.enqueueStatusChange(addr)
	dGone := locks.join(addr, waiterDeadline)
	d2 = locks.join(addr, waiterDeadline)
	c.Assert(slices.Equal(locks.queue(addr).waiters, []*orgTxWaiter{dGone, s, d2}), qt.IsTrue)
	_, err = dGone.waitCtx(context.Background(), time.Millisecond)
	c.Assert(err, qt.ErrorIs, errors.ErrOrgTxBusy)
	c.Assert(slices.Equal(locks.queue(addr).waiters, []*orgTxWaiter{d2, s}), qt.IsTrue)
	c.Assert(s.overtaken, qt.IsTrue)
	c.Assert(slices.Equal(d2.passed, []*orgTxWaiter{s}), qt.IsTrue)
	held.Unlock()
	d2.wait().Unlock()
	s.wait().Unlock()

	// a status change passed once keeps its place after that deadline waiter is served
	held = locks.lock(addr)
	s = locks.enqueueStatusChange(addr)
	d := locks.join(addr, waiterDeadline)
	c.Assert(slices.Equal(locks.queue(addr).waiters, []*orgTxWaiter{d, s}), qt.IsTrue)
	held.Unlock()
	dl := d.wait()
	again := locks.join(addr, waiterDeadline)
	c.Assert(slices.Equal(locks.queue(addr).waiters, []*orgTxWaiter{s, again}), qt.IsTrue)
	dl.Unlock()
	s.wait().Unlock()
	again.wait().Unlock()
}
