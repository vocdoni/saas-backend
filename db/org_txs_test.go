package db

import (
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	qt "github.com/frankban/quicktest"
	"github.com/vocdoni/saas-backend/internal"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func newOrgTx(org common.Address, nonce uint32) OrgTx {
	return OrgTx{
		ID: bson.NewObjectID(), OrgAddress: org, Nonce: nonce, Hashes: []internal.HexBytes{{byte(nonce)}},
		Kind: OrgTxStatus, QuestionID: bson.NewObjectID(), State: OrgTxLive, Attempt: 1, SubmittedAt: time.Now(),
	}
}

func TestOrgTxNonces(t *testing.T) {
	c := qt.New(t)
	c.Cleanup(func() { c.Assert(testDB.DeleteAllDocuments(), qt.IsNil) })
	org := common.HexToAddress("0x01")

	floor, err := testDB.OrgTxNonceFloor(org)
	c.Assert(err, qt.IsNil)
	c.Assert(floor, qt.Equals, uint32(0))

	a, b := newOrgTx(org, 5), newOrgTx(org, 6)
	c.Assert(testDB.InsertOrgTxs([]OrgTx{a, b}), qt.IsNil)
	floor, err = testDB.OrgTxNonceFloor(org)
	c.Assert(err, qt.IsNil)
	c.Assert(floor, qt.Equals, uint32(7))

	// a second writer's nonce is refused and leaves nothing of its batch behind
	dup, fresh := newOrgTx(org, 7), newOrgTx(org, 6)
	c.Assert(testDB.InsertOrgTxs([]OrgTx{dup, fresh}), qt.Equals, ErrConflict)
	floor, err = testDB.OrgTxNonceFloor(org)
	c.Assert(err, qt.IsNil)
	c.Assert(floor, qt.Equals, uint32(7))

	// a dead nonce can be recorded again, and moving a record onto a held nonce is refused
	c.Assert(testDB.RejectOrgTxs([]bson.ObjectID{b.ID}, OrgTxRejected, ""), qt.IsNil)
	c.Assert(testDB.InsertOrgTxs([]OrgTx{newOrgTx(org, 6)}), qt.IsNil)
	a.Nonce, a.Hashes = 6, []internal.HexBytes{{9}}
	_, err = testDB.ResignOrgTx(&a)
	c.Assert(err, qt.Equals, ErrConflict)
	b.Nonce, b.Hashes = 9, []internal.HexBytes{{9}}
	ok, err := testDB.ResignOrgTx(&b)
	c.Assert(err, qt.IsNil)
	c.Assert(ok, qt.IsFalse) // dead: not live anymore

	// a mined record keeps the floor when nothing is live
	c.Assert(testDB.InsertOrgTxs([]OrgTx{newOrgTx(common.HexToAddress("0x02"), 50)}), qt.IsNil)
	mined := newOrgTx(org, 8)
	c.Assert(testDB.InsertOrgTxs([]OrgTx{mined}), qt.IsNil)
	mined.State = OrgTxMined
	ok, err = testDB.SettleOrgTx(&mined)
	c.Assert(err, qt.IsNil)
	c.Assert(ok, qt.IsTrue)
	floor, err = testDB.OrgTxNonceFloor(org)
	c.Assert(err, qt.IsNil)
	c.Assert(floor, qt.Equals, uint32(9))
}

func TestSettleOrgTx(t *testing.T) {
	c := qt.New(t)
	c.Cleanup(func() { c.Assert(testDB.DeleteAllDocuments(), qt.IsNil) })
	org := common.HexToAddress("0x01")
	low, high := newOrgTx(org, 1), newOrgTx(org, 2)
	c.Assert(testDB.InsertOrgTxs([]OrgTx{low, high}), qt.IsNil)

	low.State = OrgTxMined
	ok, err := testDB.SettleOrgTx(&low)
	c.Assert(err, qt.IsNil)
	c.Assert(ok, qt.IsTrue)
	// a record resent since it was read does not die on the height it was read with
	stale := high
	c.Assert(func() error { _, err := testDB.SetOrgTxSent(high.ID, 50, nil); return err }(), qt.IsNil)
	stale.State, stale.DeadReason = OrgTxDead, OrgTxExpired
	ok, err = testDB.SettleOrgTx(&stale)
	c.Assert(err, qt.IsNil)
	c.Assert(ok, qt.IsFalse)
	// only the first settler wins
	low.State, low.DeadReason = OrgTxDead, OrgTxSuperseded
	ok, err = testDB.SettleOrgTx(&low)
	c.Assert(err, qt.IsNil)
	c.Assert(ok, qt.IsFalse)

	// the highest mined record has no TTL; mining a higher one starts the lower one's
	recs, err := testDB.UnhandledOrgTxs()
	c.Assert(err, qt.IsNil)
	c.Assert(recs, qt.HasLen, 1)
	c.Assert(recs[0].State, qt.Equals, OrgTxMined)
	c.Assert(recs[0].SettledAt.IsZero(), qt.IsTrue)
	high.State = OrgTxMined
	_, err = testDB.SettleOrgTx(&high)
	c.Assert(err, qt.IsNil)
	recs, err = testDB.UnhandledOrgTxs()
	c.Assert(err, qt.IsNil)
	c.Assert(recs, qt.HasLen, 2)
	c.Assert(recs[0].SettledAt.IsZero(), qt.IsFalse)
	c.Assert(recs[1].SettledAt.IsZero(), qt.IsTrue)

	c.Assert(testDB.MarkOrgTxHandled(recs[0].ID), qt.IsNil)
	recs, err = testDB.UnhandledOrgTxs()
	c.Assert(err, qt.IsNil)
	c.Assert(recs, qt.HasLen, 1)
	c.Assert(recs[0].Nonce, qt.Equals, uint32(2))
}

func TestOrgTxDrainAndLiveQuestions(t *testing.T) {
	c := qt.New(t)
	c.Cleanup(func() { c.Assert(testDB.DeleteAllDocuments(), qt.IsNil) })
	org := common.HexToAddress("0x01")
	rec := newOrgTx(org, 1)
	c.Assert(testDB.InsertOrgTxs([]OrgTx{rec}), qt.IsNil)

	busy, err := testDB.HasUnappliedOrgTx([]bson.ObjectID{bson.NewObjectID(), rec.QuestionID}, false)
	c.Assert(err, qt.IsNil)
	c.Assert(busy, qt.IsTrue)
	// a live publish record counts only for a publish
	pub := newOrgTx(org, 2)
	pub.Kind = OrgTxPublish
	c.Assert(testDB.InsertOrgTxs([]OrgTx{pub}), qt.IsNil)
	busy, err = testDB.HasUnappliedOrgTx([]bson.ObjectID{pub.QuestionID}, false)
	c.Assert(err, qt.IsNil)
	c.Assert(busy, qt.IsFalse)
	busy, err = testDB.HasUnappliedOrgTx([]bson.ObjectID{pub.QuestionID}, true)
	c.Assert(err, qt.IsNil)
	c.Assert(busy, qt.IsTrue)
	ofQuestions, err := testDB.LiveOrgTxsOfQuestions([]bson.ObjectID{rec.QuestionID})
	c.Assert(err, qt.IsNil)
	c.Assert(ofQuestions, qt.HasLen, 1)
	c.Assert(ofQuestions[0].ID, qt.Equals, rec.ID)

	c.Assert(func() error { _, err := testDB.SetOrgTxDrainCause(rec.ID); return err }(), qt.IsNil)
	draining, err := testDB.OrgTxDraining(org)
	c.Assert(err, qt.IsNil)
	c.Assert(draining, qt.IsTrue)
	causes, err := testDB.OrgTxDrainCauses()
	c.Assert(err, qt.IsNil)
	c.Assert(causes, qt.HasLen, 1)
	c.Assert(causes[0].ID, qt.Equals, rec.ID)

	// a resend adds its hash, and moves the expiry once the node took it
	ok, err := testDB.AddOrgTxHash(rec.ID, internal.HexBytes{7})
	c.Assert(err, qt.IsNil)
	c.Assert(ok, qt.IsTrue)
	live, err := testDB.LiveOrgTxs()
	c.Assert(err, qt.IsNil)
	c.Assert(live[0].Hashes, qt.DeepEquals, []internal.HexBytes{{1}, {7}})
	c.Assert(live[0].SubmittedHeight, qt.Equals, rec.SubmittedHeight)
	ok, err = testDB.SetOrgTxSent(rec.ID, 99, []byte{7})
	c.Assert(err, qt.IsNil)
	c.Assert(ok, qt.IsTrue)
	live, err = testDB.LiveOrgTxs()
	c.Assert(err, qt.IsNil)
	c.Assert(live[0].SubmittedHeight, qt.Equals, uint32(99))

	c.Assert(testDB.ClearOrgTxDrain(org), qt.IsNil)
	draining, err = testDB.OrgTxDraining(org)
	c.Assert(err, qt.IsNil)
	c.Assert(draining, qt.IsFalse)
}

func TestHasLaterMinedEndDate(t *testing.T) {
	c := qt.New(t)
	c.Cleanup(func() { c.Assert(testDB.DeleteAllDocuments(), qt.IsNil) })
	org := common.HexToAddress("0x01")
	end := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	qid := bson.NewObjectID()
	cases := []struct {
		name string
		edit func(*OrgTx)
		want bool
	}{
		{"mined later end", func(*OrgTx) {}, true},
		{"mined equal end", func(r *OrgTx) { r.Target = end.Format(time.RFC3339) }, false},
		{"mined earlier end", func(r *OrgTx) { r.Target = end.Add(-time.Minute).Format(time.RFC3339) }, false},
		{"live later end", func(r *OrgTx) { r.State = OrgTxLive }, false},
		{"dead later end", func(r *OrgTx) { r.State, r.DeadReason = OrgTxDead, OrgTxRejected }, false},
		{"other kind", func(r *OrgTx) { r.Kind = OrgTxStatus }, false},
		{"other question", func(r *OrgTx) { r.QuestionID = bson.NewObjectID() }, false},
	}
	for i, tc := range cases {
		c.Run(tc.name, func(c *qt.C) {
			c.Cleanup(func() { c.Assert(testDB.DeleteAllDocuments(), qt.IsNil) })
			rec := newOrgTx(org, uint32(i))
			rec.Kind, rec.QuestionID, rec.State = OrgTxEndDate, qid, OrgTxMined
			rec.Target = end.Add(time.Minute).Format(time.RFC3339)
			tc.edit(&rec)
			c.Assert(testDB.InsertOrgTxs([]OrgTx{rec}), qt.IsNil)
			got, err := testDB.HasLaterMinedEndDate([]bson.ObjectID{bson.NewObjectID(), qid}, end)
			c.Assert(err, qt.IsNil)
			c.Assert(got, qt.Equals, tc.want, qt.Commentf("record %+v", rec))
		})
	}
}

func TestTxJobLedgerHelpers(t *testing.T) {
	c := qt.New(t)
	c.Cleanup(func() { c.Assert(testDB.DeleteAllDocuments(), qt.IsNil) })
	org := common.HexToAddress("0x01")
	result := &JobResult{Questions: []QuestionJobResult{
		{QuestionID: "a", Status: JobStatusPending}, {QuestionID: "b", Status: JobStatusCompleted, NoOp: true},
	}}
	c.Assert(testDB.CreateTxJobWithResult("job", JobTypeSetProcessStatus, org, result), qt.IsNil)

	c.Assert(testDB.SetJobQuestionEntry("job", QuestionJobResult{QuestionID: "a", Status: JobStatusCompleted}), qt.IsNil)
	job, err := testDB.Job("job")
	c.Assert(err, qt.IsNil)
	c.Assert(job.Result.Questions, qt.DeepEquals, []QuestionJobResult{
		{QuestionID: "a", Status: JobStatusCompleted}, {QuestionID: "b", Status: JobStatusCompleted, NoOp: true},
	})

	c.Assert(testDB.SetJobResultStatus("job", "completed"), qt.IsNil)
	job, err = testDB.Job("job")
	c.Assert(err, qt.IsNil)
	c.Assert(job.Result.Status, qt.Equals, "completed")

	ids, err := testDB.PendingJobIDs(JobTypeSetProcessStatus)
	c.Assert(err, qt.IsNil)
	c.Assert(ids, qt.DeepEquals, []string{"job"})

	// another process adopts the job: its heartbeat vouches for it from then on
	other, err := New(mongoURI, testDB.database)
	c.Assert(err, qt.IsNil)
	defer other.Close()
	c.Assert(other.AdoptTxJobs([]string{"job"}), qt.IsNil)
	job, err = testDB.Job("job")
	c.Assert(err, qt.IsNil)
	c.Assert(job.Instance, qt.Equals, other.instanceID)

	ok, err := testDB.FinishTxJob("job", JobStatusFailed, "boom")
	c.Assert(err, qt.IsNil)
	c.Assert(ok, qt.IsTrue)
	// a terminal job is never turned around
	ok, err = testDB.FinishTxJob("job", JobStatusCompleted, "")
	c.Assert(err, qt.IsNil)
	c.Assert(ok, qt.IsFalse)
	job, err = testDB.Job("job")
	c.Assert(err, qt.IsNil)
	c.Assert(job.Status, qt.Equals, JobStatusFailed)

	c.Assert(testDB.DeleteJob("job"), qt.IsNil)
	_, err = testDB.Job("job")
	c.Assert(err, qt.Equals, ErrNotFound)
}

func TestAdoptPublishOrgTx(t *testing.T) {
	c := qt.New(t)
	c.Cleanup(func() { c.Assert(testDB.DeleteAllDocuments(), qt.IsNil) })
	org := common.HexToAddress("0x01")
	rec := newOrgTx(org, 3)
	rec.Kind, rec.SubmittedHeight = OrgTxPublish, 40
	ok, err := testDB.AdoptPublishOrgTx(rec)
	c.Assert(err, qt.IsNil)
	c.Assert(ok, qt.IsTrue)
	live, err := testDB.LiveOrgTxsOfQuestions([]bson.ObjectID{rec.QuestionID})
	c.Assert(err, qt.IsNil)
	c.Assert(live, qt.HasLen, 1)
	c.Assert(live[0].ID, qt.Equals, rec.ID)
	c.Assert(live[0].Kind, qt.Equals, OrgTxPublish)
	c.Assert(live[0].Nonce, qt.Equals, uint32(3))
	c.Assert(live[0].SubmittedHeight, qt.Equals, uint32(40))

	// a question with a live publish record is not adopted again
	again := rec
	again.ID = bson.NewObjectID()
	ok, err = testDB.AdoptPublishOrgTx(again)
	c.Assert(err, qt.IsNil)
	c.Assert(ok, qt.IsFalse)

	// a dead one does not block it: its question's txs are adopted again, at the freed nonce
	c.Assert(testDB.RejectOrgTxs([]bson.ObjectID{rec.ID}, OrgTxRejected, ""), qt.IsNil)
	ok, err = testDB.AdoptPublishOrgTx(again)
	c.Assert(err, qt.IsNil)
	c.Assert(ok, qt.IsTrue)
	live, err = testDB.LiveOrgTxsOfQuestions([]bson.ObjectID{rec.QuestionID})
	c.Assert(err, qt.IsNil)
	c.Assert(live, qt.HasLen, 1)
	c.Assert(live[0].ID, qt.Equals, again.ID)
	c.Assert(live[0].State, qt.Equals, OrgTxLive)

	// a mined one does
	mined := again
	mined.State = OrgTxMined
	ok, err = testDB.SettleOrgTx(&mined)
	c.Assert(err, qt.IsNil)
	c.Assert(ok, qt.IsTrue)
	third := rec
	third.ID = bson.NewObjectID()
	ok, err = testDB.AdoptPublishOrgTx(third)
	c.Assert(err, qt.IsNil)
	c.Assert(ok, qt.IsFalse)

	// a nonce another record holds is refused
	held := newOrgTx(org, 5)
	c.Assert(testDB.InsertOrgTxs([]OrgTx{held}), qt.IsNil)
	other := newOrgTx(org, 5)
	other.Kind = OrgTxPublish
	_, err = testDB.AdoptPublishOrgTx(other)
	c.Assert(err, qt.Equals, ErrConflict)
}
