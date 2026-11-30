# Build against vocdoni-sequencer instead of vocdoni-node: design

Status: draft   Class: architectural
Owner decisions so far:
- 2026-11-30: finish #846 first (rebased on main, stacked base for this work).
- 2026-11-30: replace dvote with the vocdoni-sequencer module itself, not with a hand-written
  `chainclient` (#755 is stale: based on the old PAYG branch, built on closed vocdoni-node#1497).

## Problem
Dev and LTS run voconed from `vocdoni/vocdoni-sequencer` (#789), but saas-backend still builds
against vocdoni-node through `go.vocdoni.io/dvote v1.10.2-0.20260901150211-33a981e44494`:

- `go list -deps ./cmd/service` gives 2006 packages; `dvote/api` → `vochain` → `zkproof` pulls
  rapidsnark and wasmer, so the binary needs CGO and links `libwasmer.so` and `libgomp` (checked
  with `ldd`), which the images must ship (`Dockerfile:16-22`, `dev.dockerfile:12-21`).
- `test/voconed.go` runs vocdoni-node's in-process vocone, so the suite tests a chain that is no
  longer deployed (#916).

## Goals
1. No `go.vocdoni.io/dvote` in `go.mod`; every former dvote import comes from
   `github.com/vocdoni/vocdoni-sequencer` (same subpaths).
2. The service binary has no wasmer/rapidsnark dependency and no dynamic libs beyond libc;
   images stop shipping libwasmer and the prover libraries.
3. The test suite runs the sequencer's in-process vocone.
4. No change any SaaS API consumer can observe.

## Non-goals
- Retargeting the `/integration` tooling (`.github/workflows/integration.yml`,
  `scripts/integration-*.sh`, `scripts/integrationtest/`, ~1400 lines) from vocdoni-node to
  vocdoni-sequencer. It is a follow-up PR stacked on this one; until it lands `/integration`
  comments are not supported (stated in the PR).
- Switching to `CGO_ENABLED=0` or a distroless base image.
- Any change to the SaaS HTTP API, the CSP flow or the stored data.
- The hand-written `chainclient` of #755.

## Current state
- dvote packages imported (all `.go`): `api`, `apiclient`, `crypto/ethereum`, `crypto/saltedkey`,
  `crypto/zk/circuit` (only `test/voconed.go` after #846), `db`, `httprouter`, `log`, `types`,
  `util`, `vochain`, `vochain/genesis`, `vochain/state`, `vochain/state/electionprice`, `vocone`.
  All but `crypto/zk/circuit` exist in vocdoni-sequencer `main` (`146aadb9c1f3`) at the same path.
- `go.vocdoni.io/proto v1.15.14`; the sequencer requires `v1.19.0`.
- Smoke test (import rewrite + `go get` of `146aadb9c1f3` + `go mod tidy`): `go build ./...`
  fails only at `errors/errors.go:129` (`log.Level` removed) and `test/voconed.go`
  (`vocone.NewVocone` → `NewVoconeWith(dir, keys, Options)`, `api.NewAPI(router, path)`,
  `Attach` without storage, no `vc.Storage`, no `api.WalletHandler`). Packages depending on a
  broken one were not type-checked yet.
- The sequencer's vocone, in Pebble mode, refuses to start without `Options.IndexerDSN`
  (a Postgres DSN for the indexer, `vocone/vocone.go:320`).
- The sequencer module has no tags; it is pinned by pseudo-version and must be fetched with
  `GOPROXY=direct` for fresh commits (the public proxy served a stale module path once).

## Design
1. **Imports.** Rewrite `go.vocdoni.io/dvote/` → `github.com/vocdoni/vocdoni-sequencer/` in every
   `.go` file; `go get github.com/vocdoni/vocdoni-sequencer@<pinned main sha>`, bump
   `go.vocdoni.io/proto` to what the sequencer requires, `go mod tidy`. The pin is recorded in
   the PR; bumps follow the same rule `/integration` documents for dvote today.
2. **`errors/errors.go` log level.** Replace `log.Level()` with the sequencer logger's level
   (`log.Logger().GetLevel()` mapped to the existing ranks), keeping the "skip Sprintf for
   discarded lines" behaviour.
3. **Test chain.** `test/voconed.go` builds the vocone with `vocone.NewVoconeWith(dir, keys,
   vocone.Options{IndexerDSN: dsn})`, where `dsn` comes from a Postgres testcontainer started next
   to Mongo in each `TestMain` that starts a vocone (same lifecycle and random-name pattern as
   `test/mongodb.go`). The API is enabled with the handlers the SaaS calls that still exist
   (elections, votes, chain, accounts); the faucet/wallet handler is dropped (#c25f678d stopped
   claiming from it). Circuit setup is removed. Funding, tx costs and election price are set as
   today through the sequencer equivalents.
4. **Remaining compile drift.** Fix whatever the full type-check reveals with the smallest change
   that keeps behaviour; any drift that changes what the SaaS sends to or reads from the node is
   escalated as a deviation, not patched silently.
5. **Images.** Drop the libwasmer copy, `WASMER_PATH`/`LD_LIBRARY_PATH` and the
   `libomp-dev openmpi-common libgomp1` packages from `Dockerfile` and `dev.dockerfile`.
6. **Docs.** AGENTS.md and README stop describing the chain dependency as vocdoni-node/dvote where
   they describe the build or tests; the `/integration` sections get a one-line note that the
   tooling is being retargeted.

### Alternatives considered
| Option | Why not |
|---|---|
| Port #755's `chainclient` (~1100 lines) | Hand-maintained node types that can drift; tests would still run vocdoni-node's vocone until #916. |
| `chainclient` + sequencer tests | Both diffs; largest option. |
| Keep dvote, only drop wasmer from images | Impossible: `libwasmer.so` is `NEEDED` at load time. |

## Compatibility and rollout
- Wire: the service already talks over HTTP to the sequencer's voconed in dev and LTS; using the
  sequencer's own Go types for those requests can only reduce mismatch. Every request/response
  type the service decodes is compared against the dvote one it replaces (AC4).
- Rollout: normal image deploy; no data migration, no config change. Rollback = redeploy the
  previous image.
- `/integration` is unavailable between this PR and the tooling follow-up.

## Failure modes and security
- Tx building and signing (`account/`), vote relay (`api/process_vote.go`), nullifiers and the
  CSP salted key (`crypto/saltedkey`) now come from a different module. A silent change in tx
  encoding, nullifier derivation or salted-key derivation would break publishes or votes, or
  invalidate existing CSP signatures. Covered by AC4 and AC5.
- Untagged dependency: pin an exact commit, never a branch.

## Acceptance criteria
- [ ] AC1: `grep -r go.vocdoni.io/dvote --include=*.go --include=go.mod .` is empty; `go build ./...`,
  `go vet ./...`, golangci-lint (`--new-from-rev`) and `scripts/check-qt-patterns.sh` pass.
- [ ] AC2: `go list -deps ./cmd/service | grep -c 'wasmer\|rapidsnark'` is 0 and `ldd` of the
  service binary lists no wasmer/gomp; the package count is reported in the PR.
- [ ] AC3: `docker build -f Dockerfile .` and `-f dev.dockerfile` succeed and the container starts
  (`/ping`).
- [ ] AC4: a written diff of every dvote function/type the service calls in `account/`, `api/`,
  `csp/`, `statussync/` against its sequencer counterpart (tx building, `SignTransaction`,
  nullifier helpers, `saltedkey`, `electionprice`, `apiclient` request paths and response types)
  shows no behavioural change, or each change is listed and ruled on.
- [ ] AC5: unit tests of `account`, `csp/...`, `db`, `errors`, `internal` pass locally; the `api`
  integration suite passes in CI on the PR.

## Constraints
- Go style per AGENTS.md (`fmt.Errorf`, lowercase messages, gofumpt, lll 130, qt matchers).
- Commits: Conventional Commits, unsigned (`git -c commit.gpgsign=false`), no AI trailers.
- No local run of the full `./api` suite (left to CI); narrow `-run` allowed for debugging.
- Stacked on #846 (`feature/remove-zk-stuff`).

## Open questions
- None.
