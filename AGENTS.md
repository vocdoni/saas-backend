# AGENTS.md

This file provides guidance to coding agents (Claude Code, Codex, etc.) when working with code in this repository.

## Overview

Vocdoni SaaS backend is a Go service that lets multiple users act on behalf of a single
organization on the Vocdoni Chain. It also acts as a **remote signer** for the Vocdoni SDK,
making the service transparent to SDK consumers. It manages organizations, members, censuses,
voting processes, wallet billing (Stripe), and a CSP (Credential Service Provider) that
authenticates voters and signs their ballots.

## Commands

```bash
make test        # go test -v ./...  (spins up MongoDB + Voconed via testcontainers — needs Docker)
make lint        # golangci-lint run
make swagger     # regenerate docs/swagger.yaml from swag annotations (run after changing API handlers/types)

./scripts/check-qt-patterns.sh   # quicktest anti-pattern gate — CI runs it alongside golangci-lint

# Run a single test / package
go test -run TestName ./api/
go test -v ./db/
# The api package is the slow one (~7 min for the whole suite) because every test
# publishes real elections against the Voconed container — always narrow with -run.

# Local dev stack (API + MongoDB + mongo-express on :8081)
cp example.env .env   # then edit secrets
docker compose up
# Optional add-ons via compose profiles (docker-compose.yml):
#   --profile with-ui      UI                     --profile with-vocone  local Voconed chain
#   --profile local-smtp   fake SMTP capture server
```

- **Tests require Docker.** `TestMain` starts ephemeral MongoDB (`mongo:7`) and Voconed
  containers via `testcontainers-go`, each test run using a random database name (`test.RandomDatabaseName()`).
  There are no unit-test-only mocks for the DB — integration tests hit a real containerized Mongo.
- After editing any API handler, route, or `apicommon` request/response type, run `make swagger`
  so `docs/swagger.yaml` stays in sync (it is generated from `//` swag annotations on `api/api.go` and handlers).
  Gotcha: `scripts/generate-swagger.sh` deletes `docs/swagger.yaml` before regenerating and calls
  `swag` without `$(go env GOPATH)/bin` on `PATH`, so on a machine without `swag` already installed
  it deletes the file and then fails. Put that directory on `PATH` (or run `swag fmt -d ./` and
  `swag init -g api/api.go -o docs --outputTypes yaml --parseDependency --parseInternal --parseDepth=4`
  by hand) if the target errors out.
- API integration tests drive the server over HTTP through generic helpers in `api/api_test.go`:
  `requestAndParse[T]`, `requestAndAssertCode`, `requestAndAssertError`, and `enqueueAndPollJob` /
  `pollJob` for the async job endpoints. Use those rather than hand-rolling requests.

## Architecture

Configuration flows through **Viper with the `VOCDONI_` env prefix** (e.g. `--mongoURL` flag ⇄
`VOCDONI_MONGOURL`). `cmd/service/main.go` wires every component into an `api.Config` and calls
`api.New(conf).Start()`. Services are optional and conditionally enabled based on whether their
config is present (SMTP, Twilio SMS); Stripe is required.

### Voting processes: one question = one on-chain election

A `db.VotingProcess` (`/processes`) is a *container* of `db.VotingProcessQuestion`s, and **each
question is its own on-chain election**, identified after publish by its `UpstreamID`. So a voter
casts one vote transaction per question, holds one CSP signature per question, and one nullifier
per question. Anything taking an on-chain election id resolves it with `db.QuestionByUpstreamID`.
Voter-facing CSP handlers live in `csp/handlers/processes.go`.

A question may restrict who can vote with `EligibleMemberIDs`; **an empty list means the whole
census, by design**. The census is never "everyone in the org": it only holds the members an admin
added to it (directly or through a group). So when a revocation pulls the last named member out of
a restricted question (`db/census_revocation.go`), the question falls back to the whole census and
`resizeEmptiedQuestions` grows its on-chain size to fit. That is the intended behaviour, not an
authorization hole; don't report it as one or "fix" it by refusing the revocation.

The legacy `/process` + `/process/bundle` API (#722) is gone, but its `processes`/`processBundles`
collections are still **read**: `GET /processes` projects legacy rows, managed-org teardown deletes
them, and `parseRelayVote` in `api/process_vote.go` tries `db.ProcessByAddress` before
`db.QuestionByUpstreamID`. Nothing writes to them anymore — do not add writers.

A consequence worth internalizing: because one voter action fans out to N elections, several
endpoints exist purely in batch form so a voter cannot end up half-done — `POST /votes` (relay),
`POST /votes/verify`, `POST /processes/{processId}/sign-batch`. They share a shape: cap the body,
validate/authorize the **whole** batch before doing anything, then act.

### On-chain writes are asynchronous jobs, not request-scoped

Any endpoint that submits a transaction returns **202 + `{"jobId": ...}`** and the caller polls
`GET /jobs/{jobId}`.

**Organization txs go through the ledger (`orgtx/`, collection `orgTxs`).** Every tx signed with an
organization key (publish, status change, end date, census resize) takes its nonce from
`a.ledger.Submit` (or `Resubmit`, which re-signs a live record at its own nonce: publish's
same-nonce rule). Under `a.orgTxLocks` (a one-slot lock, `lockCtx`: 10 s then 503 50303) it reserves
`max(chain nonce, highest live or mined record + 1)`, inserts the records as `live`, signs and
sends; it never waits for mining. Callers build and fund their txs before it; `Sign` only sets the
nonce.

- A question with a change not applied yet (a `live` record, or a `mined` one whose handler has not
  run; a publish record counts only for publish) refuses another change: 409 40905
  (`ErrQuestionChangePending`) for a request; the census resize waits (`SubmitWhenFree`). The chain
  checks a change against mined state, so changes of one question are never pipelined. An end date
  change is refused the same way when a later end of one of its questions already mined
  (`db.HasLaterMinedEndDate`, in the batch's `BeforeSend`): the chain would let it shorten the
  election.
- The confirmer (`Ledger.Run`, every `account.TxPollInterval`) settles records `mined` or `dead`
  (`rejected`, `superseded` after two passes, `expired` past `MempoolTTL` + margin; `Submit` itself
  kills those it never sent as `notSent`, which never drains) with conditional updates, runs each
  settle handler once (`HandledAt`), and finishes the job (`FinishJob`, conditional on `pending`). A
  stall at the next nonce is first resent unchanged from the record's stored bytes, stored only
  right before its send (`resendStalled`, 3 times at most; it dies only when CheckTx refuses those
  bytes, `account.CheckTxRejected`, and one never sent dies `notSent`); a dead nonce under live ones
  (not a `superseded` one: its nonce was consumed), or a stall resending did not cure, drains the
  organization: `Submit` answers 503 until no record is live (a publish is refused before its
  debit), `Resubmit` too unless its lowest nonce is the account's; the records behind it fail as
  `gap` (a census resize is resent once). At start (`Ledger.Start`, before `superviseTxJobs`) it
  adopts the jobs of records left live or unhandled.
- Deploys must stop the old instance before starting the new one: the lock is in-memory. The partial
  unique index on (`orgAddress`, `nonce`) refuses a second writer's nonce as a safety net.

The task queues are `api/jobqueue.go`:

- `a.enqueueTx(txTask{...})` pushes a publish attempt onto the organization `txQueue` (128 slots, 8
  workers); `a.enqueueRelayTxBatch(tasks)` onto the vote relay one (384 slots, 128 workers), taking
  all the slots or none. A full queue is a 503, except for a voting-process publish, which treats it
  as a transient failure: the job stays `pending` and `publishWorker.finish` re-enqueues with
  backoff (`publishRetryAttempts`), crediting the payer's wallet back if the retries run out before
  anything is mined (`reversePublishDebit`).
- A `txTask.run` closure does the submit *and* waits for the tx to be mined, so it blocks a worker
  the whole time — never spend one on work that isn't an on-chain submit.
- `txTask.record` overrides how the outcome is written. Tasks sharing one job (the envelopes of a
  batch relay) need it, or the first to finish would mark the whole job terminal.

`statussync/` closes the loop in the other direction: an enqueue-driven worker that reconciles a
published question's stored status against the Vochain, triggered by API status changes and by
reads, rather than by a timer.

Component packages (each is a focused service composed in `main.go`):

- **`api/`** — the HTTP server (chi router + JWT auth via `jwtauth`). `initRouter()` in `api/api.go`
  registers all routes in two `chi` groups: a **protected group** (behind `jwtauth.Verifier` +
  `a.authenticator`) and a **public group** (login, registration, webhooks, voter-facing CSP
  endpoints, `/ping`). Handlers live in topic files (`organizations.go`, `processes*.go`,
  `org_members.go`, `organization_groups.go`, etc.); every route path constant is in `api/routes.go`.
  `api/apicommon/` holds shared request/response types and helpers (`HTTPWriteJSON`, `UserFromContext`).
- **`db/`** — MongoDB storage layer (`MongoStorage`). One file per collection/domain
  (`organizations.go`, `org_members.go`, `census.go`, `process.go`, `jobs.go`...). Collections are
  fields on `MongoStorage` initialized in `mongo.go`. Schema migrations live in **`migrations/`** and
  run via `RunMigrationsUp()`; register new ones with `migrations.AddMigration(version, name, up, down)` or `AddBreakingMigration`
  (see "Migrations" below).
  Setting `VOCDONI_MONGO_RESET_DB=true` drops all collections on startup (used by tests).
- **`csp/`** — Credential Service Provider: authenticates voters (via email/SMS challenge) and
  blind/ECDSA-signs their votes so they can cast on-chain. `csp/signers/` (saltedkey), `csp/handlers/`
  (HTTP), `csp/notifications/` (challenge queue). Signing key derives from the service `RootKey`.
- **`account/`** — wraps the Vocdoni blockchain account: signs transactions, funds accounts via
  faucet, computes election prices. This is the "remote signer" core.
- **`notifications/`** — `NotificationService` interface with `smtp/` (email) and `twilio/` (SMS)
  implementations, plus `mailtemplates/` (HTML/text email templates, loaded with `mailtemplates.Load()`).
  `FailoverService` composes multiple services and delivers via the first that succeeds; the service
  wires it from the optional `VOCDONI_BACKUPSMTP*` vars to fail over from the primary SMTP relay to a
  backup that shares the same sender identity. The CSP drains email/SMS through
  `csp/notifications.Queue`: a concurrent worker pool (default 16) with a per-provider circuit breaker.
  `SMSTestPrefixService` (env `VOCDONI_SMSTESTPREFIXES`) is a dev/staging-only wrapper: numbers
  matching a configured prefix get a fixed OTP (last 6 digits of the number, e.g. `+442079460123` →
  `"460123"`) without calling Twilio; e2e specs and manual QA use it to pass SMS 2FA. Refused at
  startup in production. Example prefixes are in `example.env`.
- **`orgtx/`** — the organization tx ledger: nonces, records (`db.OrgTx`) and the confirmer that
  settles them and finishes their jobs (see "On-chain writes" above). Its unit tests need only
  Docker for Mongo, with a fake chain.
- **`statussync/`** — enqueue-driven worker reconciling a published question's stored on-chain
  status with the Vochain (no timer sweep). Fed by two triggers: a status change via the API
  (confirm the tx landed; a dead status tx reconciles instead) and a read of a process/question
  (catch direct on-chain changes). Wired in `cmd/service/main.go` into `api.Config.StatusSyncer` (a
  nil enqueuer — as in tests — makes enqueues no-ops). The managed-org delete guard deliberately
  reads the chain *synchronously* rather than trusting the stored status.
- **`subscriptions/`** — roles and the fixed pay-per-process restrictions, the same for every
  organization (5 admins/managers, 50 000 members, 20 drafts, 15 questions per process,
  90-day processes). Subscription plans no longer limit anything; integrators are an `integrator`
  flag on the organization and are bounded only by their wallet balance and the optional spend
  cap they set per managed organization, except that one that never kept a wallet top-up manages a
  single organization (402, 40184; enforced in `api/organizations_managed.go`). The flag is set when the organization is created with
  `integrator: true` (`POST /organizations`); migration 0034 flagged the existing integrators (an
  `integratorLimits` override granting managed orgs, or without one an active non-default integrator
  plan; API keys alone do not count).
  There is no command to switch it later.
- **`stripe/`** — Stripe client, one-time wallet top-up checkouts, and the webhooks that credit,
  refund or dispute them (subscription, invoice and product events are acknowledged and ignored).
  `stripe/topup/` issues a manual top-up as a Stripe invoice (validation, customer resolution and
  evidence, the 7-day duplicate guard, the invoice); `cmd/topup` and the staff dashboard both run it.
  A member/group/process-census write sent with `charge` bills its growth under `censusGrowthLocks` and
  debits the wallet in the request; a short wallet stores a `censusGrowthOps` op (prepared member, no
  plaintext) and opens a top-up whose `growth_op_id` webhook applies it as the requester
  (`api/census_growth_charge.go`, `api/census_growth_ops.go`, `db/census_growth_ops.go`). An API key or
  a managed organization never gets that checkout (402). Charge needs an admin (plus `voting:write` for a
  key) only when a growth is due, by design: don't report that as a hole or make it unconditional.
- **`objectstorage/`** — S3-like object storage (images) backed by Mongo, with upload/download handlers.
- **`errors/`** — typed API `Error` (code + HTTP status + optional data), JSON-serializable; handlers
  return these. Predefined errors in `errors_definition.go`.
- **`internal/`** — shared primitives: `HexBytes`, birthdate parsing, phone/argon2 helpers.
- **`cmd/`** — `service/` (the API server), `userdel/` (GDPR user erasure), `topup/` (manual wallet
  top-up as a Stripe invoice, credited by the `invoice.paid` webhook), `localsmtp/` (dev SMTP capture).
- **`assets/`** are embedded via `embed.go` (`//go:embed all:assets`).

### Migrations

A rollback re-deploys the previous image on the same database, so an older binary must keep running
after newer migrations. Register a migration with `AddMigration` when the previous release keeps
working on the migrated data: a new index, collection, or optional field it ignores. Use
`AddBreakingMigration` when it removes, renames or rewrites anything the previous release reads or
writes, or adds data the new code needs every writer to fill. A breaking migration raises the
database's compat version (document `schema-compat` in the `migrations` collection) to its own
version, and `RunMigrationsUp` refuses to start (`db.ErrIncompatibleSchema`) a binary whose newest
breaking migration is below the stored compat version; such a rollback needs the down migration first.

## Conventions

These come from `.clinerules/` and `.gemini/styleguide.md` (the Vocdoni Go style guide):

- **Errors:** use `fmt.Errorf()` (not `errors.New()`) — project-specific preference. Always wrap with
  context: `fmt.Errorf("doing x: %w", err)`. Inspect with `errors.Is` / `errors.As`. Check every error.
- **Log/error message style:** start messages with a **non-capital letter**. Use structured key/value
  logging: `log.Infow("starting api server", "host", host, "port", port)`.
- **Formatting:** `gofumpt` (enforced by golangci-lint). Line length limit 130 (`lll`).
- **Function signatures:** if >3 params or returns, pack into a struct.
- **Docs:** all exported entities must have godoc comments starting with the entity name.
- **Testing with `quicktest` (`qt`):** use the right matcher, not `len()`+`Equals`:
  - `c.Assert(s, qt.HasLen, N)` not `c.Assert(len(s), qt.Equals, N)`
  - `c.Assert(v, qt.IsNil)` / `qt.Not(qt.IsNil)`, `qt.IsTrue`/`qt.IsFalse`, `qt.Contains`, `qt.DeepEquals`
  - `scripts/check-qt-patterns.sh` flags these anti-patterns.
- **Linting:** `revive` runs with `enable-all-rules`; a few rules (`exported`, `use-errors-new`,
  `add-constant`, complexity rules) are temporarily disabled in `.golangci.yml` — don't rely on them
  being off forever, but matching existing code is fine.
- **Commits & PR titles:** [Conventional Commits](https://www.conventionalcommits.org/)
  (`fix(orgs): ...`). CI lints both but reports via a sticky PR comment instead of failing.
- **Communication** (`.clinerules/04-communication.md`): be factually rigorous and direct; don't
  reflexively agree ("You're absolutely right!") when the statement may be wrong; state uncertainty
  explicitly rather than speculating.

## API source of truth, and what follows it downstream

**The API code is the source of truth**: the route constants in `api/routes.go`, the handlers in
`api/` and `csp/handlers/`, and every type they expose (`api/apicommon`, plus the `csp/handlers` and
`db` types that reach the wire). `docs/swagger.yaml` is generated from their swag annotations
(`make swagger`) and published to GitHub Pages by `.github/workflows/swag.yml`; it is the only API
reference in this repo. Never edit it by hand, and don't add hand-written endpoint docs or request
collections here; the hand-maintained `api/docs.md` and its companion `api/examples.http` were removed
after they drifted out of date. If the spec is wrong, fix the annotations: a `@Router` path must match
the route constant the handler is registered under.

Everything else follows the API and goes stale whenever it changes without a matching update:

- the developer guides integrators actually read (quickstart, census, voting processes, casting
  votes, jobs, results, quotas...), which live in [`vocdoni/vocdoni.io`](https://github.com/vocdoni/vocdoni.io)
  under `content/developers/docs/en/`;
- the [`vocdoni/vocdoni-integrator-sdk`](https://github.com/vocdoni/vocdoni-integrator-sdk) (see below).

When one of them disagrees with the code, the code is right and they are what needs fixing — never
"fix" the API or the spec to match stale docs.

Whenever a change alters anything an API consumer can observe — a route added, removed or renamed,
a request/response field, a status or error code, auth or permission rules, job/polling behaviour,
quota checks, or the voter (CSP) flow — **suggest opening an issue or a PR in `vocdoni/vocdoni.io`**
naming the affected page(s) and what changed. Mind vocdoni.io's branches: its `main` ships to
production with the next `lts` release, while `stage` is a content-only branch shown through the docs
version selector (`?version=stage`). Docs for a change that has not reached this repo's production
branch (`lts`) belong on `stage`, not `main`. `stage` is never deployed on its own, so once the
backend change reaches `lts`, the same follow-up must also get those docs onto vocdoni.io `main`
(e.g. a PR porting them from `stage`); vocdoni.io's own AGENTS.md has the details.

The same goes for the [`vocdoni/vocdoni-integrator-sdk`](https://github.com/vocdoni/vocdoni-integrator-sdk)
TypeScript SDK, which wraps this API (`@vocdoni/api-types` mirrors the request/response types,
`@vocdoni/api-client` the endpoints and job polling, `@vocdoni/api-voting` the CSP/vote flow). When a
change means the SDK must be updated — a type or endpoint it wraps changed — or should gain support for
a new feature, **suggest opening an issue or a PR in `vocdoni/vocdoni-integrator-sdk`** describing what
it needs.

Always record the docs/SDK impact in this repo's PR description: link the issue or PR once it exists,
or say it is still pending or was deferred — never leave it out, or reviewers will read the silence as
"no impact". Suggest the follow-up rather than doing it unasked: whether to open it, and where, is the
user's call.

## CI

`.github/workflows/main.yml` gates PRs on: `golangci-lint` (v2.15.0, `only-new-issues`),
`./scripts/check-qt-patterns.sh`, a clean `go mod tidy` diff, and `go test -failfast -timeout=45m ./...`
with coverage (a diff report is posted as a PR comment). It runs on pull requests and on pushes to
`main` only, so in practice every push to `main` builds and pushes a Docker image, while its `-race`
step and the `stage`/`release*` Docker conditions never fire. The branch flow is
`main → stage → lts` (`lts` is production), and promotion PRs (head branch `main`) skip commit
linting. `.github/workflows/swag.yml` regenerates `docs/swagger.yaml` on PRs (posting the diff as a
comment) and, on pushes to `stage`, commits the regenerated spec and deploys the Swagger UI.
`.github/workflows/integration.yml` tests against an unmerged vocdoni-node: a writer's PR comment
`/integration vocdoni-node=<ref>` (SHA, branch, tag or PR number, bare `<N>` or `#<N>`) swaps
`go.vocdoni.io/dvote` for that commit (a `go.mod` replace) and runs the suite against it. A SHA runs
once; a branch, tag or PR number sticks to the PR and re-runs on every push until `/integration reset`.
A failed run's reply includes the failing step's output, and each push run on a sticky PR posts its
result as a new comment. The workflow also has a `workflow_dispatch` input `vocdoni_node_ref`. Comment
runs use the workflow from `main`, and the push report runs the report script from the PR's base
branch, so these changes take effect after merge. See the README's "Testing against an unmerged vocdoni-node" section.

### When to post `/integration`

It checks compatibility, not vocdoni-node itself: that saas-backend still builds against that commit
(dvote Go API drift) and that the `api` suite still passes on its vocone (tx format, errors, status or
price rules). Neither repo's CI covers this otherwise.

Post the comment (as the first line, from an account with write access) on a saas-backend PR when:

- the PR needs a vocdoni-node change that is not merged or tagged yet (a new tx type or endpoint, a
  vocone fix, a dvote API change). Pin the vocdoni-node PR with `/integration vocdoni-node=<N>`
  (bare number; `#<N>` also works, but GitHub autolinks it to this repo) instead of committing a `replace` or a pseudo-version of an unmerged branch;
- a vocdoni-node PR touches packages this repo imports (`api`, `apiclient`, `vochain`, `vocone`,
  `crypto`...) and you want to know whether it breaks saas-backend before it merges;
- you are about to bump `go.vocdoni.io/dvote` in `go.mod`: check the target commit first.

Use a PR number or a branch to follow an in-flight vocdoni-node PR (sticky: every push here re-runs it), and a
SHA to check one exact commit once. A pin never ships: before merging, bump `go.mod` to the merged
vocdoni-node commit, then post `/integration reset`. Mention the pin and its result in the PR
description. Agents should post it on PRs they were asked to open or maintain, and otherwise suggest it.
Locally, `scripts/integration-pin-node.sh <ref> <dir>` does the same `replace`; never commit it.
