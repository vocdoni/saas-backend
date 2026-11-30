// Package test provides testing utilities for the saas-backend service,
// including test containers for mail, MongoDB and Postgres, and an in-process Voconed chain.
package test

import (
	"context"
	"fmt"
	"net"
	"os"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/vocdoni/vocdoni-sequencer/apiclient"
	"github.com/vocdoni/vocdoni-sequencer/crypto/ethereum"
	"github.com/vocdoni/vocdoni-sequencer/db/pgstore"
	"github.com/vocdoni/vocdoni-sequencer/log"
	"github.com/vocdoni/vocdoni-sequencer/vochain/genesis"
	"github.com/vocdoni/vocdoni-sequencer/vocone"
)

const (
	// VoconedURLPath is the URL path for the Voconed API.
	VoconedURLPath = "/v2"
	// VoconedTxCosts is the flat per-transaction cost set on the test chain.
	VoconedTxCosts = 10
	// VoconedFundedAccount is the well-known account funded on the test chain (the SaaS
	// service account used to sign and fund transactions).
	VoconedFundedAccount = "0x032FaEf5d0F2c76bbD804215e822A5203e83385d"
	// VoconedFoundedPrivKey is the private key of VoconedFundedAccount.
	VoconedFoundedPrivKey = "d52a488fa1511a07778cc94ed9d8130fb255537783ea7c669f38292b4f53ac4f"
	// VoconedFunds is the initial balance minted to VoconedFundedAccount.
	VoconedFunds = 100000000
)

// Voconed is a running in-process Vocone chain for tests. It embeds *vocone.Vocone (so
// Close() stops it) and exposes the base API URL.
type Voconed struct {
	*vocone.Vocone
	Endpoint string
}

var (
	sharedVoconed     *Voconed
	sharedVoconedErr  error
	sharedVoconedOnce sync.Once
)

// SharedVoconed returns the process-wide in-process Vocone chain, starting it on first call
// and returning the same instance to every later caller. vocone registers global Prometheus
// metrics, so only one instance may exist per test binary; this enforces that. The instance
// lives for the lifetime of the test process (started with context.Background()); the OS
// reclaims it on exit, so callers must not Close() it.
func SharedVoconed() (*Voconed, error) {
	sharedVoconedOnce.Do(func() {
		sharedVoconed, sharedVoconedErr = startVoconed(context.Background())
	})
	return sharedVoconed, sharedVoconedErr
}

// startVoconed brings up an in-process Vocone chain built from the pinned vocdoni-sequencer
// dependency (so it always matches the client) and returns it with its base API URL. Callers go
// through SharedVoconed so exactly one instance runs per process; the chain stops when ctx is
// canceled. Its indexer needs Postgres: the container lives as long as the process and Ryuk reaps
// it at exit. State, blocks and mempool stay in Pebble, unlike the Postgres runtime deployed nodes run.
func startVoconed(ctx context.Context) (*Voconed, error) {
	dataDir, err := os.MkdirTemp("", "voconed-test-*")
	if err != nil {
		return nil, fmt.Errorf("could not create voconed data dir: %w", err)
	}
	_, dsn, err := StartPostgresContainer(ctx)
	if err != nil {
		return nil, err
	}
	if _, _, err := pgstore.Migrate(ctx, dsn); err != nil {
		return nil, fmt.Errorf("could not migrate the indexer database: %w", err)
	}

	keymng := &ethereum.SignKeys{}
	if err := keymng.AddHexKey(VoconedFoundedPrivKey); err != nil {
		return nil, fmt.Errorf("could not load voconed key: %w", err)
	}
	vc, err := vocone.NewVoconeWith(dataDir, keymng, vocone.Options{IndexerDSN: dsn})
	if err != nil {
		return nil, fmt.Errorf("could not create vocone: %w", err)
	}
	vc.App.SetBlockTimeTarget(time.Second)

	appState := vocone.DefaultGenesisAppState(0)
	appState.Accounts = append(appState.Accounts, genesis.Account{
		Address: common.HexToAddress(VoconedFundedAccount).Bytes(),
		Balance: VoconedFunds,
	})
	if err := vc.InitChain("test-vocone", appState); err != nil {
		return nil, fmt.Errorf("could not init the chain: %w", err)
	}
	// genesis costs are per tx type, so set the flat cost on every type like voconed --setTxCosts
	if err := vc.SetBulkTxCosts(VoconedTxCosts); err != nil {
		return nil, fmt.Errorf("could not set tx costs: %w", err)
	}
	// the price calculator InitChain built read the genesis NEW_PROCESS cost
	if err := vc.SetElectionPrice(); err != nil {
		return nil, fmt.Errorf("could not set election price: %w", err)
	}

	go func() {
		if err := vc.Start(ctx); err != nil && ctx.Err() == nil {
			log.Warnw("vocone stopped with error", "error", err)
		}
	}()

	// freePort only reserves a port momentarily, so another process could grab it before the API
	// binds. Retry with a fresh port on a bind collision (EnableAPI builds a new router each call,
	// so a retry is clean) to avoid a flaky TOCTOU startup failure.
	var port int
	for range 10 {
		port, err = freePort()
		if err != nil {
			return nil, err
		}
		if _, err = vc.EnableAPI("127.0.0.1", port, VoconedURLPath); err == nil {
			break
		}
	}
	if err != nil {
		return nil, fmt.Errorf("could not enable vocone api: %w", err)
	}
	endpoint := fmt.Sprintf("http://127.0.0.1:%d%s", port, VoconedURLPath)

	if err := waitForVocone(endpoint); err != nil {
		return nil, err
	}
	return &Voconed{Vocone: vc, Endpoint: endpoint}, nil
}

// freePort returns an available local TCP port.
func freePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, fmt.Errorf("could not find a free port: %w", err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port, nil
}

// waitForVocone blocks until the Vocone API is reachable and has produced at least one block.
func waitForVocone(endpoint string) error {
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if cli, err := apiclient.New(endpoint); err == nil {
			if info, err := cli.ChainInfo(); err == nil && info.Height >= 1 {
				return nil
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	return fmt.Errorf("timeout waiting for in-process vocone at %s", endpoint)
}
