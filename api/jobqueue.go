package api

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/vocdoni/saas-backend/db"
	"github.com/vocdoni/saas-backend/errors"
	"go.vocdoni.io/dvote/log"
)

// orgTxLockState is the state of one organization's lock: whether someone holds it and who waits
// for it, in the order they will be served. A waiter is only queued while the lock is held, so
// waiters imply held.
type orgTxLockState struct {
	held    bool
	waiters []*orgTxWaiter
}

// handOff passes the held lock to the first waiter, or frees it when nobody waits. The caller
// holds orgTxMutex.mu.
func (q *orgTxLockState) handOff() {
	if len(q.waiters) == 0 {
		q.held = false
		return
	}
	next := q.waiters[0]
	q.waiters[0] = nil // the backing array would keep the granted waiter reachable
	q.waiters = q.waiters[1:]
	close(next.granted)
}

// orgTxLock is a held per-organization lock. The holder (usually a queue worker that was
// handed the lock across the async hand-off) releases it with Unlock after the on-chain
// submit completes.
type orgTxLock struct {
	o    *orgTxMutex
	q    *orgTxLockState
	once sync.Once
}

// Unlock releases the lock to the next waiter in line. Only the first call releases: a second
// one would hand over the lock of whoever acquired it next.
func (l *orgTxLock) Unlock() {
	l.once.Do(func() {
		l.o.mu.Lock()
		defer l.o.mu.Unlock()
		l.q.handOff()
	})
}

// orgTxMutex hands out a per-organization lock so the build->sign->submit pipeline for
// backend-submitted txs (publish and status change) is serialized per org. Two concurrent
// such requests for the same org would otherwise read the same account nonce and sign
// conflicting transactions. In-process only — a multi-instance deployment would
// need a distributed lock, matching the single-instance assumption of db.keysLock. The
// locks map grows unbounded; an org count high enough to matter is not realistic here.
//
// Waiters are served in arrival order, except that a deadline waiter (lockCtx) goes ahead of the
// queued status changes (enqueueStatusChange), each of which can be passed at most once, so a pile
// of them cannot push a publish or end date change past its deadline nor be starved by deadline
// waiters. It still waits behind the holder and every plain or deadline waiter already queued, and
// gives up after orgTxLockTimeout: a worker holds the lock through tx mining (minutes).
type orgTxMutex struct {
	mu    sync.Mutex
	locks map[common.Address]*orgTxLockState
}

func newOrgTxMutex() *orgTxMutex {
	return &orgTxMutex{locks: make(map[common.Address]*orgTxLockState)}
}

// queue returns addr's lock state, creating it on first use. The caller holds o.mu.
func (o *orgTxMutex) queue(addr common.Address) *orgTxLockState {
	q, ok := o.locks[addr]
	if !ok {
		q = &orgTxLockState{}
		o.locks[addr] = q
	}
	return q
}

// orgTxWaiterKind picks where a waiter joins its organization's lock queue.
type orgTxWaiterKind uint8

const (
	// waiterPlain (lock) joins at the end of the line.
	waiterPlain orgTxWaiterKind = iota + 1
	// waiterDeadline (lockCtx, lockOrBusy) joins after the last non-status-change waiter, passing
	// only status changes no deadline waiter has passed yet.
	waiterDeadline
	// waiterStatusChange (enqueueStatusChange) joins at the end of the line.
	waiterStatusChange
)

// orgTxWaiter is a place in an organization's lock queue, fixed when it was taken. wait or
// waitCtx is called once per waiter.
type orgTxWaiter struct {
	o       *orgTxMutex
	q       *orgTxLockState
	granted chan struct{}
	kind    orgTxWaiterKind
	// overtaken marks a status change a deadline waiter already went ahead of; guarded by o.mu.
	overtaken bool
	// passed lists the status changes this deadline waiter marked overtaken; guarded by o.mu.
	passed []*orgTxWaiter
}

// enqueue takes a plain place in addr's lock queue without blocking: the lock is granted at once
// when it is free and nobody waits, otherwise the waiter is served after everyone already queued.
func (o *orgTxMutex) enqueue(addr common.Address) *orgTxWaiter {
	return o.join(addr, waiterPlain)
}

// enqueueStatusChange is enqueue for a queued status change, which one later deadline waiter may overtake.
func (o *orgTxMutex) enqueueStatusChange(addr common.Address) *orgTxWaiter {
	return o.join(addr, waiterStatusChange)
}

// advanceDeadlineWaiters moves each deadline waiter, in queue order, to where it would join now:
// after the last plain or deadline waiter and every status change already passed once, marking the
// status changes it passes. A deadline waiter never moves back, nor past another. The caller holds mu.
func (q *orgTxLockState) advanceDeadlineWaiters() {
	at := 0
	for i := range len(q.waiters) {
		x := q.waiters[i]
		if x.kind == waiterDeadline && at < i {
			for _, sc := range q.waiters[at:i] {
				sc.overtaken = true
				x.passed = append(x.passed, sc)
			}
			copy(q.waiters[at+1:i+1], q.waiters[at:i])
			q.waiters[at] = x
		}
		if x.kind != waiterStatusChange || x.overtaken {
			at = i + 1
		}
	}
}

// join takes a place of the given kind in addr's lock queue; see orgTxWaiterKind.
func (o *orgTxMutex) join(addr common.Address, kind orgTxWaiterKind) *orgTxWaiter {
	o.mu.Lock()
	defer o.mu.Unlock()
	q := o.queue(addr)
	w := &orgTxWaiter{o: o, q: q, granted: make(chan struct{}), kind: kind}
	if !q.held && len(q.waiters) == 0 {
		q.held = true
		close(w.granted)
		return w
	}
	q.waiters = append(q.waiters, w)
	if kind == waiterDeadline {
		q.advanceDeadlineWaiters()
	}
	return w
}

// wait blocks until the waiter is granted the lock and returns it.
func (w *orgTxWaiter) wait() *orgTxLock {
	<-w.granted
	return &orgTxLock{o: w.o, q: w.q}
}

// waitCtx is wait giving up after timeout or when ctx ends, with errors.ErrOrgTxBusy. A waiter
// granted the lock while giving up keeps it: grants only happen under mu, so the check below
// either sees the grant or removes the waiter before any Unlock can pick it.
func (w *orgTxWaiter) waitCtx(ctx context.Context, timeout time.Duration) (*orgTxLock, error) {
	select {
	case <-w.granted:
		return &orgTxLock{o: w.o, q: w.q}, nil
	default:
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	var cause error
	select {
	case <-w.granted:
		return &orgTxLock{o: w.o, q: w.q}, nil
	case <-ctx.Done():
		cause = ctx.Err()
	case <-timer.C:
	}
	w.o.mu.Lock()
	defer w.o.mu.Unlock()
	select {
	case <-w.granted:
		return &orgTxLock{o: w.o, q: w.q}, nil
	default:
	}
	w.q.waiters = slices.DeleteFunc(w.q.waiters, func(x *orgTxWaiter) bool { return x == w })
	// nothing went ahead of the status changes this waiter marked, so they can be passed again,
	// also by the deadline waiters already queued behind them
	for _, x := range w.passed {
		x.overtaken = false
	}
	w.q.advanceDeadlineWaiters()
	if cause != nil {
		return nil, errors.ErrOrgTxBusy.WithErr(cause)
	}
	return nil, errors.ErrOrgTxBusy
}

// lock acquires and returns the lock for addr, blocking for as long as it takes. Used
// where no HTTP caller is waiting on the acquisition.
func (o *orgTxMutex) lock(addr common.Address) *orgTxLock {
	return o.enqueue(addr).wait()
}

// tryLock acquires the lock for addr only if it is free and nobody waits for it.
func (o *orgTxMutex) tryLock(addr common.Address) (*orgTxLock, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	q := o.queue(addr)
	if q.held || len(q.waiters) > 0 {
		return nil, false
	}
	q.held = true
	return &orgTxLock{o: o, q: q}, true
}

// orgTxLockTimeout bounds how long a request waits for its organization's tx lock before
// answering 503: a worker may legitimately hold the lock through tx mining, and a caller
// is better served by a clear "busy, retry later" than by a request parked for minutes.
// It is a var so tests can shorten it.
var orgTxLockTimeout = 10 * time.Second

// lockCtx acquires the lock for addr, waiting at most orgTxLockTimeout and no longer than
// the request context allows, ahead of queued status changes (see orgTxMutex). It returns
// errors.ErrOrgTxBusy (503) when the wait ran out — before any job is created, so a refused
// request leaves nothing behind.
func (o *orgTxMutex) lockCtx(ctx context.Context, addr common.Address) (*orgTxLock, error) {
	return o.join(addr, waiterDeadline).waitCtx(ctx, orgTxLockTimeout)
}

// lockOrBusy is lockCtx for the locks that guard a check and the write it allows rather than a
// transaction: a request waits for one at most orgTxLockTimeout (or until its context ends) and
// then answers errors.ErrServerBusy (503), instead of parking on a holder and keeping its router
// slot for as long as that holder runs.
func (o *orgTxMutex) lockOrBusy(ctx context.Context, addr common.Address) (*orgTxLock, error) {
	l, err := o.lockCtx(ctx, addr)
	if err != nil {
		return nil, errors.ErrServerBusy
	}
	return l, nil
}

// pool sizes are consts; promote to config only if tuning is needed.
const (
	// relayTxQueueSize bounds the queued-but-not-yet-running vote relay tasks. It is sized to
	// hold several full vote batches at once: POST /votes reserves one slot per envelope
	// all-or-nothing, so a queue merely as large as one full batch (db.MaxBallotsPerBatch)
	// would accept it only on a completely idle service, and a client turned away falls back to
	// relaying one vote at a time — the half-voted window that endpoint exists to close. The
	// buffer is not the bottleneck (the workers below are), so a bigger one adds no chain load
	// or concurrency; it only stops rejecting work the service can serve. A txTask is a string
	// and two func pointers, so this costs tens of kilobytes.
	relayTxQueueSize = 384
	// relayTxQueueWorkers caps concurrent vote submits so a chain stall cannot drain the
	// router's shared request budget or starve the public CSP voter path. A worker holds its vote
	// for the whole inclusion wait (7.5-17.5 s: account.waitTxMined polls every 5 s and sleeps
	// 2.5 s more once mined, see account.TxPollInterval), so the relay ceiling is about
	// workers / 10.5 votes/s per instance:
	// 128 workers give ~12 votes/s. The workers only wait; the cost is ~26 req/s of tx-reference
	// polls to the chain API when all are busy, with no measurable CPU or memory.
	relayTxQueueWorkers = 128

	// orgTxQueueSize bounds the queued organization-initiated tx tasks (publish, status and
	// census changes). These enqueue one task per request (a publish batches internally), so a
	// much smaller buffer than the relay queue already means dozens of organizations waiting.
	orgTxQueueSize = 128
	// orgTxQueueWorkers caps concurrent organization submits. Org tasks serialize per
	// organization on orgTxLocks anyway, so the pool only bounds how many organizations run at
	// once — but a publish holds its worker for every mining round, so a pool much smaller than
	// this lets a few concurrent publishes stall every other organization's status changes and
	// census resizes for minutes (each queued task already holds its org lock, so that org's
	// next publish or end date change meets a 503 and its status changes queue). Keeping it
	// apart from the relay pool means a flood of public,
	// unauthenticated POST /votes traffic can never starve an organization's publish or status
	// change (and vice versa).
	orgTxQueueWorkers = 8
)

// txTask is a unit of background transaction work. run performs the on-chain submit
// plus any post-submit DB writes, returning the job result on success or an error on
// failure. The worker records the terminal outcome via db.SetJobStatus, unless record
// is set.
type txTask struct {
	jobID string
	run   func() (*db.JobResult, error)
	// record, when non-nil, takes over writing the outcome of this task. Tasks that
	// share a job with other tasks — the envelopes of one batch vote relay — need it:
	// the default path would mark the whole job terminal on the first outcome.
	record func(result *db.JobResult, err error)
}

// txQueue is one bounded task queue with all-or-nothing admission. The service runs two —
// one for organization-initiated txs, one for public vote relays — so that neither class
// of traffic can exhaust the other's slots or workers.
type txQueue struct {
	mu    sync.Mutex
	tasks chan txTask
	// held, when set, tracks the jobs of the queued and running tasks (see heldTxJobs).
	held *heldTxJobs
}

// heldTxJobs counts, per job id, the tasks and waiters of this process that will still write
// the job's outcome. Only those jobs are heartbeated, so a job nothing here will ever finish
// (its final status write failed, say) stops being vouched for and is swept as interrupted.
// A nil *heldTxJobs is a valid, empty registry.
type heldTxJobs struct {
	mu   sync.Mutex
	jobs map[string]int
}

func newHeldTxJobs() *heldTxJobs {
	return &heldTxJobs{jobs: make(map[string]int)}
}

// hold records one more holder of jobID.
func (h *heldTxJobs) hold(jobID string) {
	if h == nil || jobID == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.jobs[jobID]++
}

// release drops one holder of jobID.
func (h *heldTxJobs) release(jobID string) {
	if h == nil || jobID == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.jobs[jobID] <= 1 {
		delete(h.jobs, jobID)
		return
	}
	h.jobs[jobID]--
}

// ids returns the job ids currently held.
func (h *heldTxJobs) ids() []string {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	ids := make([]string, 0, len(h.jobs))
	for id := range h.jobs {
		ids = append(ids, id)
	}
	return ids
}

// enqueueBatch hands a group of tasks to the queue all or nothing: it returns false,
// having enqueued none of them, when the queue cannot take the whole group. A caller
// relaying several votes at once therefore never leaves a voter half-voted because the
// queue filled up midway. The mutex makes the free-slot check and the sends atomic
// against each other; workers only ever drain the queue, so no concurrent producer can
// invalidate a check taken under the lock.
func (q *txQueue) enqueueBatch(tasks []txTask) bool {
	q.mu.Lock()
	defer q.mu.Unlock()

	if cap(q.tasks)-len(q.tasks) < len(tasks) {
		return false
	}
	for _, task := range tasks {
		q.held.hold(task.jobID)
		q.tasks <- task
	}
	return true
}

// startTxQueues creates the buffered queues and launches their worker pools. Called once
// from New(). No graceful drain — on process exit in-flight tasks die and their jobs stay
// `pending` until another process sees their heartbeat stop and marks them failed (see
// superviseTxJobs).
func (a *API) startTxQueues() {
	a.heldTxJobs = newHeldTxJobs()
	a.orgTxQueue = &txQueue{tasks: make(chan txTask, orgTxQueueSize), held: a.heldTxJobs}
	a.relayTxQueue = &txQueue{tasks: make(chan txTask, relayTxQueueSize), held: a.heldTxJobs}
	for range orgTxQueueWorkers {
		go a.txWorker(a.orgTxQueue)
	}
	for range relayTxQueueWorkers {
		go a.txWorker(a.relayTxQueue)
	}
}

// txWorker runs queued tasks and records each outcome on the job row.
func (a *API) txWorker(q *txQueue) {
	for task := range q.tasks {
		a.runTxTask(task)
		q.held.release(task.jobID)
	}
}

// runTxTask runs one task and records its outcome, recovering from a panic so a single bad task
// marks its job failed instead of crashing the whole worker pool (and process).
func (a *API) runTxTask(task txTask) {
	defer func() {
		if r := recover(); r != nil {
			log.Errorw(fmt.Errorf("tx task %s panicked: %v", task.jobID, r), "tx task panicked")
			a.recordTxOutcome(task, nil, fmt.Errorf("panic: %v", r))
		}
	}()
	result, err := task.run()
	a.recordTxOutcome(task, result, err)
}

// recordTxOutcome persists the outcome of a finished task, handing over to the task's
// own recorder when it has one.
func (a *API) recordTxOutcome(task txTask, result *db.JobResult, err error) {
	if task.record != nil {
		task.record(result, err)
		return
	}
	if err != nil {
		if e := a.db.SetJobStatus(task.jobID, db.JobStatusFailed, nil, err.Error()); e != nil {
			log.Warnw("could not record failed job", "jobId", task.jobID, "error", e)
		}
		return
	}
	if e := a.db.SetJobStatus(task.jobID, db.JobStatusCompleted, result, ""); e != nil {
		log.Warnw("could not record completed job", "jobId", task.jobID, "error", e)
	}
}

// txJobHeartbeatInterval is how often this process heartbeats its pending tx jobs and sweeps
// for the jobs of processes that stopped heartbeating theirs. It must stay well below
// db.TxJobStaleAfter, or a live replica's jobs could be taken for orphans between two beats.
var txJobHeartbeatInterval = 30 * time.Second

// superviseTxJobs keeps the tx jobs of every replica honest about whether a worker still holds
// them. Each tick it heartbeats the jobs this process still holds (see heldTxJobs), then fails
// the pending jobs nobody heartbeats anymore: their queue was in-memory, so no worker will ever finish
// them, and the transactions are never replayed (their outcome is unknown — the status syncer
// reconciles stored statuses against the chain instead). It runs periodically rather than only
// at startup because in a rolling deploy the replica that replaces a dead one usually starts
// while the old one is still alive, and with several replicas a startup sweep would otherwise
// fail jobs its siblings are still running. It stops when the API context is done.
func (a *API) superviseTxJobs() {
	ticker := time.NewTicker(txJobHeartbeatInterval)
	defer ticker.Stop()
	for {
		if _, err := a.db.HeartbeatTxJobs(a.heldTxJobs.ids()); err != nil {
			log.Warnw("could not heartbeat pending tx jobs", "error", err)
		}
		if n, err := a.db.FailInterruptedTxJobs(); err != nil {
			log.Warnw("could not close interrupted tx jobs", "error", err)
		} else if n > 0 {
			log.Infow("closed tx jobs interrupted by a stopped service process", "jobs", n)
		}
		select {
		case <-a.ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// enqueueTx hands an organization-initiated task (publish, status change, census resize)
// to the org worker pool without blocking. It returns false when the queue is full so the
// caller can refuse or fail the job.
func (a *API) enqueueTx(task txTask) bool {
	return a.orgTxQueue.enqueueBatch([]txTask{task})
}

// enqueueRelayTx hands one public vote relay task to the relay worker pool without
// blocking. It returns false when the queue is full so the caller can respond 503.
func (a *API) enqueueRelayTx(task txTask) bool {
	return a.relayTxQueue.enqueueBatch([]txTask{task})
}

// enqueueRelayTxBatch hands a batch of vote relay tasks to the relay worker pool all or
// nothing (see txQueue.enqueueBatch).
func (a *API) enqueueRelayTxBatch(tasks []txTask) bool {
	return a.relayTxQueue.enqueueBatch(tasks)
}
