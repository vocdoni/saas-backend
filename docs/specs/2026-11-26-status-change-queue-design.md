# Status changes queue for the org tx lock and never leave the stored status behind: design

Status: audited   Class: architectural (concurrency on the org tx lock, voting-adjacent state)
Owner decisions (2026-11-26):
- Every org-lock taker joins one FIFO per organization; status changes wait with no timeout,
  publish / end-date keep their bounded wait then 503, nobody can overtake an earlier waiter.
- Over the per-process cap of pending status changes: `503 50303` with `Retry-After`.
- A status-change tx not seen mined within 40 s keeps being polled under the lock (bounded);
  only if still unmined then is the question handed to the syncer.
- Such a still-unconfirmed question's job entry is `failed` with an "unconfirmed" error.
- Accepted: publish and end-date answer 503 more often while status changes run or queue (making
  end-date asynchronous is a separate epic item).
- A restart must not lose a status change's follow-up: it is persisted on the question
  (2026-11-27, replaces the earlier "documented exception").

Source: epic vocdoni/saas-backend#899 §3 (both items). Two PRs, stacked on #906:
Part A (queue) then Part B (slow mining).

## Problem

An organizer running an assembly question by question closes question N and opens N+1 from the
dashboard. Each status change is an on-chain tx that holds the organization's tx lock until mined
(`enqueueStatusChange` / `submitStatusChange`, `api/processes_publish.go:1441`, `:1570`;
`account/process.go:360-371` waits up to 40 s). Any other request waits at most `orgTxLockTimeout`
(10 s, `api/jobqueue.go:82`) and answers `503 50303` (`lockCtx`, `:88-105`). So "open next" is refused
whenever a previous status change, a census resize (late members), an end-date change or a publish
holds the lock.

If mining is not seen within 40 s, `submitStatusChange` returns an error: the stored status is not
written and no confirm is enqueued (`:1585-1590`), but the tx may be mined later (the Vochain keeps a
tx in the mempool for 60 blocks, about 10 min). The CSP authorizes signing from the stored status
(`unvotableElection`), so after a "close" it keeps signing ballots the chain rejects, and after an
"open" it refuses a question the chain opened. The lock is released with the tx possibly still
pending, so the next tx can be built on a stale account nonce (read at build time,
`account/process.go:285-294`; the chain requires an exact match). Convergence today depends on
read-triggered reconciles (30 s throttle); the syncer's poll interval is 60 s by default.

## Goals

1. A status change is never refused for a busy organization: the job is created at once and stays
   `pending` until its turn (Part A).
2. Waiters for an organization's tx lock are served in request order, whoever they are (Part A).
3. At most `maxPendingStatusChanges` (4) status changes per process are queued or running; one more
   answers `503 50303` and creates nothing (Part A).
4. A queued status change re-validates its targets when it gets the lock (Part A).
5. A status-change tx mined within `statusChangeMineWait` (3 min) updates the stored status as today,
   and the lock is not released while that tx may still be pending within that bound (Part B).
6. A tx still unmined after that bound is followed by the syncer until the Vochain can no longer
   mine it (mempool TTL), and the stored status is converged to the chain without anyone reading
   the process (Part B).
7. A service restart at any point after a status-change tx is sent loses neither that follow-up nor
   an ordinary confirm: both are persisted on the question and resumed when the syncer starts (Part B).

## Non-goals

- Making publish, end-date or census resize asynchronous (they keep their current request contract).
- A distributed lock (single-instance assumption stays, as documented on `orgTxMutex`).
- Persisting the status-change queue itself (a restart before the tx is sent sweeps the job as
  interrupted, as today; nothing was sent).
- Pushing status changes to voters (SSE); app/SDK changes.

## Current state

- `orgTxMutex` (`api/jobqueue.go:38-117`): a one-slot channel per org; `lock` blocks, `tryLock` takes
  it only if free, `lockCtx` waits up to `orgTxLockTimeout` or the request context then `ErrOrgTxBusy`,
  `lockOrBusy` maps that to `ErrServerBusy`. The same type also backs `walletLocks`,
  `censusGrowthLocks`, `managedOrgLocks`, `writerLocks` and `draftLocks` (`api/api.go:336-348`).
- Tx-lock takers: status change (`processes_publish.go:1511`, `lockCtx`), publish request (`:478`,
  `lockCtx`), publish worker retries (`:581`, `lock`), end date (`processes_end_date.go:244`,
  `lockCtx`), census resize (`processes_admin.go:1198` `tryLock`, else `:1212` background `lock` with
  `heldTxJobs`).
- `heldTxJobs` (`jobqueue.go:177-225`): jobs held by a task or waiter in this process are
  heartbeated; an unheld pending job is swept as interrupted. `enqueueTx` takes its own hold.
- `enqueueStatusChange` validates transitions (no-op for "already in status", 400 for terminal) before
  taking the lock; one `txTask` loops over the batch under one lock hold. A full tx queue answers
  `503 50301` today. Every 503 already carries `Retry-After: 10` (`errors/errors.go:155-159`).
- statussync: confirm (`expected` set) polls up to `ConfirmTimeout / interval` attempts, CAS on
  `expected`; reconcile (`known` set) reads once, CAS from `known`. The loop wakes on an enqueue or
  every `interval` (`statussync/statussync.go:111-121`). The queue is in memory.

## Design — Part A: FIFO lock and queued status changes

### FIFO `orgTxMutex`

Replace the one-slot channel with an explicit per-org queue, guarded by `orgTxMutex.mu`:
```go
type orgTxQueue struct {
	held    bool
	waiters []chan struct{} // FIFO; a waiter's channel is closed when it is granted the lock
}
```
- `enqueue(addr) *orgTxWaiter`: under `mu`, take the lock at once if free and no waiters (returns a
  granted waiter), else append a waiter; never blocks. It fixes the queue position.
- `(w *orgTxWaiter) wait() *orgTxLock` blocks until granted; `waitCtx(ctx, timeout)` gives up after the
  timeout or `ctx.Done()`: under `mu` it removes its waiter; if it was granted in the meantime it keeps
  the lock and returns it.
- `lock(addr)` = `enqueue(addr).wait()`; `lockCtx(ctx, addr)` = `enqueue` + `waitCtx(ctx,
  orgTxLockTimeout)` returning `ErrOrgTxBusy` on give-up; `lockOrBusy` unchanged on top of it.
- `tryLock(addr)`: take it only if not held **and** no waiters (never overtakes).
- `orgTxLock.Unlock()` (idempotent via `sync.Once`): under `mu`, hand the lock to the first waiter
  (close its channel, `held` stays true) or mark it free.
- The `locks` map keeps its entries, as today. The other five lock families get the same FIFO order
  and no other change; `TestOrgTxLockBoundedWait` and `TestLockOrBusy` must pass unmodified.

### Queued status change

`enqueueStatusChange` keeps everything before the lock (published targets, transition validation,
all-no-op fast path — taken only when no status change of the process is pending, else the
request queues and is re-validated at its turn, so it cannot overtake an earlier change —, org load, org signer restore — the signer derives from the stored key salt; the
chain account nonce is read when each tx is built, under the lock). Then:
1. Cap: an in-memory per-process counter (`statusChangeSlots`, keyed by process id, under a mutex)
   counts status changes queued or running. At `maxPendingStatusChanges` (4) answer
   `errors.ErrOrgTxBusy.Withf("too many pending status changes for this process")` (Retry-After is
   already set by `Error.Write`) and create nothing.
2. Create the job (`CreateTxJob`, pending), `heldTxJobs.hold(jobID)`, join the FIFO with
   `orgTxLocks.enqueue(org)` **before answering**, then answer 202.
3. A goroutine (no request-scoped values; `defer heldTxJobs.release(jobID)`; a deferred `recover`
   that records the job failed) waits for the grant, then re-loads the targets and re-runs the
   transition check against their current stored status: already in the status → no-op entry; now
   terminal → failed entry ("question is X and cannot change to Y"); no longer exists → failed entry
   ("question not found"). If nothing is left to submit, record the job (completed, or failed if any
   entry failed) and release the lock. Otherwise `enqueueTx` the same `run`/`record` as today (the run
   releases the lock). If the tx queue is full, record the job failed ("tx queue full") and release
   the lock. Authorization is the one checked when the request was accepted.
4. Release, each exactly once: the slot through one `sync.OnceFunc`, called by the handler on any
   failure before the goroutine starts, by the goroutine on every path that does not hand a task to
   the queue (deferred), and otherwise by `record` before and regardless of its `SetJobStatus` result.

## Design — Part B: slow mining

- `account`: `SubmitSignedTxWait(stx, wait) (hash, data, error)` sends and waits `wait`. When the send
  succeeded and mining was not seen it returns the hash and an error matching
  `errors.Is(err, ErrTxNotMined)`. `SubmitSignedTx` becomes a call to it with 40 s and keeps its
  signature; its timeout error now also matches `ErrTxNotMined`.
- `submitStatusChange` uses `statusChangeMineWait = 3 * time.Minute` (a `var`, so tests can shorten
  it), under the org lock. Queued status changes do not see the longer hold; publish and end-date do:
  they keep their 10 s bounded wait, so they answer `503 50303` for as long as status changes are
  running or queued ahead of them (accepted).
- Mined within the bound: unchanged (write stored status, `enqueueConfirm`).
- `ErrTxNotMined`: do not write the stored status; `a.enqueuePendingStatus(q.UpstreamID, known=q.Status,
  expected=statusStr)`; the entry is `failed` with `"status change sent but not confirmed in 3m0s; the
  stored status will follow the chain"`.
- After the first `ErrTxNotMined` in a batch, nothing else is submitted: every remaining question gets
  a `failed` entry `"not sent: an earlier status change of this batch is still unconfirmed"`. A job
  therefore holds the lock at most `statusChangeMineWait` past its last mined tx.
- statussync gains a third task kind, **pending** (`known != ""` and `expected != ""`), next to confirm
  (`known == ""`) and reconcile (`expected == ""`):
  - cadence `pendingInterval = min(interval, 10 s)`; the loop sleeps until the earliest `nextAt` of any
    queued task, capped at `interval` (today it always sleeps `interval`);
  - polled for `pendingTimeout = 8 * time.Minute`, independent of `ConfirmTimeout`: with the 3 min
    under the lock that outlives the Vochain mempool TTL (60 blocks, about 10 min). Attempts =
    `pendingTimeout / pendingInterval`; reschedules and chain-read retries use `pendingInterval`;
  - chain reaches `expected`: CAS `known -> expected`, record `endedAt`, drop;
  - give-up: CAS `known -> chainStatus`, drop;
  - dedup in `add`: a reconcile never replaces a pending task (as for a confirm); a confirm or a newer
    pending task replaces it.
  Cost: one election read per pending question every 10 s, for at most 8 min.

### Restart safety: the follow-up is persisted on the question

- `db.VotingProcessQuestion` gains `PendingStatus *PendingStatusChange` (`bson:"pendingStatus,omitempty"`,
  `json:"-"`, never on the wire): `{Known, Expected string; Until time.Time}`. Optional field, no
  migration; questions without it behave as today.
- `submitStatusChange` writes it **before sending** the tx (`db.SetQuestionPendingStatus(id, {known:
  q.Status, expected: statusStr, until: now + statusChangeMineWait + pendingTimeout})`); if the send
  itself fails (nothing reached the chain), it clears it (`db.ClearQuestionPendingStatus`).
- Mined in time: unchanged (optimistic `SetQuestionStatus`, `enqueueConfirm`). Not mined: pending task.
- The terminal writes of a confirm or pending task (reached `expected`, or give-up) clear the field in
  the same update as the status CAS: `SetQuestionStatusSynced` gains a variant (or flag) that also
  `$unset`s `pendingStatus`; read-triggered reconciles never clear it.
- `Syncer.Start` first resumes: `db.QuestionsWithPendingStatus()` (startup-only query, no index; the
  field is rare and short-lived). For each: `Until` passed → one reconcile read from `Known` (if the
  stored status still equals `Known`, else from the stored value) and clear; stored == `Expected` →
  confirm with the attempts left until `Until`; stored == `Known` → pending task with the attempts left;
  anything else (changed meanwhile) → clear.
- Covered: restart during the 3 min wait, after the hand-off, and during an ordinary confirm.
  Not covered (nothing to follow): restart while the change is still queued, before its tx is sent.

## Compatibility and rollout

API, both `PUT /processes/{processId}/questions/status` and `PUT .../questions/{questionId}/status`:
- no `503 50303` for a busy organization any more: 202, and the job stays `pending` until its turn
  (no upper bound);
- no `503 50301` any more: a full tx queue is a `failed` job with error `tx queue full`;
- new `503 50303` (+ `Retry-After: 10`) when 4 status changes of the process are pending;
- a question entry may be `failed` with `status change sent but not confirmed in 3m0s; ...`: the tx may
  still be mined, and the stored status follows the chain; later entries of that batch `not sent`;
- swagger `@Failure 503` on both handlers becomes
  `"Too many pending status changes for this process (50303), retry after Retry-After"`.
Other endpoints keep their contracts; their 503 is now fair (no overtaking) and more likely while
status changes are queued or a status-change tx is slow (lock held up to 3 min instead of 40 s).
No schema or config change; no migration. Rollback is a revert.

## Failure modes and security

- Lock bug = deadlock or double grant: the queue is only touched under `mu`; grant happens in `Unlock`
  exactly once (`sync.Once`); a timed-out waiter that raced a grant keeps the lock.
- Goroutine lifetime: one per queued status change, ends when its job is recorded; bounded by the cap.
  A panic in it is recovered and records the job failed (`runTxTask`'s recover only covers the task).
- Restart while queued: the job is unheld and swept as interrupted (existing behaviour); no tx was sent.
  Restart after the tx was sent: the follow-up is resumed from `pendingStatus` at startup (Goal 7).
  The job of an interrupted status change is still swept as interrupted; the stored status converges.
- Stale transition after waiting: re-validated at lock time.
- A role revoked while a change is queued does not cancel it (bounded by the queue wait).
- Slow chain: one status-change job holds the lock at most 3 min past its last mined tx.
- Only org admins/managers reach these endpoints (unchanged auth).

## Acceptance criteria

- [ ] AC1 (A): unit tests for `orgTxMutex`: FIFO grant order across `lock` / `lockCtx` / `tryLock`;
  `enqueue` fixes the position before the wait starts; `tryLock` fails while a waiter is queued; a
  timed-out `lockCtx` is removed and does not consume a grant; the race where it is granted at timeout
  keeps the lock; `Unlock` twice is harmless; existing lock tests unchanged; `-race`.
- [ ] AC2 (A): unit test for the per-process cap counter (acquire up to 4, fifth refused, release); the
  slot is free again after job creation failure, a batch that became all no-op, tx queue full, and a
  completed job.
- [ ] AC3 (A): integration (`api/`, CI): two status changes in a row on one process both answer 202 (no
  503) and complete in request order; a status change while the lock is held answers 202 and completes
  after release; the fifth pending change answers 503 50303 with `Retry-After` and creates no job (job
  count of the organization unchanged); a queued change whose target became terminal meanwhile records
  that entry failed.
- [ ] AC4 (B): `account` unit test with an httptest node (as `txwait_test.go`): `SubmitSignedTxWait`
  returns `ErrTxNotMined` and the hash when the send succeeded and the wait ran out, and a plain error
  when the send failed. Integration (`api/statussync_test.go`, CI) for the pending task with
  `ProcessPending`: chain at expected → CAS from known; give-up → CAS to chain; stored status changed
  meanwhile → no write.
- [ ] AC5 (B): integration (`api/`, CI) with `statusChangeMineWait` shortened to expire before the tx is
  mined: the stored status is unchanged, the entry is `failed` with the unconfirmed error, later
  questions of the batch are `failed` "not sent"; once the tx is mined `ProcessPending` moves the stored
  status. With the default wait, a normal status change still completes.
- [ ] AC5b (B): integration (`api/statussync_test.go`, CI): `pendingStatus` is written before the send
  and cleared on send failure and on each terminal syncer write, not by a read reconcile; a fresh
  syncer started over questions carrying `pendingStatus` resumes confirm (stored == expected), pending
  (stored == known), clears a changed one, and reconciles-and-clears an expired one.
- [ ] AC6: `make swagger`, lint, qt-patterns, gofumpt, `go test -race ./...` except `./api` locally;
  AC3-AC5 integration parts run in CI only.

## Constraints

AGENTS.md Go conventions; comments 1-3 lines; unsigned conventional commits. Before Part A merges,
confirm in vocdoni-app and in `@vocdoni/api-client` how long job polling waits before giving up, and
record it in the PR. Update AGENTS.md ("On-chain writes are asynchronous jobs") for the queued status
change. PR records docs/SDK impact.

## Open questions

None.
