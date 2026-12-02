package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	qt "github.com/frankban/quicktest"
	"github.com/vocdoni/saas-backend/api/apicommon"
	"github.com/vocdoni/saas-backend/db"
	"github.com/vocdoni/saas-backend/errors"
	"github.com/vocdoni/saas-backend/pricing"
	"github.com/vocdoni/saas-backend/stripe"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// growthCheckoutFixture is an organization with an empty wallet and a paid process on its auto
// group of growthTierEnd members, so one more member is due and goes to a checkout.
type growthCheckoutFixture struct {
	token string
	org   common.Address
	ids   []string
	pid   string
	paid  pricing.Cents
	fake  *fakePaymentGW
}

// growthFixtureSessions gives each growth fixture its own block of fake checkout session ids.
var growthFixtureSessions atomic.Int64

func newGrowthCheckoutFixture(t *testing.T, password string) growthCheckoutFixture {
	t.Helper()
	c := qt.New(t)
	fake := installFakePaymentGW(t)
	// ops of earlier tests stay stored, and their session ids are unique across the collection
	fake.seq = int(growthFixtureSessions.Add(1000))
	installStripeWebhookService(t)
	token := testCreateUser(t, password)
	org := testCreateProvisionedOrganization(t, token)
	ids := memberIDs(postOrgMembers(t, token, org, newOrgMembers(growthTierEnd)...))
	pid := publishPaidGrowthProcess(t, token, org, ids, growthProcess{})
	return growthCheckoutFixture{token: token, org: org, ids: ids, pid: pid, paid: processPaidCents(c, org, pid), fake: fake}
}

// createMember sends member with charge and returns the 202 of its checkout.
func (f growthCheckoutFixture) createMember(t *testing.T, member apicommon.OrgMember) apicommon.UpsertOrgMemberResponse {
	t.Helper()
	resp := requestAndParseWithAssertCode[apicommon.UpsertOrgMemberResponse](http.StatusAccepted, t,
		http.MethodPut, f.token, withCharge(member), organizationMembersURL(f.org.String()))
	qt.Assert(t, resp.Payment, qt.Not(qt.IsNil))
	qt.Assert(t, resp.ChargedCents, qt.IsNil)
	return resp
}

// session is the webhook object of the checkout r opened, paid or not.
func (f growthCheckoutFixture) session(r apicommon.GrowthChargeResponse, status string) map[string]any {
	return checkoutSessionObject(r.Payment.SessionID, status, r.Payment.AmountCents, map[string]string{
		stripe.MetadataKeyWalletTopUpOrg: f.org.String(), stripe.MetadataKeyGrowthOpID: r.OperationID,
	})
}

// deliver posts the paid webhook of the checkout r opened and returns its status code.
func (f growthCheckoutFixture) deliver(t *testing.T, eventID string, r apicommon.GrowthChargeResponse) int {
	t.Helper()
	return postSignedStripeEvent(t, testWebhookSecret, eventID, "checkout.session.completed", f.session(r, "paid"))
}

// growthOp is the stored op with the id hex a 202 returned.
func growthOp(c *qt.C, id string) *db.CensusGrowthOp {
	op, err := testDB.CensusGrowthOp(objectID(c, id))
	c.Assert(err, qt.IsNil)
	return op
}

// TestChargedMemberCheckout (AC4, AC7, AC17): a short wallet stores the prepared member, with no
// plaintext phone or password, and opens a checkout; its webhook credits, debits and creates the
// member, which logs in with what was sent. A replay debits and writes nothing more.
func TestChargedMemberCheckout(t *testing.T) {
	c := qt.New(t)
	f := newGrowthCheckoutFixture(t, "growthmember1234")
	due := oneVoterCents(t)
	member := newOrgMember()
	resp := f.createMember(t, member)
	c.Assert(resp.Payment.AmountCents, qt.Equals, max(due, pricing.MinimumChargeCents))
	_, err := testDB.OrgMember(f.org, resp.ID)
	c.Assert(err, qt.ErrorIs, db.ErrNotFound)

	op := growthOp(c, resp.OperationID)
	c.Assert(op.Status, qt.Equals, db.GrowthOpPending)
	c.Assert(op.SessionID, qt.Equals, resp.Payment.SessionID)
	c.Assert(op.DueCents, qt.Equals, due)
	c.Assert(op.Member.PlaintextPhone, qt.Equals, "")
	c.Assert(op.Member.Password, qt.Equals, "")

	c.Assert(f.deliver(t, "evt_growth_member", resp.GrowthChargeResponse), qt.Equals, http.StatusOK)
	op = growthOp(c, resp.OperationID)
	c.Assert(op.Status, qt.Equals, db.GrowthOpApplied)
	c.Assert(op.Member, qt.IsNil)
	c.Assert(op.Result.MemberID, qt.Equals, resp.ID)
	c.Assert(op.Result.Debited, qt.HasLen, 1)
	c.Assert(processPaidCents(c, f.org, f.pid), qt.Equals, f.paid+due)
	c.Assert(walletCents(c, f.org), qt.Equals, resp.Payment.AmountCents-due)

	// the member logs in with the phone and password sent: both stored as login compares them
	stored, err := testDB.OrgMember(f.org, resp.ID)
	c.Assert(err, qt.IsNil)
	c.Assert(stored.HashedPass, qt.DeepEquals, db.HashMemberPassword(passwordSalt, stored.ID, member.Password))
	org, err := testDB.Organization(f.org)
	c.Assert(err, qt.IsNil)
	phone, err := db.NewHashedPhone(member.Phone, org)
	c.Assert(err, qt.IsNil)
	c.Assert(stored.Phone, qt.DeepEquals, phone)

	// a replay from another replica: nothing debited or written twice
	c.Assert(f.deliver(t, "evt_growth_member_replay", resp.GrowthChargeResponse), qt.Equals, http.StatusOK)
	c.Assert(processPaidCents(c, f.org, f.pid), qt.Equals, f.paid+due)
	c.Assert(growthOp(c, resp.OperationID).Result.Debited, qt.HasLen, 1)

	// the checkout reports the member it paid for
	stubStripeSessions(t, f.org, resp.Payment.SessionID)
	got := requestAndParse[CheckoutSessionResponse](t, http.MethodGet, f.token, nil,
		"wallet", "checkout", resp.Payment.SessionID)
	c.Assert(got.Operation.Status, qt.Equals, string(db.GrowthOpApplied))
	c.Assert(got.Operation.ID, qt.Equals, resp.OperationID)
	c.Assert(got.Operation.Result.MemberID, qt.Equals, resp.ID)
}

// TestChargedGroupAndCensusCheckout (AC5, AC21): a group addition and a process census addition
// each go to a checkout and are applied by its webhook, the census one with its resize job. A
// group update that would also remove members cannot wait on a checkout.
func TestChargedGroupAndCensusCheckout(t *testing.T) {
	c := qt.New(t)
	f := newGrowthCheckoutFixture(t, "growthgroup12345")
	// the auto group's process ended, so new members cost nothing there
	endProcess(c, f.pid)
	// postOrgMembers lists every member of the organization: keep only the two new ones
	extra := slices.DeleteFunc(memberIDs(postOrgMembers(t, f.token, f.org, newOrgMembers(2)...)),
		func(id string) bool { return slices.Contains(f.ids, id) })
	c.Assert(extra, qt.HasLen, 2)

	group := postGroup(t, f.token, f.org, f.ids[:5]...)
	groupPid := publishPaidGrowthProcess(t, f.token, f.org, f.ids[:5],
		growthProcess{census: &apicommon.CensusSpec{GroupID: group.ID}})
	groupPaid := processPaidCents(c, f.org, groupPid)

	apiErr := requestAndExpectError(t, http.MethodPut, f.token, &apicommon.UpdateOrganizationMemberGroupsRequest{
		AddMembers: f.ids[5:], RemoveMembers: f.ids[:1], Charge: &apicommon.GrowthChargeRequest{},
	}, "organizations", f.org.String(), "groups", group.ID)
	c.Assert(apiErr.Code, qt.Equals, errors.ErrInvalidData.Code)

	groupResp := requestAndParseWithAssertCode[apicommon.UpdateOrganizationMemberGroupResponse](http.StatusAccepted, t,
		http.MethodPut, f.token, &apicommon.UpdateOrganizationMemberGroupsRequest{
			AddMembers: f.ids[5:], Charge: &apicommon.GrowthChargeRequest{},
		}, "organizations", f.org.String(), "groups", group.ID)
	c.Assert(groupResp.Payment, qt.Not(qt.IsNil))
	c.Assert(f.deliver(t, "evt_growth_group", groupResp.GrowthChargeResponse), qt.Equals, http.StatusOK)
	op := growthOp(c, groupResp.OperationID)
	c.Assert(op.Status, qt.Equals, db.GrowthOpApplied, qt.Commentf("refusal: %+v, error: %s", op.Refusal, op.LastError))
	c.Assert(op.Result.CensusJobIDs, qt.Not(qt.HasLen), 0)
	c.Assert(processPaidCents(c, f.org, groupPid), qt.Equals, groupPaid+growthCents(t, growthTierEnd)-growthCents(t, 5))

	listPid := publishPaidGrowthProcess(t, f.token, f.org, f.ids,
		growthProcess{census: &apicommon.CensusSpec{MemberIDs: f.ids}})
	listPaid := processPaidCents(c, f.org, listPid)
	censusResp := requestAndParseWithAssertCode[apicommon.UpdateProcessCensusResponse](http.StatusAccepted, t,
		http.MethodPut, f.token, &apicommon.AddCensusParticipantsRequest{
			MemberIDs: extra, Charge: &apicommon.GrowthChargeRequest{},
		}, "processes", listPid, "census")
	c.Assert(censusResp.Payment, qt.Not(qt.IsNil))
	c.Assert(censusResp.JobID, qt.Equals, "")
	c.Assert(f.deliver(t, "evt_growth_census", censusResp.GrowthChargeResponse), qt.Equals, http.StatusOK)
	op = growthOp(c, censusResp.OperationID)
	c.Assert(op.Status, qt.Equals, db.GrowthOpApplied, qt.Commentf("refusal: %+v, error: %s", op.Refusal, op.LastError))
	c.Assert(op.Result.Added, qt.Equals, 2)
	c.Assert(op.Result.CensusJobIDs, qt.HasLen, 1)
	c.Assert(pollJob(t, op.Result.CensusJobIDs[0]).Status, qt.Equals, db.JobStatusCompleted)
	c.Assert(processPaidCents(c, f.org, listPid), qt.Equals, listPaid+growthCents(t, growthTierEnd+2)-growthCents(t, growthTierEnd))
}

// TestGrowthCheckoutPriceMovedIsRefused (AC8): the process paid a different amount by the time the
// webhook runs, so the agreed bill no longer holds: refused with 40177, the credit kept and nothing
// written.
func TestGrowthCheckoutPriceMovedIsRefused(t *testing.T) {
	c := qt.New(t)
	f := newGrowthCheckoutFixture(t, "growthmoved12345")
	resp := f.createMember(t, newOrgMember())

	vp, err := testDB.VotingProcess(objectID(c, f.pid))
	c.Assert(err, qt.IsNil)
	org, err := testDB.Organization(f.org)
	c.Assert(err, qt.IsNil)
	fundWallet(t, f.org, 1)
	from := f.paid
	_, err = testAPI.chargeProcessWallet(processCharge{
		vp: vp, org: org, quote: pricing.Quote{TotalCents: f.paid + 1}, fromCents: &from,
	})
	c.Assert(err, qt.IsNil)

	c.Assert(f.deliver(t, "evt_growth_moved", resp.GrowthChargeResponse), qt.Equals, http.StatusOK)
	op := growthOp(c, resp.OperationID)
	c.Assert(op.Status, qt.Equals, db.GrowthOpRefused)
	c.Assert(op.Refusal.Code, qt.Equals, errors.ErrPaymentSessionConflict.Code)
	c.Assert(op.Member, qt.IsNil)
	c.Assert(walletCents(c, f.org), qt.Equals, resp.Payment.AmountCents)
	_, err = testDB.OrgMember(f.org, resp.ID)
	c.Assert(err, qt.ErrorIs, db.ErrNotFound)
}

// TestGrowthCheckoutLostAdmin (AC9, apply): the requester lost Admin before the webhook: refused,
// nothing debited or written.
func TestGrowthCheckoutLostAdmin(t *testing.T) {
	c := qt.New(t)
	f := newGrowthCheckoutFixture(t, "growthdemoted123")
	resp := f.createMember(t, newOrgMember())

	user, err := testDB.UserByEmail(growthOp(c, resp.OperationID).RequestedBy)
	c.Assert(err, qt.IsNil)
	for i := range user.Organizations {
		if user.Organizations[i].Address == f.org {
			user.Organizations[i].Role = db.ManagerRole
		}
	}
	_, err = testDB.SetUser(user)
	c.Assert(err, qt.IsNil)

	c.Assert(f.deliver(t, "evt_growth_demoted", resp.GrowthChargeResponse), qt.Equals, http.StatusOK)
	op := growthOp(c, resp.OperationID)
	c.Assert(op.Status, qt.Equals, db.GrowthOpRefused)
	c.Assert(op.Refusal.Code, qt.Equals, errors.ErrUnauthorized.Code)
	c.Assert(processPaidCents(c, f.org, f.pid), qt.Equals, f.paid)
	c.Assert(walletCents(c, f.org), qt.Equals, resp.Payment.AmountCents)
}

// TestGrowthCheckoutExpired (AC10): an expired checkout drops its op and clears the member; a newer
// checkout drops the older pending one; an expiry after the op applied changes nothing.
func TestGrowthCheckoutExpired(t *testing.T) {
	c := qt.New(t)
	f := newGrowthCheckoutFixture(t, "growthexpired123")
	first := f.createMember(t, newOrgMember())
	second := f.createMember(t, newOrgMember())
	c.Assert(growthOp(c, first.OperationID).Status, qt.Equals, db.GrowthOpDropped)
	c.Assert(f.fake.expireCalls, qt.DeepEquals, []string{first.Payment.SessionID}) // expired once

	c.Assert(postSignedStripeEvent(t, testWebhookSecret, "evt_growth_expired", "checkout.session.expired",
		f.session(second.GrowthChargeResponse, "unpaid")), qt.Equals, http.StatusOK)
	op := growthOp(c, second.OperationID)
	c.Assert(op.Status, qt.Equals, db.GrowthOpDropped)
	c.Assert(op.Member, qt.IsNil)

	third := f.createMember(t, newOrgMember())
	c.Assert(f.deliver(t, "evt_growth_applied", third.GrowthChargeResponse), qt.Equals, http.StatusOK)
	c.Assert(postSignedStripeEvent(t, testWebhookSecret, "evt_growth_late_expiry", "checkout.session.expired",
		f.session(third.GrowthChargeResponse, "unpaid")), qt.Equals, http.StatusOK)
	c.Assert(growthOp(c, third.OperationID).Status, qt.Equals, db.GrowthOpApplied)
}

// TestGrowthCheckoutKeepsACompletedOne: a newer checkout does not drop an older op whose checkout
// completed with its payment still clearing, so the delayed payment still applies it.
func TestGrowthCheckoutKeepsACompletedOne(t *testing.T) {
	c := qt.New(t)
	f := newGrowthCheckoutFixture(t, "growthclearing12")
	first := f.createMember(t, newOrgMember())
	f.fake.setSessionStatus(first.Payment.SessionID, stripe.SessionStatusComplete)
	second := f.createMember(t, newOrgMember())
	c.Assert(growthOp(c, first.OperationID).Status, qt.Equals, db.GrowthOpPending)
	c.Assert(f.fake.expired, qt.Not(qt.Contains), first.Payment.SessionID)
	c.Assert(growthOp(c, second.OperationID).Status, qt.Equals, db.GrowthOpPending)

	c.Assert(postSignedStripeEvent(t, testWebhookSecret, "evt_growth_clearing", "checkout.session.async_payment_succeeded",
		f.session(first.GrowthChargeResponse, "paid")), qt.Equals, http.StatusOK)
	op := growthOp(c, first.OperationID)
	c.Assert(op.Status, qt.Equals, db.GrowthOpApplied, qt.Commentf("refusal: %+v, error: %s", op.Refusal, op.LastError))
}

// TestGrowthCheckoutReplacedExpireFails: a newer checkout keeps the older op whose open checkout it
// cannot expire, and drops the one Stripe already expired, without expiring it again.
func TestGrowthCheckoutReplacedExpireFails(t *testing.T) {
	c := qt.New(t)
	f := newGrowthCheckoutFixture(t, "growthexpirefail")
	first := f.createMember(t, newOrgMember())
	f.fake.expireErr = fmt.Errorf("stripe unreachable")
	second := f.createMember(t, newOrgMember())
	f.fake.expireErr = nil
	c.Assert(growthOp(c, first.OperationID).Status, qt.Equals, db.GrowthOpPending)
	c.Assert(growthOp(c, second.OperationID).Status, qt.Equals, db.GrowthOpPending)

	// both stay payable until a third replaces them; Stripe already expired the second on its own
	f.fake.setSessionStatus(second.Payment.SessionID, stripe.SessionStatusExpired)
	third := f.createMember(t, newOrgMember())
	c.Assert(growthOp(c, first.OperationID).Status, qt.Equals, db.GrowthOpDropped)
	c.Assert(growthOp(c, second.OperationID).Status, qt.Equals, db.GrowthOpDropped)
	c.Assert(growthOp(c, third.OperationID).Status, qt.Equals, db.GrowthOpPending)
	c.Assert(f.fake.expired, qt.DeepEquals, []string{first.Payment.SessionID})
	// the failed try, then one call per replaced session
	c.Assert(f.fake.expireCalls, qt.DeepEquals,
		[]string{first.Payment.SessionID, first.Payment.SessionID, second.Payment.SessionID})
}

// TestGrowthCheckoutRetriesAfterAFailedDebit (AC6, AC15): a member reaching two processes, and a
// delivery that fails right after the first debit. The redelivery debits the second process only,
// writes the member once, and reports both debits.
func TestGrowthCheckoutRetriesAfterAFailedDebit(t *testing.T) {
	c := qt.New(t)
	f := newGrowthCheckoutFixture(t, "growthretry12345")
	second := publishPaidGrowthProcess(t, f.token, f.org, f.ids, growthProcess{})
	due := oneVoterCents(t)
	resp := f.createMember(t, newOrgMember())
	c.Assert(growthOp(c, resp.OperationID).Bill, qt.HasLen, 2)

	failed := false
	moneyStepHook = func(s moneyStep, _ bson.ObjectID) error {
		if s == moneyStepCache && !failed {
			failed = true
			return fmt.Errorf("simulated crash after the first debit")
		}
		return nil
	}
	t.Cleanup(func() { moneyStepHook = nil })

	c.Assert(f.deliver(t, "evt_growth_retry", resp.GrowthChargeResponse), qt.Equals, http.StatusInternalServerError)
	op := growthOp(c, resp.OperationID)
	c.Assert(op.LastError, qt.Not(qt.Equals), "")
	c.Assert(op.Result.Debited, qt.HasLen, 1)

	c.Assert(f.deliver(t, "evt_growth_retry", resp.GrowthChargeResponse), qt.Equals, http.StatusOK)
	op = growthOp(c, resp.OperationID)
	c.Assert(op.Status, qt.Equals, db.GrowthOpApplied)
	c.Assert(op.Result.Debited, qt.HasLen, 2)
	c.Assert(processPaidCents(c, f.org, f.pid), qt.Equals, f.paid+due)
	c.Assert(processPaidCents(c, f.org, second), qt.Equals, f.paid+due)
	c.Assert(walletCents(c, f.org), qt.Equals, resp.Payment.AmountCents-2*due)
}

// TestGrowthCheckoutRetriesAfterAFailedPropagation: a resize job that cannot be stored leaves the op
// applying, with its member kept for the redelivery, which finishes the census write.
func TestGrowthCheckoutRetriesAfterAFailedPropagation(t *testing.T) {
	c := qt.New(t)
	f := newGrowthCheckoutFixture(t, "growthpropag1234")
	resp := f.createMember(t, newOrgMember())

	// while this validator is on, inserting a census resize job fails, so enqueueSetProcessCensus does;
	// "moderate" leaves updates to the resize jobs other tests already stored alone
	database := testDB.DBClient.Database(testDBName)
	setValidator := func(validator bson.M, level string) {
		c.Assert(database.RunCommand(context.Background(), bson.D{
			{Key: "collMod", Value: "jobs"},
			{Key: "validator", Value: validator},
			{Key: "validationLevel", Value: level},
		}).Err(), qt.IsNil)
	}
	setValidator(bson.M{"type": bson.M{"$ne": db.JobTypeSetProcessCensus}}, "moderate")
	t.Cleanup(func() { setValidator(bson.M{}, "strict") })
	c.Assert(f.deliver(t, "evt_growth_propagation", resp.GrowthChargeResponse), qt.Equals, http.StatusInternalServerError)
	op := growthOp(c, resp.OperationID)
	c.Assert(op.Status, qt.Equals, db.GrowthOpApplying)
	c.Assert(op.LastError, qt.Not(qt.Equals), "")
	c.Assert(op.Member, qt.Not(qt.IsNil))

	setValidator(bson.M{}, "strict")
	c.Assert(f.deliver(t, "evt_growth_propagation", resp.GrowthChargeResponse), qt.Equals, http.StatusOK)
	op = growthOp(c, resp.OperationID)
	c.Assert(op.Status, qt.Equals, db.GrowthOpApplied, qt.Commentf("refusal: %+v, error: %s", op.Refusal, op.LastError))
	c.Assert(op.Result.CensusJobIDs, qt.HasLen, 1)
	c.Assert(op.Result.Debited, qt.HasLen, 1)
}

// TestGrowthCheckoutRetriesAfterAFailedResizePricing: a pricing read failing after the debit
// leaves the op applying, member kept; the redelivery resizes without debiting again.
func TestGrowthCheckoutRetriesAfterAFailedResizePricing(t *testing.T) {
	c := qt.New(t)
	f := newGrowthCheckoutFixture(t, "growthresize1234")
	due := oneVoterCents(t)
	resp := f.createMember(t, newOrgMember())

	pid := objectID(c, f.pid)
	payments := testDB.DBClient.Database(testDBName).Collection("processPayments")
	// after the debit, a string field of the payment row stops decoding: the resize pricing read fails
	moneyStepHook = func(s moneyStep, id bson.ObjectID) error {
		if s != moneyStepCache || id != pid {
			return nil
		}
		_, err := payments.UpdateOne(context.Background(), bson.M{"_id": pid},
			bson.M{"$set": bson.M{"requestedBy": 1}})
		return err
	}
	t.Cleanup(func() { moneyStepHook = nil })

	c.Assert(f.deliver(t, "evt_growth_resize_pricing", resp.GrowthChargeResponse),
		qt.Equals, http.StatusInternalServerError)
	op := growthOp(c, resp.OperationID)
	c.Assert(op.Status, qt.Equals, db.GrowthOpApplying)
	c.Assert(op.LastError, qt.Not(qt.Equals), "")
	c.Assert(op.Member, qt.Not(qt.IsNil))
	c.Assert(op.Result.Debited, qt.HasLen, 1)

	moneyStepHook = nil
	_, err := payments.UpdateOne(context.Background(), bson.M{"_id": pid},
		bson.M{"$unset": bson.M{"requestedBy": ""}})
	c.Assert(err, qt.IsNil)
	c.Assert(f.deliver(t, "evt_growth_resize_pricing", resp.GrowthChargeResponse), qt.Equals, http.StatusOK)
	op = growthOp(c, resp.OperationID)
	c.Assert(op.Status, qt.Equals, db.GrowthOpApplied, qt.Commentf("refusal: %+v, error: %s", op.Refusal, op.LastError))
	c.Assert(op.Result.CensusJobIDs, qt.HasLen, 1)
	c.Assert(op.Result.Debited, qt.HasLen, 1)
	c.Assert(processPaidCents(c, f.org, f.pid), qt.Equals, f.paid+due)
	c.Assert(walletCents(c, f.org), qt.Equals, resp.Payment.AmountCents-due)
}

// TestGrowthTopUpOfAnotherWalletOrSessionIsIgnored: a paid session that credited another wallet, or
// is not the one the op is bound to, never runs the op; the credit stays where it landed.
func TestGrowthTopUpOfAnotherWalletOrSessionIsIgnored(t *testing.T) {
	c := qt.New(t)
	f := newGrowthCheckoutFixture(t, "growthforeign123")
	resp := f.createMember(t, newOrgMember())
	other := testCreateOrganization(t, f.token)
	for sessionID, org := range map[string]common.Address{"cs_other_wallet": other, "cs_other_session": f.org} {
		session := checkoutSessionObject(sessionID, "paid", resp.Payment.AmountCents, map[string]string{
			stripe.MetadataKeyWalletTopUpOrg: org.String(), stripe.MetadataKeyGrowthOpID: resp.OperationID,
		})
		c.Assert(postSignedStripeEvent(t, testWebhookSecret, "evt_"+sessionID, "checkout.session.completed", session),
			qt.Equals, http.StatusOK)
		c.Assert(walletCents(c, org), qt.Equals, resp.Payment.AmountCents)
	}
	op := growthOp(c, resp.OperationID)
	c.Assert(op.Status, qt.Equals, db.GrowthOpPending)
	c.Assert(op.SessionID, qt.Equals, resp.Payment.SessionID)
	c.Assert(processPaidCents(c, f.org, f.pid), qt.Equals, f.paid)
	_, err := testDB.OrgMember(f.org, resp.ID)
	c.Assert(err, qt.ErrorIs, db.ErrNotFound)
}

// TestGrowthCheckoutClaim (AC16): a delivery meeting a fresh claim answers 500 and changes nothing;
// one meeting a claim older than db.GrowthOpClaimStaleAfter takes it over and applies.
func TestGrowthCheckoutClaim(t *testing.T) {
	c := qt.New(t)
	f := newGrowthCheckoutFixture(t, "growthclaim12345")
	resp := f.createMember(t, newOrgMember())
	opID := objectID(c, resp.OperationID)

	_, claimed, err := testDB.ClaimCensusGrowthOp(opID, time.Now())
	c.Assert(err, qt.IsNil)
	c.Assert(claimed, qt.IsTrue)
	c.Assert(f.deliver(t, "evt_growth_claim", resp.GrowthChargeResponse), qt.Equals, http.StatusInternalServerError)
	c.Assert(processPaidCents(c, f.org, f.pid), qt.Equals, f.paid)

	// the holder crashed: its claim goes stale
	c.Assert(testDB.ReleaseCensusGrowthOp(opID, ""), qt.IsNil)
	_, claimed, err = testDB.ClaimCensusGrowthOp(opID, time.Now().Add(-db.GrowthOpClaimStaleAfter-time.Minute))
	c.Assert(err, qt.IsNil)
	c.Assert(claimed, qt.IsTrue)
	c.Assert(f.deliver(t, "evt_growth_claim", resp.GrowthChargeResponse), qt.Equals, http.StatusOK)
	c.Assert(growthOp(c, resp.OperationID).Status, qt.Equals, db.GrowthOpApplied)
}

// TestChargeWithAPIKeyNeverOpensACheckout (AC13): a key of an organization paying for itself, with a
// short wallet, gets the 402 a write without charge gets: no checkout, no op, no member.
func TestChargeWithAPIKeyNeverOpensACheckout(t *testing.T) {
	c := qt.New(t)
	f := newGrowthCheckoutFixture(t, "growthkeyshort12")
	org, err := testDB.Organization(f.org)
	c.Assert(err, qt.IsNil)
	org.Integrator = true
	c.Assert(testDB.SetOrganization(org), qt.IsNil)
	key := newIntegratorAPIKey(t, f.token, f.org, ScopeMembersWrite, ScopeVotingWrite)

	apiErr := requestAndExpectError(t, http.MethodPut, key, withCharge(newOrgMember()),
		organizationMembersURL(f.org.String()))
	c.Assert(apiErr.Code, qt.Equals, errors.ErrPaymentRequired.Code)
	c.Assert(f.fake.created, qt.HasLen, 0)
	user := requestAndParse[apicommon.UserInfo](t, http.MethodGet, f.token, nil, usersMeEndpoint)
	pending, err := testDB.DropPendingCensusGrowthOps(db.DropPendingParams{
		Org: f.org, RequestedBy: user.Email, Kind: db.GrowthOpMemberCreate,
	})
	c.Assert(err, qt.IsNil)
	c.Assert(pending, qt.HasLen, 0)
	c.Assert(processPaidCents(c, f.org, f.pid), qt.Equals, f.paid)
}

// TestAgreedGrowthLines (AC8): apply debits only what the op agreed: a new process, a moved base, a
// higher target or a higher total is refused; a lower target or a covered line is not.
func TestAgreedGrowthLines(t *testing.T) {
	c := qt.New(t)
	p1, p2 := bson.NewObjectID(), bson.NewObjectID()
	op := &db.CensusGrowthOp{DueCents: 100, Bill: []db.GrowthOpCharge{
		{ProcessID: p1, FromCents: 500, TargetCents: 566, DueCents: 66},
		{ProcessID: p2, FromCents: 0, TargetCents: 34, DueCents: 34},
	}}
	bill := func(lines ...growthBillLine) growthBill {
		b := growthBill{Lines: lines}
		for i := range lines {
			b.Lines[i].DueCents = lines[i].TargetCents - lines[i].FromCents
			b.TotalDueCents += b.Lines[i].DueCents
		}
		return b
	}
	for _, agreed := range []growthBill{
		bill(growthBillLine{ProcessID: p1, FromCents: 500, TargetCents: 566}, growthBillLine{ProcessID: p2, TargetCents: 34}),
		bill(growthBillLine{ProcessID: p1, FromCents: 500, TargetCents: 533}),
		bill(),
	} {
		got, err := agreedGrowthLines(op, agreed)
		c.Assert(err, qt.IsNil)
		c.Assert(got.TotalDueCents, qt.Equals, agreed.TotalDueCents)
	}
	for _, moved := range []growthBill{
		bill(growthBillLine{ProcessID: bson.NewObjectID(), TargetCents: 1}),
		bill(growthBillLine{ProcessID: p1, FromCents: 501, TargetCents: 566}),
		bill(growthBillLine{ProcessID: p1, FromCents: 500, TargetCents: 567}),
	} {
		_, err := agreedGrowthLines(op, moved)
		c.Assert(err, qt.ErrorIs, errors.ErrPaymentSessionConflict)
	}
	op.DueCents = 99
	_, err := agreedGrowthLines(op, bill(growthBillLine{ProcessID: p1, FromCents: 500, TargetCents: 566},
		growthBillLine{ProcessID: p2, TargetCents: 34}))
	c.Assert(err, qt.ErrorIs, errors.ErrPaymentSessionConflict)
}

// TestGrowthCheckoutReplacedWhileOpening: a second charged request of the same kind runs whole while
// the first is opening its checkout. The second stays pending and payable; the first answers 409 and
// its session is expired, so it can never be paid for a dropped op.
func TestGrowthCheckoutReplacedWhileOpening(t *testing.T) {
	c := qt.New(t)
	f := newGrowthCheckoutFixture(t, "growthreplaced12")
	var raced atomic.Bool
	var newerBody []byte
	newerCode := 0
	// an atomic flag, not sync.Once: the inner request calls createFn again from another goroutine
	f.fake.createFn = func() {
		if raced.Swap(true) {
			return
		}
		newerBody, newerCode = testRequest(t, http.MethodPut, f.token, withCharge(newOrgMember()),
			organizationMembersURL(f.org.String()))
	}
	olderBody, olderCode := testRequest(t, http.MethodPut, f.token, withCharge(newOrgMember()),
		organizationMembersURL(f.org.String()))

	c.Assert(newerCode, qt.Equals, http.StatusAccepted)
	var newer apicommon.UpsertOrgMemberResponse
	c.Assert(json.Unmarshal(newerBody, &newer), qt.IsNil)
	c.Assert(newer.Payment, qt.Not(qt.IsNil))
	c.Assert(olderCode, qt.Equals, http.StatusConflict)
	var older errors.Error
	c.Assert(json.Unmarshal(olderBody, &older), qt.IsNil)
	c.Assert(older.Code, qt.Equals, errors.ErrDuplicateConflict.Code)

	op := growthOp(c, newer.OperationID)
	c.Assert(op.Status, qt.Equals, db.GrowthOpPending)
	c.Assert(op.SessionID, qt.Equals, newer.Payment.SessionID)
	c.Assert(f.fake.expired, qt.HasLen, 1)
	c.Assert(f.fake.expired, qt.Not(qt.Contains), newer.Payment.SessionID)
	user := requestAndParse[apicommon.UserInfo](t, http.MethodGet, f.token, nil, usersMeEndpoint)
	pending, err := testDB.DropPendingCensusGrowthOps(db.DropPendingParams{
		Org: f.org, RequestedBy: user.Email, Kind: db.GrowthOpMemberCreate,
	})
	c.Assert(err, qt.IsNil)
	c.Assert(pending, qt.HasLen, 1)
	c.Assert(pending[0].ID, qt.Equals, op.ID)
	members, err := testDB.CountOrgMembers(f.org)
	c.Assert(err, qt.IsNil)
	c.Assert(members, qt.Equals, int64(len(f.ids)))
}

// TestGrowthCheckoutOpenFails: a checkout Stripe cannot open discards its own op and writes nothing,
// and the user's earlier checkout stays pending and payable.
func TestGrowthCheckoutOpenFails(t *testing.T) {
	c := qt.New(t)
	f := newGrowthCheckoutFixture(t, "growthopenfail12")
	first := f.createMember(t, newOrgMember())

	f.fake.createErr = fmt.Errorf("stripe unreachable")
	apiErr := requestAndExpectError(t, http.MethodPut, f.token, withCharge(newOrgMember()),
		organizationMembersURL(f.org.String()))
	c.Assert(apiErr.Code, qt.Equals, errors.ErrStripeError.Code)
	members, err := testDB.CountOrgMembers(f.org)
	c.Assert(err, qt.IsNil)
	c.Assert(members, qt.Equals, int64(len(f.ids)))
	c.Assert(f.fake.expired, qt.Not(qt.Contains), first.Payment.SessionID)

	user := requestAndParse[apicommon.UserInfo](t, http.MethodGet, f.token, nil, usersMeEndpoint)
	pending, err := testDB.DropPendingCensusGrowthOps(db.DropPendingParams{
		Org: f.org, RequestedBy: user.Email, Kind: db.GrowthOpMemberCreate,
	})
	c.Assert(err, qt.IsNil)
	c.Assert(pending, qt.HasLen, 1)
	c.Assert(pending[0].ID.Hex(), qt.Equals, first.OperationID)
}

// TestGrowthCheckoutRequesterGone (AC9, apply): the requester no longer exists at the webhook: refused,
// the credit kept in the wallet and nothing written.
func TestGrowthCheckoutRequesterGone(t *testing.T) {
	c := qt.New(t)
	f := newGrowthCheckoutFixture(t, "growthgone123456")
	resp := f.createMember(t, newOrgMember())

	user, err := testDB.UserByEmail(growthOp(c, resp.OperationID).RequestedBy)
	c.Assert(err, qt.IsNil)
	c.Assert(testDB.DelUser(user), qt.IsNil)

	c.Assert(f.deliver(t, "evt_growth_gone", resp.GrowthChargeResponse), qt.Equals, http.StatusOK)
	op := growthOp(c, resp.OperationID)
	c.Assert(op.Status, qt.Equals, db.GrowthOpRefused)
	c.Assert(op.Refusal.Code, qt.Equals, errors.ErrUnauthorized.Code)
	c.Assert(op.Member, qt.IsNil)
	c.Assert(processPaidCents(c, f.org, f.pid), qt.Equals, f.paid)
	c.Assert(walletCents(c, f.org), qt.Equals, resp.Payment.AmountCents)
	_, err = testDB.OrgMember(f.org, resp.ID)
	c.Assert(err, qt.ErrorIs, db.ErrNotFound)
}
