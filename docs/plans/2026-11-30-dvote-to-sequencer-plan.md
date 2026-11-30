# Build against vocdoni-sequencer instead of vocdoni-node: implementation plan

Spec: docs/specs/2026-11-30-dvote-to-sequencer-design.md (approved 2026-11-30, 6dafb59f)
Class: architectural
Repos and branches: /home/lucasmenendez/saas-backend/.worktrees/feature-saas-zksnarks → refactor/dvote-to-sequencer (base 6dafb59f; code base d1550366, PR #846)
Dependency pin: github.com/vocdoni/vocdoni-sequencer@146aadb9c1f3 (v0.0.0-20261130110040-146aadb9c1f3), go.vocdoni.io/proto v1.19.0

Every task was implemented and run in the scratch worktree
`~/.cache/saas-backend/scratch/dvote-to-sequencer` (detached at 6dafb59f), one commit per task. The
patches under `.delivery/2026-11-30-dvote-to-sequencer/patches/task-<N>.patch` are those commits
(`git format-patch -1`) and are authoritative: the code blocks below are cut from them, and
`git am` of the four patches on 6dafb59f reproduces scratch HEAD `fd18ac9c`. Task 1's patch also holds
the mechanical import rewrite of ~125 files and the regenerated `go.sum`, which this plan gives as
commands, not as text.

## Global Constraints
- Read and follow AGENTS.md. Load the skills `vocdoni-comments:comments`, `vocdoni-go:go-modern` and
  `vocdoni-go:go-code-quality` before writing code or comments. Target Go 1.27.4 (go.mod).
- Go style: `fmt.Errorf` (not `errors.New`), wrap with `%w`, lowercase log/error messages, gofumpt,
  `lll` 130, quicktest matchers (`qt.HasLen`, `qt.IsNil`, `qt.IsTrue`...); `scripts/check-qt-patterns.sh` must pass.
- Commits: Conventional Commits, header ≤ 100 chars, no AI attribution or Co-Authored-By trailers.
  Never sign: every commit is `git -c commit.gpgsign=false commit ...` (never rely on or change git config).
- Never push; commit with explicit paths only.
- Build output under `~/.cache/saas-backend/`, never `/tmp`.
- The sequencer module is private: every `go` command runs with
  `GOPRIVATE=github.com/vocdoni/vocdoni-sequencer GOFLAGS=-mod=mod` (local git has credentials). Pin
  exactly `@146aadb9c1f3`; never `@latest`, never `go get -u` (the proxy lists `v0.0.x` tags of another module).
- Never run the full `./api` suite locally (left to CI); narrow `-run` only.
- Lint: `~/.cache/saas-backend/bin/golangci-lint run --new-from-rev d1550366 ./...` and
  `~/.cache/saas-backend/bin/golangci-lint fmt --diff`.
- Docker: a token from `gh auth token` may be exported into one command's environment only; never write
  it to a file in the repo, a build arg, or a log.
- Must stay unchanged: the SaaS HTTP API (routes, bodies, codes), `docs/swagger.yaml` (byte-identical
  after `make swagger`), the CSP flow, stored data, and no test expectation on a SaaS response body.

## Review Focus
- `account/vote.go` `transientSendErr` (task 1): the only classifier deciding resend vs definitive
  failure of a relayed vote; the exhausted-503 prefix `service unavailable after ` must match
  `apiclient/client.go:355` of the pinned module.
- `account/node_token.go` `NewAPIClient` (task 2): `AllowInsecureBearer(true)` only when a node token is set.
- `account/account.go` `New` (task 2): refuses an empty chain ID before anything else touches the node.
- `account/price.go` `vochainTxCosts` (task 1): `genesis.TxCostNameToTxTypeMap[name]`, a missing key is `TX_UNKNOWN` (0) as before.
- `test/voconed.go` `startVoconed` (task 1): migrate, genesis funding, tx costs before `Start`, `EnableAPI` retry.
- `Dockerfile:8-15`, `dev.dockerfile:15-21` (task 3): the token exists only in one RUN's environment;
  `.github/workflows/main.yml` / `swag.yml` token step and `docker/build-push-action` `secrets:`.
- Not covered by the spec, owner call (see Risks): GitHub Actions caches (setup-go module cache,
  `cache-to: type=gha,mode=max`) will hold the private module source in a public repo's caches.

## Deviations from the spec (for the pre-flight rulings)
1. **Task shaping.** Design 3 (harness) and Design 8 (vote error classification) are in task 1, not
   in their own tasks: `test/voconed.go` is a non-test file, so `go build ./...` fails until the
   harness is ported, and the swap itself fails `TestSubmitVoteServiceUnavailableNotRetried`. With
   them in task 1 every commit builds, vets, lints and passes its tests.
2. **More compile drift than the spec lists** (the smoke test type-checked non-test code only):
   `api` tests used `apiclient.ElectionVoteCount` (gone; the node answers `GET /elections/{id}/votes/count`
   with "removed", sequencer `api/removed.go:54`) → test helper `electionVoteCount` reading
   `Election(id).VoteCount`; `types.HexStringToHexBytes` (gone) →
   `types.HexBytes(internal.HexBytesFromString(...))` in `api/processes_legacy_test.go`. Test-only.
3. **Vote fixtures.** The sequencer node rejects at CheckTx a plaintext ballot whose package is not
   `{"votes":[...]}` (`vochain/transaction/vote_rules.go:98-104`, `CheckPlaintextBallot`); dvote's
   vocone accepted `["N"]`. Eleven `api` test fixtures change from `["N"]` to `{"votes":[N]}`. They are
   request inputs to the node, not SaaS response bodies, so AC6 holds. Other `api` tests were not run
   locally and may hit further node-side differences: CI decides.
4. **Design 3 tx costs.** The flat cost is set with `SetBulkTxCosts(VoconedTxCosts)` + `SetElectionPrice()`
   after `InitChain` and **before** `Start` (the module's voconed does the same for `--setTxCosts`),
   not in genesis: `genesis.TransactionCosts` has no field for `SET_PROCESS_METADATA`, which
   `state.TxTypeCostToStateKey` costs. Genesis carries only the funded account.
5. **Design 8.** The sequencer client exposes no type or status for the exhausted 503
   (`client.go:355` returns a plain `fmt.Errorf`, and `SendTx` drops the status), so the classifier
   checks that one prefix as a constant; every non-200 goes through `errors.AsType[*apiclient.APIError]`.
   The real client in `TestSubmitVoteServiceUnavailableNotRetried` pins the prefix. The test sets
   `SetRetries(1)` and asserts `sends == 1` (the client's own retry count) instead of 3: the client's
   503 back-off is a fixed `PollInterval` (5 s, a const) times the attempt, 15 s per test with 3 retries.
   Polls (0) and lookups (1) are unchanged. `TestSendTxStatus` becomes `TestTransientSendErr`, and
   the fake node drops `serveInfo`/`height`, which only served dvote's `WaitUntilNextBlock` after a 503.
6. **Design 9.** `AllowInsecureBearer(true)` can only be called after `NewWithBearer` returns, so the
   constructor's own `/chain/info` probe goes without the token and logs "the bearer token is not sent
   over plaintext http" once per client (seen in the container smoke run). Every later request carries it.
7. **Design 10.** Only `account.New` checks; `cmd/service/main.go` is unchanged. Its separate client
   goes to `api.Config.Client`, whose `client` field nothing outside tests reads; the signer is
   `account.New`'s client. dvote also returned a client without a chain ID on a non-200, non-503
   `/chain/info` (dvote `apiclient/client.go:83-85`).
8. **Design 7, Dockerfiles.** The token reaches git through `GIT_CONFIG_COUNT/KEY_0/VALUE_0` in the
   environment of the single `go mod download` RUN instead of `git config --global`: a global config
   would write the token into the builder layer, which `cache-to: type=gha,mode=max` exports. CI jobs
   use `git config --global` as specified (GitHub-hosted runners are ephemeral). All pieces carry the
   tag `sequencer-private` (`git grep -n sequencer-private` lists them for the removal commit).
9. Import aliases `dvoteapi`/`dvotetypes` stay (only the paths change), to keep the rewrite mechanical.

## Risks and observations (not deviations, for the owner)
- The setup-go module cache (`cache: true` on GitHub-hosted runners in `main.yml`) and the Docker GHA
  cache (`mode=max`, builder layers include `/go/pkg/mod`) will store the private module's source in
  this public repo's Actions caches, which fork PR runs can restore. Options: accept (the repo goes
  public soon), or `cache: false` / `mode=min` under `sequencer-private`. Not changed here.
- The sequencer node never answers "already exists in cache" (only its `cmd/end2endtest` mentions it),
  so `txInCacheMsg` (kept for the batch path, as the spec says) does not match anything on this node.
  Pre-existing since dev/LTS run the sequencer (#789); out of scope.
- README's services table still calls the compose vocone "gateway + faucet"; the sequencer has no
  faucet endpoint (`api/removed.go:56`). Pre-existing; out of scope.
- Fork PRs get no `SEQUENCER_READ_TOKEN`, so their `lint`, `test` and `swag` jobs fail at module
  download until the module is public. CI fails everywhere until the owner creates the secret.

## Task order and parallelism
| Task | Depends on | Repo/files | May run in parallel with |
|---|---|---|---|
| 1 Swap the module, port the test chain, classify node errors | — | go.mod, go.sum, ~140 `.go` files, test/postgres.go | — |
| 2 Node token over plaintext, chain ID at startup | 1 | account/node_token.go, account/account.go, tests | — |
| 3 Images and private-module access | 1 | Dockerfile, dev.dockerfile, docker-compose.yml, main.yml, swag.yml, README.md | 2 (but apply after 2 to keep the patch order) |
| 4 Docs and disable /integration | 3 (README context) | AGENTS.md, README.md, integration.yml | — |

Apply in order 1 → 2 → 3 → 4 (`git am` of the patches applies cleanly in that order on 6dafb59f).

## Tasks

### Task 1: Swap the module, port the test chain, classify node errors
Model: strong   Repo: /home/lucasmenendez/saas-backend/.worktrees/feature-saas-zksnarks   Files: go.mod, go.sum,
every `.go` file importing `go.vocdoni.io/dvote/...` (138), errors/errors.go, account/price.go,
account/tx_funder_test.go, account/vote.go, account/submit_vote_test.go,
csp/signers/saltedkey/saltedkey_test.go, test/postgres.go (new), test/voconed.go, api/api_test.go,
api/process_vote_test.go, api/processes_legacy_test.go, api/csp_voting_test.go, api/processes_csp_test.go
Goal: AC1, AC2, AC5 (unit part), and Designs 1, 2, 3, 4, 8.
Patch: .delivery/2026-11-30-dvote-to-sequencer/patches/task-1.patch

Step 1: rewrite the imports and the module (mechanical)
```bash
export GOPRIVATE=github.com/vocdoni/vocdoni-sequencer GOFLAGS=-mod=mod
grep -rl 'go.vocdoni.io/dvote/' --include='*.go' . | xargs sed -i 's#go.vocdoni.io/dvote/#github.com/vocdoni/vocdoni-sequencer/#g'
go get github.com/vocdoni/vocdoni-sequencer@146aadb9c1f3   # never @latest / -u
go mod tidy
gofmt -w $(gofmt -l .)    # the rewrite breaks the import sort order in 60 files; this only re-sorts imports
```
Expected: `go: added github.com/vocdoni/vocdoni-sequencer v0.0.0-20261130110040-146aadb9c1f3`,
`go: upgraded go.vocdoni.io/proto v1.15.14 => v1.19.0`; the direct requirements in go.mod become:
```diff
+	github.com/vocdoni/vocdoni-sequencer v0.0.0-20261130110040-146aadb9c1f3
-	go.vocdoni.io/dvote v1.10.2-0.20260901150211-33a981e44494
-	go.vocdoni.io/proto v1.15.14
+	go.vocdoni.io/proto v1.19.0
```
(238 `// indirect` lines change with `go mod tidy`; take them from the patch.)
Run: `go build ./... 2>&1 | head`
Expected (the failing state Step 2-4 fix):
```
errors/errors.go:129:48: undefined: log.Level
test/voconed.go:84:20: undefined: vocone.NewVocone
test/voconed.go:142:46: too many arguments in call to api.NewAPI
test/voconed.go:146:47: vc.Storage undefined (type *vocone.Vocone has no field or method Storage)
test/voconed.go:146:56: too many arguments in call to uAPI.Attach
test/voconed.go:151:7: undefined: api.WalletHandler
```
and, once those compile, `go vet ./...` reports `account/price.go` (`NewElectionPriceCalculator`,
`TxCostNameToTxType`), `account/tx_funder_test.go:56`, `csp/signers/saltedkey/saltedkey_test.go:37`,
`api/api_test.go:633` (`ElectionVoteCount`) and `api/processes_legacy_test.go:40` (`HexStringToHexBytes`).

Step 2: compile drift outside the harness (Designs 2 and 4)
```diff
diff --git a/account/price.go b/account/price.go
index 461785d8..123c5196 100644
--- a/account/price.go
+++ b/account/price.go
@@ -7,10 +7,10 @@ import (
 	"strconv"
 	"time"
 
-	"go.vocdoni.io/dvote/api"
-	"go.vocdoni.io/dvote/log"
-	"go.vocdoni.io/dvote/vochain/genesis"
-	"go.vocdoni.io/dvote/vochain/state/electionprice"
+	"github.com/vocdoni/vocdoni-sequencer/api"
+	"github.com/vocdoni/vocdoni-sequencer/log"
+	"github.com/vocdoni/vocdoni-sequencer/vochain/genesis"
+	"github.com/vocdoni/vocdoni-sequencer/vochain/state/electionprice"
 	"go.vocdoni.io/proto/build/go/models"
 )
 
@@ -31,7 +31,7 @@ func InitElectionPriceCalculator(vochainURI string) (*electionprice.Calculator,
 	if err != nil {
 		return nil, fmt.Errorf("failed to get election price factors: %w", err)
 	}
-	electionPriceCalc := electionprice.NewElectionPriceCalculator(factors)
+	electionPriceCalc := &electionprice.Calculator{Factors: factors}
 	electionPriceCalc.SetBasePrice(basePrice)
 	electionPriceCalc.SetCapacity(capacity)
 	log.Infow("Election price calculator initialized",
@@ -87,7 +87,7 @@ func vochainTxCosts(vochainURI string) (map[models.TxType]uint64, error) {
 
 	txCosts := make(map[models.TxType]uint64)
 	for strType, cost := range strTxCosts.Costs {
-		txCosts[genesis.TxCostNameToTxType(strType)] = cost + extraCost
+		txCosts[genesis.TxCostNameToTxTypeMap[strType]] = cost + extraCost
 	}
 	return txCosts, nil
 }
diff --git a/account/tx_funder_test.go b/account/tx_funder_test.go
index 48588683..8408b5e6 100644
--- a/account/tx_funder_test.go
+++ b/account/tx_funder_test.go
@@ -11,10 +11,10 @@ import (
 
 	qt "github.com/frankban/quicktest"
 	"github.com/vocdoni/saas-backend/errors"
-	"go.vocdoni.io/dvote/api"
-	"go.vocdoni.io/dvote/apiclient"
-	"go.vocdoni.io/dvote/crypto/ethereum"
-	"go.vocdoni.io/dvote/vochain/state/electionprice"
+	"github.com/vocdoni/vocdoni-sequencer/api"
+	"github.com/vocdoni/vocdoni-sequencer/apiclient"
+	"github.com/vocdoni/vocdoni-sequencer/crypto/ethereum"
+	"github.com/vocdoni/vocdoni-sequencer/vochain/state/electionprice"
 	"go.vocdoni.io/proto/build/go/models"
 	"google.golang.org/protobuf/proto"
 )
@@ -53,7 +53,7 @@ func TestFundSetProcessDuration(t *testing.T) {
 	c.Assert(err, qt.IsNil)
 	signer := ethereum.NewSignKeys()
 	c.Assert(signer.Generate(), qt.IsNil)
-	calc := electionprice.NewElectionPriceCalculator(electionprice.DefaultElectionPriceFactors)
+	calc := &electionprice.Calculator{Factors: electionprice.DefaultElectionPriceFactors}
 	calc.SetBasePrice(10)
 	calc.SetCapacity(2000)
 	const baseCost = 3
diff --git a/csp/signers/saltedkey/saltedkey_test.go b/csp/signers/saltedkey/saltedkey_test.go
index a9877641..58b92db4 100644
--- a/csp/signers/saltedkey/saltedkey_test.go
+++ b/csp/signers/saltedkey/saltedkey_test.go
@@ -7,9 +7,10 @@ import (
 	"math/big"
 	"testing"
 
+	ethcrypto "github.com/ethereum/go-ethereum/crypto"
 	qt "github.com/frankban/quicktest"
 	blind "github.com/vocdoni/go-blindsecp256k1"
-	"go.vocdoni.io/dvote/crypto/ethereum"
+	"github.com/vocdoni/vocdoni-sequencer/crypto/ethereum"
 )
 
 func TestECDSAsaltedKey(t *testing.T) {
@@ -33,12 +34,14 @@ func assertECDSAsaltedKey(t *testing.T, privHex string) {
 	saltAddr, err := ethereum.AddrFromSignature(msg, signature)
 	qt.Assert(t, err, qt.IsNil)
 
-	signingKeys := ethereum.NewSignKeys()
-	signingKeys.AddAuthKey(saltAddr)
-
-	ok, _, err := signingKeys.VerifySender(msg, signature)
-	qt.Assert(t, err, qt.IsNil)
+	// the signer must be the root key plus the salt, mod the curve order
+	root, ok := new(big.Int).SetString(privHex, 16)
 	qt.Assert(t, ok, qt.IsTrue)
+	saltedPriv := root.Add(root, new(big.Int).SetBytes(salt[:]))
+	saltedPriv.Mod(saltedPriv, ethcrypto.S256().Params().N)
+	want := ethereum.NewSignKeys()
+	qt.Assert(t, want.AddHexKey(fmt.Sprintf("%064x", saltedPriv)), qt.IsNil)
+	qt.Assert(t, saltAddr, qt.Equals, want.Address())
 }
 
 func TestBlindsaltedKey(t *testing.T) {
diff --git a/errors/errors.go b/errors/errors.go
index f66fb223..1e9bea5c 100644
--- a/errors/errors.go
+++ b/errors/errors.go
@@ -7,7 +7,7 @@ import (
 	"net/http"
 	"runtime"
 
-	"go.vocdoni.io/dvote/log"
+	"github.com/vocdoni/vocdoni-sequencer/log"
 )
 
 // Error is used by handler functions to wrap errors, assigning a unique error code
@@ -126,7 +126,7 @@ func (e Error) Write(w http.ResponseWriter) {
 			logLevel = "error"
 		}
 	}
-	if logLevelRank(logLevel) >= logLevelRank(log.Level()) {
+	if logLevelRank(logLevel) >= int(log.Logger().GetLevel()) {
 		// Get caller information for better logging, only for the lines that are logged
 		pc, file, line, _ := runtime.Caller(1)
 		caller := runtime.FuncForPC(pc).Name()
@@ -162,7 +162,8 @@ func (e Error) Write(w http.ResponseWriter) {
 	http.Error(w, string(msg), e.HTTPstatus)
 }
 
-// logLevelRank orders the dvote log levels, unknown levels rank as debug like in Write.
+// logLevelRank maps a level name to its zerolog value (debug=0 ... error=3), unknown levels rank as
+// debug like in Write.
 func logLevelRank(level string) int {
 	switch level {
 	case "info":
```

Step 3: the test chain (Design 3)
```diff
diff --git a/test/postgres.go b/test/postgres.go
new file mode 100644
index 00000000..8292c04e
--- /dev/null
+++ b/test/postgres.go
@@ -0,0 +1,50 @@
+package test
+
+import (
+	"context"
+	"fmt"
+
+	"github.com/testcontainers/testcontainers-go"
+	"github.com/testcontainers/testcontainers-go/wait"
+)
+
+// PostgresImage is the Postgres image the test vocone indexes into, pinned by digest like
+// MongoImage. The sequencer develops and tests against Postgres 17.
+const PostgresImage = "postgres:17.12@sha256:97fb53376be3e4fb1a8a61421daa69dcc3bf2fa39bda3259f5245f9a455af1a9"
+
+// StartPostgresContainer starts an empty Postgres and returns it with a DSN for it.
+// The caller is responsible for terminating the container.
+func StartPostgresContainer(ctx context.Context) (testcontainers.Container, string, error) {
+	const user, password, dbName = "vocone", "vocone", "vocone"
+	c, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
+		ContainerRequest: testcontainers.ContainerRequest{
+			Image:        PostgresImage,
+			ExposedPorts: []string{"5432/tcp"},
+			Env: map[string]string{
+				"POSTGRES_USER":     user,
+				"POSTGRES_PASSWORD": password,
+				"POSTGRES_DB":       dbName,
+			},
+			// over TCP: the init-time server listens on the unix socket only, so this waits
+			// for the final server
+			WaitingFor: wait.ForAll(
+				wait.ForListeningPort("5432/tcp"),
+				wait.ForExec([]string{"pg_isready", "-h", "127.0.0.1", "-U", user, "-d", dbName}),
+			),
+		},
+		Started: true,
+	})
+	if err != nil {
+		return nil, "", fmt.Errorf("failed to start postgres container: %w", err)
+	}
+	host, err := c.Host(ctx)
+	if err != nil {
+		return c, "", fmt.Errorf("could not get postgres host: %w", err)
+	}
+	port, err := c.MappedPort(ctx, "5432/tcp")
+	if err != nil {
+		return c, "", fmt.Errorf("could not get postgres port: %w", err)
+	}
+	dsn := fmt.Sprintf("postgres://%s:%s@%s:%s/%s?sslmode=disable", user, password, host, port.Port(), dbName)
+	return c, dsn, nil
+}
diff --git a/test/voconed.go b/test/voconed.go
index c06bedf0..e67196d8 100644
--- a/test/voconed.go
+++ b/test/voconed.go
@@ -1,5 +1,5 @@
 // Package test provides testing utilities for the saas-backend service,
-// including test containers for mail and MongoDB, and an in-process Voconed chain.
+// including test containers for mail, MongoDB and Postgres, and an in-process Voconed chain.
 package test
 
 import (
@@ -11,15 +11,12 @@ import (
 	"time"
 
 	"github.com/ethereum/go-ethereum/common"
-	"go.vocdoni.io/dvote/api"
-	"go.vocdoni.io/dvote/apiclient"
-	"go.vocdoni.io/dvote/crypto/ethereum"
-	"go.vocdoni.io/dvote/db"
-	"go.vocdoni.io/dvote/httprouter"
-	"go.vocdoni.io/dvote/log"
-	"go.vocdoni.io/dvote/vochain/state"
-	"go.vocdoni.io/dvote/vocone"
-	"go.vocdoni.io/proto/build/go/models"
+	"github.com/vocdoni/vocdoni-sequencer/apiclient"
+	"github.com/vocdoni/vocdoni-sequencer/crypto/ethereum"
+	"github.com/vocdoni/vocdoni-sequencer/db/pgstore"
+	"github.com/vocdoni/vocdoni-sequencer/log"
+	"github.com/vocdoni/vocdoni-sequencer/vochain/genesis"
+	"github.com/vocdoni/vocdoni-sequencer/vocone"
 )
 
 const (
@@ -61,33 +58,51 @@ func SharedVoconed() (*Voconed, error) {
 	return sharedVoconed, sharedVoconedErr
 }
 
-// startVoconed brings up an in-process Vocone chain built from the pinned dvote dependency
-// (so it always matches the client, including the batch-transaction endpoint) and returns
-// its base API URL together with the running instance. Callers go through SharedVoconed so
-// exactly one instance runs per process; the chain stops when ctx is canceled. Unlike a
-// pulled container image, this cannot drift from the version the code is compiled against.
+// startVoconed brings up an in-process Vocone chain built from the pinned vocdoni-sequencer
+// dependency (so it always matches the client) and returns it with its base API URL. Callers go
+// through SharedVoconed so exactly one instance runs per process; the chain stops when ctx is
+// canceled. Its indexer needs Postgres: the container lives as long as the process and Ryuk reaps
+// it at exit. State, blocks and mempool stay in Pebble, unlike the Postgres runtime deployed nodes run.
 func startVoconed(ctx context.Context) (*Voconed, error) {
 	dataDir, err := os.MkdirTemp("", "voconed-test-*")
 	if err != nil {
 		return nil, fmt.Errorf("could not create voconed data dir: %w", err)
 	}
+	_, dsn, err := StartPostgresContainer(ctx)
+	if err != nil {
+		return nil, err
+	}
+	if _, _, err := pgstore.Migrate(ctx, dsn); err != nil {
+		return nil, fmt.Errorf("could not migrate the indexer database: %w", err)
+	}
 
 	keymng := &ethereum.SignKeys{}
 	if err := keymng.AddHexKey(VoconedFoundedPrivKey); err != nil {
 		return nil, fmt.Errorf("could not load voconed key: %w", err)
 	}
-
-	// IPFS is disabled: it binds fixed ports (colliding with a local daemon or parallel
-	// test binaries) and the SaaS never uses the chain's IPFS-backed census — it runs an
-	// off-chain (CSP) census. We therefore also enable only the API handlers the SaaS uses
-	// (see enableVoconeAPI); census/SIK need the IPFS census DB and are skipped.
-	vc, err := vocone.NewVocone(dataDir, keymng, true, "", nil)
+	vc, err := vocone.NewVoconeWith(dataDir, keymng, vocone.Options{IndexerDSN: dsn})
 	if err != nil {
 		return nil, fmt.Errorf("could not create vocone: %w", err)
 	}
-	vc.App.SetChainID("test-vocone")
 	vc.App.SetBlockTimeTarget(time.Second)
 
+	appState := vocone.DefaultGenesisAppState(0)
+	appState.Accounts = append(appState.Accounts, genesis.Account{
+		Address: common.HexToAddress(VoconedFundedAccount).Bytes(),
+		Balance: VoconedFunds,
+	})
+	if err := vc.InitChain("test-vocone", appState); err != nil {
+		return nil, fmt.Errorf("could not init the chain: %w", err)
+	}
+	// genesis costs are per tx type, so set the flat cost on every type like voconed --setTxCosts
+	if err := vc.SetBulkTxCosts(VoconedTxCosts); err != nil {
+		return nil, fmt.Errorf("could not set tx costs: %w", err)
+	}
+	// the price calculator InitChain built read the genesis NEW_PROCESS cost
+	if err := vc.SetElectionPrice(); err != nil {
+		return nil, fmt.Errorf("could not set election price: %w", err)
+	}
+
 	go func() {
 		if err := vc.Start(ctx); err != nil && ctx.Err() == nil {
 			log.Warnw("vocone stopped with error", "error", err)
@@ -95,15 +110,15 @@ func startVoconed(ctx context.Context) (*Voconed, error) {
 	}()
 
 	// freePort only reserves a port momentarily, so another process could grab it before the API
-	// binds. Retry with a fresh port on a bind collision (enableVoconeAPI builds a new router each
-	// call, so a retry is clean) to avoid a flaky TOCTOU startup failure.
+	// binds. Retry with a fresh port on a bind collision (EnableAPI builds a new router each call,
+	// so a retry is clean) to avoid a flaky TOCTOU startup failure.
 	var port int
 	for range 10 {
 		port, err = freePort()
 		if err != nil {
 			return nil, err
 		}
-		if err = enableVoconeAPI(vc, "127.0.0.1", port, VoconedURLPath); err == nil {
+		if _, err = vc.EnableAPI("127.0.0.1", port, VoconedURLPath); err == nil {
 			break
 		}
 	}
@@ -112,47 +127,12 @@ func startVoconed(ctx context.Context) (*Voconed, error) {
 	}
 	endpoint := fmt.Sprintf("http://127.0.0.1:%d%s", port, VoconedURLPath)
 
-	// wait until the chain has produced its first block before touching state
 	if err := waitForVocone(endpoint); err != nil {
 		return nil, err
 	}
-
-	if err := vc.SetBulkTxCosts(VoconedTxCosts, true); err != nil {
-		return nil, fmt.Errorf("could not set tx costs: %w", err)
-	}
-	if err := vc.SetElectionPrice(); err != nil {
-		return nil, fmt.Errorf("could not set election price: %w", err)
-	}
-	if err := vc.CreateAccount(common.HexToAddress(VoconedFundedAccount), &state.Account{
-		Account: models.Account{Balance: VoconedFunds},
-	}); err != nil {
-		return nil, fmt.Errorf("could not fund voconed account: %w", err)
-	}
 	return &Voconed{Vocone: vc, Endpoint: endpoint}, nil
 }
 
-// enableVoconeAPI serves the Vocone API on host:port/urlPath with only the handlers the
-// SaaS uses. It mirrors vocone.EnableAPI but omits the census and SIK handlers, which
-// require the IPFS-backed census DB that is intentionally not initialized here.
-func enableVoconeAPI(vc *vocone.Vocone, host string, port int, urlPath string) error {
-	vc.Router = new(httprouter.HTTProuter)
-	if err := vc.Router.Init(host, port); err != nil {
-		return err
-	}
-	uAPI, err := api.NewAPI(vc.Router, urlPath, vc.Config.DataDir, db.TypePebble)
-	if err != nil {
-		return err
-	}
-	uAPI.Attach(vc.App, vc.Stats, vc.Indexer, vc.Storage, vc.CensusDB)
-	return uAPI.EnableHandlers(
-		api.ElectionHandler,
-		api.VoteHandler,
-		api.ChainHandler,
-		api.WalletHandler,
-		api.AccountHandler,
-	)
-}
-
 // freePort returns an available local TCP port.
 func freePort() (int, error) {
 	l, err := net.Listen("tcp", "127.0.0.1:0")
```
Step 4: api test drift and vote fixtures (deviations 2 and 3)
```diff
diff --git a/api/api_test.go b/api/api_test.go
index 2b0952b9..06658533 100644
--- a/api/api_test.go
+++ b/api/api_test.go
@@ -35,10 +35,10 @@ import (
 	"github.com/vocdoni/saas-backend/objectstorage"
 	"github.com/vocdoni/saas-backend/subscriptions"
 	"github.com/vocdoni/saas-backend/test"
-	dvoteapi "go.vocdoni.io/dvote/api"
-	"go.vocdoni.io/dvote/apiclient"
-	"go.vocdoni.io/dvote/crypto/ethereum"
-	"go.vocdoni.io/dvote/log"
+	dvoteapi "github.com/vocdoni/vocdoni-sequencer/api"
+	"github.com/vocdoni/vocdoni-sequencer/apiclient"
+	"github.com/vocdoni/vocdoni-sequencer/crypto/ethereum"
+	"github.com/vocdoni/vocdoni-sequencer/log"
 	"go.vocdoni.io/proto/build/go/models"
 	"google.golang.org/protobuf/proto"
 )
@@ -173,7 +173,7 @@ func TestMain(m *testing.M) {
 		panic(err)
 	}
 	defer testDB.Close()
-	// start an in-process voconed chain (built from the pinned dvote dep, so it always
+	// start an in-process voconed chain (built from the pinned vocdoni-sequencer dep, so it always
 	// includes the batch-transaction endpoint the /processes publish path relies on)
 	voconed, err := test.SharedVoconed()
 	if err != nil {
@@ -624,13 +624,22 @@ func testCSPSign(t *testing.T, pid string, authToken, processID, payload interna
 	return signResp.Signature
 }
 
+// electionVoteCount reads voteCount from GET /elections/{id}; the node serves no /votes/count.
+func electionVoteCount(cli *apiclient.HTTPclient, electionID []byte) (uint64, error) {
+	election, err := cli.Election(electionID)
+	if err != nil {
+		return 0, err
+	}
+	return election.VoteCount, nil
+}
+
 func testAuthenthicateAndVote(t *testing.T, vocdoniClient *apiclient.HTTPclient,
 	pid string, processID internal.HexBytes, expectedWeight string, authRequest *handlers.AuthRequest,
 ) {
 	t.Helper()
 	c := qt.New(t)
 
-	votesBefore, err := vocdoniClient.ElectionVoteCount(processID.Bytes())
+	votesBefore, err := electionVoteCount(vocdoniClient, processID.Bytes())
 	c.Assert(err, qt.IsNil)
 
 	// Create the voting address for the first user
@@ -662,12 +671,12 @@ func testAuthenthicateAndVote(t *testing.T, vocdoniClient *apiclient.HTTPclient,
 	proof := testGenerateVoteProof(processID, user1Addr, signature, weight)
 
 	// Cast a vote
-	votePackage := []byte("[\"1\"]") // Vote for option 1
+	votePackage := []byte(`{"votes":[1]}`) // Vote for option 1
 	nullifier := testCastVote(t, vocdoniClient, &user1, processID, proof, votePackage)
 	t.Logf("Vote cast successfully with nullifier: %x", nullifier)
 
 	// Verify the vote was counted
-	votesAfter, err := vocdoniClient.ElectionVoteCount(processID.Bytes())
+	votesAfter, err := electionVoteCount(vocdoniClient, processID.Bytes())
 	c.Assert(err, qt.IsNil)
 	c.Assert(votesAfter, qt.Equals, votesBefore+1, qt.Commentf("expected 1 more vote, got %d", votesAfter))
 }
diff --git a/api/csp_voting_test.go b/api/csp_voting_test.go
index 52f38480..9b28d5f7 100644
--- a/api/csp_voting_test.go
+++ b/api/csp_voting_test.go
@@ -14,7 +14,7 @@ import (
 	"github.com/vocdoni/saas-backend/db"
 	"github.com/vocdoni/saas-backend/errors"
 	"github.com/vocdoni/saas-backend/internal"
-	"go.vocdoni.io/dvote/crypto/ethereum"
+	"github.com/vocdoni/vocdoni-sequencer/crypto/ethereum"
 	"go.vocdoni.io/proto/build/go/models"
 	"google.golang.org/protobuf/proto"
 )
@@ -288,7 +288,7 @@ func TestCSPVoting(t *testing.T) {
 
 		// hasVoted flips to true only once the vote is mined.
 		testCastVote(t, vocdoniClient, &voter, processID,
-			testGenerateVoteProof(processID, voterAddr, signature, 1), []byte("[\"1\"]"))
+			testGenerateVoteProof(processID, voterAddr, signature, 1), []byte(`{"votes":[1]}`))
 		resp = check(checkReq)
 		c.Assert(resp.Questions[0].HasSigned, qt.IsTrue)
 		c.Assert(resp.Questions[0].HasVoted, qt.IsTrue)
@@ -654,7 +654,7 @@ func TestCSPVoting(t *testing.T) {
 			proof := testGenerateVoteProof(processID, user2Addr, signature, weight)
 
 			// Cast a vote
-			votePackage := []byte("[\"0\"]") // Vote for option 0
+			votePackage := []byte(`{"votes":[0]}`) // Vote for option 0
 			nullifier := testCastVote(t, vocdoniClient, &user2, processID, proof, votePackage)
 			t.Logf("Vote cast successfully with nullifier: %x", nullifier)
 
@@ -702,7 +702,7 @@ func TestCSPVoting(t *testing.T) {
 			proof := testGenerateVoteProof(processID, user4Addr, signature, weight)
 
 			// Cast a vote
-			votePackage := []byte("[\"1\"]") // Vote for option 1
+			votePackage := []byte(`{"votes":[1]}`) // Vote for option 1
 			nullifier := testCastVote(t, vocdoniClient, &user4, processID, proof, votePackage)
 			t.Logf("Vote cast successfully with nullifier: %x", nullifier)
 
@@ -739,7 +739,7 @@ func TestCSPVoting(t *testing.T) {
 						ProcessId:   processID,
 						Nonce:       internal.RandomBytes(16),
 						Proof:       invalidProof,
-						VotePackage: []byte("[\"0\"]"),
+						VotePackage: []byte(`{"votes":[0]}`),
 					},
 				},
 			}
@@ -770,7 +770,7 @@ func TestCSPVoting(t *testing.T) {
 						ProcessId:   processID,
 						Nonce:       internal.RandomBytes(16),
 						Proof:       invalidProof,
-						VotePackage: []byte("[\"1\"]"),
+						VotePackage: []byte(`{"votes":[1]}`),
 					},
 				},
 			}
diff --git a/api/process_vote_test.go b/api/process_vote_test.go
index 9af24723..db3bf13f 100644
--- a/api/process_vote_test.go
+++ b/api/process_vote_test.go
@@ -13,11 +13,11 @@ import (
 	"github.com/vocdoni/saas-backend/db"
 	"github.com/vocdoni/saas-backend/errors"
 	"github.com/vocdoni/saas-backend/internal"
+	"github.com/vocdoni/vocdoni-sequencer/apiclient"
+	"github.com/vocdoni/vocdoni-sequencer/crypto/ethereum"
+	"github.com/vocdoni/vocdoni-sequencer/types"
+	"github.com/vocdoni/vocdoni-sequencer/vochain/state"
 	"go.mongodb.org/mongo-driver/v2/bson"
-	"go.vocdoni.io/dvote/apiclient"
-	"go.vocdoni.io/dvote/crypto/ethereum"
-	"go.vocdoni.io/dvote/types"
-	"go.vocdoni.io/dvote/vochain/state"
 	"go.vocdoni.io/proto/build/go/models"
 	"google.golang.org/protobuf/proto"
 )
@@ -173,13 +173,13 @@ func TestRelayVote(t *testing.T) {
 	proof := f.proofFor(t, processID)
 
 	// relay the vote and assert the chain counted it
-	votesBefore, err := f.client.ElectionVoteCount(processID.Bytes())
+	votesBefore, err := electionVoteCount(f.client, processID.Bytes())
 	c.Assert(err, qt.IsNil)
 
-	nullifier := testRelayVoteRequest(t, f.voter, processID, proof, []byte("[\"1\"]"), nil)
+	nullifier := testRelayVoteRequest(t, f.voter, processID, proof, []byte(`{"votes":[1]}`), nil)
 	c.Assert(nullifier, qt.Not(qt.HasLen), 0)
 
-	votesAfter, err := f.client.ElectionVoteCount(processID.Bytes())
+	votesAfter, err := electionVoteCount(f.client, processID.Bytes())
 	c.Assert(err, qt.IsNil)
 	c.Assert(votesAfter, qt.Equals, votesBefore+1, qt.Commentf("expected 1 more vote, got %d", votesAfter))
 
@@ -237,14 +237,14 @@ func TestRelayVotesBatch(t *testing.T) {
 	f := setupRelayVoting(t, questions)
 
 	req := &apicommon.RelayVotesRequest{Votes: make([]apicommon.RelayVoteRequest, questions)}
-	votesBefore := make([]uint32, questions)
+	votesBefore := make([]uint64, questions)
 	for i, processID := range f.processIDs {
 		var err error
-		votesBefore[i], err = f.client.ElectionVoteCount(processID.Bytes())
+		votesBefore[i], err = electionVoteCount(f.client, processID.Bytes())
 		c.Assert(err, qt.IsNil)
 		proof := f.proofFor(t, processID)
 		req.Votes[i] = apicommon.RelayVoteRequest{
-			TxPayload: testSignVoteTx(t, f.voter, processID, proof, []byte("[\"1\"]"), nil),
+			TxPayload: testSignVoteTx(t, f.voter, processID, proof, []byte(`{"votes":[1]}`), nil),
 		}
 	}
 
@@ -278,7 +278,7 @@ func TestRelayVotesBatch(t *testing.T) {
 
 	// every question got its vote, and every relayed envelope was metered
 	for i, processID := range f.processIDs {
-		votesAfter, err := f.client.ElectionVoteCount(processID.Bytes())
+		votesAfter, err := electionVoteCount(f.client, processID.Bytes())
 		c.Assert(err, qt.IsNil)
 		c.Assert(votesAfter, qt.Equals, votesBefore[i]+1, qt.Commentf("process %d was not voted", i))
 	}
@@ -318,7 +318,7 @@ func TestRelayVotesRejectsBatch(t *testing.T) {
 	c.Assert(voter.Generate(), qt.IsNil)
 	voteFor := func(processID internal.HexBytes) apicommon.RelayVoteRequest {
 		return apicommon.RelayVoteRequest{
-			TxPayload: testSignVoteTx(t, voter, processID, nil, []byte("[\"1\"]"), nil),
+			TxPayload: testSignVoteTx(t, voter, processID, nil, []byte(`{"votes":[1]}`), nil),
 		}
 	}
 	// a well-formed SignedTx that is not a vote
@@ -387,20 +387,20 @@ func TestRelayVoteReRelay(t *testing.T) {
 	c := qt.New(t)
 	f := setupRelayVoting(t, 1)
 	processID := f.processIDs[0]
-	stx := testSignVoteTx(t, f.voter, processID, f.proofFor(t, processID), []byte("[\"1\"]"), nil)
+	stx := testSignVoteTx(t, f.voter, processID, f.proofFor(t, processID), []byte(`{"votes":[1]}`), nil)
 	relay := func() apicommon.JobResponse {
 		return enqueueAndPollJob(t, http.MethodPost, "", &apicommon.RelayVoteRequest{TxPayload: stx}, "vote")
 	}
 
 	first := relay()
 	c.Assert(first.Status, qt.Equals, db.JobStatusCompleted, qt.Commentf("error: %s", first.Errors))
-	votes, err := f.client.ElectionVoteCount(processID.Bytes())
+	votes, err := electionVoteCount(f.client, processID.Bytes())
 	c.Assert(err, qt.IsNil)
 
 	again := relay()
 	c.Assert(again.Status, qt.Equals, db.JobStatusCompleted, qt.Commentf("error: %s", again.Errors))
 	c.Assert(again.Result.VoteID, qt.DeepEquals, first.Result.VoteID)
-	votesAfter, err := f.client.ElectionVoteCount(processID.Bytes())
+	votesAfter, err := electionVoteCount(f.client, processID.Bytes())
 	c.Assert(err, qt.IsNil)
 	c.Assert(votesAfter, qt.Equals, votes)
 
diff --git a/api/processes_csp_test.go b/api/processes_csp_test.go
index 98bccf16..ca6aab99 100644
--- a/api/processes_csp_test.go
+++ b/api/processes_csp_test.go
@@ -17,8 +17,8 @@ import (
 	"github.com/vocdoni/saas-backend/db"
 	"github.com/vocdoni/saas-backend/errors"
 	"github.com/vocdoni/saas-backend/internal"
+	"github.com/vocdoni/vocdoni-sequencer/crypto/ethereum"
 	"go.mongodb.org/mongo-driver/v2/bson"
-	"go.vocdoni.io/dvote/crypto/ethereum"
 )
 
 // verifyProcessCSP completes the OTP challenge for a mid-challenge process auth token and
@@ -280,7 +280,7 @@ func TestProcessCSP(t *testing.T) {
 
 	// once the vote is mined, hasVoted flips to true (and stays, now from the cached flag)
 	testCastVote(t, testNewVocdoniClient(t), &voter, openElection,
-		testGenerateVoteProof(openElection, voter.Address().Bytes(), sign0.Signature, 1), []byte("[\"1\"]"))
+		testGenerateVoteProof(openElection, voter.Address().Bytes(), sign0.Signature, 1), []byte(`{"votes":[1]}`))
 	assertParticipant(true, true)
 	// the found vote is cached on the row: a chain that cannot be asked no longer matters
 	failVoteLookup(signInfo.Consumed[0].Nullifier)
diff --git a/api/processes_legacy_test.go b/api/processes_legacy_test.go
index 8e9cb83b..80043f1e 100644
--- a/api/processes_legacy_test.go
+++ b/api/processes_legacy_test.go
@@ -13,9 +13,9 @@ import (
 	"github.com/vocdoni/saas-backend/api/apicommon"
 	"github.com/vocdoni/saas-backend/db"
 	"github.com/vocdoni/saas-backend/internal"
+	dvoteapi "github.com/vocdoni/vocdoni-sequencer/api"
+	"github.com/vocdoni/vocdoni-sequencer/types"
 	"go.mongodb.org/mongo-driver/v2/bson"
-	dvoteapi "go.vocdoni.io/dvote/api"
-	"go.vocdoni.io/dvote/types"
 	"go.vocdoni.io/proto/build/go/models"
 )
 
@@ -37,7 +37,7 @@ func legacyTestElection(results [][]uint64, questions []map[string]any) *dvoteap
 	}
 	return &dvoteapi.Election{
 		ElectionSummary: dvoteapi.ElectionSummary{
-			ElectionID:   types.HexStringToHexBytes(explorerElectionID),
+			ElectionID:   types.HexBytes(internal.HexBytesFromString(explorerElectionID)),
 			Status:       "RESULTS",
 			VoteCount:    8,
 			FinalResults: true,
@@ -357,7 +357,7 @@ func TestLegacyProjectionStoredParams(t *testing.T) {
 	// no Metadata on the election: whatever the projection reports has to come from the params.
 	election := &dvoteapi.Election{
 		ElectionSummary: dvoteapi.ElectionSummary{
-			ElectionID: types.HexStringToHexBytes(explorerElectionID),
+			ElectionID: types.HexBytes(internal.HexBytesFromString(explorerElectionID)),
 			Status:     "ENDED",
 			VoteCount:  2,
 		},
@@ -429,7 +429,7 @@ func TestLegacyProcessIDShape(t *testing.T) {
 // would, and returns a source spanning it. The election id is not on the test chain, so any read
 // that misses the caches fails.
 func legacyTestSource(election *dvoteapi.Election) *legacyProcessSource {
-	election.ElectionID = types.HexStringToHexBytes(fmt.Sprintf("%064x", bson.NewObjectID()))
+	election.ElectionID = types.HexBytes(internal.HexBytesFromString(fmt.Sprintf("%064x", bson.NewObjectID())))
 	if election.Status == "RESULTS" {
 		testAPI.electionCache.Add(election.ElectionID.String(), election)
 	} else {
```
(The fixture change is the command
`sed -i -E 's/\[\]byte\("\[\\"([0-9])\\"\]"\)/[]byte(`{"votes":[\1]}`)/g' api/process_vote_test.go api/api_test.go api/csp_voting_test.go api/processes_csp_test.go`.)
Run: `go build ./... && go vet ./...`
Expected: no output.

Step 5: the failing vote-classification test (Design 8)
```diff
diff --git a/account/submit_vote_test.go b/account/submit_vote_test.go
index 3ca1089a..e16d3742 100644
--- a/account/submit_vote_test.go
+++ b/account/submit_vote_test.go
@@ -14,8 +14,8 @@ import (
 	"time"
 
 	qt "github.com/frankban/quicktest"
-	"go.vocdoni.io/dvote/api"
-	"go.vocdoni.io/dvote/apiclient"
+	"github.com/vocdoni/vocdoni-sequencer/api"
+	"github.com/vocdoni/vocdoni-sequencer/apiclient"
 )
 
 // sendAnswer scripts one answer of the fake node to POST /chain/transactions.
@@ -36,12 +36,9 @@ func answerStatus(code int, body string) sendAnswer {
 
 // fakeVoteNode is a scripted Vochain API: the i-th send gets sends[i] (the last answer repeats),
 // the tx reference of txHash is found from poll minedOnPoll on (0: never), and the vote of
-// nullifier exists when voteOnChain. Once serveInfo is set, /chain/info reports a height that
-// grows on every call, so dvote's wait for the next block after a 503 returns at once.
+// nullifier exists when voteOnChain.
 type fakeVoteNode struct {
 	mu          sync.Mutex
-	serveInfo   bool
-	height      uint32
 	sends       []sendAnswer
 	txHash      string
 	minedOnPoll int
@@ -88,10 +85,6 @@ func (f *fakeVoteNode) ServeHTTP(w http.ResponseWriter, r *http.Request) {
 		}
 		w.Header().Set("Content-Type", "application/json")
 		_ = json.NewEncoder(w).Encode(&api.Vote{BlockHeight: 7, TxHash: txHash})
-	case r.URL.Path == "/chain/info" && f.serveInfo:
-		f.height++
-		w.Header().Set("Content-Type", "application/json")
-		_ = json.NewEncoder(w).Encode(&api.ChainInfo{Height: f.height})
 	default: // including the /chain/info probe apiclient.New makes
 		http.Error(w, "not found", http.StatusNotFound)
 	}
@@ -126,9 +119,6 @@ func newFakeVoteNode(c *qt.C, node *fakeVoteNode) *Account {
 	// the trailing slash matters: see TestVoteByNullifier
 	client, err := apiclient.New(srv.URL + "/")
 	c.Assert(err, qt.IsNil)
-	node.mu.Lock()
-	node.serveInfo = true
-	node.mu.Unlock()
 	return &Account{client: client}
 }
 
@@ -258,17 +248,19 @@ func TestSubmitVoteInCacheIsAccepted(t *testing.T) {
 	c.Assert(lookups, qt.Equals, 0)
 }
 
-// AC3c: a 503 has already been retried by dvote's client (apiclient.DefaultRetries sends, one
-// block apart); the outer loop does not add more, and the failure goes to the nullifier lookup.
+// AC3c: a 503 has already been retried by the client; the outer loop does not add more sends, and
+// the failure goes to the nullifier lookup. One client retry skips its back-off of seconds.
 func TestSubmitVoteServiceUnavailableNotRetried(t *testing.T) {
 	c := qt.New(t)
 	node := &fakeVoteNode{sends: []sendAnswer{answerStatus(503, "mempool is full")}}
 	a := newFakeVoteNode(c, node)
+	const clientRetries = 1
+	a.client.SetRetries(clientRetries)
 
 	_, err := a.SubmitVote(context.Background(), testVoteTx, testVoteNullifier)
-	c.Assert(err, qt.ErrorMatches, `could not submit vote tx: .*read on closed response body`)
+	c.Assert(err, qt.ErrorMatches, `could not submit vote tx: service unavailable after 1 retries`)
 	sends, polls, lookups := node.counts()
-	c.Assert(sends, qt.Equals, apiclient.DefaultRetries)
+	c.Assert(sends, qt.Equals, clientRetries)
 	c.Assert(polls, qt.Equals, 0, qt.Commentf("a full mempool did not take the tx"))
 	c.Assert(lookups, qt.Equals, 1)
 }
@@ -307,15 +299,21 @@ func TestSendNeverLeft(t *testing.T) {
 	c.Assert(sendNeverLeft(fmt.Errorf("API error: 502 ()")), qt.IsFalse)
 }
 
-// sendTxStatus parses the status out of dvote's error string, and only out of it.
-func TestSendTxStatus(t *testing.T) {
+// Only a transport error or a proxy's 502/504 is worth a resend; the error text of a non-200
+// answer is never parsed.
+func TestTransientSendErr(t *testing.T) {
 	c := qt.New(t)
-	for msg, want := range map[string]int{
-		"API error: 502 ()":                           502,
-		"API error: 500 (tx already exists in cache)": 500,
-		`Post "http://node/chain/transactions": EOF`:  0,
-		"API error: notanumber":                       0,
+	for _, tc := range []struct {
+		err  error
+		want bool
+	}{
+		{&apiclient.APIError{Status: http.StatusBadGateway}, true},
+		{fmt.Errorf("wrapped: %w", &apiclient.APIError{Status: http.StatusGatewayTimeout}), true},
+		{&apiclient.APIError{Status: http.StatusInternalServerError, Body: "API error: 502"}, false},
+		{&apiclient.APIError{Status: http.StatusServiceUnavailable}, false},
+		{fmt.Errorf("service unavailable after 3 retries"), false},
+		{fmt.Errorf(`Post "http://node/chain/transactions": EOF`), true},
 	} {
-		c.Assert(sendTxStatus(fmt.Errorf("%s", msg)), qt.Equals, want, qt.Commentf("%q", msg))
+		c.Assert(transientSendErr(tc.err), qt.Equals, tc.want, qt.Commentf("%v", tc.err))
 	}
 }
```
Run: `go test -count=1 -run 'TestSubmitVote|TestTransientSendErr|TestSendNeverLeft' ./account/`
Expected with the old `vote.go` (observed):
```
--- FAIL: TestSubmitVoteServiceUnavailableNotRetried (2.16s)   # the 503 error is resent until the budget
--- FAIL: TestTransientSendErr (0.00s)                          # "service unavailable after 3 retries" → true
FAIL	github.com/vocdoni/saas-backend/account
```

Step 6: classify node errors by type (Design 8)
```diff
diff --git a/account/vote.go b/account/vote.go
index 37634037..6fe79c6d 100644
--- a/account/vote.go
+++ b/account/vote.go
@@ -7,9 +7,11 @@ import (
 	"errors"
 	"fmt"
 	"net"
-	"strconv"
+	"net/http"
 	"strings"
 	"time"
+
+	"github.com/vocdoni/vocdoni-sequencer/apiclient"
 )
 
 // Retry knobs of SubmitVote. Package vars rather than constants so tests can shorten them.
@@ -27,51 +29,26 @@ var (
 )
 
 const (
-	// apiErrorPrefix starts every error dvote's SendTx returns for a non-200 answer
-	// ("API error: <status> (<body>)"); a transport failure has no such prefix.
-	apiErrorPrefix = "API error: "
 	// txInCacheMsg is cometbft's mempool.ErrTxInCache, which the node returns (HTTP 500) for a
 	// tx it already holds: an earlier send of the same bytes was accepted.
 	txInCacheMsg = "already exists in cache"
-	// mempoolFullMsg is what dvote's Request returns once its own 503 ("mempool is full")
-	// retries run out: it closes the last 503 body and then reads it (apiclient/client.go:210-232),
-	// so a persistent 503 never surfaces as "API error: 503".
-	mempoolFullMsg = "read on closed response body"
+	// serviceUnavailableMsg starts the error apiclient's Request returns once its own 503
+	// ("mempool is full") retries run out. The client exposes no type or status for it.
+	serviceUnavailableMsg = "service unavailable after "
 )
 
-// sendTxStatus returns the HTTP status of an error returned by dvote's SendTx, or 0 when the
-// request never got an HTTP answer (connection reset, client timeout...). The string is all dvote
-// exposes.
-func sendTxStatus(err error) int {
-	rest, ok := strings.CutPrefix(err.Error(), apiErrorPrefix)
-	if !ok {
-		return 0
-	}
-	code, _, _ := strings.Cut(rest, " ")
-	status, convErr := strconv.Atoi(code)
-	if convErr != nil {
-		return 0
-	}
-	return status
-}
-
 // transientSendErr reports whether a SendTx error may be gone on a resend: a transport error, or
-// a 502/504 that only a proxy in front of the node answers. A 503 is definitive here: dvote has
-// already retried it, waiting a block each time.
+// a 502/504 that only a proxy in front of the node answers. A 503 is definitive here: the client
+// has already retried it.
 func transientSendErr(err error) bool {
-	if strings.Contains(err.Error(), mempoolFullMsg) {
-		return false
-	}
-	switch sendTxStatus(err) {
-	case 0, 502, 504:
-		return true
-	default:
-		return false
+	if apiErr, ok := errors.AsType[*apiclient.APIError](err); ok {
+		return apiErr.Status == http.StatusBadGateway || apiErr.Status == http.StatusGatewayTimeout
 	}
+	return !strings.HasPrefix(err.Error(), serviceUnavailableMsg)
 }
 
 // sendNeverLeft reports whether a SendTx error proves the tx never reached the node: the
-// connection could not even be opened (refused, unreachable, DNS). dvote returns the HTTP client's
+// connection could not even be opened (refused, unreachable, DNS). apiclient returns the HTTP client's
 // error as is, so the dial failure is still in the chain. Any other transport error may have hit
 // after the request was written, so the node may hold the tx.
 func sendNeverLeft(err error) bool {
```
Run: `go test -count=1 -run 'TestSubmitVote|TestTransientSendErr|TestSendNeverLeft' ./account/`
Expected: `ok  github.com/vocdoni/saas-backend/account`

Step 7: verify
```bash
~/.cache/saas-backend/bin/golangci-lint fmt --diff            # no output
~/.cache/saas-backend/bin/golangci-lint run --new-from-rev d1550366 ./...   # 0 issues.
./scripts/check-qt-patterns.sh                                   # ✅ No qt anti-patterns found!
go mod tidy && git diff --exit-code go.mod go.sum                # clean
grep -r go.vocdoni.io/dvote --include='*.go' --include=go.mod . | wc -l     # 0
go test -count=1 ./account/... ./csp/... ./db/... ./errors/... ./internal/... ./test/...   # 809 passed in 12 packages
go list -deps ./cmd/service | wc -l                              # 780 (2006 before)
go list -deps ./cmd/service | grep -c 'wasmer\|rapidsnark'       # 0
go build -o ~/.cache/saas-backend/build/dts-service ./cmd/service && ldd ~/.cache/saas-backend/build/dts-service
#   linux-vdso.so.1, libc.so.6, /lib64/ld-linux-x86-64.so.2 only
go test -count=1 -run '^TestRelayVote$' ./api/                  # ok (7.3 s; starts Mongo, Postgres, the vocone)
go test -count=1 -run '^(TestRelayVote|TestRelayVotesBatch|TestRelayVoteReRelay|TestRelayVotesRejectsBatch|TestCSPVoting|TestProcessCSP)$' ./api/
#   ok (28.3 s): the tests whose vote fixtures changed
```

Step 8: commit
```bash
git -c commit.gpgsign=false commit -m "refactor: build against vocdoni-sequencer instead of vocdoni-node" -m "<body, see patch>" -- <every changed path, test/postgres.go added first>
```

Interfaces this task provides to later tasks: `test.StartPostgresContainer(ctx) (testcontainers.Container, string, error)`,
`test.PostgresImage`; `account.transientSendErr(error) bool`; `serviceUnavailableMsg`.

### Task 2: Node token over plaintext, chain ID at startup
Model: standard   Repo: same   Files: account/node_token.go, account/node_token_test.go, account/account.go, account/account_test.go (new)
Goal: Designs 9 and 10; AC5.
Patch: .delivery/2026-11-30-dvote-to-sequencer/patches/task-2.patch

Step 1: write the failing tests
```diff
diff --git a/account/account_test.go b/account/account_test.go
new file mode 100644
index 00000000..6ecb723d
--- /dev/null
+++ b/account/account_test.go
@@ -0,0 +1,24 @@
+package account
+
+import (
+	"net/http"
+	"net/http/httptest"
+	"testing"
+
+	qt "github.com/frankban/quicktest"
+	"github.com/vocdoni/vocdoni-sequencer/crypto/ethereum"
+)
+
+// A node that does not report its chain ID (apiclient keeps a client without one on a 503 or
+// another non-200 /chain/info) must stop the startup: every signed tx would name the wrong chain.
+func TestNewRequiresChainID(t *testing.T) {
+	c := qt.New(t)
+	srv := httptest.NewServer(http.NotFoundHandler())
+	c.Cleanup(srv.Close)
+	signer := ethereum.NewSignKeys()
+	c.Assert(signer.Generate(), qt.IsNil)
+	_, privKey := signer.HexString()
+
+	_, err := New(privKey, srv.URL+"/")
+	c.Assert(err, qt.ErrorMatches, `.*did not report its chain ID.*`)
+}
diff --git a/account/node_token_test.go b/account/node_token_test.go
index 24f1cb79..cc5e6650 100644
--- a/account/node_token_test.go
+++ b/account/node_token_test.go
@@ -1,10 +1,14 @@
 package account
 
 import (
+	"net"
+	"net/http"
 	"net/http/httptest"
+	"sync/atomic"
 	"testing"
 
 	qt "github.com/frankban/quicktest"
+	"github.com/vocdoni/vocdoni-sequencer/apiclient"
 )
 
 func TestNodeToken(t *testing.T) {
@@ -24,3 +28,44 @@ func TestNodeToken(t *testing.T) {
 	setNodeAuth(req)
 	c.Assert(req.Header.Get("Authorization"), qt.Equals, "Bearer "+tok)
 }
+
+// The node token reaches a plaintext endpoint on a non-loopback address, like setNodeAuth sends it.
+func TestNewAPIClientSendsTokenOverPlaintext(t *testing.T) {
+	c := qt.New(t)
+	ip := nonLoopbackIP(c)
+	t.Cleanup(func() { nodeToken.Store(nil) })
+	const tok = "11111111-2222-3333-4444-555555555555"
+	c.Assert(SetNodeToken(tok), qt.IsNil)
+
+	var auth atomic.Value
+	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
+		auth.Store(r.Header.Get("Authorization"))
+		http.Error(w, "not found", http.StatusNotFound)
+	}))
+	l, err := net.Listen("tcp", net.JoinHostPort(ip.String(), "0"))
+	c.Assert(err, qt.IsNil)
+	srv.Listener = l
+	srv.Start()
+	c.Cleanup(srv.Close)
+
+	// the trailing slash matters: see TestVoteByNullifier
+	cli, err := NewAPIClient(srv.URL + "/")
+	c.Assert(err, qt.IsNil)
+	_, _, err = cli.Request(apiclient.HTTPGET, nil, "chain", "info")
+	c.Assert(err, qt.IsNil)
+	c.Assert(auth.Load(), qt.Equals, "Bearer "+tok)
+}
+
+// nonLoopbackIP returns an IPv4 address of this host that is not a loopback one, skipping the test
+// when there is none.
+func nonLoopbackIP(c *qt.C) net.IP {
+	addrs, err := net.InterfaceAddrs()
+	c.Assert(err, qt.IsNil)
+	for _, a := range addrs {
+		if n, ok := a.(*net.IPNet); ok && !n.IP.IsLoopback() && n.IP.To4() != nil {
+			return n.IP
+		}
+	}
+	c.Skip("no non-loopback IPv4 address")
+	return nil
+}
```
Run: `go test -count=1 -run 'TestNewAPIClientSendsTokenOverPlaintext|TestNewRequiresChainID' ./account/`
Expected:
```
TestNewAPIClientSendsTokenOverPlaintext: values are not equal; got: ""; want: "Bearer 11111111-2222-3333-4444-555555555555"
TestNewRequiresChainID: error does not match regexp; got error: failed to get account 0x…, it must exist on chain … API error: 404 ("404 page not found\n")
```
Note: the plaintext test needs the trailing `/` on the endpoint (apiclient joins paths without a
leading slash otherwise and the server answers 400), and skips when the host has no non-loopback IPv4.

Step 2: implement
```diff
diff --git a/account/account.go b/account/account.go
index 9e4e0ea8..28fad897 100644
--- a/account/account.go
+++ b/account/account.go
@@ -37,6 +37,11 @@ func New(privateKey string, apiEndpoint string) (*Account, error) {
 	if err != nil {
 		return nil, fmt.Errorf("failed to create API client: %w", err)
 	}
+	// apiclient keeps a client without a chain ID when /chain/info answers 503, and every tx is
+	// signed for the chain ID read here
+	if apiClient.ChainID() == "" {
+		return nil, fmt.Errorf("the node at %s did not report its chain ID", apiEndpoint)
+	}
 	if err := apiClient.SetAccount(privateKey); err != nil {
 		return nil, fmt.Errorf("failed to set account: %w", err)
 	}
diff --git a/account/node_token.go b/account/node_token.go
index ff33182e..512ace08 100644
--- a/account/node_token.go
+++ b/account/node_token.go
@@ -29,12 +29,19 @@ func SetNodeToken(token string) error {
 	return nil
 }
 
-// NewAPIClient returns a node API client that presents the node token, when one is set.
+// NewAPIClient returns a node API client that presents the node token, when one is set. The token
+// is sent over plaintext http too, like setNodeAuth does: the operator chose the endpoint.
 func NewAPIClient(apiEndpoint string) (*apiclient.HTTPclient, error) {
-	if t := nodeToken.Load(); t != nil {
-		return apiclient.NewWithBearer(apiEndpoint, t)
+	t := nodeToken.Load()
+	if t == nil {
+		return apiclient.New(apiEndpoint)
+	}
+	cli, err := apiclient.NewWithBearer(apiEndpoint, t)
+	if err != nil {
+		return nil, err
 	}
-	return apiclient.New(apiEndpoint)
+	cli.AllowInsecureBearer(true)
+	return cli, nil
 }
 
 // setNodeAuth adds the node token to a request sent outside apiclient.
```
Run: `go test -count=1 ./account/ && go vet ./account/ && go test -count=1 -run '^TestRelayVote$' ./api/`
Expected: `ok  github.com/vocdoni/saas-backend/account`, then `ok  github.com/vocdoni/saas-backend/api`
(the test chain reports its chain ID, so `account.New` still starts).

Step 3: commit
`git -c commit.gpgsign=false commit -m "fix(account): keep the node token and chain ID guarantees on the sequencer client" -m "<body, see patch>" -- account/node_token.go account/node_token_test.go account/account.go account/account_test.go`
(`git add account/account_test.go` first.)

### Task 3: Images and private-module access
Model: standard   Repo: same   Files: Dockerfile, dev.dockerfile, docker-compose.yml, .github/workflows/main.yml, .github/workflows/swag.yml, README.md
Goal: Designs 5 and 7; AC2 (images), AC3.
Patch: .delivery/2026-11-30-dvote-to-sequencer/patches/task-3.patch

Step 1: implement
````diff
diff --git a/.github/workflows/main.yml b/.github/workflows/main.yml
index 53dcebb2..cd4b52bb 100644
--- a/.github/workflows/main.yml
+++ b/.github/workflows/main.yml
@@ -10,6 +10,10 @@ permissions:
   contents: read
   pull-requests: read # allow read access to pull requests. Needed for golangci-lint `only-new-issues` option.
 
+env:
+  # sequencer-private: fetch the private module directly, not through the public proxy and sumdb
+  GOPRIVATE: github.com/vocdoni/vocdoni-sequencer
+
 jobs:
   lint:
     runs-on: ${{ github.event.repository.private && 'self-hosted' || 'ubuntu-latest' }}
@@ -19,6 +23,15 @@ jobs:
         with:
           go-version-file: 'go.mod'
           cache: ${{ runner.environment == 'github-hosted' }}
+      # sequencer-private: read access to the private vocdoni-sequencer module, with GOPRIVATE above.
+      # Fork PRs get no secrets, so they cannot build until the module is published.
+      - name: Configure vocdoni-sequencer access
+        env:
+          SEQUENCER_READ_TOKEN: ${{ secrets.SEQUENCER_READ_TOKEN }}
+        run: >-
+          git config --global
+          url."https://x-access-token:${SEQUENCER_READ_TOKEN}@github.com/vocdoni/vocdoni-sequencer".insteadOf
+          https://github.com/vocdoni/vocdoni-sequencer
       - name: Run golangci-lint
         uses: golangci/golangci-lint-action@v9
         with:
@@ -35,6 +48,15 @@ jobs:
         with:
           go-version-file: 'go.mod'
           cache: ${{ runner.environment == 'github-hosted' }}
+      # sequencer-private: read access to the private vocdoni-sequencer module, with GOPRIVATE above.
+      # Fork PRs get no secrets, so they cannot build until the module is published.
+      - name: Configure vocdoni-sequencer access
+        env:
+          SEQUENCER_READ_TOKEN: ${{ secrets.SEQUENCER_READ_TOKEN }}
+        run: >-
+          git config --global
+          url."https://x-access-token:${SEQUENCER_READ_TOKEN}@github.com/vocdoni/vocdoni-sequencer".insteadOf
+          https://github.com/vocdoni/vocdoni-sequencer
       - name: Tidy go module
         run: |
           go mod tidy
@@ -97,6 +119,9 @@ jobs:
           file: ./Dockerfile
           build-args: |
             GOLANG_VERSION=${{ steps.goversion.outputs.version }}
+          # sequencer-private: read token for the private vocdoni-sequencer module
+          secrets: |
+            seq_token=${{ secrets.SEQUENCER_READ_TOKEN }}
           platforms: linux/amd64
           push: true
           tags: |
diff --git a/.github/workflows/swag.yml b/.github/workflows/swag.yml
index 95e60d0d..5e656a03 100644
--- a/.github/workflows/swag.yml
+++ b/.github/workflows/swag.yml
@@ -11,6 +11,10 @@ on:
       - 'db/**/*'
       - 'scripts/generate-swagger.sh'
 
+env:
+  # sequencer-private: fetch the private module directly, not through the public proxy and sumdb
+  GOPRIVATE: github.com/vocdoni/vocdoni-sequencer
+
 jobs:
   api-swagger:
     name: Generate swagger.yaml
@@ -21,6 +25,15 @@ jobs:
         with:
           go-version-file: 'go.mod'
           cache: false
+      # sequencer-private: read access to the private vocdoni-sequencer module, with GOPRIVATE above.
+      # Fork PRs get no secrets, so they cannot build until the module is published.
+      - name: Configure vocdoni-sequencer access
+        env:
+          SEQUENCER_READ_TOKEN: ${{ secrets.SEQUENCER_READ_TOKEN }}
+        run: >-
+          git config --global
+          url."https://x-access-token:${SEQUENCER_READ_TOKEN}@github.com/vocdoni/vocdoni-sequencer".insteadOf
+          https://github.com/vocdoni/vocdoni-sequencer
       - name: Make swagger.yaml
         run: ./scripts/generate-swagger.sh
 
diff --git a/Dockerfile b/Dockerfile
index 6d20a89e..30ce8036 100644
--- a/Dockerfile
+++ b/Dockerfile
@@ -5,7 +5,14 @@ WORKDIR /src
 ENV CGO_ENABLED=1
 RUN go env -w GOCACHE=/go-cache
 COPY . .
-RUN --mount=type=cache,target=/go-cache go mod download
+# sequencer-private: vocdoni-sequencer is private until it is published. The token is a BuildKit
+# secret passed to git through the environment of this RUN only, so no layer stores it.
+ENV GOPRIVATE=github.com/vocdoni/vocdoni-sequencer
+RUN --mount=type=cache,target=/go-cache --mount=type=secret,id=seq_token,required=true \
+    GIT_CONFIG_COUNT=1 \
+    GIT_CONFIG_KEY_0="url.https://x-access-token:$(cat /run/secrets/seq_token)@github.com/vocdoni/vocdoni-sequencer.insteadOf" \
+    GIT_CONFIG_VALUE_0=https://github.com/vocdoni/vocdoni-sequencer \
+    go mod download
 RUN --mount=type=cache,target=/go-cache go build -o=backend -ldflags="-s -w" cmd/service/main.go
 
 FROM debian:bookworm-slim AS base
@@ -13,13 +20,8 @@ FROM debian:bookworm-slim AS base
 WORKDIR /app
 COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
 
-# Support for go-rapidsnark witness calculator (https://github.com/iden3/go-rapidsnark/tree/main/witness)
-COPY --from=builder /go/pkg/mod/github.com/wasmerio/wasmer-go@v1.0.4/wasmer/packaged/lib/linux-amd64/libwasmer.so \
-                    /go/pkg/mod/github.com/wasmerio/wasmer-go@v1.0.4/wasmer/packaged/lib/linux-amd64/libwasmer.so
-
-# Support for go-rapidsnark prover (https://github.com/iden3/go-rapidsnark/tree/main/prover)
 RUN apt-get update && \
-	apt-get install --no-install-recommends -y libc6-dev libomp-dev openmpi-common libgomp1 curl && \
+	apt-get install --no-install-recommends -y libc6-dev curl && \
 	apt-get autoremove -y && \
     apt-get clean && \
     rm -rf /var/lib/apt/lists/*
diff --git a/README.md b/README.md
index a6517e95..d1b4e690 100644
--- a/README.md
+++ b/README.md
@@ -64,6 +64,26 @@ both follow the API, so when either disagrees with it, the API is right and they
 - [Docker](https://docs.docker.com/get-docker/) with [Compose V2](https://docs.docker.com/compose/)
 - Git
 
+### Access to vocdoni-sequencer (temporary)
+
+<!-- sequencer-private: remove this section once vocdoni-sequencer is public -->
+The chain client comes from the Go module `github.com/vocdoni/vocdoni-sequencer`, a private
+repository until it is published. Every build needs read access to it:
+
+- `go` commands: `export GOPRIVATE=github.com/vocdoni/vocdoni-sequencer` and git credentials for
+  that repository (an SSH key or a credential helper, as for `git clone`).
+- Docker builds take a read-only token as a BuildKit secret, never as a build argument:
+
+  ```bash
+  export SEQUENCER_READ_TOKEN=<token with read access to vocdoni/vocdoni-sequencer>
+  docker compose build   # docker-compose.yml passes it as the seq_token secret
+  docker build --secret id=seq_token,env=SEQUENCER_READ_TOKEN \
+    --build-arg GOLANG_VERSION=$(awk '/^go /{print $2}' go.mod) .
+  ```
+
+Never run `go get github.com/vocdoni/vocdoni-sequencer@latest` or `go get -u`: the public proxy
+still lists old tags of another module under that path. Pin an exact commit.
+
 ### Setup
 
 1. **Copy the environment file** and adjust variables as needed:
diff --git a/dev.dockerfile b/dev.dockerfile
index 6c4305a6..dd905358 100644
--- a/dev.dockerfile
+++ b/dev.dockerfile
@@ -9,17 +9,21 @@ ENV CGO_ENABLED=1 \
 
 RUN apt-get update && \
     apt-get install --no-install-recommends -y \
-      libc6-dev libomp-dev openmpi-common libgomp1 ca-certificates curl && \
+      libc6-dev ca-certificates curl && \
     rm -rf /var/lib/apt/lists/*
 
 COPY go.mod go.sum ./
-RUN --mount=type=cache,target=/go-cache go mod download
+# sequencer-private: vocdoni-sequencer is private until it is published. The token is a BuildKit
+# secret passed to git through the environment of this RUN only, so no layer stores it.
+ENV GOPRIVATE=github.com/vocdoni/vocdoni-sequencer
+RUN --mount=type=cache,target=/go-cache --mount=type=secret,id=seq_token,required=true \
+    GIT_CONFIG_COUNT=1 \
+    GIT_CONFIG_KEY_0="url.https://x-access-token:$(cat /run/secrets/seq_token)@github.com/vocdoni/vocdoni-sequencer.insteadOf" \
+    GIT_CONFIG_VALUE_0=https://github.com/vocdoni/vocdoni-sequencer \
+    go mod download
 
 COPY . .
 
-ENV WASMER_PATH=/go/pkg/mod/github.com/wasmerio/wasmer-go@v1.0.4/wasmer/packaged/lib/linux-amd64
-ENV LD_LIBRARY_PATH=${WASMER_PATH}
-
 # API target
 FROM base AS api
 RUN go build -o /usr/local/bin/api ./cmd/service/main.go
diff --git a/docker-compose.yml b/docker-compose.yml
index 220bde31..f8d6369e 100644
--- a/docker-compose.yml
+++ b/docker-compose.yml
@@ -11,6 +11,8 @@ services:
       context: ./
       dockerfile: dev.dockerfile
       target: api
+      secrets:
+        - seq_token
     image: saas-backend-api
 
     ports:
@@ -69,6 +71,8 @@ services:
       context: ./
       dockerfile: dev.dockerfile
       target: localsmtp
+      secrets:
+        - seq_token
     image: saas-backend-localsmtp
     env_file:
       - .env
@@ -138,6 +142,11 @@ services:
       retries: 10
       start_period: 15s
 
+# sequencer-private: read token for the private vocdoni-sequencer module, see the README
+secrets:
+  seq_token:
+    environment: SEQUENCER_READ_TOKEN
+
 volumes:
   mongodb: {}
   vocone_pg: {}
````

Step 2: verify (all run on this machine; the token only lives in the command's environment)
```bash
python3 -c "import yaml; [yaml.safe_load(open(f)) for f in ['.github/workflows/main.yml','.github/workflows/swag.yml']]"
SEQUENCER_READ_TOKEN=$(gh auth token) docker build --secret id=seq_token,env=SEQUENCER_READ_TOKEN \
  --build-arg GOLANG_VERSION=1.27.4 -f Dockerfile -t dts-backend:test --progress=plain . > ~/.cache/saas-backend/scratch/logs/dts-docker.log 2>&1
SEQUENCER_READ_TOKEN=$(gh auth token) docker build --secret id=seq_token,env=SEQUENCER_READ_TOKEN \
  -f dev.dockerfile --target api -t dts-dev:test --progress=plain . > ~/.cache/saas-backend/scratch/logs/dts-docker-dev.log 2>&1
T=$(gh auth token)
docker history --no-trunc dts-backend:test | grep -c "$T"     # 0
docker save dts-backend:test | grep -a -c "$T"                # 0
docker save dts-dev:test | grep -a -c "$T"                    # 0
# builder stage too (it is what cache-to: type=gha,mode=max exports):
SEQUENCER_READ_TOKEN=$T docker build -q --secret id=seq_token,env=SEQUENCER_READ_TOKEN --build-arg GOLANG_VERSION=1.27.4 \
  -f Dockerfile --target builder -t dts-builder:test . && docker save dts-builder:test | grep -a -c "$T"   # 0
grep -c "$T" ~/.cache/saas-backend/scratch/logs/dts-docker*.log   # 0, 0
docker run --rm --entrypoint sh dts-backend:test -c 'ldd /app/backend'   # linux-vdso, libc, ld-linux only
docker build -q --build-arg GOLANG_VERSION=1.27.4 -f Dockerfile --target builder --no-cache .
#   ERROR: failed to build: failed to solve: secret seq_token: not found
cp example.env .env && SEQUENCER_READ_TOKEN=dummy docker compose config | grep -A3 seq_token; rm .env
```
Container start (AC3, `/ping`), observed: on a docker network with `mongo:7`, `postgres:17` and
`ghcr.io/vocdoni/vocdoni-sequencer:main` (env as in docker-compose.yml's `vocone`, funded
`0x032FaEf5d0F2c76bbD804215e822A5203e83385d:100000000`), `dts-backend:test` with `VOCDONI_SECRET`,
`VOCDONI_PRIVATEKEY` (the test key), `VOCDONI_VOCDONIAPI=http://dts-vocone:9090/v2`,
`VOCDONI_VOCDONIAPITOKEN`, `VOCDONI_MONGOURL`, `VOCDONI_MONGODB`, and dummy Stripe secrets logged
`Vocdoni account initialized … chainID=dev` and answered `GET /ping` with 200. Remove the containers afterwards.
Not run: `docker compose build` (same Dockerfile and secret as the dev build above; config validated only),
and the workflows themselves (no `actionlint` installed; YAML parses).

Step 3: commit
`git -c commit.gpgsign=false commit -m "build: drop the prover libraries and read the private sequencer module" -m "<body, see patch>" -- Dockerfile dev.dockerfile docker-compose.yml .github/workflows/main.yml .github/workflows/swag.yml README.md`

### Task 4: Docs and disable /integration
Model: fast   Repo: same   Files: AGENTS.md, README.md, .github/workflows/integration.yml
Goal: Design 6.
Patch: .delivery/2026-11-30-dvote-to-sequencer/patches/task-4.patch

Step 1: implement
````diff
diff --git a/.github/workflows/integration.yml b/.github/workflows/integration.yml
index bc6d7fef..c5dad6c4 100644
--- a/.github/workflows/integration.yml
+++ b/.github/workflows/integration.yml
@@ -21,7 +21,10 @@ jobs:
     runs-on: ${{ github.event.repository.private && 'self-hosted' || 'ubuntu-latest' }}
     # Runs for a dispatch, a pull_request, or a `/integration` comment on a pull
     # request. An unrelated comment is skipped here, which skips the test job too.
-    if: github.event_name == 'workflow_dispatch' || github.event_name == 'pull_request' || (github.event_name == 'issue_comment' && github.event.issue.pull_request && startsWith(github.event.comment.body, '/integration'))
+    # Disabled: the build no longer uses go.vocdoni.io/dvote, so a replace of it tests nothing. The
+    # follow-up PR retargeting /integration at vocdoni-sequencer restores the condition below:
+    # github.event_name == 'workflow_dispatch' || github.event_name == 'pull_request' || (github.event_name == 'issue_comment' && github.event.issue.pull_request && startsWith(github.event.comment.body, '/integration'))
+    if: false
     permissions:
       contents: read
       pull-requests: write
diff --git a/AGENTS.md b/AGENTS.md
index 5036684f..7dea2f7b 100644
--- a/AGENTS.md
+++ b/AGENTS.md
@@ -13,7 +13,7 @@ authenticates voters and signs their ballots.
 ## Commands
 
 ```bash
-make test        # go test -v ./...  (spins up MongoDB + Voconed via testcontainers — needs Docker)
+make test        # go test -v ./...  (MongoDB + Postgres via testcontainers, in-process vocone — needs Docker)
 make lint        # golangci-lint run
 make swagger     # regenerate docs/swagger.yaml from swag annotations (run after changing API handlers/types)
 
@@ -23,7 +23,7 @@ make swagger     # regenerate docs/swagger.yaml from swag annotations (run after
 go test -run TestName ./api/
 go test -v ./db/
 # The api package is the slow one (~7 min for the whole suite) because every test
-# publishes real elections against the Voconed container — always narrow with -run.
+# publishes real elections against the in-process vocone — always narrow with -run.
 
 # Local dev stack (API + MongoDB + mongo-express on :8081)
 cp example.env .env   # then edit secrets
@@ -33,9 +33,14 @@ docker compose up
 #   --profile local-smtp   fake SMTP capture server
 ```
 
-- **Tests require Docker.** `TestMain` starts ephemeral MongoDB (`mongo:7`) and Voconed
-  containers via `testcontainers-go`, each test run using a random database name (`test.RandomDatabaseName()`).
-  There are no unit-test-only mocks for the DB — integration tests hit a real containerized Mongo.
+- **Tests require Docker.** `TestMain` starts an ephemeral MongoDB (`mongo:7`) container via
+  `testcontainers-go`, each test run using a random database name (`test.RandomDatabaseName()`), and
+  `test.SharedVoconed()` runs the vocdoni-sequencer vocone in process (Pebble state, its indexer in a
+  Postgres 17 container). There are no unit-test-only mocks for the DB — integration tests hit a real containerized Mongo.
+- **The chain client is the Go module `github.com/vocdoni/vocdoni-sequencer`**, private until it is
+  published: `go` commands need `GOPRIVATE=github.com/vocdoni/vocdoni-sequencer` and git credentials
+  for it (README, "Access to vocdoni-sequencer"). Pin an exact commit; never `go get …@latest` or
+  `go get -u` on it, the public proxy lists old tags of another module under that path.
 - After editing any API handler, route, or `apicommon` request/response type, run `make swagger`
   so `docs/swagger.yaml` stays in sync (it is generated from `//` swag annotations on `api/api.go` and handlers).
   Gotcha: `scripts/generate-swagger.sh` deletes `docs/swagger.yaml` before regenerating and calls
@@ -229,6 +234,10 @@ step and the `stage`/`release*` Docker conditions never fire. The branch flow is
 `main → stage → lts` (`lts` is production), and promotion PRs (head branch `main`) skip commit
 linting. `.github/workflows/swag.yml` regenerates `docs/swagger.yaml` on PRs (posting the diff as a
 comment) and, on pushes to `stage`, commits the regenerated spec and deploys the Swagger UI.
+**`/integration` is disabled** (its `resolve` job is `if: false`): it pins vocdoni-node through a
+`go.vocdoni.io/dvote` replace, and the build now uses vocdoni-sequencer. Do not post or suggest it
+until the follow-up PR retargets it at vocdoni-sequencer; the rest of this section describes it as it
+will work again then.
 `.github/workflows/integration.yml` tests against an unmerged vocdoni-node: a writer's PR comment
 `/integration vocdoni-node=<ref>` (SHA, branch, tag or PR number, bare `<N>` or `#<N>`) swaps
 `go.vocdoni.io/dvote` for that commit (a `go.mod` replace) and runs the suite against it. A SHA runs
diff --git a/README.md b/README.md
index d1b4e690..22b485c5 100644
--- a/README.md
+++ b/README.md
@@ -236,6 +236,10 @@ docker compose down -v
 
 ### Testing against an unmerged vocdoni-node
 
+> **Disabled.** The build now uses vocdoni-sequencer instead of `go.vocdoni.io/dvote`, so a dvote
+> replace no longer changes what is tested. `/integration` comments get no run until a follow-up PR
+> retargets the workflow at vocdoni-sequencer.
+
 Comment on a pull request to run the test suite with `go.vocdoni.io/dvote` replaced by a
 vocdoni-node commit (a `go.mod` replace, so the in-process vocone runs that code too):
 
````
Run: `python3 -c "import yaml; yaml.safe_load(open('.github/workflows/integration.yml'))"` and
`PATH=$PATH:$(go env GOPATH)/bin make swagger && git status --short docs/` (AC6)
Expected: no error; `docs/swagger.yaml` unchanged (observed byte-identical).

Step 2: commit
`git -c commit.gpgsign=false commit -m "docs: describe the sequencer test chain and disable /integration" -m "<body, see patch>" -- AGENTS.md README.md .github/workflows/integration.yml`

## Merge and release
1. Full suites: locally `go test -count=1 $(go list ./... | grep -v '/api$')` → all `ok` (observed);
   lint/qt/tidy as in task 1 step 7; the `api` suite runs in CI only (`go test -failfast -timeout=45m ./...`).
2. Before CI can pass: the owner creates `secrets.SEQUENCER_READ_TOKEN` (read-only, single repo:
   vocdoni/vocdoni-sequencer). Without it every Go job fails at module download.
3. Merge order: refactor/dvote-to-sequencer is stacked on #846 (`feature/remove-zk-stuff`): #846
   merges first, then this PR into `main`; then the `/integration` retarget follow-up.
4. PR description must state: the package count (780 from 2006) and `ldd` output (AC2); the Pebble-vs-Postgres
   test runtime (Design 3); that fork PRs cannot run CI until the module is public; that `/integration`
   is disabled; docs/SDK impact: none on the API (AC6) — say so explicitly.
5. **Owner OK required before:** creating the secret, push, opening the PR, merge, and the later
   commit that removes every `sequencer-private` piece once vocdoni-sequencer is public.
6. Post-release checks: the backend image starts against DEV's voconed (`Vocdoni account initialized … chainID=…`),
   no "bearer token is not sent" warning beyond the constructor's one per client, `/ping` 200,
   a vote relay completes.

## Appendix: AC4 confirmation table
`$DV` = `go.vocdoni.io/dvote@v1.10.2-0.20260901150211-33a981e44494`, `$SEQ` =
`github.com/vocdoni/vocdoni-sequencer@v0.0.0-20261130110040-146aadb9c1f3`, both in the module cache.

### Client-side behaviour differences
| Item | dvote | sequencer | Result | Effect here |
|---|---|---|---|---|
| Non-200 error text `API error: <status> (%q body)`, body ≤ 1024 bytes | `$DV/apiclient/helpers.go:71,90` `fmt.Errorf("%s: %d (%s)", errCodeNot200, code, resp)` (raw body) | `$SEQ/apiclient/client.go:60-88` `APIError`, `maxErrBody = 1024`, `Error()` uses `%q`; `helpers.go:92` | confirmed | Node error text logged/stored in job errors changes format; classification now by type (task 1). No SaaS response body asserts it (AC6). |
| Exhausted 503 | `$DV/apiclient/client.go:216-220` waits a block per retry, then reads the closed body ("read on closed response body") | `$SEQ/apiclient/client.go:351-361` sleeps `i*PollInterval`, returns `service unavailable after N retries` | confirmed | Design 8, task 1. |
| Bearer over plaintext | `$DV/apiclient/client.go:191` sets `Authorization` always | `$SEQ/apiclient/client.go:100-103,327-328` only https/loopback unless `AllowInsecureBearer` | confirmed | Design 9, task 2. |
| Empty chain ID on 503 | `$DV/apiclient/client.go:79-82` 503 → error (closed-body read); `:83-85` other non-200 → client without chain ID | `$SEQ/apiclient/client.go:185-195` 503 or non-200 → client without chain ID | confirmed | Design 10, task 2. |
| `Request` rejects `..` segments, caps bodies at 64 MiB | none | `$SEQ/apiclient/client.go:313-317`; `:42-44,205-214` `maxBodySize = 64 << 20` | confirmed | Paths the service builds are hex ids and fixed words; no node answer near 64 MiB. |
| `Account()` rejects a non-hex address first | `$DV/apiclient/account.go:33-40` requests as is | `$SEQ/apiclient/account.go:24-32` `invalid account address` | confirmed | Service passes `""` (own account) or hex addresses. |
| `GenerateFaucetPackage` identifier | `$DV/vochain/apputils.go:74-76` `RandomInt(0, MaxInt32)` (31 bits) | `$SEQ/vochain/apputils.go:17-24` 8 `crypto/rand` bytes (64 bits) | confirmed | Wider replay-nonce space; chain accepts any uint64. |
| `electionprice.Price` forbids FMA | `$DV/vochain/state/electionprice/electionprice.go:164-215` (e.g. `:186` no explicit conversion) | `$SEQ/…/electionprice.go:157-235`, `:181` explicit `float64(...)`, `floatToUint64` `:221` | confirmed | Same on amd64 (Go emits no FMA at the default GOAMD64=v1); can differ on arm64. Images are linux/amd64. |
| `AddrFromSignature` needs exactly 65 bytes, no mutation | `$DV/crypto/ethereum/ethereum.go:222-230` accepts 65-77 bytes, rewrites `signature[64]` in place | `$SEQ/crypto/ethereum/ethereum.go:171-185` `len != 65` rejected, works on a copy | confirmed | `account.VerifySignature` callers get an error for padded signatures (were accepted). |
| `types.BigInt.UnmarshalText` errors instead of panicking | `$DV/types/big.go:15-19` `panic(err)` | `$SEQ/types/big.go:19-23` returns the error | confirmed | Bad node JSON fails the decode instead of crashing. |
| `HexBytes.UnmarshalJSON` no longer reuses the target | `$DV/types/encoding.go:36-37` reuses `*b` when it has capacity | `$SEQ/types/encoding.go:42,49` always a new slice | confirmed | No caller relies on aliasing. |
| `log.Fatal*` stack in a field; console escapes control chars | `$DV/log/log.go:208-209` stack appended to the message | `$SEQ/log/log.go:234-235` `.Str("stack", …)`; `:41,74` `escapeControl` | confirmed | Seen in the smoke run: `FTL … stack="goroutine 1 …"`. Log format only. |
| `LOG_PANIC_ON_INVALIDCHARS` only in test binaries | `$DV/log/log.go:28-29` any binary | `$SEQ/log/log.go:30-36` `inTest && env == "true"` | confirmed | Not set anywhere in this repo. |
| (new) `apiclient.ElectionVoteCount`, `types.HexStringToHexBytes` removed | `$DV/apiclient/election.go:409-425`, `$DV/types/encoding.go:45-58` | absent; `$SEQ/api/removed.go:54` | confirmed | Test-only, deviation 2. |
| (new) plaintext ballot must be `{"votes":[…]}` | dvote vocone accepted `["N"]` | `$SEQ/vochain/transaction/vote_rules.go:98-104` | confirmed | Node-side; test fixtures, deviation 3. |

### Byte-identical list
| Item | dvote | sequencer | Result |
|---|---|---|---|
| `state.GenerateNullifier` | `$DV/vochain/state/utils.go:15-19` `HashRaw(address‖processID)`, `HashRaw = Keccak256` (`$DV/crypto/ethereum/ethereum.go:258-260`) | `$SEQ/vochain/state/utils.go:14-16` `Keccak256(address, processID)` | confirmed (text differs, `Keccak256` of the concatenation in both) |
| `saltedkey.Salt` / `SaltSize` | `$DV/crypto/saltedkey/saltedkey.go:95`, `:21 SaltSize = 20` | `$SEQ/crypto/saltedkey/saltedkey.go:95`, `:21 SaltSize = 20` | confirmed (function body identical) |
| `SignKeys.SignEthereum` | `$DV/crypto/ethereum/ethereum.go:152` | `$SEQ/crypto/ethereum/ethereum.go:142` | confirmed (identical) |
| `SignVocdoniTx` / `BuildVocdoniTransaction` | `$DV/crypto/ethereum/vocdoni_tx.go:133,171` | `$SEQ/crypto/ethereum/vocdoni_tx.go:110,128` | confirmed: `BuildVocdoniTransaction` identical; `SignVocdoniTx` now calls it and signs `Hash(payload)` exactly as dvote inlined; `BuildVocdoniProtoTxMessage` (`$DV:42`, `$SEQ:37`) differs only by the removed SIK cases and templates, which the service never builds |
| `ethereum.HashRaw` (and `Hash`) | `$DV/crypto/ethereum/ethereum.go:258` (`:251`) | `$SEQ/crypto/ethereum/ethereum.go:212` (`:205`) | confirmed (identical) |
| `apiclient.PollInterval` / `DefaultRetries` | `$DV/apiclient/helpers.go:26` `DefaultMinerTargetBlockTime/2`, `client.go:34 = 3` | `$SEQ/apiclient/helpers.go:22` `types.DefaultBlockTime/2` (`types/consts.go:11` 10 s), `client.go:39 = 3` | confirmed (5 s and 3 in both) |
| `electionprice` JSON, `SetBasePrice`, `SetCapacity` | `$DV/…/electionprice.go` `Calculator`/`Factors`, `:222,230` | `$SEQ/…/electionprice.go:125-131`, `:241,249` | confirmed (struct tags identical; setters identical) |
| `electionprice.Price` | `$DV:164` | `$SEQ:157` | differs in text (FMA rule above); same result on amd64 |

## Pre-flight amendments
The pre-flight audit (2026-11-30) amended this plan: CI caches are off under `sequencer-private`
(owner decision), token-leak checks grep inside the containers, and the Merge and release steps
3 and 5-8 are replaced by:

```
3. Merge order: #846 (`feature/remove-zk-stuff`) merges first. Then rebase this branch on `main`
   (`git -c commit.gpgsign=false rebase main`), re-run task 1 step 7's lint with `--new-from-rev main`,
   retarget the PR to `main`, and merge it once CI is green (lint, test with the full `api` suite, swag).
   The `/integration` retarget follows as its own PR.
5. Owner OK required before: the F1 cache decision, creating the secret, each push, opening the PR,
   the merge, the deploy of the new image, and the later commit that removes every
   `sequencer-private` piece. That commit also restores the caches (F1), and the owner revokes the
   token and deletes `secrets.SEQUENCER_READ_TOKEN` with it.
6. After the merge, before any deploy:
   a. note the digest of the image DEV runs now (`docker inspect --format '{{index .RepoDigests 0}}'`
      on the host, or the package page): it is the rollback target;
   b. watch the `docker-release` job of the merge commit: it is the first run of the BuildKit secret
      in CI. If it fails, nothing is deployed; fix forward on a branch.
7. Post-release checks on DEV: the log line `Vocdoni account initialized … chainID=…`; `/ping` 200;
   one vote relay completes; the "bearer token is not sent" warning appears at most once per client,
   at startup.
8. Rollback: if a check in 7 fails, redeploy the digest from 6a and tell the owner before any fix.
   No data migration or config change shipped, so the old image runs against the same database.
```

## Gate amendments
The gate audit added one AC4 row, accepted (ruling R8):

| (new) redirects | dvote `apiclient/client.go` `NewWithURLAndBearer`: plain `http.Client`, follows up to 10 redirects to any host | sequencer `apiclient/client.go:104-131,179` `checkRedirect` refuses another host, another port or an https→http downgrade | confirmed | An endpoint that redirects to another host fails `account.New` at startup. `VOCDONI_VOCDONIAPI` must be the final URL: check the DEV, STG and LTS values before each deploy. |
