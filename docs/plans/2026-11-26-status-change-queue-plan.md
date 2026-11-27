# Status change queue (Part A): implementation plan

Spec: docs/specs/2026-11-26-status-change-queue-design.md (Part A only: "Design — Part A", AC1, AC2, AC3, AC6 for Part A, the Part A compatibility/swagger changes, the AGENTS.md update)
Class: architectural
Repos and branches: /home/lucasmenendez/saas-backend/.worktrees/feature-saas-qbq-epic → feat/899-status-change-queue (base 69462a5a, stacked on PR #906)

Part B (slow mining, `pendingStatus`, `SubmitSignedTxWait`, statussync pending task) is a later PR: nothing here touches `account/`, `statussync/` or `db/`.

## Global Constraints
- Commits unsigned via `git -c commit.gpgsign=false commit -m "..." -- <paths>`; Conventional Commits, header ≤100 chars; no AI attribution, no Co-Authored-By trailer.
- Never push. Never rewrite history (no amend, rebase, reset of pushed or committed work). No bare `git stash` (if ever needed: `git stash push -u -m "<unique-tag>"`, apply by SHA). Commit with explicit paths only.
- Build/scratch output under `~/.cache/saas-backend/`, never `/tmp`, never in the repo working tree.
- Go conventions from AGENTS.md: `fmt.Errorf` (not `errors.New`), lowercase messages, structured logs, godoc on exported entities, comments 1-3 lines carrying the why, line length ≤130, gofumpt.
- Lint: `~/.cache/saas-backend/bin/golangci-lint run --new-from-rev=95f05d00 ./...` → `0 issues.`; `./scripts/check-qt-patterns.sh` → `No qt anti-patterns found!`; `gofumpt -l api` → empty.
- Swagger: `PATH=$(go env GOPATH)/bin:$PATH make swagger` after the handler annotations change; never edit `docs/swagger.yaml` by hand.
- Unit tests only locally. Package `./api` (TestMain starts Mongo + Voconed) runs in CI only: do NOT run `go test ./api/...` locally. Locally compile it with `go vet ./api/` and run the new lock/slot unit tests through the harness in Task 1 Step 4 (`-race`).
- Behaviour that must stay unchanged: `TestOrgTxLockBoundedWait` and `TestLockOrBusy` pass unmodified; publish (`processes_publish.go` `lockCtx` ~:478, worker `lock` ~:581), end date (`processes_end_date.go` `lockCtx` ~:244), census resize (`processes_admin.go` `tryLock` ~:1198 then background `lock` ~:1212) and the five other lock families (`walletLocks`, `censusGrowthLocks`, `managedOrgLocks`, `writerLocks`, `draftLocks`, `api/api.go` ~:336-348) keep their call sites and contracts; only the grant order becomes FIFO.
- Exact messages (from the spec): cap refusal `errors.ErrOrgTxBusy.Withf("too many pending status changes for this process")`; entries `question not found`, `question is <STATUS> and cannot change to <STATUS>`; full tx queue job error `tx queue full`.

## Review Focus
- `api/jobqueue.go` `orgTxWaiter.waitCtx`: the give-up path re-checks `granted` under `orgTxMutex.mu` before removing the waiter. Grants happen only under `mu` (`enqueue`, `orgTxQueue.handOff` from `Unlock`), so a waiter either sees its grant (keeps the lock) or leaves the line before any `Unlock` can pick it: no lost grant, no double grant.
- `api/jobqueue.go` invariant: a waiter is appended only while the lock is held (`enqueue`), `handOff` keeps `held` when it passes the lock on, so `len(waiters) > 0` implies `held`; `tryLock` refuses while held or with waiters (never overtakes).
- `api/jobqueue.go` `orgTxLock.Unlock`: `sync.Once` per hold; a second call must not hand the lock of the next holder on.
- `api/processes_publish.go` `enqueueStatusChange`: slot acquired before the job, released on each pre-goroutine failure; `heldTxJobs.hold` and `orgTxLocks.enqueue` both happen before the 202.
- `api/processes_publish.go` `runQueuedStatusChange`: on every path that does not hand a task to the queue it unlocks the org lock and frees the slot (deferred, `handedOff` guard); a panic is recovered and records the job failed; once handed off, the task's `run` unlocks and `record` frees the slot before (and regardless of) `SetJobStatus`.
- `api/processes_admin.go` ~:1198: `tryLock` now also fails while waiters are queued, so a census resize falls back to the background FIFO `lock` more often (intended, no code change).

## Task order and parallelism
| Task | Depends on | Repo/files | May run in parallel with |
|---|---|---|---|
| 1. FIFO `orgTxMutex` (AC1) | — | `api/jobqueue.go`, `api/jobqueue_test.go` | — |
| 2. Queued status change + cap (AC2, AC3, swagger) | 1 | `api/processes_publish.go`, `api/api.go`, `api/processes_status_queue_test.go`, `docs/swagger.yaml` | — |
| 3. AGENTS.md | 2 | `AGENTS.md` | — |

## Tasks

### Task 1: FIFO organization tx lock
Model: strong   Repo: /home/lucasmenendez/saas-backend/.worktrees/feature-saas-qbq-epic   Files: `api/jobqueue.go`, `api/jobqueue_test.go`
Goal: every taker of an organization's tx lock joins one FIFO; `enqueue` fixes the place without blocking; give-ups leave the line without consuming a grant (AC1).

Step 1: write the failing tests. Append to `api/jobqueue_test.go` (after the last test), and add `"runtime"` to its imports right after `stderrors "errors"`:
```go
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

// TestOrgTxMutexFIFO pins that an organization's tx lock is granted in arrival order across lock,
// lockCtx and enqueue, and that tryLock never overtakes a queued waiter.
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
```
Run: `go vet ./api/`
Expected: `api/jobqueue_test.go:...: locks.queue undefined (type *orgTxMutex has no field or method queue)` (and `enqueue undefined`).

Step 2: implement. In `api/jobqueue.go` add `"slices"` to the imports (after `"fmt"`), then replace everything from the line `// orgTxLock is a held per-organization lock.` down to the closing `}` of `lockOrBusy` (the line before `// pool sizes are consts; ...`) with:
```go
// orgTxQueue is the state of one organization's lock: whether someone holds it and who waits for
// it, in arrival order. A waiter is only appended while the lock is held, so waiters imply held.
type orgTxQueue struct {
	held    bool
	waiters []chan struct{} // a waiter's channel is closed when it is granted the lock
}

// handOff passes the held lock to the first waiter, or frees it when nobody waits. The caller
// holds orgTxMutex.mu.
func (q *orgTxQueue) handOff() {
	if len(q.waiters) == 0 {
		q.held = false
		return
	}
	next := q.waiters[0]
	q.waiters = q.waiters[1:]
	close(next)
}

// orgTxLock is a held per-organization lock. The holder (usually a queue worker that was
// handed the lock across the async hand-off) releases it with Unlock after the on-chain
// submit completes.
type orgTxLock struct {
	o    *orgTxMutex
	q    *orgTxQueue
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
// Waiters are served in arrival order, whoever they are, and a waiter can give up: a worker
// holds the lock through tx mining (minutes), and a request blocked that long would hold a
// router slot with no way to answer the caller.
type orgTxMutex struct {
	mu    sync.Mutex
	locks map[common.Address]*orgTxQueue
}

func newOrgTxMutex() *orgTxMutex {
	return &orgTxMutex{locks: make(map[common.Address]*orgTxQueue)}
}

// queue returns addr's lock state, creating it on first use. The caller holds o.mu.
func (o *orgTxMutex) queue(addr common.Address) *orgTxQueue {
	q, ok := o.locks[addr]
	if !ok {
		q = &orgTxQueue{}
		o.locks[addr] = q
	}
	return q
}

// orgTxWaiter is a place in an organization's lock queue, fixed when it was taken.
type orgTxWaiter struct {
	o       *orgTxMutex
	q       *orgTxQueue
	granted chan struct{}
}

// enqueue takes a place in addr's lock queue without blocking: the lock is granted at once when
// it is free and nobody waits, otherwise the waiter is served after everyone already queued.
func (o *orgTxMutex) enqueue(addr common.Address) *orgTxWaiter {
	o.mu.Lock()
	defer o.mu.Unlock()
	q := o.queue(addr)
	w := &orgTxWaiter{o: o, q: q, granted: make(chan struct{})}
	if !q.held && len(q.waiters) == 0 {
		q.held = true
		close(w.granted)
		return w
	}
	q.waiters = append(q.waiters, w.granted)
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
	w.q.waiters = slices.DeleteFunc(w.q.waiters, func(ch chan struct{}) bool { return ch == w.granted })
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
// the request context allows. It returns errors.ErrOrgTxBusy (503) when the organization
// already has a transaction in flight and the wait ran out — before any job is created,
// so a refused request leaves nothing behind.
func (o *orgTxMutex) lockCtx(ctx context.Context, addr common.Address) (*orgTxLock, error) {
	return o.enqueue(addr).waitCtx(ctx, orgTxLockTimeout)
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
```
Run: `gofumpt -l api; go build ./... && go vet ./api/ && echo OK`
Expected: `OK` (no gofumpt output).

Step 3: lint. Run: `~/.cache/saas-backend/bin/golangci-lint run --new-from-rev=95f05d00 ./...` → `0 issues.`

Step 4: run the lock unit tests with `-race` outside package api (its TestMain needs Docker). Save this harness as `~/.cache/saas-backend/scratch/899a-harness.sh` (not in the repo). It copies the tracked tree to `~/.cache/saas-backend/scratch/899a-harness/`, extracts the lock code (and, from Task 2 on, the slot code) plus their tests into a standalone package `lockcheck`, and runs them with `-race`. In Task 1 run it with `SKIP_SLOTS=1` (the slot code does not exist yet).
```bash
#!/usr/bin/env bash
# Runs the orgTxMutex (and, unless SKIP_SLOTS=1, statusChangeSlots) unit tests with -race outside
# package api, whose TestMain needs Docker. Usage: [SKIP_SLOTS=1] 899a-harness.sh <repo dir>
set -euo pipefail
repo=$(cd "$1" && pwd)
out=~/.cache/saas-backend/scratch/899a-harness
rm -rf "$out" && mkdir -p "$out/lockcheck"
(cd "$repo" && git ls-files -z | xargs -0 tar -cf -) | tar -xf - -C "$out"
bson='\t"go.mongodb.org/mongo-driver/v2/bson"\n'
[ "${SKIP_SLOTS:-}" = 1 ] && bson=''
{
  printf 'package lockcheck\n\nimport (\n\t"context"\n\t"slices"\n\t"sync"\n\t"time"\n\n'
  printf '\t"github.com/ethereum/go-ethereum/common"\n\t"github.com/vocdoni/saas-backend/errors"\n'"$bson"')\n\n'
  awk '/^\/\/ orgTxQueue is the state/{f=1} /^\/\/ pool sizes are consts/{f=0} f' "$repo/api/jobqueue.go"
  [ -n "$bson" ] && awk '/^\/\/ maxPendingStatusChanges caps/{f=1} /^\/\/ queuedStatusChange is/{f=0} f' \
    "$repo/api/processes_publish.go"
  true
} > "$out/lockcheck/lock.go"
{
  printf 'package lockcheck\n\nimport (\n\t"context"\n\tstderrors "errors"\n\t"runtime"\n\t"testing"\n\t"time"\n\n'
  printf '\t"github.com/ethereum/go-ethereum/common"\n\tqt "github.com/frankban/quicktest"\n'
  printf '\t"github.com/vocdoni/saas-backend/errors"\n'"$bson"')\n\n'
  awk '/^\/\/ TestOrgTxLockBoundedWait/{f=1} /^\/\/ TestTxQueueBatchAllOrNothing/{f=0} f' "$repo/api/jobqueue_test.go"
  awk '/^\/\/ queuedWaiters returns/{f=1} f' "$repo/api/jobqueue_test.go"
  [ -n "$bson" ] && awk '/^\/\/ TestStatusChangeSlots/{f=1} /^\/\/ TestQueuedStatusChangeFreesItsSlot/{f=0} f' \
    "$repo/api/processes_status_queue_test.go"
  true
} > "$out/lockcheck/lock_test.go"
cd "$out" && go vet ./lockcheck && go test -race -count=3 -v ./lockcheck
```
Run: `SKIP_SLOTS=1 bash ~/.cache/saas-backend/scratch/899a-harness.sh /home/lucasmenendez/saas-backend/.worktrees/feature-saas-qbq-epic 2>&1 | grep -E '^(--- |ok|FAIL)' | sort | uniq -c`
Expected:
```
      1 ok  	github.com/vocdoni/saas-backend/lockcheck	...
      3 --- PASS: TestLockOrBusy
      3 --- PASS: TestOrgTxLockBoundedWait
      3 --- PASS: TestOrgTxMutexFIFO
      3 --- PASS: TestOrgTxMutexGiveUp
```

Step 5: commit
`git -c commit.gpgsign=false commit -m "feat(api): serve organization tx lock waiters in arrival order" -- api/jobqueue.go api/jobqueue_test.go`

Interfaces this task provides to later tasks:
- `func (o *orgTxMutex) enqueue(addr common.Address) *orgTxWaiter`
- `func (w *orgTxWaiter) wait() *orgTxLock`
- `func (w *orgTxWaiter) waitCtx(ctx context.Context, timeout time.Duration) (*orgTxLock, error)`
- `func (o *orgTxMutex) queue(addr common.Address) *orgTxQueue` (caller holds `o.mu`; tests use it)
- `lock`, `lockCtx`, `lockOrBusy`, `tryLock`, `(*orgTxLock).Unlock` with unchanged signatures.

### Task 2: queued status changes and the per-process cap
Model: strong   Repo: same   Files: `api/processes_publish.go`, `api/api.go`, `api/processes_status_queue_test.go`, `docs/swagger.yaml`
Goal: a status change is never refused for a busy organization (202, pending until its turn), re-validates at its turn, at most 4 pending per process (AC2, AC3, swagger part of AC6).

Step 1: write the failing tests. Create `api/processes_status_queue_test.go`:
```go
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
	testAPI.statusChangeSlots.mu.Lock()
	c.Assert(testAPI.statusChangeSlots.inUse[objectID(c, pid)], qt.Equals, 0)
	testAPI.statusChangeSlots.mu.Unlock()
}
```
Notes for the reviewer:
- AC3 forces queuing by taking `testAPI.orgTxLocks.lock(orgAddress)` directly: `testAPI` is the package-level `*API` the HTTP server runs on (`api/api_test.go:92`, set in `TestMain`), so the test holds the very lock the handlers queue on; the org is fresh, so no other test contends for it. Deterministic: while the test holds the lock no queued job can finish, so `pending` is asserted without sleeps.
- Request order is proven by outcome: pause then end of the same question both complete only if served in order (ending first would make the pause fail as terminal). Relies on the Vochain accepting PAUSED→ENDED.
- AC2 drives `runQueuedStatusChange` on a private `API` (own locks, slots, tx queue; shared `testDB`, `testAPI.account`) to reach the no-op, deleted/terminal, queue-full and recorded-task paths. The "job creation failed" path is not reachable without a DB fault seam; it is the `release()` call on the `CreateTxJob` error branch (review by inspection).
- Both test functions run in CI only (package api).

Run: `go vet ./api/`
Expected: `api/processes_status_queue_test.go:...: a.statusChangeSlots undefined (type *API has no field or method statusChangeSlots)` (and `undefined: queuedStatusChange`, `maxPendingStatusChanges`).

Step 2: implement.

2a. `api/api.go`, in the `API` struct right after `heldTxJobs   *heldTxJobs`:
```go
	// statusChangeSlots caps the status changes queued or running per process
	statusChangeSlots statusChangeSlots
```
(The zero value is ready; nothing to add in `New`. gofumpt realigns the neighbouring fields; run it.)

2b. `api/processes_publish.go`, both status handlers: replace the line
`//	@Failure	503			{object}	errors.Error	"Organization transaction in progress (50303), or tx queue full"`
with
`//	@Failure	503			{object}	errors.Error	"Too many pending status changes for this process (50303), retry after Retry-After"`
and change both calls `a.enqueueStatusChange(w, r, vp, targets, status)` to `a.enqueueStatusChange(w, vp, targets, status)` (the request is no longer used: nothing waits on its context).

2c. `enqueueStatusChange`: change the first doc paragraph and the signature to
```go
// enqueueStatusChange builds+submits a SET_PROCESS_STATUS tx per published target question
// on the tx worker pool, serialized under the org lock, and updates the stored status. A busy
// organization never refuses it: the job stays pending in the lock queue until its turn, and only
// more than maxPendingStatusChanges pending changes of one process answer 503.
//
```
(keep the second paragraph as is), and
```go
func (a *API) enqueueStatusChange(
	w http.ResponseWriter, vp *db.VotingProcess, targets []db.VotingProcessQuestion, status models.ProcessStatus,
) {
```
2d. In `enqueueStatusChange`, keep everything up to and including the all-no-op fast path. Replace from `orgSigner, err := account.OrganizationSigner(a.secret, org.SignerSeedValue(), org.Nonce)` down to the closing `}` of the function (the line before `// submitStatusChange builds, funds, ...`) with:
```go
	orgSigner, err := account.OrganizationSigner(a.secret, org.SignerSeedValue(), org.Nonce)
	if err != nil {
		errors.ErrGenericInternalServerError.Withf("could not restore organization signer: %v", err).Write(w)
		return
	}
	release, ok := a.statusChangeSlots.acquire(vp.ID)
	if !ok {
		errors.ErrOrgTxBusy.Withf("too many pending status changes for this process").Write(w)
		return
	}
	jobID, err := apicommon.NewJobID()
	if err != nil {
		release()
		errors.ErrGenericInternalServerError.WithErr(err).Write(w)
		return
	}
	if err := a.db.CreateTxJob(jobID, db.JobTypeSetProcessStatus, org.Address); err != nil {
		release()
		errors.ErrGenericInternalServerError.WithErr(err).Write(w)
		return
	}
	// the place in the organization's lock queue is taken before answering, so changes sent one
	// after another are applied in that order
	a.heldTxJobs.hold(jobID)
	go a.runQueuedStatusChange(&queuedStatusChange{
		jobID:     jobID,
		targets:   published,
		status:    status,
		orgSigner: orgSigner,
		waiter:    a.orgTxLocks.enqueue(org.Address),
		release:   release,
	})
	apicommon.HTTPWriteJSONStatus(w, http.StatusAccepted, &apicommon.EnqueuedResponse{JobID: jobID})
}

// maxPendingStatusChanges caps the status changes of one process queued or running at once.
const maxPendingStatusChanges = 4

// statusChangeSlots counts, per process, the status changes queued or running in this service
// process. The zero value is ready to use.
type statusChangeSlots struct {
	mu    sync.Mutex
	inUse map[bson.ObjectID]int
}

// acquire takes one of processID's slots, or reports false when all are taken. The returned
// release frees it; calling it again is a no-op.
func (s *statusChangeSlots) acquire(processID bson.ObjectID) (release func(), ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.inUse[processID] >= maxPendingStatusChanges {
		return nil, false
	}
	if s.inUse == nil {
		s.inUse = make(map[bson.ObjectID]int)
	}
	s.inUse[processID]++
	return sync.OnceFunc(func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.inUse[processID] <= 1 {
			delete(s.inUse, processID)
			return
		}
		s.inUse[processID]--
	}), true
}

// queuedStatusChange is an accepted status change waiting for its organization's tx lock.
type queuedStatusChange struct {
	jobID     string
	targets   []db.VotingProcessQuestion // published targets, as validated when accepted
	status    models.ProcessStatus
	orgSigner *ethereum.SignKeys
	waiter    *orgTxWaiter
	release   func() // frees the process slot; once-only
}

// runQueuedStatusChange waits for the organization's tx lock, re-validates the targets against
// their current stored status and hands the submits to the tx queue. Authorization is the one
// checked when the request was accepted.
func (a *API) runQueuedStatusChange(sc *queuedStatusChange) {
	defer a.heldTxJobs.release(sc.jobID)
	statusStr := sc.status.String()
	// record writes the outcome and frees the process slot, whatever the write's result
	record := func(result *db.JobResult, runErr error) {
		sc.release()
		jobStatus, errMsg := db.JobStatusCompleted, ""
		if runErr != nil {
			jobStatus, errMsg = db.JobStatusFailed, runErr.Error()
		}
		if e := a.db.SetJobStatus(sc.jobID, jobStatus, result, errMsg); e != nil {
			log.Warnw("could not record status change job", "jobId", sc.jobID, "error", e)
		}
	}
	var orgLock *orgTxLock
	handedOff := false
	defer func() {
		if handedOff {
			return // the task owns the lock and the slot now
		}
		if r := recover(); r != nil {
			log.Errorw(fmt.Errorf("status change %s panicked: %v", sc.jobID, r), "status change panicked")
			record(nil, fmt.Errorf("panic: %v", r))
		}
		if orgLock != nil {
			orgLock.Unlock()
		}
		sc.release()
	}()
	orgLock = sc.waiter.wait()

	targets := make([]db.VotingProcessQuestion, len(sc.targets))
	entries := make([]db.QuestionJobResult, len(sc.targets))
	toSubmit := make([]int, 0, len(sc.targets))
	failed := 0
	for i := range sc.targets {
		entries[i] = db.QuestionJobResult{QuestionID: sc.targets[i].ID.Hex()}
		q, err := a.db.Question(sc.targets[i].ID)
		if err != nil {
			entries[i].Status = db.JobStatusFailed
			entries[i].Error = fmt.Sprintf("could not load question: %v", err)
			if errors.Is(err, db.ErrNotFound) {
				entries[i].Error = "question not found"
			}
			failed++
			continue
		}
		targets[i] = *q
		switch q.Status {
		case statusStr:
			entries[i].Status = db.JobStatusCompleted
			entries[i].NoOp = true
		case db.QuestionStatusEnded, db.QuestionStatusCanceled, db.QuestionStatusResults:
			entries[i].Status = db.JobStatusFailed
			entries[i].Error = fmt.Sprintf("question is %s and cannot change to %s", q.Status, statusStr)
			failed++
		default:
			entries[i].Status = db.JobStatusPending
			toSubmit = append(toSubmit, i)
		}
	}
	if len(toSubmit) == 0 {
		var err error
		if failed > 0 {
			err = fmt.Errorf("%d of %d questions failed to change status", failed, len(entries))
		}
		record(&db.JobResult{Status: statusStr, Questions: entries}, err)
		return
	}
	run := func() (*db.JobResult, error) {
		defer orgLock.Unlock()
		for _, i := range toSubmit {
			if err := a.submitStatusChange(sc.orgSigner, &targets[i], sc.status, statusStr); err != nil {
				entries[i].Status = db.JobStatusFailed
				entries[i].Error = err.Error()
				failed++
				continue
			}
			entries[i].Status = db.JobStatusCompleted
		}
		result := &db.JobResult{Status: statusStr, Questions: entries}
		if failed > 0 {
			return result, fmt.Errorf("%d of %d questions failed to change status", failed, len(entries))
		}
		return result, nil
	}
	if !a.enqueueTx(txTask{jobID: sc.jobID, run: run, record: record}) {
		record(nil, fmt.Errorf("tx queue full"))
		return
	}
	handedOff = true
}
```
`submitStatusChange` is unchanged.

Run: `gofumpt -l api; go build ./... && go vet ./api/ && echo OK`
Expected: `OK`.

Step 3: swagger, lint, qt patterns, harness.
- `PATH=$(go env GOPATH)/bin:$PATH make swagger` then `git diff --stat docs/swagger.yaml` → only the two 503 descriptions change (`Too many pending status changes for this process (50303), retry after Retry-After`, wrapped by swag over two lines). If `swag fmt` touched any `.go` file, keep only whitespace it requires and re-run gofumpt.
- `~/.cache/saas-backend/bin/golangci-lint run --new-from-rev=95f05d00 ./...` → `0 issues.`
- `./scripts/check-qt-patterns.sh` → `No qt anti-patterns found!`
- `bash ~/.cache/saas-backend/scratch/899a-harness.sh /home/lucasmenendez/saas-backend/.worktrees/feature-saas-qbq-epic 2>&1 | grep -E '^(--- |ok|FAIL)' | sort | uniq -c` → the four Task 1 lines plus `3 --- PASS: TestStatusChangeSlots`, and `ok`.
- `TestQueuedStatusChangeFreesItsSlot` and `TestStatusChangesQueueForTheOrgLock` run in CI (`go test -run 'TestQueuedStatusChangeFreesItsSlot|TestStatusChangesQueueForTheOrgLock|TestStatusChangeNoOpAndPerQuestionOutcomes' ./api/`), not locally.

Step 4: commit
`git -c commit.gpgsign=false commit -m "feat(processes): queue status changes behind the organization tx lock" -- api/processes_publish.go api/api.go api/processes_status_queue_test.go docs/swagger.yaml`

Interfaces: `statusChangeSlots.acquire(processID bson.ObjectID) (release func(), ok bool)`, `const maxPendingStatusChanges = 4`, `queuedStatusChange`, `(*API).runQueuedStatusChange(*queuedStatusChange)`.

### Task 3: AGENTS.md
Model: fast   Repo: same   Files: `AGENTS.md`
Goal: document the FIFO lock and queued status changes ("On-chain writes are asynchronous jobs").

Step 1: replace the bullet
```
- `a.orgTxLocks.lock(org)` serializes build→sign→submit per organization so two concurrent requests
  cannot read the same account nonce. The lock is handed to the worker and released after submit.
```
with
```
- `a.orgTxLocks` serializes build→sign→submit per organization so two concurrent requests cannot
  read the same account nonce. The lock is handed to the worker and released after submit. Waiters
  are served in arrival order (`enqueue` fixes the place; `tryLock` never overtakes; a waiter that
  gives up leaves the line). Publish and end date wait at most `orgTxLockTimeout` (10 s), then 503
  50303. A status change never does: its job is created and queued (`orgTxLocks.enqueue`) before the
  202, and re-validates its targets at its turn (`runQueuedStatusChange`). At most
  `maxPendingStatusChanges` (4) per process are queued or running; one more answers 503 50303.
```
Step 2: commit
`git -c commit.gpgsign=false commit -m "docs(agents): document the FIFO org tx lock and queued status changes" -- AGENTS.md`

## Merge and release
1. Full checks: `go build ./... && go vet ./...`; lint and qt patterns as in Global Constraints; harness (Task 2 Step 3) → all PASS with `-race`. The `./api` suite (AC3 and the AC2 DB paths) runs in CI: read the CI result after the push, especially `TestStatusChangesQueueForTheOrgLock`, `TestQueuedStatusChangeFreesItsSlot`, `TestStatusChangeNoOpAndPerQuestionOutcomes`, `TestOrgTxLockBoundedWait`, `TestLockOrBusy`, the publish/end-date/census-resize tests.
2. Before merge (spec constraint): check read-only with `gh` how long job polling waits before giving up, in `vocdoni/vocdoni-app` (dashboard status-change polling) and in `@vocdoni/api-client` (`vocdoni/vocdoni-integrator-sdk`, job polling helper), e.g. `gh search code --repo vocdoni/vocdoni-integrator-sdk "pollJob"` / `gh api repos/<repo>/contents/<path>`. Record both timeouts in the PR: a queued status change can now stay `pending` longer than before (no upper bound while the org lock is busy).
3. Issue/PR: a sub-issue of epic vocdoni/saas-backend#899 for Part A (contributing skill); the PR is stacked on #906 with `gh stack` (base = #906's branch), conventional title ≤100 chars. The PR description records: API changes (no 503 50303 for a busy org on both status endpoints, no 503 50301 — `failed` job `tx queue full` instead, new 503 50303 + `Retry-After: 10` at 4 pending per process, swagger 503 text), docs/SDK impact (suggest a vocdoni.io `stage` docs issue/PR for the jobs and voting-process status pages, and an integrator-sdk issue only if its polling timeout is too short; link or mark pending), the polling timeouts from step 2, and that `/integration` is not needed (no vocdoni-node change).
4. **Owner OK required before:** opening the sub-issue; pushing the branch; opening the PR (and `gh stack` submit); merging. Each separately.
5. Merge order: #906 first, then this PR (restack with `gh stack` if #906 changes). Release follows the normal `main → stage → lts` promotion; no migration, no config; rollback is a revert.
6. Post-merge: on stage, close then open two questions back to back from the dashboard: both 202, both jobs complete in order, no 503.
