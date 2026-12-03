package orgtx

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/vocdoni/saas-backend/account"
	"github.com/vocdoni/saas-backend/db"
	"github.com/vocdoni/saas-backend/errors"
	"github.com/vocdoni/saas-backend/internal"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// liveRec returns a live record of kind at nonce, submitted at height, for a fresh question of job.
func liveRec(kind db.OrgTxKind, job string, nonce, height uint32) db.OrgTx {
	return db.OrgTx{
		ID: bson.NewObjectID(), OrgAddress: testOrg, Nonce: nonce, Hashes: []internal.HexBytes{{byte(nonce), 1}},
		SubmittedHeight: height, SubmittedAt: time.Now(), Kind: kind, JobID: job, QuestionID: bson.NewObjectID(),
		Target: "PAUSED", State: db.OrgTxLive, Attempt: 1,
	}
}

// pendingJob stores a pending job of type typ whose entries are the questions of recs.
func pendingJob(c *qt.C, id string, typ db.JobType, recs ...db.OrgTx) {
	entries := make([]db.QuestionJobResult, len(recs))
	for i := range recs {
		entries[i] = db.QuestionJobResult{QuestionID: recs[i].QuestionID.Hex(), Status: db.JobStatusPending}
	}
	c.Assert(testDB.CreateTxJobWithResult(id, typ, testOrg, &db.JobResult{Questions: entries}), qt.IsNil)
}

// stored reads rec again, whatever its state.
func stored(c *qt.C, rec db.OrgTx) db.OrgTx {
	byJob := func() ([]db.OrgTx, error) { return testDB.OrgTxsByJob(rec.JobID) }
	for _, list := range []func() ([]db.OrgTx, error){testDB.LiveOrgTxs, testDB.UnhandledOrgTxs, byJob} {
		recs, err := list()
		c.Assert(err, qt.IsNil)
		for _, r := range recs {
			if r.ID == rec.ID {
				return r
			}
		}
	}
	c.Fatalf("record %s not found", rec.ID.Hex())
	return db.OrgTx{}
}

func job(c *qt.C, id string) *db.Job {
	j, err := testDB.Job(id)
	c.Assert(err, qt.IsNil)
	return j
}

// TestResolve covers the resolution rules of one record (AC5).
func TestResolve(t *testing.T) {
	type pass struct {
		chainNonce, height uint32
		mined              bool
		lookupErr          error
		wantState          db.OrgTxState
		wantReason         db.OrgTxDeadReason
	}
	for _, tc := range []struct {
		name   string
		kind   db.OrgTxKind
		passes []pass
	}{
		{name: "mined by its second hash", kind: db.OrgTxStatus, passes: []pass{
			{chainNonce: 6, mined: true, wantState: db.OrgTxMined},
		}},
		{name: "superseded only on the second pass", kind: db.OrgTxStatus, passes: []pass{
			{chainNonce: 6, wantState: db.OrgTxLive},
			{chainNonce: 6, wantState: db.OrgTxDead, wantReason: db.OrgTxSuperseded},
		}},
		{name: "a lookup error stays live and restarts the count", kind: db.OrgTxStatus, passes: []pass{
			{chainNonce: 6, wantState: db.OrgTxLive},
			{chainNonce: 6, lookupErr: fmt.Errorf("indexer down"), wantState: db.OrgTxLive},
			{chainNonce: 6, wantState: db.OrgTxLive},
			{chainNonce: 6, wantState: db.OrgTxDead, wantReason: db.OrgTxSuperseded},
		}},
		{name: "expired by height", kind: db.OrgTxStatus, passes: []pass{
			{chainNonce: 5, height: 100 + 60 + 30, wantState: db.OrgTxLive},
			{chainNonce: 5, height: 100 + 60 + 31, wantState: db.OrgTxDead, wantReason: db.OrgTxExpired},
		}},
		{name: "a publish expires later", kind: db.OrgTxPublish, passes: []pass{
			{chainNonce: 5, height: 100 + 60 + 31, wantState: db.OrgTxLive},
			{chainNonce: 5, height: 100 + 60 + 121, wantState: db.OrgTxDead, wantReason: db.OrgTxExpired},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := qt.New(t)
			ledger, chain := newTestLedger(t)
			rec := liveRec(tc.kind, "", 5, 100)
			rec.Hashes = []internal.HexBytes{{1}, {2}}
			for i, p := range tc.passes {
				chain.set(func(f *fakeChain) {
					f.mined[internal.HexBytes{2}.String()], f.lookupErr = p.mined, p.lookupErr
				})
				height := func() (uint32, error) { return p.height, nil }
				state, reason := ledger.resolve(rec, p.chainNonce, height)
				c.Assert(state, qt.Equals, p.wantState, qt.Commentf("pass %d", i))
				c.Assert(reason, qt.Equals, p.wantReason, qt.Commentf("pass %d", i))
			}
		})
	}
}

// TestDrain: a dead nonce under live ones drains the organization until the last settles; the
// records behind it fail as gaps, the cause with its own reason, and a restart keeps the drain (AC6).
func TestDrain(t *testing.T) {
	c := qt.New(t)
	ledger, chain := newTestLedger(t)
	cause, gap := liveRec(db.OrgTxStatus, "cause", 0, 0), liveRec(db.OrgTxStatus, "gap", 1, 50)
	c.Assert(testDB.InsertOrgTxs([]db.OrgTx{cause, gap}), qt.IsNil)
	pendingJob(c, "cause", db.JobTypeSetProcessStatus, cause)
	pendingJob(c, "gap", db.JobTypeSetProcessStatus, gap)

	chain.height = 91 // past the cause's expiry, not the gap's
	ledger.tick()
	c.Assert(stored(c, cause).DeadReason, qt.Equals, db.OrgTxExpired)
	c.Assert(stored(c, cause).DrainCause, qt.IsTrue)
	submit := func(l *Ledger) error {
		_, err := l.Submit(context.Background(), Batch{Org: testOrg, Txs: statusTxs("new", 1), Sign: signAs("n")})
		return err
	}
	c.Assert(submit(ledger), qt.Equals, ErrDraining)
	restarted := New(ledger.cfg)
	c.Assert(submit(restarted), qt.Equals, ErrDraining)
	c.Assert(job(c, "cause").Status, qt.Equals, db.JobStatusFailed)
	c.Assert(job(c, "cause").Result.Questions[0].Error, qt.Equals, "not mined in time")

	chain.set(func(f *fakeChain) { f.height = 141 })
	ledger.tick()
	c.Assert(stored(c, gap).DeadReason, qt.Equals, db.OrgTxGap)
	c.Assert(job(c, "gap").Result.Questions[0].Error, qt.Equals, deadReasonMessages[db.OrgTxGap])
	c.Assert(chain.sentTxs(), qt.HasLen, 0) // a status gap is not resent
	c.Assert(submit(ledger), qt.IsNil)
}

// TestStallDrains: a record not mining at the account's nonce, with nothing to resend, drains its
// organization after stallBlocks, staying live (AC6).
func TestStallDrains(t *testing.T) {
	c := qt.New(t)
	ledger, chain := newTestLedger(t)
	stuck := liveRec(db.OrgTxPublish, "", 3, 10)
	stuck.Adopted = true
	c.Assert(testDB.InsertOrgTxs([]db.OrgTx{stuck}), qt.IsNil)
	chain.nonce, chain.height = 3, 15
	ledger.tick()
	draining, err := testDB.OrgTxDraining(testOrg)
	c.Assert(err, qt.IsNil)
	c.Assert(draining, qt.IsFalse)

	chain.set(func(f *fakeChain) { f.height = 16 })
	ledger.tick()
	c.Assert(stored(c, stuck).State, qt.Equals, db.OrgTxLive)
	c.Assert(stored(c, stuck).DrainCause, qt.IsTrue)
	_, err = ledger.Submit(context.Background(), Batch{Org: testOrg, Txs: statusTxs("j", 1), Sign: signAs("a")})
	c.Assert(err, qt.Equals, ErrDraining)
}

// TestCensusGapResentOnce: a census resize dropped behind a gap is resent once the drain is over,
// never while a record of its organization is live (AC6).
func TestCensusGapResentOnce(t *testing.T) {
	c := qt.New(t)
	ledger, chain := newTestLedger(t)
	cause := liveRec(db.OrgTxStatus, "", 0, 0)
	census := liveRec(db.OrgTxCensusSize, "census", 1, 0)
	later := liveRec(db.OrgTxStatus, "", 2, 100)
	c.Assert(testDB.InsertOrgTxs([]db.OrgTx{cause, census, later}), qt.IsNil)
	pendingJob(c, "census", db.JobTypeSetProcessCensus, census)
	var resent []db.OrgTx
	ledger.cfg.ResendCensus = func(rec db.OrgTx) error {
		resent = append(resent, rec)
		return nil
	}

	chain.height = 91
	ledger.tick()
	c.Assert(stored(c, census).DeadReason, qt.Equals, db.OrgTxGap)
	c.Assert(resent, qt.HasLen, 0) // later is still live

	chain.set(func(f *fakeChain) { f.height = 191 })
	ledger.tick()
	c.Assert(resent, qt.HasLen, 1)
	c.Assert(resent[0].ID, qt.Equals, census.ID)
	ledger.tick()
	c.Assert(resent, qt.HasLen, 1)
}

// TestRestartAdoptsJobs: a job whose live record another process created is adopted, outlives the
// stale sweep and completes when the record mines; a mined record with no handler run reruns it
// (AC10, AC11).
func TestRestartAdoptsJobs(t *testing.T) {
	c := qt.New(t)
	ledger, chain := newTestLedger(t)
	old, err := db.New(mongoURI, testDBName)
	c.Assert(err, qt.IsNil)
	defer old.Close()

	q := &db.VotingProcessQuestion{ProcessID: bson.NewObjectID(), Status: db.QuestionStatusReady, UpstreamID: internal.HexBytes{9}}
	_, err = testDB.SetQuestion(q)
	c.Assert(err, qt.IsNil)
	live := liveRec(db.OrgTxStatus, "live", 0, 0)
	live.QuestionID = q.ID
	mined := liveRec(db.OrgTxStatus, "mined", 1, 0)
	c.Assert(old.InsertOrgTxs([]db.OrgTx{live, mined}), qt.IsNil)
	for _, r := range []db.OrgTx{live, mined} {
		entries := []db.QuestionJobResult{{QuestionID: r.QuestionID.Hex(), Status: db.JobStatusPending}}
		c.Assert(old.CreateTxJobWithResult(r.JobID, db.JobTypeSetProcessStatus, testOrg,
			&db.JobResult{Status: "PAUSED", Questions: entries}), qt.IsNil)
	}
	mined.State = db.OrgTxMined
	_, err = old.SettleOrgTx(&mined)
	c.Assert(err, qt.IsNil)

	var mu sync.Mutex
	held := map[string]int{}
	var confirmed []string
	ledger.cfg.Hold = func(id string) { mu.Lock(); held[id]++; mu.Unlock() }
	ledger.cfg.Release = func(id string) { mu.Lock(); held[id]--; mu.Unlock() }
	ledger.cfg.Confirm = func(up internal.HexBytes, status string) { confirmed = append(confirmed, up.String()+":"+status) }
	c.Assert(ledger.Start(), qt.IsNil)
	c.Assert(held, qt.DeepEquals, map[string]int{"live": 1, "mined": 1})

	restore := db.TxJobStaleAfter
	db.TxJobStaleAfter = 50 * time.Millisecond
	defer func() { db.TxJobStaleAfter = restore }()
	time.Sleep(100 * time.Millisecond)
	_, err = testDB.HeartbeatTxJobs([]string{"live", "mined"})
	c.Assert(err, qt.IsNil)
	_, err = testDB.FailInterruptedTxJobs()
	c.Assert(err, qt.IsNil)
	c.Assert(job(c, "live").Status, qt.Equals, db.JobStatusPending)

	ledger.tick() // the mined record's handler reruns
	c.Assert(job(c, "mined").Status, qt.Equals, db.JobStatusCompleted)
	c.Assert(job(c, "live").Status, qt.Equals, db.JobStatusPending)

	chain.set(func(f *fakeChain) { f.mined[live.Hashes[0].String()], f.nonce = true, 1 })
	ledger.tick()
	j := job(c, "live")
	c.Assert(j.Status, qt.Equals, db.JobStatusCompleted)
	c.Assert(j.Result.Questions[0].Status, qt.Equals, db.JobStatusCompleted)
	stq, err := testDB.Question(q.ID)
	c.Assert(err, qt.IsNil)
	c.Assert(stq.Status, qt.Equals, "PAUSED")
	c.Assert(confirmed, qt.DeepEquals, []string{internal.HexBytes{9}.String() + ":PAUSED"})
	c.Assert(held, qt.DeepEquals, map[string]int{"live": 0, "mined": 0})
}

// TestEndDateJob: an end date change over 3 questions goes in one batch and stores the process end
// only once all three mined; with one dead, it stores nothing and names that question (AC12).
func TestEndDateJob(t *testing.T) {
	end := time.Now().Add(48 * time.Hour).Truncate(time.Second).UTC()
	for _, tc := range []struct {
		name     string
		dead     bool
		stored   time.Time
		wantErr  string
		wantEnds bool
	}{
		{name: "all mined", stored: end.Add(-time.Hour), wantEnds: true},
		// a later extension finished first: this job's retry keeps it
		{name: "later end kept", stored: end.Add(time.Hour)},
		{
			name: "one dead", stored: end.Add(-time.Hour), dead: true,
			wantErr: "1 of 3 questions failed; send the same endDate again to finish the rest",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := qt.New(t)
			ledger, chain := newTestLedger(t)
			c.Assert(testDB.SetOrganization(&db.Organization{Address: testOrg}), qt.IsNil)
			vp := &db.VotingProcess{OrgAddress: testOrg, Published: true, EndDate: tc.stored}
			_, err := testDB.SetVotingProcess(vp)
			c.Assert(err, qt.IsNil)
			txs := make([]PreparedTx, 3)
			entries := make([]db.QuestionJobResult, 3)
			for i := range txs {
				txs[i] = PreparedTx{
					Kind: db.OrgTxEndDate, JobID: "end", ProcessID: vp.ID, QuestionID: bson.NewObjectID(),
					Target: end.Format(time.RFC3339),
				}
				entries[i] = db.QuestionJobResult{QuestionID: txs[i].QuestionID.Hex(), Status: db.JobStatusPending}
			}
			c.Assert(testDB.CreateTxJobWithResult("end", db.JobTypeSetProcessEndDate, testOrg,
				&db.JobResult{Status: end.Format(time.RFC3339), Questions: entries}), qt.IsNil)
			out, err := ledger.Submit(context.Background(), Batch{Org: testOrg, Txs: txs, Sign: signAs("e")})
			c.Assert(err, qt.IsNil)
			c.Assert(chain.batches, qt.Equals, 1)

			for i := range out[:2] {
				chain.mine(signed("e", i, out[i].Record.Nonce), out[i].Record.Nonce)
			}
			ledger.tick()
			c.Assert(job(c, "end").Status, qt.Equals, db.JobStatusPending)
			if tc.dead {
				chain.set(func(f *fakeChain) { f.height = 91 })
			} else {
				chain.mine(signed("e", 2, out[2].Record.Nonce), out[2].Record.Nonce)
			}
			ledger.tick()
			j := job(c, "end")
			got, err := testDB.VotingProcess(vp.ID)
			c.Assert(err, qt.IsNil)
			c.Assert(got.EndDate.Equal(end), qt.Equals, tc.wantEnds)
			if !tc.dead {
				c.Assert(got.EndDate.Equal(end) || got.EndDate.Equal(tc.stored), qt.IsTrue, qt.Commentf("end %s", got.EndDate))
				c.Assert(j.Status, qt.Equals, db.JobStatusCompleted)
				return
			}
			c.Assert(j.Status, qt.Equals, db.JobStatusFailed)
			c.Assert(j.Error, qt.Equals, tc.wantErr)
			c.Assert(j.Result.Questions[2].Status, qt.Equals, db.JobStatusFailed)
			c.Assert(j.Result.Questions[2].QuestionID, qt.Equals, txs[2].QuestionID.Hex())
		})
	}
}

// TestSubmitWhenFree: a census resize waiting behind a live record of its question is prepared
// again and sent once that record settles (AC13).
func TestSubmitWhenFree(t *testing.T) {
	c := qt.New(t)
	ledger, chain := newTestLedger(t)
	busy := liveRec(db.OrgTxCensusSize, "", 0, 0)
	c.Assert(testDB.InsertOrgTxs([]db.OrgTx{busy}), qt.IsNil)
	var prepared atomic.Int32
	done := make(chan []Outcome)
	go func() {
		out, err := ledger.SubmitWhenFree(context.Background(), testOrg, func() (Batch, error) {
			prepared.Add(1)
			return Batch{
				Org: testOrg, Sign: signAs("c"),
				Txs: []PreparedTx{{Kind: db.OrgTxCensusSize, QuestionID: busy.QuestionID, Target: "10"}},
			}, nil
		})
		c.Check(err, qt.IsNil)
		done <- out
	}()
	for deadline := time.Now().Add(5 * time.Second); prepared.Load() < 2; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			c.Fatal("the batch was not prepared again")
		}
	}
	c.Assert(chain.sentTxs(), qt.HasLen, 0)

	chain.set(func(f *fakeChain) { f.mined[busy.Hashes[0].String()], f.nonce = true, 1 })
	ledger.tick()
	out := <-done
	c.Assert(out[0].Record.Nonce, qt.Equals, uint32(1))
	c.Assert(chain.sentTxs(), qt.HasLen, 1)
}

// TestCensusResendFailsForGood: a census resize that cannot be sent again fails its entry as a gap
// and its job finishes, instead of being tried every pass.
func TestCensusResendFailsForGood(t *testing.T) {
	c := qt.New(t)
	ledger, chain := newTestLedger(t)
	cause, census := liveRec(db.OrgTxStatus, "", 0, 0), liveRec(db.OrgTxCensusSize, "census", 1, 0)
	c.Assert(testDB.InsertOrgTxs([]db.OrgTx{cause, census}), qt.IsNil)
	pendingJob(c, "census", db.JobTypeSetProcessCensus, census)
	calls := 0
	ledger.cfg.ResendCensus = func(db.OrgTx) error {
		calls++
		return fmt.Errorf("could not load the question: %w", db.ErrNotFound)
	}
	chain.height = 91
	ledger.tick()
	ledger.tick()
	c.Assert(calls, qt.Equals, 1)
	j := job(c, "census")
	c.Assert(j.Status, qt.Equals, db.JobStatusFailed)
	c.Assert(j.Result.Questions[0].Error, qt.Equals, deadReasonMessages[db.OrgTxGap])
}

// TestFinishJobRetried: a job whose outcome cannot be written in the pass that handled its last
// record is finished by a later pass.
func TestFinishJobRetried(t *testing.T) {
	c := qt.New(t)
	ledger, chain := newTestLedger(t)
	rec := liveRec(db.OrgTxStatus, "retry", 0, 0)
	c.Assert(testDB.InsertOrgTxs([]db.OrgTx{rec}), qt.IsNil)
	pendingJob(c, "retry", db.JobTypeSetProcessStatus, rec)
	jobs := testDB.DBClient.Database(testDBName).Collection("jobs")
	setStatus := func(status any) {
		_, err := jobs.UpdateOne(context.Background(), bson.M{"jobId": "retry"}, bson.M{"$set": bson.M{"status": status}})
		c.Assert(err, qt.IsNil)
	}
	setStatus(5) // the job no longer decodes: FinishJob fails
	chain.set(func(f *fakeChain) { f.mined[rec.Hashes[0].String()], f.nonce = true, 1 })
	ledger.tick()
	setStatus(db.JobStatusPending)
	c.Assert(job(c, "retry").Status, qt.Equals, db.JobStatusPending)
	ledger.tick()
	c.Assert(job(c, "retry").Status, qt.Equals, db.JobStatusCompleted)
}

// TestStartRetriesOrphanFinish: an orphan job Start could not finish is retried on the next pass.
func TestStartRetriesOrphanFinish(t *testing.T) {
	c := qt.New(t)
	ledger, _ := newTestLedger(t)
	rec := liveRec(db.OrgTxStatus, "orphan", 0, 0)
	c.Assert(testDB.InsertOrgTxs([]db.OrgTx{rec}), qt.IsNil)
	pendingJob(c, "orphan", db.JobTypeSetProcessStatus, rec)
	rec.State = db.OrgTxMined
	_, err := testDB.SettleOrgTx(&rec)
	c.Assert(err, qt.IsNil)
	c.Assert(testDB.MarkOrgTxHandled(rec.ID), qt.IsNil)
	jobs := testDB.DBClient.Database(testDBName).Collection("jobs")
	setResult := func(result any) {
		_, err := jobs.UpdateOne(context.Background(), bson.M{"jobId": "orphan"}, bson.M{"$set": bson.M{"result": result}})
		c.Assert(err, qt.IsNil)
	}
	setResult("not a result") // the job no longer decodes: FinishJob fails
	c.Assert(ledger.Start(), qt.IsNil)
	setResult(nil)
	c.Assert(job(c, "orphan").Status, qt.Equals, db.JobStatusPending)
	ledger.tick()
	c.Assert(job(c, "orphan").Status, qt.Equals, db.JobStatusCompleted)
}

// TestSubmitWhenFreeWaitsOutDrain: nothing is prepared while the organization drains; once the drain
// ends the batch is prepared and sent.
func TestSubmitWhenFreeWaitsOutDrain(t *testing.T) {
	c := qt.New(t)
	ledger, chain := newTestLedger(t)
	cause := liveRec(db.OrgTxStatus, "", 0, 0)
	c.Assert(testDB.InsertOrgTxs([]db.OrgTx{cause}), qt.IsNil)
	c.Assert(func() error { _, err := testDB.SetOrgTxDrainCause(cause.ID); return err }(), qt.IsNil)
	var prepared atomic.Int32
	done, started := make(chan []Outcome), make(chan struct{})
	go func() {
		close(started)
		out, err := ledger.SubmitWhenFree(context.Background(), testOrg, func() (Batch, error) {
			prepared.Add(1)
			return Batch{
				Org: testOrg, Sign: signAs("d"),
				Txs: []PreparedTx{{Kind: db.OrgTxCensusSize, QuestionID: bson.NewObjectID(), Target: "10"}},
			}, nil
		})
		c.Check(err, qt.IsNil)
		done <- out
	}()
	<-started
	time.Sleep(3 * account.TxPollInterval)
	// at least two drain checks ran since the start, and none prepared
	c.Assert(prepared.Load(), qt.Equals, int32(0))

	chain.set(func(f *fakeChain) { f.mined[cause.Hashes[0].String()], f.nonce = true, 1 })
	ledger.tick()
	out := <-done
	c.Assert(prepared.Load(), qt.Equals, int32(1))
	c.Assert(out[0].Record.Nonce, qt.Equals, uint32(1))
	c.Assert(chain.sentTxs(), qt.HasLen, 1)
}

// minedRec returns a mined status record at nonce for a fresh question of job.
func minedRec(job string, nonce uint32) db.OrgTx {
	rec := liveRec(db.OrgTxStatus, job, nonce, 0)
	rec.State = db.OrgTxMined
	return rec
}

// TestBlockedHandlerHoldsLaterOnes: a failed settle handler holds back the later records of its
// organization until it runs, so they are handled in nonce order.
func TestBlockedHandlerHoldsLaterOnes(t *testing.T) {
	c := qt.New(t)
	ledger, _ := newTestLedger(t)
	first, second := minedRec("a", 0), minedRec("b", 1)
	c.Assert(testDB.InsertOrgTxs([]db.OrgTx{first, second}), qt.IsNil)
	questions := testDB.DBClient.Database(testDBName).Collection("processesQuestions")
	// a question that does not decode: the first record's handler fails
	_, err := questions.InsertOne(context.Background(), bson.M{"_id": first.QuestionID, "status": 42})
	c.Assert(err, qt.IsNil)
	ledger.tick()
	c.Assert(stored(c, first).HandledAt.IsZero(), qt.IsTrue)
	c.Assert(stored(c, second).HandledAt.IsZero(), qt.IsTrue)

	_, err = questions.DeleteOne(context.Background(), bson.M{"_id": first.QuestionID})
	c.Assert(err, qt.IsNil)
	ledger.tick()
	a, b := stored(c, first), stored(c, second)
	c.Assert(a.HandledAt.IsZero(), qt.IsFalse)
	c.Assert(b.HandledAt.IsZero(), qt.IsFalse)
	c.Assert(b.HandledAt.Before(a.HandledAt), qt.IsFalse)
}

// TestBusyCensusResendRetried: a census resend refused by a busy organization is tried again next
// pass without holding back the later records of its organization.
func TestBusyCensusResendRetried(t *testing.T) {
	c := qt.New(t)
	ledger, _ := newTestLedger(t)
	census := liveRec(db.OrgTxCensusSize, "census", 0, 0)
	census.State, census.DeadReason = db.OrgTxDead, db.OrgTxGap
	later := minedRec("later", 1)
	c.Assert(testDB.InsertOrgTxs([]db.OrgTx{census, later}), qt.IsNil)
	resendErr := error(errors.ErrOrgTxBusy)
	ledger.cfg.ResendCensus = func(db.OrgTx) error { return resendErr }
	ledger.tick()
	c.Assert(stored(c, census).HandledAt.IsZero(), qt.IsTrue)
	c.Assert(stored(c, later).HandledAt.IsZero(), qt.IsFalse)

	resendErr = nil
	ledger.tick()
	c.Assert(stored(c, census).HandledAt.IsZero(), qt.IsFalse)
}

// TestPausedWaits: during a maintenance window (Paused) a census resize is neither prepared nor
// resent; both go on once the window ends.
func TestPausedWaits(t *testing.T) {
	c := qt.New(t)
	ledger, chain := newTestLedger(t)
	var paused atomic.Bool
	paused.Store(true)
	ledger.cfg.Paused = paused.Load

	census := liveRec(db.OrgTxCensusSize, "census", 0, 0)
	census.State, census.DeadReason = db.OrgTxDead, db.OrgTxGap
	c.Assert(testDB.InsertOrgTxs([]db.OrgTx{census}), qt.IsNil)
	var resent atomic.Int32
	ledger.cfg.ResendCensus = func(db.OrgTx) error {
		resent.Add(1)
		return nil
	}
	ledger.tick()
	c.Assert(resent.Load(), qt.Equals, int32(0))
	c.Assert(stored(c, census).HandledAt.IsZero(), qt.IsTrue)

	var prepared atomic.Int32
	done := make(chan error)
	go func() {
		_, err := ledger.SubmitWhenFree(context.Background(), testOrg, func() (Batch, error) {
			prepared.Add(1)
			return Batch{Org: testOrg, Sign: signAs("c"), Txs: []PreparedTx{{Kind: db.OrgTxCensusSize, Target: "10"}}}, nil
		})
		done <- err
	}()
	time.Sleep(3 * account.TxPollInterval)
	c.Assert(prepared.Load(), qt.Equals, int32(0))
	c.Assert(chain.sentTxs(), qt.HasLen, 0)

	paused.Store(false)
	c.Assert(<-done, qt.IsNil)
	c.Assert(prepared.Load(), qt.Equals, int32(1))
	c.Assert(chain.sentTxs(), qt.HasLen, 1)
	ledger.tick()
	c.Assert(resent.Load(), qt.Equals, int32(1))
}

// TestSafeTickRecovers: a panic in a confirmation pass is recovered, so the confirmer goes on.
func TestSafeTickRecovers(t *testing.T) {
	c := qt.New(t)
	ledger, _ := newTestLedger(t)
	census := liveRec(db.OrgTxCensusSize, "census", 0, 0)
	census.State, census.DeadReason = db.OrgTxDead, db.OrgTxGap
	c.Assert(testDB.InsertOrgTxs([]db.OrgTx{census}), qt.IsNil)
	ledger.cfg.ResendCensus = func(db.OrgTx) error { panic("boom") }
	c.Assert(ledger.safeTick, qt.Not(qt.PanicMatches), ".*")
}

// TestDrainCauseOnlyWhenSettled: a dead record resent between its resolve and its settle stays live
// and causes no drain, so the record above it keeps its own reason instead of a gap.
func TestDrainCauseOnlyWhenSettled(t *testing.T) {
	c := qt.New(t)
	ledger, chain := newTestLedger(t)
	low, high := liveRec(db.OrgTxStatus, "low", 3, 0), liveRec(db.OrgTxStatus, "high", 4, 0)
	c.Assert(testDB.InsertOrgTxs([]db.OrgTx{low, high}), qt.IsNil)
	pendingJob(c, "high", db.JobTypeSetProcessStatus, high)
	chain.nonce = 5
	ledger.tick() // both not found once
	chain.set(func(f *fakeChain) {
		f.onLookup = func(hash internal.HexBytes) {
			if hash.String() == low.Hashes[0].String() { // a Resubmit lands meanwhile
				_, err := testDB.SetOrgTxSent(low.ID, 50, nil)
				c.Check(err, qt.IsNil)
			}
		}
	})
	ledger.tick()
	c.Assert(stored(c, low).State, qt.Equals, db.OrgTxLive)
	c.Assert(stored(c, high).DeadReason, qt.Equals, db.OrgTxSuperseded)
	draining, err := testDB.OrgTxDraining(testOrg)
	c.Assert(err, qt.IsNil)
	c.Assert(draining, qt.IsFalse)
}

// TestRejectedKeepsNodeReason: a tx the node refuses fails its entry with the node's reason.
func TestRejectedKeepsNodeReason(t *testing.T) {
	c := qt.New(t)
	ledger, chain := newTestLedger(t)
	chain.refuse = func([]byte) bool { return true }
	txs := statusTxs("j", 1)
	entries := []db.QuestionJobResult{{QuestionID: txs[0].QuestionID.Hex(), Status: db.JobStatusPending}}
	c.Assert(testDB.CreateTxJobWithResult("j", db.JobTypeSetProcessStatus, testOrg, &db.JobResult{Questions: entries}), qt.IsNil)
	out, err := ledger.Submit(context.Background(), Batch{Org: testOrg, Txs: txs, Sign: signAs("a")})
	c.Assert(err, qt.IsNil)
	c.Assert(out[0].Record.DeadDetail, qt.Equals, refusedErr)
	ledger.tick()
	c.Assert(job(c, "j").Result.Questions[0].Error, qt.Equals, "rejected by the chain: "+refusedErr)
}

// TestStallResent: a tx whose send failed in transit is resent unchanged once it stalls, so the
// organization does not drain and the tx after it mines too.
func TestStallResent(t *testing.T) {
	c := qt.New(t)
	ledger, chain := newTestLedger(t)
	chain.batchErr = fmt.Errorf("connection reset")
	first, err := ledger.Submit(context.Background(), Batch{Org: testOrg, Txs: statusTxs("a", 1), Sign: signAs("a")})
	c.Assert(err, qt.IsNil)
	pendingJob(c, "a", db.JobTypeSetProcessStatus, first[0].Record)
	chain.set(func(f *fakeChain) { f.batchErr = nil })
	second, err := ledger.Submit(context.Background(), Batch{Org: testOrg, Txs: statusTxs("b", 1), Sign: signAs("b")})
	c.Assert(err, qt.IsNil)
	pendingJob(c, "b", db.JobTypeSetProcessStatus, second[0].Record)
	c.Assert(nonces(append(first, second...)), qt.DeepEquals, []uint32{0, 1})

	chain.set(func(f *fakeChain) { f.height = stallBlocks })
	ledger.tick()
	draining, err := testDB.OrgTxDraining(testOrg)
	c.Assert(err, qt.IsNil)
	c.Assert(draining, qt.IsFalse)
	c.Assert(chain.sentTxs(), qt.DeepEquals, [][]byte{signed("b", 0, 1), signed("a", 0, 0)})
	c.Assert(stored(c, first[0].Record).SubmittedHeight, qt.Equals, stallBlocks)

	chain.mine(signed("a", 0, 0), 0)
	chain.mine(signed("b", 0, 1), 1)
	ledger.tick()
	c.Assert(job(c, "a").Status, qt.Equals, db.JobStatusCompleted)
	c.Assert(job(c, "b").Status, qt.Equals, db.JobStatusCompleted)
}

// TestStallResendBounded: a stalled tx the node takes but never mines is resent maxStallResends
// times, stallBlocks apart and never in a maintenance window, then its organization drains.
func TestStallResendBounded(t *testing.T) {
	c := qt.New(t)
	ledger, chain := newTestLedger(t)
	paused := true
	ledger.cfg.Paused = func() bool { return paused }
	out, err := ledger.Submit(context.Background(), Batch{Org: testOrg, Txs: statusTxs("a", 1), Sign: signAs("a")})
	c.Assert(err, qt.IsNil)
	rec := out[0].Record
	draining := func() bool {
		d, err := testDB.OrgTxDraining(testOrg)
		c.Assert(err, qt.IsNil)
		return d
	}
	chain.set(func(f *fakeChain) { f.height = stallBlocks })
	ledger.tick()
	c.Assert(chain.sentTxs(), qt.HasLen, 1) // paused: neither resent nor drained
	c.Assert(draining(), qt.IsFalse)

	paused = false
	for k := range maxStallResends {
		chain.set(func(f *fakeChain) { f.height = stallBlocks * uint32(k+1) })
		ledger.tick()
		ledger.tick() // not again before stallBlocks
		c.Assert(chain.sentTxs(), qt.HasLen, k+2)
		c.Assert(draining(), qt.IsFalse)
	}
	chain.set(func(f *fakeChain) { f.height = stallBlocks * (maxStallResends + 1) })
	ledger.tick()
	c.Assert(draining(), qt.IsTrue)
	c.Assert(stored(c, rec).State, qt.Equals, db.OrgTxLive)
}

// TestStallResendRefused: a stalled tx whose own bytes the node's CheckTx refuses dies as rejected,
// with the node's reason.
func TestStallResendRefused(t *testing.T) {
	c := qt.New(t)
	ledger, chain := newTestLedger(t)
	out, err := ledger.Submit(context.Background(), Batch{Org: testOrg, Txs: statusTxs("r", 1), Sign: signAs("r")})
	c.Assert(err, qt.IsNil)
	pendingJob(c, "r", db.JobTypeSetProcessStatus, out[0].Record)
	const checkTx = "vochain SendTx failed: process not found"
	chain.set(func(f *fakeChain) {
		f.height = stallBlocks
		f.refuse = func([]byte) bool { return true }
		f.refuseErr = checkTx
	})
	ledger.tick()
	r := stored(c, out[0].Record)
	c.Assert(r.State, qt.Equals, db.OrgTxDead)
	c.Assert(r.DeadReason, qt.Equals, db.OrgTxRejected)
	c.Assert(r.DeadDetail, qt.Equals, checkTx)
	c.Assert(job(c, "r").Result.Questions[0].Error, qt.Equals, "rejected by the chain: "+checkTx)
}

// TestStallResendNotTaken: a stalled tx the node could not take (a refused batch, a full mempool)
// stays live, since an earlier copy may still mine; once the resends run out the organization drains.
func TestStallResendNotTaken(t *testing.T) {
	for _, tc := range []struct {
		name     string
		batchErr error
		itemErr  string
	}{
		{name: "rate limited batch", batchErr: fmt.Errorf("%w: status 429 (too many requests)", account.ErrBatchRefused)},
		{name: "full mempool", itemErr: "vochain overloaded: mempool is full: number of txs 5000 (max: 5000)"},
		{name: "rechecking mempool", itemErr: "vochain SendTx failed: mempool is still rechecking after a new committed block"},
		{name: "unknown error", itemErr: "refused"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := qt.New(t)
			ledger, chain := newTestLedger(t)
			out, err := ledger.Submit(context.Background(), Batch{Org: testOrg, Txs: statusTxs("r", 1), Sign: signAs("r")})
			c.Assert(err, qt.IsNil)
			chain.set(func(f *fakeChain) {
				f.batchErr = tc.batchErr
				f.refuse = func([]byte) bool { return tc.itemErr != "" }
				f.refuseErr = tc.itemErr
			})
			for k := range maxStallResends {
				chain.set(func(f *fakeChain) { f.height = stallBlocks * uint32(k+1) })
				ledger.tick()
				r := stored(c, out[0].Record)
				c.Assert(r.State, qt.Equals, db.OrgTxLive)
				c.Assert(r.DrainCause, qt.IsFalse)
			}
			chain.set(func(f *fakeChain) { f.height = stallBlocks * (maxStallResends + 1) })
			ledger.tick()
			r := stored(c, out[0].Record)
			c.Assert(r.State, qt.Equals, db.OrgTxLive)
			c.Assert(r.DrainCause, qt.IsTrue)
		})
	}
}

// TestHandleReconcilesDeadStatus: a dead status record asks for a reconcile of its question; a
// mined one confirms instead.
func TestHandleReconcilesDeadStatus(t *testing.T) {
	c := qt.New(t)
	ledger, _ := newTestLedger(t)
	var got []string
	ledger.cfg.Reconcile = func(up internal.HexBytes, known string) { got = append(got, up.String()+":"+known) }
	confirmed := 0
	ledger.cfg.Confirm = func(internal.HexBytes, string) { confirmed++ }

	q := &db.VotingProcessQuestion{ProcessID: bson.NewObjectID(), Status: db.QuestionStatusReady, UpstreamID: internal.HexBytes{7}}
	_, err := testDB.SetQuestion(q)
	c.Assert(err, qt.IsNil)
	dead, mined := liveRec(db.OrgTxStatus, "dead", 0, 0), liveRec(db.OrgTxStatus, "mined", 1, 0)
	dead.QuestionID, mined.QuestionID = q.ID, q.ID
	dead.State, dead.DeadReason = db.OrgTxDead, db.OrgTxExpired
	mined.State = db.OrgTxMined
	pendingJob(c, "dead", db.JobTypeSetProcessStatus, dead)
	pendingJob(c, "mined", db.JobTypeSetProcessStatus, mined)

	c.Assert(ledger.handle(mined), qt.IsNil)
	c.Assert(got, qt.HasLen, 0)
	c.Assert(confirmed, qt.Equals, 1)
	c.Assert(ledger.handle(dead), qt.IsNil)
	c.Assert(got, qt.DeepEquals, []string{internal.HexBytes{7}.String() + ":PAUSED"}) // the mined record set it
	c.Assert(confirmed, qt.Equals, 1)
}

// TestStallNeverResendsUnsent: a record left live without being sent (a crash or a failed reject
// after BeforeSend) is never resent by the confirmer, nor drains: it dies as never sent.
func TestStallNeverResendsUnsent(t *testing.T) {
	c := qt.New(t)
	ledger, chain := newTestLedger(t)
	txs := statusTxs("e", 1)
	txs[0].Kind = db.OrgTxEndDate
	submit := func() {
		_, _ = ledger.Submit(context.Background(), Batch{
			Org: testOrg, Txs: txs, Sign: signAs("e"),
			BeforeSend: func([]db.OrgTx) error { panic("crash before the send") },
		})
	}
	c.Assert(submit, qt.PanicMatches, "crash before the send")
	live, err := testDB.LiveOrgTxs()
	c.Assert(err, qt.IsNil)
	c.Assert(live, qt.HasLen, 1)
	c.Assert(live[0].SignedTx, qt.HasLen, 0)

	chain.set(func(f *fakeChain) { f.height = stallBlocks })
	ledger.tick()
	c.Assert(chain.sentTxs(), qt.HasLen, 0)
	r := stored(c, live[0])
	c.Assert(r.State, qt.Equals, db.OrgTxDead)
	c.Assert(r.DeadReason, qt.Equals, db.OrgTxNotSent)
	c.Assert(r.DrainCause, qt.IsFalse)
	draining, err := testDB.OrgTxDraining(testOrg)
	c.Assert(err, qt.IsNil)
	c.Assert(draining, qt.IsFalse)
	_, err = ledger.Submit(context.Background(), Batch{Org: testOrg, Txs: statusTxs("j", 1), Sign: signAs("a")})
	c.Assert(err, qt.IsNil)
}

// TestSupersededNoDrain: a record superseded under live ones does not drain its organization: its
// nonce was consumed, so the records above it can still mine.
func TestSupersededNoDrain(t *testing.T) {
	c := qt.New(t)
	ledger, chain := newTestLedger(t)
	low, high := liveRec(db.OrgTxStatus, "low", 3, 0), liveRec(db.OrgTxStatus, "high", 4, 0)
	c.Assert(testDB.InsertOrgTxs([]db.OrgTx{low, high}), qt.IsNil)
	chain.nonce = 4
	ledger.tick()
	ledger.tick() // not found twice running
	c.Assert(stored(c, low).DeadReason, qt.Equals, db.OrgTxSuperseded)
	c.Assert(stored(c, low).DrainCause, qt.IsFalse)
	c.Assert(stored(c, high).State, qt.Equals, db.OrgTxLive)
	draining, err := testDB.OrgTxDraining(testOrg)
	c.Assert(err, qt.IsNil)
	c.Assert(draining, qt.IsFalse)
	_, err = ledger.Submit(context.Background(), Batch{Org: testOrg, Txs: statusTxs("n", 1), Sign: signAs("n")})
	c.Assert(err, qt.IsNil)
}

// TestStatusJobOutcomeCountsAttempted: a failed status job counts only the questions it tried to
// change, not the no-op ones.
func TestStatusJobOutcomeCountsAttempted(t *testing.T) {
	c := qt.New(t)
	ledger, _ := newTestLedger(t)
	job := &db.Job{Type: db.JobTypeSetProcessStatus, Result: &db.JobResult{Questions: []db.QuestionJobResult{
		{QuestionID: "a", Status: db.JobStatusCompleted, NoOp: true},
		{QuestionID: "b", Status: db.JobStatusFailed, Error: "expired"},
		{QuestionID: "c", Status: db.JobStatusCompleted},
	}}}
	status, msg := ledger.jobOutcome(job, nil)
	c.Assert(status, qt.Equals, db.JobStatusFailed)
	c.Assert(msg, qt.Equals, "1 of 2 questions failed to change status")
}

// TestFinishJobUnsentParent: a status job whose questions settled while its parent's follow-up batch
// was never sent waits while its submitter may still send it, and otherwise fails the parent entry
// as not sent instead of completing with it pending.
func TestFinishJobUnsentParent(t *testing.T) {
	c := qt.New(t)
	ledger, _ := newTestLedger(t)
	following := true
	ledger.cfg.FollowingUp = func(string) bool { return following }
	rec := liveRec(db.OrgTxStatus, "parent", 0, 0)
	c.Assert(testDB.InsertOrgTxs([]db.OrgTx{rec}), qt.IsNil)
	c.Assert(testDB.CreateTxJobWithResult("parent", db.JobTypeSetProcessStatus, testOrg, &db.JobResult{
		Questions: []db.QuestionJobResult{{QuestionID: rec.QuestionID.Hex(), Status: db.JobStatusPending}},
		Parent:    &db.QuestionJobResult{Status: db.JobStatusPending},
	}), qt.IsNil)
	rec.State = db.OrgTxMined
	_, err := testDB.SettleOrgTx(&rec)
	c.Assert(err, qt.IsNil)
	c.Assert(ledger.handle(rec), qt.IsNil)
	c.Assert(testDB.MarkOrgTxHandled(rec.ID), qt.IsNil)

	c.Assert(ledger.FinishJob("parent"), qt.IsNil)
	c.Assert(job(c, "parent").Status, qt.Equals, db.JobStatusPending)

	following = false
	c.Assert(ledger.FinishJob("parent"), qt.IsNil)
	got := job(c, "parent")
	c.Assert(got.Status, qt.Equals, db.JobStatusFailed)
	c.Assert(got.Result.Parent.Status, qt.Equals, db.JobStatusFailed)
	c.Assert(got.Result.Parent.Error, qt.Equals, NotSentError)
}
