# Build against vocdoni-sequencer instead of vocdoni-node: design

Status: audited (2026-11-30, REWORK folded in)   Class: architectural
Owner decisions so far:
- 2026-11-30: finish #846 first (rebased on main, stacked base for this work).
- 2026-11-30: replace dvote with the vocdoni-sequencer module itself, not with a hand-written
  `chainclient` (#755 is stale: based on the old PAYG branch, built on closed vocdoni-node#1497).
- 2026-11-30: vocdoni-sequencer will be made public; until then builds read it with a read-only
  token (Design 7). The token plumbing is removed once the repo is public.

## Problem
Dev and LTS run voconed from `vocdoni/vocdoni-sequencer` (#789), but saas-backend still builds
against vocdoni-node through `go.vocdoni.io/dvote v1.10.2-0.20260901150211-33a981e44494`:

- `go list -deps ./cmd/service` gives 2006 packages; `dvote/api` → `vochain` → `zkproof` pulls
  rapidsnark and wasmer, so the binary needs CGO and links `libwasmer.so` and `libgomp`, which the
  images must ship (`Dockerfile:15-25`, `dev.dockerfile:10-13,19-20`).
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
  vocdoni-sequencer. It is a follow-up PR stacked on this one; this PR disables it (Design 6).
- Switching to `CGO_ENABLED=0` or a distroless base image.
- Any change to the SaaS HTTP API, the CSP flow or the stored data.
- The hand-written `chainclient` of #755.
- Running the test vocone on the Postgres runtime DEV/STG/LTS use (Design 3).

## Current state
- dvote packages imported (all `.go`): `api`, `apiclient`, `crypto/ethereum`, `crypto/saltedkey`,
  `db`, `httprouter`, `log`, `types`, `util`, `vochain`, `vochain/genesis`, `vochain/state`,
  `vochain/state/electionprice`, `vocone`. All exist in vocdoni-sequencer `main` (`146aadb9c1f3`)
  at the same path.
- `go.vocdoni.io/proto v1.15.14`; the sequencer requires `v1.19.0` (additive for what the service
  uses; the removals — Ethereum/Farcaster proofs, ERC census origins, SIK — are unreferenced here).
- Smoke test (import rewrite + `go get` of `146aadb9c1f3` + `go mod tidy`, then a full type-check
  with the first failures stubbed): the compile errors are `errors/errors.go:129` (`log.Level`
  removed); `test/voconed.go` (`NewVocone` → `NewVoconeWith(dir, keys, Options)`,
  `api.NewAPI(router, path)`, `Attach` without storage, no `vc.Storage`, no `api.WalletHandler`,
  `SetBulkTxCosts(cost)` without `force`); `account/price.go:34` and `account/tx_funder_test.go:56`
  (`electionprice.NewElectionPriceCalculator` removed); `account/price.go:90`
  (`genesis.TxCostNameToTxType` removed); `csp/signers/saltedkey/saltedkey_test.go:37`
  (`SignKeys.AddAuthKey`/`VerifySender` removed). Nothing else fails.
- The sequencer's vocone, in Pebble mode, refuses to start without `Options.IndexerDSN`
  (`vocone/vocone.go:320`), and the indexer refuses an unmigrated database
  (`vochain/indexer/indexer.go:170-174`, "run voconed migrate").
- `github.com/vocdoni/vocdoni-sequencer` is a private repository: proxy.golang.org and
  sum.golang.org cannot serve it, so every build needs `GOPRIVATE=github.com/vocdoni/vocdoni-sequencer`
  and git credentials for that repo. The proxy still lists tags `v0.0.1`…`v0.0.8-rc1` of the
  repository that used this path before (`module github.com/vocdoni/davinci-node`), and `@latest`
  resolves to `v0.0.7`: never run `go get …@latest` or `go get -u` on it.
- Its image `ghcr.io/vocdoni/vocdoni-sequencer:main` is publicly pullable.
- Verified byte-identical between dvote and the sequencer: `state.GenerateNullifier`,
  `saltedkey.Salt`/`SaltSize` (existing CSP signatures stay valid), `SignKeys.SignEthereum`,
  `SignVocdoniTx`/`BuildVocdoniTransaction` for every tx type the service builds, `ethereum.HashRaw`,
  `apiclient.PollInterval`/`DefaultRetries`, `electionprice` JSON and `Price` on amd64.

## Design
1. **Imports.** Rewrite `go.vocdoni.io/dvote/` → `github.com/vocdoni/vocdoni-sequencer/` in every
   `.go` file; `go get github.com/vocdoni/vocdoni-sequencer@146aadb9c1f3` (an exact commit, never a
   branch or `@latest`), bump `go.vocdoni.io/proto` to what the sequencer requires, `go mod tidy`.
2. **`errors/errors.go` log level.** Replace `logLevelRank(log.Level())` with
   `int(log.Logger().GetLevel())` (zerolog debug=0 … error=3 match `logLevelRank`); a level above
   error (fatal, disabled) skips every line and trace logs every line, with no panic.
3. **Test chain.** `test/postgres.go` adds `StartPostgresContainer(ctx)` (generic testcontainer,
   image `postgres:17` pinned by digest like `MongoImage`, wait on `pg_isready`). `startVoconed`
   starts it itself (the vocone is process-wide and lazily created, so the container has the same
   lifetime and is reaped by Ryuk at process exit; `SharedVoconed()` keeps its signature and
   `api/api_test.go` does not change), runs `pgstore.Migrate(ctx, dsn)`, then
   `vocone.NewVoconeWith(dir, keys, vocone.Options{IndexerDSN: dsn})`. Before `Start`, the chain is
   created with `vc.InitChain("test-vocone", appState)` where `appState` is
   `vocone.DefaultGenesisAppState(0)` plus the funded account and the flat `VoconedTxCosts`; if a
   cost cannot be expressed in genesis, `SetBulkTxCosts(VoconedTxCosts)` + `SetElectionPrice()` run
   after the first block as today. The API is served with `vc.EnableAPI(host, port, path)`; the
   hand-written `enableVoconeAPI` is deleted (the faucet/wallet handler is no longer needed since
   commit c25f678d). The Pebble runtime is used on purpose: it is the smallest setup, and it is not
   the Postgres runtime DEV/STG/LTS run (state, blocks and mempool stay in Pebble); the PR says so.
4. **Remaining compile drift.** Known replacements: `&electionprice.Calculator{Factors: factors}`
   for the removed constructor; `genesis.TxCostNameToTxTypeMap[name]` for the lookup (a missing key
   yields `TX_UNKNOWN` = 0, as before); the saltedkey test compares `AddrFromSignature(msg, sig)`
   with the expected salted address instead of `VerifySender`. Any other drift that changes what
   the SaaS sends to or reads from the node is escalated as a deviation, not patched silently.
5. **Images.** Drop the libwasmer copy, `WASMER_PATH`/`LD_LIBRARY_PATH` and the
   `libomp-dev openmpi-common libgomp1` packages from `Dockerfile` and `dev.dockerfile`.
6. **Docs and `/integration`.** AGENTS.md and README stop describing the chain dependency as
   vocdoni-node/dvote where they describe the build or tests. This PR also disables
   `.github/workflows/integration.yml` (its `resolve` job condition becomes `false`, with a comment
   naming the follow-up), so no run can report a result for a module the build no longer uses;
   README and AGENTS.md say `/integration` is disabled until the retarget lands.
7. **Module access (temporary, until vocdoni-sequencer is public).** CI jobs that build Go
   (`main.yml` lint, tidy, test, docker; `swag.yml`) export
   `GOPRIVATE=github.com/vocdoni/vocdoni-sequencer` and configure
   `git config --global url."https://x-access-token:${TOKEN}@github.com/vocdoni/vocdoni-sequencer".insteadOf https://github.com/vocdoni/vocdoni-sequencer`
   from a read-only, single-repo token stored as `secrets.SEQUENCER_READ_TOKEN` (created by the
   owner). `Dockerfile` and `dev.dockerfile` take it as a BuildKit secret
   (`RUN --mount=type=secret,id=seq_token …`), never as an `ARG`/`ENV`; `main.yml` and
   `docker-compose.yml` pass it (`secrets:`, read from the `SEQUENCER_READ_TOKEN` env/file locally).
   The README documents the local setup. Every piece is marked so it can be removed in one commit
   once the repo is public. Fork PRs cannot run CI meanwhile; the PR says so.
8. **Node error classification (`account/vote.go`).** Stop matching dvote's error text. Classify
   with `errors.As` into `*apiclient.APIError` (`Status`, `Code`) for a non-200 answer, and treat
   the sequencer client's exhausted-503 error as a definitive, not-accepted failure (no resend, no
   mined wait, straight to the nullifier lookup), exactly as today. `sendTxStatus`,
   `apiErrorPrefix` and `mempoolFullMsg` are removed or rewritten accordingly; `txInCacheMsg` stays
   for the batch path. `TestSubmitVoteServiceUnavailableNotRetried` keeps its assertions on sends
   (3), polls (0) and lookups (1) and changes only the expected error text; its fake's 503 back-off
   is shortened with `SetRetries`/a test hook if it costs more than a few seconds.
9. **Node token over plaintext.** `account.NewAPIClient` calls `AllowInsecureBearer(true)` on the
   client it returns when a node token is set, so the token is sent exactly where dvote sent it
   (same trust decision as `setNodeAuth`). A unit test with an `httptest` server on a non-loopback
   address (or host alias) asserts the header arrives.
10. **Chain ID at startup.** `account.New` fails when the node client reports an empty chain ID
    (the sequencer's `apiclient.New` returns a usable client without one on a 503 from
    `/chain/info`), so a signer never runs without one.

### Alternatives considered
| Option | Why not |
|---|---|
| Port #755's `chainclient` (~1100 lines) | Hand-maintained node types that can drift; owner chose the module. |
| Own client + public image in tests | Same drift risk; only needed if the repo stayed private. |
| Keep dvote, only drop wasmer from images | Impossible: `libwasmer.so` is `NEEDED` at load time. |

## Compatibility and rollout
- Wire: the service already talks over HTTP to the sequencer's voconed in dev and LTS; using the
  sequencer's own Go types can only reduce mismatch. No dvote type reaches the SaaS wire or
  `docs/swagger.yaml`.
- Client-side behaviour differences (each confirmed and ruled on under AC4): `apiclient` error
  text is `API error: <status> (%q body)` with the body cut at 1024 bytes; exhausted 503 (Design 8);
  Bearer over plaintext (Design 9); empty chain ID on 503 (Design 10); `Request` rejects `..` path
  segments and caps bodies at 64 MiB; `Account()` rejects a non-hex address before any request;
  `vochain.GenerateFaucetPackage` uses a 64-bit random identifier; `electionprice.Price` forbids FMA
  (identical on amd64, differs from dvote on arm64); `ethereum.AddrFromSignature` requires exactly
  65 bytes and no longer mutates its argument; `types.BigInt.UnmarshalText` errors instead of
  panicking; `HexBytes.UnmarshalJSON` no longer reuses the target slice; `log.Fatal*` puts the stack
  in a field and console messages escape control characters.
- Rollout: normal image deploy; no data migration, no config change; the node token keeps being
  sent over `http://` endpoints (Design 9). Rollback = redeploy the previous image.
- `/integration` is disabled between this PR and the tooling follow-up.
- Once vocdoni-sequencer is public, one commit removes Design 7.

## Failure modes and security
- Tx building and signing (`account/`), vote relay (`api/process_vote.go`), nullifiers and the
  CSP salted key now come from a different module; the byte-identical list above is re-checked
  by AC4.
- Untagged dependency: pin an exact commit, never a branch or `@latest`.
- The read token (Design 7) is a new secret: it must not reach an image layer, a build log or a
  fork PR run.
- A backend that boots while the node answers 503 refuses to start (Design 10) instead of signing
  for an empty chain ID.

## Acceptance criteria
- [ ] AC1: `grep -r go.vocdoni.io/dvote --include=*.go --include=go.mod .` is empty; `go build ./...`,
  `go vet ./...`, golangci-lint (`--new-from-rev`) and `scripts/check-qt-patterns.sh` pass.
- [ ] AC2: `go list -deps ./cmd/service | grep -c 'wasmer\|rapidsnark'` is 0; `ldd` of the service
  binary lists only `linux-vdso`, `libc`, `ld-linux` and, if present, `libresolv`/`libm`/`libpthread`;
  the package count (expected about 780, from 2006) is reported in the PR.
- [ ] AC3: `docker build --secret id=seq_token,env=SEQUENCER_READ_TOKEN -f Dockerfile .` and the
  same for `dev.dockerfile` succeed, the container starts (`/ping`), and `docker history` of the
  image shows no token.
- [ ] AC4: every item of the "Client-side behaviour differences" list and of the byte-identical
  list is confirmed against the pinned commit and ruled on in the ledger.
- [ ] AC5: unit tests of `account`, `csp/...`, `db`, `errors`, `internal`, `test` pass locally
  (including the new Design 8/9/10 tests); the `api` integration suite passes in CI on the PR.
- [ ] AC6: `make swagger` leaves `docs/swagger.yaml` byte-identical, and no test expectation on a
  SaaS response body is edited in this PR (node error text ruled under AC4 excepted).

## Constraints
- Go style per AGENTS.md (`fmt.Errorf`, lowercase messages, gofumpt, lll 130, qt matchers).
- Commits: Conventional Commits, unsigned (`git -c commit.gpgsign=false`), no AI trailers.
- No local run of the full `./api` suite (left to CI); narrow `-run` allowed for debugging.
- Stacked on #846 (`feature/remove-zk-stuff`).
- Fetch the sequencer with `GOPRIVATE=github.com/vocdoni/vocdoni-sequencer` locally.

## Open questions
- None.
