package orgtx

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	qt "github.com/frankban/quicktest"
	"github.com/vocdoni/saas-backend/account"
	"github.com/vocdoni/saas-backend/db"
	"github.com/vocdoni/saas-backend/errors"
	"github.com/vocdoni/saas-backend/internal"
	"go.mongodb.org/mongo-driver/v2/bson"
)

var testOrg = common.HexToAddress("0x0a")

// statusTxs returns n status txs of fresh questions of job.
func statusTxs(job string, n int) []PreparedTx {
	txs := make([]PreparedTx, n)
	for i := range txs {
		txs[i] = PreparedTx{Kind: db.OrgTxStatus, JobID: job, QuestionID: bson.NewObjectID(), Target: "PAUSED"}
	}
	return txs
}

func nonces(out []Outcome) []uint32 {
	n := make([]uint32, len(out))
	for i := range out {
		n[i] = out[i].Record.Nonce
	}
	return n
}

// storeLive stores a live record of kind at nonce for a fresh question and returns it.
func storeLive(c *qt.C, kind db.OrgTxKind, nonce uint32) db.OrgTx {
	rec := db.OrgTx{
		ID: bson.NewObjectID(), OrgAddress: testOrg, Nonce: nonce, Hashes: []internal.HexBytes{{byte(nonce)}},
		Kind: kind, QuestionID: bson.NewObjectID(), State: db.OrgTxLive, Attempt: 1, SubmittedAt: time.Now(),
	}
	c.Assert(testDB.InsertOrgTxs([]db.OrgTx{rec}), qt.IsNil)
	return rec
}

// TestSubmitConcurrentNonces: two Submits of one organization get disjoint, contiguous ranges (AC1).
func TestSubmitConcurrentNonces(t *testing.T) {
	c := qt.New(t)
	ledger, _ := newTestLedger(t)
	var wg sync.WaitGroup
	got := make([][]uint32, 2)
	for k := range got {
		wg.Go(func() {
			out, err := ledger.Submit(context.Background(), Batch{
				Org: testOrg, Txs: statusTxs(fmt.Sprint(k), 3), Sign: signAs(fmt.Sprint(k)),
			})
			c.Check(err, qt.IsNil)
			got[k] = nonces(out)
		})
	}
	wg.Wait()
	for _, n := range got {
		c.Assert(n, qt.HasLen, 3)
		c.Assert(n[1] == n[0]+1 && n[2] == n[0]+2, qt.IsTrue, qt.Commentf("not contiguous: %v", n))
	}
	all := slices.Sorted(slices.Values(append(got[0], got[1]...)))
	c.Assert(all, qt.DeepEquals, []uint32{0, 1, 2, 3, 4, 5})
}

// TestSubmitNonceFloor: the next nonce is never below a live or mined record (AC2, AC3).
func TestSubmitNonceFloor(t *testing.T) {
	for _, tc := range []struct {
		name   string
		state  db.OrgTxState
		stored []uint32
		chain  uint32
		want   uint32
	}{
		{name: "live records after a restart", state: db.OrgTxLive, stored: []uint32{5, 6, 7}, chain: 5, want: 8},
		{name: "mined record the node does not show yet", state: db.OrgTxMined, stored: []uint32{5}, chain: 5, want: 6},
		{name: "chain ahead of the ledger", state: db.OrgTxMined, stored: []uint32{5}, chain: 9, want: 9},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := qt.New(t)
			ledger, chain := newTestLedger(t)
			chain.nonce = tc.chain
			for _, n := range tc.stored {
				rec := storeLive(c, db.OrgTxStatus, n)
				if tc.state != db.OrgTxLive {
					rec.State = tc.state
					_, err := testDB.SettleOrgTx(&rec)
					c.Assert(err, qt.IsNil)
				}
			}
			out, err := ledger.Submit(context.Background(), Batch{Org: testOrg, Txs: statusTxs("j", 1), Sign: signAs("a")})
			c.Assert(err, qt.IsNil)
			c.Assert(out[0].Record.Nonce, qt.Equals, tc.want)
		})
	}
}

// TestSubmitDoesNotWaitForMining: with a chain that never mines, a second change of another
// question returns at once (AC4).
func TestSubmitDoesNotWaitForMining(t *testing.T) {
	c := qt.New(t)
	ledger, _ := newTestLedger(t)
	_, err := ledger.Submit(context.Background(), Batch{Org: testOrg, Txs: statusTxs("a", 1), Sign: signAs("a")})
	c.Assert(err, qt.IsNil)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	out, err := ledger.Submit(ctx, Batch{Org: testOrg, Txs: statusTxs("b", 1), Sign: signAs("b")})
	c.Assert(err, qt.IsNil)
	c.Assert(out[0].Record.Nonce, qt.Equals, uint32(1))
	c.Assert(out[0].Record.State, qt.Equals, db.OrgTxLive)
}

// TestSubmitRefusesBusyQuestionAndDrain: a question with a change not applied yet answers 409 (a
// live publish record does not count for other kinds) and an org in drain 503, sending nothing.
func TestSubmitRefusesBusyQuestionAndDrain(t *testing.T) {
	c := qt.New(t)
	ledger, chain := newTestLedger(t)
	live := storeLive(c, db.OrgTxStatus, 0)
	txs := statusTxs("j", 2)
	txs[1].QuestionID = live.QuestionID
	_, err := ledger.Submit(context.Background(), Batch{Org: testOrg, Txs: txs, Sign: signAs("a")})
	c.Assert(errors.Is(err, errors.ErrQuestionChangePending), qt.IsTrue, qt.Commentf("%v", err))

	// a question past its publish tx: the record still live does not refuse a status change
	pub := storeLive(c, db.OrgTxPublish, 1)
	txs = statusTxs("p", 1)
	txs[0].QuestionID = pub.QuestionID
	out, err := ledger.Submit(context.Background(), Batch{Org: testOrg, Txs: txs, Sign: signAs("p")})
	c.Assert(err, qt.IsNil)
	// a mined record whose handler has not run yet still refuses
	mined := out[0].Record
	mined.State = db.OrgTxMined
	_, err = testDB.SettleOrgTx(&mined)
	c.Assert(err, qt.IsNil)
	_, err = ledger.Submit(context.Background(), Batch{Org: testOrg, Txs: txs, Sign: signAs("q")})
	c.Assert(errors.Is(err, errors.ErrQuestionChangePending), qt.IsTrue, qt.Commentf("%v", err))
	sent := len(chain.sentTxs())

	c.Assert(func() error { _, err := testDB.SetOrgTxDrainCause(live.ID); return err }(), qt.IsNil)
	_, err = ledger.Submit(context.Background(), Batch{Org: testOrg, Txs: statusTxs("j", 1), Sign: signAs("b")})
	c.Assert(errors.Is(err, errors.ErrOrgTxBusy), qt.IsTrue, qt.Commentf("%v", err))
	c.Assert(chain.sentTxs(), qt.HasLen, sent)
}

// TestSubmitRefusedItem: only a refused item dies, and the ones after it move down to its nonce (AC8).
func TestSubmitRefusedItem(t *testing.T) {
	c := qt.New(t)
	ledger, chain := newTestLedger(t)
	chain.nonce = 4
	chain.refuse = func(stx []byte) bool { return string(stx) == string(signed("a", 1, 5)) }
	out, err := ledger.Submit(context.Background(), Batch{Org: testOrg, Txs: statusTxs("j", 3), Sign: signAs("a")})
	c.Assert(err, qt.IsNil)
	c.Assert(out[0].Record.State, qt.Equals, db.OrgTxLive)
	c.Assert(out[1].Record.State, qt.Equals, db.OrgTxDead)
	c.Assert(out[1].Record.DeadReason, qt.Equals, db.OrgTxRejected)
	c.Assert(out[2].Record.State, qt.Equals, db.OrgTxLive)
	c.Assert(out[2].Record.Nonce, qt.Equals, uint32(5))
	c.Assert(out[2].Result.Status, qt.Equals, account.BatchSubmitted)
	c.Assert(chain.sentTxs(), qt.DeepEquals, [][]byte{signed("a", 0, 4), signed("a", 2, 5)})
	live, err := testDB.LiveOrgTxs()
	c.Assert(err, qt.IsNil)
	c.Assert(live, qt.HasLen, 2)
	c.Assert(live[1].Hashes, qt.DeepEquals, []internal.HexBytes{txHash(signed("a", 2, 5))})

	// publish retries its unsent items in its own rounds: they die instead
	chain.set(func(f *fakeChain) {
		f.refuse = func(stx []byte) bool { return string(stx) == string(signed("p", 0, 6)) }
	})
	txs := statusTxs("p", 2)
	for i := range txs {
		txs[i].Kind = db.OrgTxPublish
	}
	out, err = ledger.Submit(context.Background(), Batch{Org: testOrg, Txs: txs, Sign: signAs("p")})
	c.Assert(err, qt.IsNil)
	c.Assert(out[0].Record.State, qt.Equals, db.OrgTxDead)
	c.Assert(out[1].Record.State, qt.Equals, db.OrgTxDead)
	c.Assert(out[1].Record.DeadReason, qt.Equals, db.OrgTxNotSent)
	c.Assert(out[1].Result.Status, qt.Equals, account.BatchPending)
}

// TestSubmitBatchErrors: a batch the node refused as a whole gives its nonces back; one whose answer
// was lost stays live.
func TestSubmitBatchErrors(t *testing.T) {
	c := qt.New(t)
	ledger, chain := newTestLedger(t)
	chain.batchErr = fmt.Errorf("%w: status 400", account.ErrBatchRefused)
	out, err := ledger.Submit(context.Background(), Batch{Org: testOrg, Txs: statusTxs("j", 2), Sign: signAs("a")})
	c.Assert(err, qt.IsNil)
	for _, o := range out {
		c.Assert(o.Record.State, qt.Equals, db.OrgTxDead)
		c.Assert(o.Record.DeadReason, qt.Equals, db.OrgTxRejected)
	}

	chain.set(func(f *fakeChain) { f.batchErr = fmt.Errorf("connection reset") })
	out, err = ledger.Submit(context.Background(), Batch{Org: testOrg, Txs: statusTxs("j", 2), Sign: signAs("b")})
	c.Assert(err, qt.IsNil)
	c.Assert(nonces(out), qt.DeepEquals, []uint32{0, 1})
	c.Assert(out[0].Record.State, qt.Equals, db.OrgTxLive)
	c.Assert(out[1].Record.State, qt.Equals, db.OrgTxLive)
}

// TestSubmitBeforeSendFailure: a failed BeforeSend sends nothing and leaves no live record.
func TestSubmitBeforeSendFailure(t *testing.T) {
	c := qt.New(t)
	ledger, chain := newTestLedger(t)
	_, err := ledger.Submit(context.Background(), Batch{
		Org: testOrg, Txs: statusTxs("j", 1), Sign: signAs("a"),
		BeforeSend: func([]db.OrgTx) error { return fmt.Errorf("boom") },
	})
	c.Assert(err, qt.ErrorMatches, "boom")
	c.Assert(chain.sentTxs(), qt.HasLen, 0)
	live, err := testDB.LiveOrgTxs()
	c.Assert(err, qt.IsNil)
	c.Assert(live, qt.HasLen, 0)
}

// setHoldTimeout sets holdTimeout to d for the test.
func setHoldTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	restore := holdTimeout
	holdTimeout = d
	t.Cleanup(func() { holdTimeout = restore })
}

// TestSubmitHoldTimeout: a Submit out of time under the lock stores and sends nothing.
func TestSubmitHoldTimeout(t *testing.T) {
	c := qt.New(t)
	ledger, chain := newTestLedger(t)
	setHoldTimeout(t, 0)
	_, err := ledger.Submit(context.Background(), Batch{Org: testOrg, Txs: statusTxs("j", 2), Sign: signAs("a")})
	c.Assert(err, qt.ErrorIs, errors.ErrOrgTxBusy)
	floor, err := testDB.OrgTxNonceFloor(testOrg)
	c.Assert(err, qt.IsNil)
	c.Assert(floor, qt.Equals, uint32(0))
	c.Assert(chain.sentTxs(), qt.HasLen, 0)
}

// TestSendHoldTimeout: records stored but out of time before their send die as not sent, and their
// entries say a retry may work.
func TestSendHoldTimeout(t *testing.T) {
	c := qt.New(t)
	ledger, chain := newTestLedger(t)
	// the hold must outlast setup (nonce, floor, insert); no seam reaches it, so the margin is wall-clock
	const hold = time.Second
	setHoldTimeout(t, hold)
	txs := statusTxs("j", 2)
	entries := []db.QuestionJobResult{
		{QuestionID: txs[0].QuestionID.Hex(), Status: db.JobStatusPending},
		{QuestionID: txs[1].QuestionID.Hex(), Status: db.JobStatusPending},
	}
	c.Assert(testDB.CreateTxJobWithResult("j", db.JobTypeSetProcessStatus, testOrg, &db.JobResult{Questions: entries}), qt.IsNil)
	out, err := ledger.Submit(context.Background(), Batch{
		Org: testOrg, Txs: txs, Sign: signAs("a"),
		BeforeSend: func([]db.OrgTx) error { time.Sleep(hold + 100*time.Millisecond); return nil },
	})
	c.Assert(err, qt.IsNil)
	c.Assert(chain.batches, qt.Equals, 0)
	for _, o := range out {
		c.Assert(o.Result.Status, qt.Equals, account.BatchPending)
		c.Assert(o.Record.State, qt.Equals, db.OrgTxDead)
		c.Assert(o.Record.DeadReason, qt.Equals, db.OrgTxNotSent)
	}
	live, err := testDB.LiveOrgTxs()
	c.Assert(err, qt.IsNil)
	c.Assert(live, qt.HasLen, 0)
	ledger.tick()
	draining, err := testDB.OrgTxDraining(testOrg)
	c.Assert(err, qt.IsNil)
	c.Assert(draining, qt.IsFalse)
	j, err := testDB.Job("j")
	c.Assert(err, qt.IsNil)
	for _, e := range j.Result.Questions {
		c.Assert(e.Error, qt.Equals, NotSentError)
	}
}

// TestResubmitHoldTimeout: a Resubmit out of time before its sends sends nothing and keeps the
// records live.
func TestResubmitHoldTimeout(t *testing.T) {
	c := qt.New(t)
	ledger, chain := newTestLedger(t)
	const hold = time.Second
	setHoldTimeout(t, hold)
	held := storeLive(c, db.OrgTxPublish, 0)
	out, err := ledger.Resubmit(context.Background(), Batch{
		Org: testOrg, Txs: []PreparedTx{{Kind: db.OrgTxPublish}}, Sign: signAs("r"),
		BeforeSend: func([]db.OrgTx) error { time.Sleep(hold + 100*time.Millisecond); return nil },
	}, []db.OrgTx{held})
	c.Assert(err, qt.IsNil)
	c.Assert(out[0].Result.Status, qt.Equals, account.BatchPending)
	c.Assert(chain.sentTxs(), qt.HasLen, 0)
	live, err := testDB.LiveOrgTxs()
	c.Assert(err, qt.IsNil)
	c.Assert(live, qt.HasLen, 1)
}

// TestSubmitChunks: a batch over maxBatchTxs goes in node-sized chunks; a refusal in the second dies
// alone and the rest move down one nonce, in a third batch.
func TestSubmitChunks(t *testing.T) {
	c := qt.New(t)
	ledger, chain := newTestLedger(t)
	refused := maxBatchTxs + 1
	chain.refuse = func(stx []byte) bool { return string(stx) == string(signed("a", refused, uint32(refused))) }
	out, err := ledger.Submit(context.Background(), Batch{
		Org: testOrg, Txs: statusTxs("j", maxBatchTxs+5), Sign: signAs("a"),
	})
	c.Assert(err, qt.IsNil)
	c.Assert(chain.batches, qt.Equals, 3)
	c.Assert(chain.sentTxs(), qt.HasLen, maxBatchTxs+4)
	c.Assert(out[refused].Record.State, qt.Equals, db.OrgTxDead)
	c.Assert(out[refused].Record.DeadReason, qt.Equals, db.OrgTxRejected)
	rest := slices.Delete(slices.Clone(out), refused, refused+1)
	for i, o := range rest {
		c.Assert(o.Record.State, qt.Equals, db.OrgTxLive)
		c.Assert(o.Record.Nonce, qt.Equals, uint32(i))
	}
}

// TestSubmitInCache: a refused tx the node already holds stays live, and the items after it go
// unchanged in the next batch.
func TestSubmitInCache(t *testing.T) {
	c := qt.New(t)
	ledger, chain := newTestLedger(t)
	chain.inCache = true
	chain.refuse = func(stx []byte) bool { return string(stx) == string(signed("a", 0, 0)) }
	out, err := ledger.Submit(context.Background(), Batch{Org: testOrg, Txs: statusTxs("j", 3), Sign: signAs("a")})
	c.Assert(err, qt.IsNil)
	c.Assert(chain.batches, qt.Equals, 2)
	c.Assert(nonces(out), qt.DeepEquals, []uint32{0, 1, 2})
	c.Assert(out[0].Record.State, qt.Equals, db.OrgTxLive)
	c.Assert(out[0].Record.DeadReason, qt.Equals, db.OrgTxDeadReason(""))
	c.Assert(chain.sentTxs(), qt.DeepEquals, [][]byte{signed("a", 1, 1), signed("a", 2, 2)})
	live, err := testDB.LiveOrgTxs()
	c.Assert(err, qt.IsNil)
	c.Assert(live, qt.HasLen, 3)
}

// TestResubmit: a held publish question is re-signed at its record's nonce, allocating none, while a
// status change of another process is live (AC9).
func TestResubmit(t *testing.T) {
	c := qt.New(t)
	ledger, chain := newTestLedger(t)
	chain.height = 7
	storeLive(c, db.OrgTxStatus, 10)
	held := storeLive(c, db.OrgTxPublish, 11)
	// a failed BeforeSend sends nothing and leaves the stored record as it was
	_, err := ledger.Resubmit(context.Background(), Batch{
		Org: testOrg, Txs: []PreparedTx{{Kind: db.OrgTxPublish}}, Sign: signAs("b"),
		BeforeSend: func([]db.OrgTx) error { return fmt.Errorf("boom") },
	}, []db.OrgTx{held})
	c.Assert(err, qt.ErrorMatches, "boom")
	c.Assert(chain.sentTxs(), qt.HasLen, 0)
	live, err := testDB.LiveOrgTxs()
	c.Assert(err, qt.IsNil)
	c.Assert(live[1].Hashes, qt.DeepEquals, held.Hashes)
	c.Assert(live[1].SubmittedHeight, qt.Equals, held.SubmittedHeight)

	out, err := ledger.Resubmit(context.Background(), Batch{
		Org: testOrg, Txs: []PreparedTx{{Kind: db.OrgTxPublish}}, Sign: signAs("r"),
	}, []db.OrgTx{held})
	c.Assert(err, qt.IsNil)
	c.Assert(out[0].Result.Status, qt.Equals, account.BatchSubmitted)
	c.Assert(chain.sentTxs(), qt.DeepEquals, [][]byte{signed("r", 0, 11)})
	floor, err := testDB.OrgTxNonceFloor(testOrg)
	c.Assert(err, qt.IsNil)
	c.Assert(floor, qt.Equals, uint32(12))
	live, err = testDB.LiveOrgTxs()
	c.Assert(err, qt.IsNil)
	c.Assert(live, qt.HasLen, 2)
	c.Assert(live[1].Hashes, qt.HasLen, 2)

	// a record that settled meanwhile is not resent
	c.Assert(testDB.RejectOrgTxs([]bson.ObjectID{held.ID}, db.OrgTxRejected, ""), qt.IsNil)
	_, err = ledger.Resubmit(context.Background(), Batch{
		Org: testOrg, Txs: []PreparedTx{{Kind: db.OrgTxPublish}}, Sign: signAs("s"),
	}, []db.OrgTx{held})
	c.Assert(err, qt.Equals, errResubmitStale)
	c.Assert(chain.sentTxs(), qt.HasLen, 1)

	// one that settles inside BeforeSend (the real order) is stale after the caller recorded it
	stale := storeLive(c, db.OrgTxPublish, 20)
	ran := false
	_, err = ledger.Resubmit(context.Background(), Batch{
		Org: testOrg, Txs: []PreparedTx{{Kind: db.OrgTxPublish}}, Sign: signAs("t"),
		BeforeSend: func([]db.OrgTx) error {
			ran = true
			return testDB.RejectOrgTxs([]bson.ObjectID{stale.ID}, db.OrgTxRejected, "")
		},
	}, []db.OrgTx{stale})
	c.Assert(ran, qt.IsTrue)
	c.Assert(err, qt.Equals, errResubmitStale)
	c.Assert(chain.sentTxs(), qt.HasLen, 1)
}

// TestResubmitInDrain: in a drain, a resend above the account's nonce is refused, sending nothing and
// keeping its expiry; the record at the account's nonce goes out.
func TestResubmitInDrain(t *testing.T) {
	c := qt.New(t)
	ledger, chain := newTestLedger(t)
	chain.nonce, chain.height = 10, 40
	low, high := storeLive(c, db.OrgTxPublish, 10), storeLive(c, db.OrgTxPublish, 11)
	c.Assert(func() error { _, err := testDB.SetOrgTxDrainCause(low.ID); return err }(), qt.IsNil)
	resend := func(rec db.OrgTx) error {
		_, err := ledger.Resubmit(context.Background(), Batch{
			Org: testOrg, Txs: []PreparedTx{{Kind: db.OrgTxPublish}}, Sign: signAs("r"),
		}, []db.OrgTx{rec})
		return err
	}
	c.Assert(resend(high), qt.Equals, ErrDraining)
	c.Assert(chain.sentTxs(), qt.HasLen, 0)
	live, err := testDB.LiveOrgTxs()
	c.Assert(err, qt.IsNil)
	c.Assert(live[1].SubmittedHeight, qt.Equals, uint32(0))
	c.Assert(resend(low), qt.IsNil)
	c.Assert(chain.sentTxs(), qt.DeepEquals, [][]byte{signed("r", 0, 10)})
}

// TestSubmitNonceConflict: a second writer taking a nonce between the floor read and the insert
// answers ErrOrgTxBusy, sends nothing and leaves none of the batch stored.
func TestSubmitNonceConflict(t *testing.T) {
	c := qt.New(t)
	ledger, chain := newTestLedger(t)
	var planted db.OrgTx
	sign := signAs("a")
	_, err := ledger.Submit(context.Background(), Batch{
		Org: testOrg, Txs: statusTxs("j", 2),
		Sign: func(i int, nonce uint32) ([]byte, error) {
			if i == 1 { // another writer takes this nonce after the floor was read
				planted = storeLive(c, db.OrgTxStatus, nonce)
			}
			return sign(i, nonce)
		},
	})
	c.Assert(err, qt.ErrorIs, errors.ErrOrgTxBusy)
	c.Assert(err, qt.ErrorIs, db.ErrConflict)
	c.Assert(chain.sentTxs(), qt.HasLen, 0)
	live, err := testDB.LiveOrgTxs()
	c.Assert(err, qt.IsNil)
	c.Assert(live, qt.HasLen, 1)
	c.Assert(live[0].ID, qt.Equals, planted.ID)
}

// TestResubmitRefusedKeepsHeight: a resend the node refuses keeps the record's expiry and stall
// clocks; one it takes moves them to the send height.
func TestResubmitRefusedKeepsHeight(t *testing.T) {
	c := qt.New(t)
	ledger, chain := newTestLedger(t)
	held := storeLive(c, db.OrgTxPublish, 0)
	resend := func(tag string) []Outcome {
		out, err := ledger.Resubmit(context.Background(), Batch{
			Org: testOrg, Txs: []PreparedTx{{Kind: db.OrgTxPublish}}, Sign: signAs(tag),
		}, []db.OrgTx{held})
		c.Assert(err, qt.IsNil)
		return out
	}
	chain.height = 100
	chain.refuse = func([]byte) bool { return true }
	out := resend("r")
	c.Assert(out[0].Record.SubmittedHeight, qt.Equals, uint32(0))
	live, err := testDB.LiveOrgTxs()
	c.Assert(err, qt.IsNil)
	c.Assert(live[0].SubmittedHeight, qt.Equals, uint32(0))
	c.Assert(live[0].Hashes, qt.HasLen, 2)

	chain.set(func(f *fakeChain) { f.refuse = nil })
	out = resend("s")
	c.Assert(out[0].Record.SubmittedHeight, qt.Equals, uint32(100))
	live, err = testDB.LiveOrgTxs()
	c.Assert(err, qt.IsNil)
	c.Assert(live[0].SubmittedHeight, qt.Equals, uint32(100))
}

// TestIsDraining: ErrDraining is told apart from a busy lock, which errors.Is cannot do.
func TestIsDraining(t *testing.T) {
	c := qt.New(t)
	c.Assert(IsDraining(ErrDraining), qt.IsTrue)
	c.Assert(IsDraining(fmt.Errorf("wrapped: %w", ErrDraining)), qt.IsTrue)
	c.Assert(IsDraining(errors.ErrOrgTxBusy), qt.IsFalse)
	c.Assert(IsDraining(errors.ErrOrgTxBusy.WithErr(fmt.Errorf("timeout"))), qt.IsFalse)
}

// TestSubmitUndecidedItem: an item the node could not judge may still mine, so it stays live and
// nothing is re-signed onto its nonce; the items after it were never sent.
func TestSubmitUndecidedItem(t *testing.T) {
	for _, kind := range []db.OrgTxKind{db.OrgTxStatus, db.OrgTxPublish} {
		t.Run(string(kind), func(t *testing.T) {
			c := qt.New(t)
			ledger, chain := newTestLedger(t)
			chain.nonce = 4
			chain.refuse = func(stx []byte) bool { return string(stx) == string(signed("a", 1, 5)) }
			chain.refuseErr = "vochain SendTx failed: broadcast confirmation not received: context deadline exceeded"
			txs := statusTxs("j", 3)
			for i := range txs {
				txs[i].Kind = kind
			}
			out, err := ledger.Submit(context.Background(), Batch{Org: testOrg, Txs: txs, Sign: signAs("a")})
			c.Assert(err, qt.IsNil)
			c.Assert(nonces(out), qt.DeepEquals, []uint32{4, 5, 6})
			c.Assert(out[1].Record.State, qt.Equals, db.OrgTxLive)
			c.Assert(out[2].Record.State, qt.Equals, db.OrgTxDead)
			c.Assert(out[2].Record.DeadReason, qt.Equals, db.OrgTxNotSent)
			c.Assert(chain.sentTxs(), qt.DeepEquals, [][]byte{signed("a", 0, 4)})
			live, err := testDB.LiveOrgTxs()
			c.Assert(err, qt.IsNil)
			c.Assert(live, qt.HasLen, 2)
			c.Assert(live[1].Nonce, qt.Equals, uint32(5))
			c.Assert(live[1].SignedTx, qt.DeepEquals, signed("a", 1, 5))
		})
	}
}
