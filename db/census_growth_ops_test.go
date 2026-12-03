package db

import (
	"context"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	qt "github.com/frankban/quicktest"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// newTestGrowthOp stores a pending group_add op of user in the test organization.
func newTestGrowthOp(c *qt.C, user string) *CensusGrowthOp {
	op := &CensusGrowthOp{
		OrgAddress: testOrgAddress, RequestedBy: user, Kind: GrowthOpGroupAdd,
		GroupID: "group", MemberIDs: []string{"m1", "m2"}, DueCents: 66,
		Bill: []GrowthOpCharge{{ProcessID: bson.NewObjectID(), FromCents: 100, TargetCents: 166, DueCents: 66}},
	}
	c.Assert(testDB.InsertCensusGrowthOp(op), qt.IsNil)
	return op
}

func TestCensusGrowthOpLifecycle(t *testing.T) {
	c := qt.New(t)
	c.Cleanup(func() { c.Assert(testDB.DeleteAllDocuments(), qt.IsNil) })

	op := newTestGrowthOp(c, "admin@example.com")
	c.Assert(op.Status, qt.Equals, GrowthOpPending)
	c.Assert(op.ExpiresAt.Sub(op.CreatedAt), qt.Equals, GrowthOpTTL)

	// bound once: the same session again holds, another does not
	bound, err := testDB.SetCensusGrowthOpSession(op.ID, "cs_op")
	c.Assert(err, qt.IsNil)
	c.Assert(bound, qt.IsTrue)
	bound, err = testDB.SetCensusGrowthOpSession(op.ID, "cs_op")
	c.Assert(err, qt.IsNil)
	c.Assert(bound, qt.IsTrue)
	bound, err = testDB.SetCensusGrowthOpSession(op.ID, "cs_other")
	c.Assert(err, qt.IsNil)
	c.Assert(bound, qt.IsFalse)
	got, err := testDB.CensusGrowthOpBySession("cs_op")
	c.Assert(err, qt.IsNil)
	c.Assert(got.ID, qt.Equals, op.ID)

	// one session per op: the unique index refuses a second op on it
	other := newTestGrowthOp(c, "admin@example.com")
	_, err = testDB.SetCensusGrowthOpSession(other.ID, "cs_op")
	c.Assert(err, qt.Not(qt.IsNil))

	now := time.Now()
	claimed, ok, err := testDB.ClaimCensusGrowthOp(op.ID, now)
	c.Assert(err, qt.IsNil)
	c.Assert(ok, qt.IsTrue)
	c.Assert(claimed.Status, qt.Equals, GrowthOpApplying)

	// a fresh claim is not taken over, a stale one is
	got, ok, err = testDB.ClaimCensusGrowthOp(op.ID, now.Add(time.Minute))
	c.Assert(err, qt.IsNil)
	c.Assert(ok, qt.IsFalse)
	c.Assert(got.Status, qt.Equals, GrowthOpApplying)
	_, ok, err = testDB.ClaimCensusGrowthOp(op.ID, now.Add(GrowthOpClaimStaleAfter+time.Second))
	c.Assert(err, qt.IsNil)
	c.Assert(ok, qt.IsTrue)

	// a released claim is taken at once, and keeps the error and the debits recorded before it
	c.Assert(testDB.AddCensusGrowthOpDebits(op.ID, op.Bill), qt.IsNil)
	c.Assert(testDB.ReleaseCensusGrowthOp(op.ID, "busy"), qt.IsNil)
	got, ok, err = testDB.ClaimCensusGrowthOp(op.ID, now)
	c.Assert(err, qt.IsNil)
	c.Assert(ok, qt.IsTrue)
	c.Assert(got.LastError, qt.Equals, "busy")
	c.Assert(got.Result.Debited, qt.DeepEquals, op.Bill)

	result := &GrowthOpResult{Added: 2, Debited: op.Bill}
	done, err := testDB.FinishCensusGrowthOp(op.ID, GrowthOpOutcome{Status: GrowthOpApplied, Result: result})
	c.Assert(err, qt.IsNil)
	c.Assert(done, qt.IsTrue)

	// a replay finds it applied, and a late expiry drops nothing
	got, ok, err = testDB.ClaimCensusGrowthOp(op.ID, now.Add(time.Hour))
	c.Assert(err, qt.IsNil)
	c.Assert(ok, qt.IsFalse)
	c.Assert(got.Status, qt.Equals, GrowthOpApplied)
	c.Assert(got.Result, qt.DeepEquals, result)
	c.Assert(got.LastError, qt.Equals, "")
	c.Assert(got.MemberIDs, qt.IsNil) // finishing clears the payload
	dropped, err := testDB.DropCensusGrowthOp(op.ID)
	c.Assert(err, qt.IsNil)
	c.Assert(dropped, qt.IsFalse)
	done, err = testDB.FinishCensusGrowthOp(op.ID, GrowthOpOutcome{Status: GrowthOpRefused})
	c.Assert(err, qt.IsNil)
	c.Assert(done, qt.IsFalse)

	_, err = testDB.CensusGrowthOp(bson.NewObjectID())
	c.Assert(err, qt.ErrorIs, ErrNotFound)
	c.Assert(testDB.DeleteCensusGrowthOp(other.ID), qt.IsNil)
	_, err = testDB.CensusGrowthOp(other.ID)
	c.Assert(err, qt.ErrorIs, ErrNotFound)
}

func TestCensusGrowthOpRefusedAndDropped(t *testing.T) {
	c := qt.New(t)
	c.Cleanup(func() { c.Assert(testDB.DeleteAllDocuments(), qt.IsNil) })

	// a refusal clears the payload, whatever it debited
	refused := newTestGrowthOp(c, "admin@example.com")
	_, ok, err := testDB.ClaimCensusGrowthOp(refused.ID, time.Now())
	c.Assert(err, qt.IsNil)
	c.Assert(ok, qt.IsTrue)
	done, err := testDB.FinishCensusGrowthOp(refused.ID, GrowthOpOutcome{
		Status: GrowthOpRefused, Refusal: &TopUpRefusal{Code: 40177, Message: "price rose"},
	})
	c.Assert(err, qt.IsNil)
	c.Assert(done, qt.IsTrue)
	got, err := testDB.CensusGrowthOp(refused.ID)
	c.Assert(err, qt.IsNil)
	c.Assert(got.Status, qt.Equals, GrowthOpRefused)
	c.Assert(got.Refusal.Code, qt.Equals, 40177)
	c.Assert(got.MemberIDs, qt.IsNil)

	// a newer checkout drops the user's pending op of the same kind, and only that one
	mine := newTestGrowthOp(c, "admin@example.com")
	theirs := newTestGrowthOp(c, "other@example.com")
	otherKind := newTestGrowthOp(c, "admin@example.com")
	_, err = testDB.censusGrowthOps.UpdateOne(context.Background(), bson.M{"_id": otherKind.ID},
		bson.M{"$set": bson.M{"kind": GrowthOpProcessCensusAdd}})
	c.Assert(err, qt.IsNil)
	_, err = testDB.SetCensusGrowthOpSession(mine.ID, "cs_mine")
	c.Assert(err, qt.IsNil)
	ops, err := testDB.DropPendingCensusGrowthOps(DropPendingParams{
		Org: testOrgAddress, RequestedBy: "admin@example.com", Kind: GrowthOpGroupAdd, Except: bson.NilObjectID,
	})
	c.Assert(err, qt.IsNil)
	c.Assert(ops, qt.HasLen, 1)
	c.Assert(ops[0].ID, qt.Equals, mine.ID)
	c.Assert(ops[0].SessionID, qt.Equals, "cs_mine")
	got, err = testDB.CensusGrowthOp(mine.ID)
	c.Assert(err, qt.IsNil)
	c.Assert(got.Status, qt.Equals, GrowthOpDropped)
	c.Assert(got.MemberIDs, qt.IsNil)
	for _, id := range []bson.ObjectID{theirs.ID, otherKind.ID} {
		got, err = testDB.CensusGrowthOp(id)
		c.Assert(err, qt.IsNil)
		c.Assert(got.Status, qt.Equals, GrowthOpPending)
	}

	// the op that replaces the pending ones is never dropped
	old := newTestGrowthOp(c, "admin@example.com")
	keep := newTestGrowthOp(c, "admin@example.com")
	ops, err = testDB.DropPendingCensusGrowthOps(DropPendingParams{
		Org: testOrgAddress, RequestedBy: "admin@example.com", Kind: GrowthOpGroupAdd, Except: keep.ID,
	})
	c.Assert(err, qt.IsNil)
	c.Assert(ops, qt.HasLen, 1)
	c.Assert(ops[0].ID, qt.Equals, old.ID)
	got, err = testDB.CensusGrowthOp(keep.ID)
	c.Assert(err, qt.IsNil)
	c.Assert(got.Status, qt.Equals, GrowthOpPending)

	// listed as they would be dropped, and Keep spares an op
	clearing := newTestGrowthOp(c, "admin@example.com")
	stale := newTestGrowthOp(c, "admin@example.com")
	params := DropPendingParams{Org: testOrgAddress, RequestedBy: "admin@example.com", Kind: GrowthOpGroupAdd}
	listed, err := testDB.PendingCensusGrowthOps(params)
	c.Assert(err, qt.IsNil)
	c.Assert(listed, qt.HasLen, 3) // keep, clearing and stale
	params.Keep = []bson.ObjectID{keep.ID, clearing.ID}
	ops, err = testDB.DropPendingCensusGrowthOps(params)
	c.Assert(err, qt.IsNil)
	c.Assert(ops, qt.HasLen, 1)
	c.Assert(ops[0].ID, qt.Equals, stale.ID)

	c.Assert(testDB.InsertCensusGrowthOp(&CensusGrowthOp{OrgAddress: common.Address{}}), qt.ErrorIs, ErrInvalidData)
	c.Assert(testDB.InsertCensusGrowthOp(&CensusGrowthOp{
		OrgAddress: testOrgAddress, RequestedBy: "a", Kind: GrowthOpGroupAdd,
		MemberIDs: make([]string, MaxGrowthOpMemberIDs+1),
	}), qt.ErrorIs, ErrInvalidData)
}

// TestPreparedOrgMember (AC17, db): a member prepared for a later write holds no plaintext phone and
// no client password hash, the stored op neither, and the written member logs in with them.
func TestPreparedOrgMember(t *testing.T) {
	c := qt.New(t)
	c.Cleanup(func() { c.Assert(testDB.DeleteAllDocuments(), qt.IsNil) })

	org := &Organization{Address: testOrgAddress}
	phone, password, name := testPlaintextPhone, "clienthash-of-the-password", "Ada"
	member, err := PrepareNewOrgMember(context.Background(), NewOrgMember{Org: org, Update: &OrgMemberUpdate{
		Name: &name, Phone: &phone, Password: &password,
	}, Salt: testSalt})
	c.Assert(err, qt.IsNil)
	c.Assert(member.ID.IsZero(), qt.IsFalse)
	c.Assert(member.OrgAddress, qt.Equals, testOrgAddress)
	c.Assert(member.PlaintextPhone, qt.Equals, "")
	c.Assert(member.Password, qt.Equals, "")
	c.Assert(member.HashedPass, qt.DeepEquals, HashMemberPassword(testSalt, member.ID, password))
	wantPhone, err := NewHashedPhone(phone, org)
	c.Assert(err, qt.IsNil)
	c.Assert(member.Phone, qt.DeepEquals, wantPhone)

	op := &CensusGrowthOp{OrgAddress: testOrgAddress, RequestedBy: "a", Kind: GrowthOpMemberCreate, Member: member}
	c.Assert(testDB.InsertCensusGrowthOp(op), qt.IsNil)
	raw, err := testDB.censusGrowthOps.FindOne(context.Background(), bson.M{"_id": op.ID}).Raw()
	c.Assert(err, qt.IsNil)
	c.Assert(string(raw), qt.Not(qt.Contains), phone)
	c.Assert(string(raw), qt.Not(qt.Contains), password)

	// invalid data is refused before anything is stored
	bad := "not-a-date"
	_, err = PrepareNewOrgMember(context.Background(),
		NewOrgMember{Org: org, Update: &OrgMemberUpdate{BirthDate: &bad}, Salt: testSalt})
	c.Assert(err, qt.ErrorIs, ErrInvalidData)

	created, err := testDB.InsertPreparedOrgMember(org, member)
	c.Assert(err, qt.IsNil)
	c.Assert(created, qt.IsTrue)
	stored, err := testDB.OrgMember(testOrgAddress, member.ID.Hex())
	c.Assert(err, qt.IsNil)
	c.Assert(stored.HashedPass, qt.DeepEquals, HashMemberPassword(testSalt, member.ID, password))
	c.Assert(stored.Phone, qt.DeepEquals, wantPhone)

	// a retry is a no-op, and the id cannot land in another organization
	created, err = testDB.InsertPreparedOrgMember(org, member)
	c.Assert(err, qt.IsNil)
	c.Assert(created, qt.IsFalse)
	elsewhere := &Organization{Address: common.Address{0x42}}
	moved := *member
	moved.OrgAddress = elsewhere.Address
	_, err = testDB.InsertPreparedOrgMember(elsewhere, &moved)
	c.Assert(err, qt.ErrorIs, ErrInvalidData)

	c.Assert(testDB.ValidateOrgMembers(testOrgAddress, []string{member.ID.Hex()}), qt.IsNil)
	c.Assert(testDB.ValidateOrgMembers(testOrgAddress, []string{bson.NewObjectID().Hex()}), qt.ErrorIs, ErrInvalidData)
	c.Assert(testDB.ValidateOrgMembers(testOrgAddress, []string{"not-an-id"}), qt.ErrorIs, ErrInvalidData)
	c.Assert(testDB.ValidateOrgMembers(common.Address{0x42}, []string{member.ID.Hex()}), qt.ErrorIs, ErrInvalidData)

	// an id held by any organization is not free
	free, err := testDB.OrgMemberIDFree(member.ID)
	c.Assert(err, qt.IsNil)
	c.Assert(free, qt.IsFalse)
	free, err = testDB.OrgMemberIDFree(bson.NewObjectID())
	c.Assert(err, qt.IsNil)
	c.Assert(free, qt.IsTrue)
}

func TestDeleteCensusGrowthOpsOfOrg(t *testing.T) {
	c := qt.New(t)
	c.Cleanup(func() { c.Assert(testDB.DeleteAllDocuments(), qt.IsNil) })

	op := newTestGrowthOp(c, "admin@example.com")
	other := &CensusGrowthOp{
		OrgAddress: common.HexToAddress("0x02"), RequestedBy: "admin@example.com", Kind: GrowthOpGroupAdd,
		GroupID: "group", MemberIDs: []string{"m1"},
	}
	c.Assert(testDB.InsertCensusGrowthOp(other), qt.IsNil)

	c.Assert(testDB.DeleteCensusGrowthOpsOfOrg(testOrgAddress), qt.IsNil)
	_, err := testDB.CensusGrowthOp(op.ID)
	c.Assert(err, qt.ErrorIs, ErrNotFound)
	_, err = testDB.CensusGrowthOp(other.ID)
	c.Assert(err, qt.IsNil)
}

// TestCensusGrowthOpReplacedWhileBinding: an older op dropped by a newer one can no longer bind its
// session, and its own later drop leaves the newer op pending.
func TestCensusGrowthOpReplacedWhileBinding(t *testing.T) {
	c := qt.New(t)
	c.Cleanup(func() { c.Assert(testDB.DeleteAllDocuments(), qt.IsNil) })
	params := func(except bson.ObjectID) DropPendingParams {
		return DropPendingParams{Org: testOrgAddress, RequestedBy: "admin@example.com", Kind: GrowthOpGroupAdd, Except: except}
	}

	a := newTestGrowthOp(c, "admin@example.com")
	b := newTestGrowthOp(c, "admin@example.com")
	ops, err := testDB.DropPendingCensusGrowthOps(params(b.ID))
	c.Assert(err, qt.IsNil)
	c.Assert(ops, qt.HasLen, 1)
	c.Assert(ops[0].ID, qt.Equals, a.ID)

	bound, err := testDB.SetCensusGrowthOpSession(a.ID, "cs_a")
	c.Assert(err, qt.IsNil)
	c.Assert(bound, qt.IsFalse)
	got, err := testDB.CensusGrowthOp(a.ID)
	c.Assert(err, qt.IsNil)
	c.Assert(got.SessionID, qt.Equals, "")

	ops, err = testDB.DropPendingCensusGrowthOps(params(a.ID))
	c.Assert(err, qt.IsNil)
	c.Assert(ops, qt.HasLen, 0)
	got, err = testDB.CensusGrowthOp(b.ID)
	c.Assert(err, qt.IsNil)
	c.Assert(got.Status, qt.Equals, GrowthOpPending)

	// a bound op re-binds its own session after it is dropped, so a late bind stays idempotent
	bound, err = testDB.SetCensusGrowthOpSession(b.ID, "cs_x")
	c.Assert(err, qt.IsNil)
	c.Assert(bound, qt.IsTrue)
	ops, err = testDB.DropPendingCensusGrowthOps(params(bson.NilObjectID))
	c.Assert(err, qt.IsNil)
	c.Assert(ops, qt.HasLen, 1)
	c.Assert(ops[0].SessionID, qt.Equals, "cs_x")
	bound, err = testDB.SetCensusGrowthOpSession(b.ID, "cs_x")
	c.Assert(err, qt.IsNil)
	c.Assert(bound, qt.IsTrue)
}

// TestForgetCensusGrowthOpsRequesterEmptyEmail: an empty email is refused, as it would match erased ops.
func TestForgetCensusGrowthOpsRequesterEmptyEmail(t *testing.T) {
	c := qt.New(t)
	c.Assert(testDB.ForgetCensusGrowthOpsRequester(""), qt.ErrorIs, ErrInvalidData)
}
