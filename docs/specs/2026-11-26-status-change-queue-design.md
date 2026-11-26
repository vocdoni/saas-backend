# Status changes queue for the org tx lock and never leave the stored status behind: design

Status: draft   Class: architectural (concurrency on the org tx lock, voting-adjacent state)
Owner decisions (2026-11-26):
- Every org-lock taker joins one FIFO per organization; status changes wait with no timeout,
  publish / end-date keep their bounded wait then 503, nobody can overtake an earlier waiter.
- Over the per-process cap of pending status changes: `503 50303` with `Retry-After`.
- A status-change tx not seen mined within 40 s keeps being polled under the lock (bounded);
  only if still unmined then is the question handed to the syncer.
- Such a still-unconfirmed question's job entry is `failed` with an "unconfirmed" error.

Source: epic vocdoni/saas-backend#899 §3 (both items). Two PRs, stacked on #906:
Part A (queue) then Part B (slow mining).

## Problem

An organizer running an assembly question by question closes question N and opens N+1 from the
dashboard. Each status change is an on-chain tx that holds the organization's tx lock until mined
(`enqueueStatusChange` / `submitStatusChange`, `api/processes_publish.go:1441`, `:1570`;
`account/process.go:360-371` waits up to 40 s). Any other request waits at most `orgTxLockTimeout`
(10 s, `api/jobqueue.go:82`) and answers `503 50303` (`lockCtx`, `:88-105`). So "open next" is refused
whenever a previous status change, a census resize (late members), an end-date change or a publish
holds the lock; the dashboard shows "busy" and does not retry.

If mining is not seen within 40 s, `submitStatusChange` returns an error: the stored status is not
written and no confirm is enqueued (`:1585-1590`), but the tx may be mined seconds later. The CSP
authorizes signing from the stored status (`unvotableElection`), so after a "close" it keeps signing
ballots the chain rejects, and after an "open" it refuses a question the chain opened. The lock is
released (`defer orgLock.Unlock()`) with the tx possibly still pending, so the next tx can be built on a
stale account nonce. Convergence today depends on read-triggered reconciles, throttled to 30 s, and the
syncer's poll interval is 60 s by default (`cmd/service/main.go:113`).

## Goals

1. A status change is never refused for a busy organization: the job is created at once and stays
   `pending` until its turn (Part A).
2. Waiters for an organization's tx lock are served in arrival order, whoever they are (Part A).
3. Stacked clicks cannot pile up: at most `maxPendingStatusChanges` (4) status changes per process
   are queued or running; one more answers `503 50303` with `Retry-After` and creates nothing (Part A).
4. A queued status change re-validates its transitions when it gets the lock (Part A).
5. A status-change tx that is mined late still updates the stored status, and the lock is not released
   while that tx may still be pending, within a bounded wait (Part B).
6. A tx still unmined after that bound never leaves the stored status disagreeing with the chain once
   the chain moves: the syncer converges it (Part B).

## Non-goals

- Making publish, end-date or census resize asynchronous (they keep their current request contract).
- A distributed lock (single-instance assumption stays, as documented on `orgTxMutex`).
- Persisting the queue across restarts (a restart sweeps unheld pending jobs as interrupted, as today).
- Pushing status changes to voters (SSE), app/SDK changes (the dashboard already treats a slow job as
  still working, vocdoni-app `src/queries/status-job.ts`).

## Current state

- `orgTxMutex` (`api/jobqueue.go:38-117`): a one-slot channel per org. `lock` blocks, `tryLock` takes
  it only if free, `lockCtx` waits up to `orgTxLockTimeout` or the request context then `ErrOrgTxBusy`,
  `lockOrBusy` maps that to `ErrServerBusy`. Go's channel send queue gives no explicit fairness
  guarantee across these three ways of taking it.
- Takers: status change (`processes_publish.go:1511`, `lockCtx`), publish request (`:478`, `lockCtx`),
  publish worker retries (`:581`, `lock`), end date (`processes_end_date.go:244`, `lockCtx`), census
  resize (`processes_admin.go:1198` `tryLock`, else `:1212` background `lock` with `heldTxJobs`).
- `heldTxJobs` (`jobqueue.go:177-225`): jobs held by a task or waiter in this process are heartbeated;
  an unheld pending job is swept as interrupted.
- `enqueueStatusChange` validates transitions (no-op for "already in status", 400 for terminal) before
  taking the lock, then holds the lock across the whole batch in one `txTask`.
- statussync: `EnqueueConfirm(upstreamID, expected)` polls until the chain reaches `expected`, writes
  with compare-and-set on `expected`; `EnqueueReconcile(upstreamID, known)` reads once and CASes from
  `known` (`statussync/statussync.go:126-250`).

## Design — Part A: FIFO lock and queued status changes

### FIFO `orgTxMutex`

Replace the one-slot channel with an explicit per-org queue:
```go
type orgTxQueue struct {
	held    bool
	waiters []chan struct{} // FIFO; each is closed when its waiter is granted the lock
}
```
guarded by `orgTxMutex.mu`. Operations keep their names and contracts:
- `lock(addr)`: if not held and no waiters, take it; else append a waiter and block until granted.
- `tryLock(addr)`: take it only if not held **and** no waiters (it never overtakes).
- `lockCtx(ctx, addr)`: like `lock`, but give up after `orgTxLockTimeout` or `ctx.Done()`: remove
  its waiter under `mu`; if it was granted in the meantime (race), keep the lock and return it.
- `lockOrBusy`: unchanged on top of `lockCtx`.
- `orgTxLock.Unlock()` (idempotent via `sync.Once`, as today): under `mu`, hand the lock to the first
  waiter (close its channel, `held` stays true) or mark it free.
The `locks` map entry may be dropped when free with no waiters (bounded growth); optional.

### Queued status change

`enqueueStatusChange` keeps everything before the lock (published targets, transition validation,
all-no-op fast path, org and signer load) and changes the rest:
1. Cap: an in-memory per-process counter (`statusChangeSlots`, keyed by process id, under a mutex)
   counts status changes queued or running. If it is at `maxPendingStatusChanges` (4), answer
   `ErrOrgTxBusy` with `Retry-After: orgTxLockRetryAfter` (10 s) and create nothing.
2. Create the job (`CreateTxJob`, pending), `heldTxJobs.hold(jobID)`, answer 202 at once.
3. In a goroutine: take `orgTxLocks.lock(org)` (FIFO, no timeout). Re-load the target questions and
   re-run the transition check against their current stored status: a question now already in the
   status becomes a no-op entry, one now terminal becomes a failed entry ("question is X and cannot
   change to Y"); if nothing is left to submit, record the job completed/failed and release the lock.
   Otherwise `enqueueTx` the same `run`/`record` as today (the run releases the lock). If the tx queue
   is full, record the job failed ("tx queue full") and release the lock.
4. The slot is released and `heldTxJobs.release` runs when the job's outcome is recorded (or on any
   early failure).
The org signer is restored with the nonce read when the lock is granted, not at request time.

`Retry-After` is set on the 503 for both the cap and (unchanged otherwise) any existing `lockCtx` 503.

## Design — Part B: slow mining

- `account`: split the wait so callers can tell "not sent" from "sent, not yet mined": `SubmitSignedTx`
  keeps its contract; a new `SubmitSignedTxWait(stx, wait time.Duration) (hash, data, error)` returns a
  sentinel `ErrTxNotMined` (wrapping the hash) when the send succeeded but mining was not seen in `wait`.
- `submitStatusChange` uses a longer bound for status changes, `statusChangeMineWait = 3 * time.Minute`,
  still under the org lock (Part A makes the longer hold invisible to other callers as a 503).
- Mined within the bound: unchanged (write stored status, `enqueueConfirm`).
- `ErrTxNotMined` after the bound: do not write the stored status; call
  `a.enqueuePendingStatus(q.UpstreamID, known=q.Status, expected=statusStr)` — a syncer task that polls
  like a confirm but writes with CAS from `known` (the old stored status): when the chain reaches
  `expected`, CAS `known → expected`; on give-up, CAS `known → chainStatus`. The job entry is `failed`
  with `"status change sent but not confirmed in 3m0s; the stored status will follow the chain"`.
- statussync gains the third task kind (pending) next to confirm and reconcile; poll cadence for it
  is `min(interval, 10s)` so convergence after late mining is within about one block, independent of
  the 60 s default interval.

## Compatibility and rollout

API: `PUT /processes/{id}/questions/status` and the single-question variant no longer answer
`503 50303` for a busy organization; they answer 202 and the job may stay `pending` longer. A new
`503 50303` + `Retry-After` appears when 4 status changes for the process are already pending. Swagger
descriptions updated. Other endpoints keep their contracts; their 503 is now fair (no overtaking).
No schema or config change; no migration. Rollback is a revert.

## Failure modes and security

- Lock fairness bug = deadlock or double grant: the queue is only touched under `mu`; grant happens in
  `Unlock` exactly once (`sync.Once`); a timed-out `lockCtx` that raced a grant keeps the lock.
- Goroutine lifetime: each queued status change has one goroutine that ends when its job is recorded;
  bounded by the cap (4 per process).
- Restart while queued: the job is unheld and swept as interrupted (existing behaviour).
- A stale transition after waiting: re-validated at lock time (Goal 4).
- Slow chain: the lock may be held up to 3 min per status-change tx; queued callers wait, they are
  not refused.
- Only org admins/managers reach these endpoints (unchanged auth).

## Acceptance criteria

- [ ] AC1 (A): unit tests for `orgTxMutex`: FIFO grant order across `lock` / `lockCtx` / `tryLock`;
  `tryLock` fails while a waiter is queued; a timed-out `lockCtx` is removed and does not consume a
  grant; the race where it is granted at timeout keeps the lock; `Unlock` twice is harmless; `-race`.
- [ ] AC2 (A): unit test for the per-process cap counter (acquire up to 4, fifth refused, release).
- [ ] AC3 (A): integration (`api/`, CI): two status changes in a row on one process both answer 202
  (no 503) and both jobs complete in order; a status change while the lock is held answers 202 and
  completes after release; the fifth pending change answers 503 50303 with `Retry-After`; a queued
  change whose target became terminal meanwhile records that entry failed.
- [ ] AC4 (B): unit test for `ErrTxNotMined` from `SubmitSignedTxWait` and statussync's pending task
  (chain reaches expected → CAS from known; give-up → CAS to chain; stored status changed by someone
  else meanwhile → no write).
- [ ] AC5 (B): `submitStatusChange` on `ErrTxNotMined` leaves the stored status, enqueues the pending
  task and records the unconfirmed entry (unit with fakes or integration).
- [ ] AC6: `make swagger`, lint, qt-patterns, gofumpt, `go test -race ./...` except `./api` locally.

## Constraints

AGENTS.md Go conventions; comments 1-3 lines; unsigned conventional commits; PR records docs/SDK
impact (dashboard unaffected; vocdoni.io jobs page may mention the new 503 cap).

## Open questions

None.
