package orgtx

import (
	"cmp"
	"context"
	"crypto/sha256"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/vocdoni/saas-backend/account"
	"github.com/vocdoni/saas-backend/db"
	"github.com/vocdoni/saas-backend/errors"
	"github.com/vocdoni/saas-backend/internal"
	"github.com/vocdoni/saas-backend/test"
)

var (
	testDB     *db.MongoStorage
	mongoURI   string
	testDBName string
)

func TestMain(m *testing.M) {
	ctx := context.Background()
	container, err := test.StartMongoContainer(ctx)
	if err != nil {
		panic(fmt.Sprintf("failed to start MongoDB container: %v", err))
	}
	if mongoURI, err = container.ConnectionString(ctx); err != nil {
		panic(fmt.Sprintf("failed to get MongoDB endpoint: %v", err))
	}
	account.TxPollInterval = 20 * time.Millisecond
	testDBName = test.RandomDatabaseName()
	if testDB, err = db.New(mongoURI, testDBName); err != nil {
		panic(fmt.Sprintf("failed to connect to MongoDB: %v", err))
	}
	m.Run()
	testDB.Close()
	if err := container.Terminate(ctx); err != nil {
		panic(fmt.Sprintf("failed to stop MongoDB container: %v", err))
	}
}

// refusedErr is a CheckTx refusal, as the node reports it.
const refusedErr = "vochain SendTx failed: refused"

// fakeChain is a node that takes every tx unless refuse says otherwise and mines what the test says.
type fakeChain struct {
	mu        sync.Mutex
	nonce     uint32
	height    uint32
	mined     map[string]bool
	lookupErr error
	batchErr  error
	refuse    func(stx []byte) bool
	// refuseErr is the error of a refused tx, a CheckTx refusal (refusedErr) when empty
	refuseErr string
	sent      [][]byte
	batches   int
	// inCache marks a refused tx as one the node already holds
	inCache bool
	// onLookup, when set, runs at each TxMined call, before it answers
	onLookup func(hash internal.HexBytes)
}

func newFakeChain() *fakeChain { return &fakeChain{mined: map[string]bool{}} }

func (f *fakeChain) AccountNonce(common.Address) (uint32, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.nonce, nil
}

func (f *fakeChain) ChainHeight() (uint32, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.height, nil
}

func (f *fakeChain) TxMined(hash internal.HexBytes) (bool, error) {
	f.mu.Lock()
	hook := f.onLookup
	f.mu.Unlock()
	if hook != nil {
		hook(hash)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.mined[hash.String()], f.lookupErr
}

func (f *fakeChain) SubmitSignedTxBatch(stxs [][]byte) ([]account.BatchItemResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.batches++
	if f.batchErr != nil {
		return nil, f.batchErr
	}
	out := make([]account.BatchItemResult, len(stxs))
	failed := false
	for i, stx := range stxs {
		switch {
		case failed:
			out[i].Status = account.BatchPending
		case f.refuse != nil && f.refuse(stx):
			out[i] = account.BatchItemResult{Status: account.BatchFailed, Err: cmp.Or(f.refuseErr, refusedErr), InCache: f.inCache}
			failed = true
		default:
			h := sha256.Sum256(stx)
			out[i] = account.BatchItemResult{Status: account.BatchSubmitted, Hash: h[:]}
			f.sent = append(f.sent, stx)
		}
	}
	return out, nil
}

// mine marks the tx with the signed bytes stx mined and moves the account nonce past nonce.
func (f *fakeChain) mine(stx []byte, nonce uint32) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mined[txHash(stx).String()] = true
	f.nonce = max(f.nonce, nonce+1)
}

func (f *fakeChain) sentTxs() [][]byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([][]byte(nil), f.sent...)
}

func (f *fakeChain) set(fn func(f *fakeChain)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

// testLocks is a one-slot lock per organization, like api's orgTxMutex.lockCtx.
type testLocks struct {
	mu sync.Mutex
	m  map[common.Address]chan struct{}
}

func (t *testLocks) lock(ctx context.Context, org common.Address) (func(), error) {
	t.mu.Lock()
	if t.m == nil {
		t.m = map[common.Address]chan struct{}{}
	}
	ch := t.m[org]
	if ch == nil {
		ch = make(chan struct{}, 1)
		t.m[org] = ch
	}
	t.mu.Unlock()
	select {
	case ch <- struct{}{}:
		return func() { <-ch }, nil
	case <-ctx.Done():
		return nil, errors.ErrOrgTxBusy
	}
}

// signAs returns a SignFunc whose bytes name tag, the tx index and the nonce.
func signAs(tag string) SignFunc {
	return func(i int, nonce uint32) ([]byte, error) { return fmt.Appendf(nil, "%s/%d@%d", tag, i, nonce), nil }
}

// signed is the bytes signAs(tag) gives tx i at nonce.
func signed(tag string, i int, nonce uint32) []byte {
	return fmt.Appendf(nil, "%s/%d@%d", tag, i, nonce)
}

// newTestLedger returns a ledger on the test database and a fake chain, cleaning the database after.
func newTestLedger(t *testing.T) (*Ledger, *fakeChain) {
	t.Helper()
	t.Cleanup(func() {
		if err := testDB.DeleteAllDocuments(); err != nil {
			t.Error(err)
		}
	})
	chain := newFakeChain()
	locks := &testLocks{}
	return New(Config{
		DB: testDB, Chain: chain, Lock: locks.lock,
		ResendCensus: func(db.OrgTx) error { return fmt.Errorf("no resend in this test") },
		Hold:         func(string) {},
		Release:      func(string) {},
	}), chain
}
