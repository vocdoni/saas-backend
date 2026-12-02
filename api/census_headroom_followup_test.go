package api

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	qt "github.com/frankban/quicktest"
	"github.com/vocdoni/saas-backend/api/apicommon"
	"github.com/vocdoni/saas-backend/db"
	"github.com/vocdoni/saas-backend/errors"
	"github.com/vocdoni/saas-backend/pricing"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// headroomFixture is the #908 setup: a paid process published on the organization's auto group,
// so a member added through the memberbase grows its census past what it paid.
type headroomFixture struct {
	token string
	org   common.Address
	pid   string
	oid   bson.ObjectID
	paid  pricing.Cents
	fake  *fakePaymentGW
}

// newHeadroomFixture publishes a process on the auto group of growthTierEnd members, paid for
// exactly that many voters, with an empty wallet.
func newHeadroomFixture(t *testing.T, password string) headroomFixture {
	t.Helper()
	c := qt.New(t)
	fake := installFakePaymentGW(t)
	installStripeWebhookService(t)
	token := testCreateUser(t, password)
	org := testCreateProvisionedOrganization(t, token)
	ids := memberIDs(postOrgMembers(t, token, org, newOrgMembers(growthTierEnd)...))
	autoGroup, err := testDB.AutoMemberGroup(org)
	c.Assert(err, qt.IsNil)
	req := newVotingProcessRequest(org, ids)
	req.StartDate = "" // takes votes at once
	req.Questions = req.Questions[:1]
	req.Census = apicommon.CensusSpec{
		AuthFields: db.OrgMemberAuthFields{db.OrgMemberAuthFieldsMemberNumber},
		GroupID:    autoGroup.ID.Hex(),
	}
	pid := requestAndParse[apicommon.CreateVotingProcessResponse](
		t, http.MethodPost, token, req, processesCreateEndpoint).ProcessID
	paid := markProcessPaid(t, pid)
	job := enqueueAndPollJob(t, http.MethodPost, token, nil, "processes", pid, "publish")
	c.Assert(job.Status, qt.Equals, db.JobStatusCompleted, qt.Commentf("publish job error: %s", job.Errors))
	return headroomFixture{token: token, org: org, pid: pid, oid: objectID(c, pid), paid: paid, fake: fake}
}

// headroomCheckout is a census/checkout that opened a top-up, and the session its webhook carries.
type headroomCheckout struct {
	apicommon.ProcessCheckoutResponse
	session map[string]any
}

// checkout buys headroom up to censusSize, which the empty wallet cannot cover.
func (f headroomFixture) checkout(t *testing.T, censusSize int64) headroomCheckout {
	t.Helper()
	resp := requestAndParse[apicommon.ProcessCheckoutResponse](t, http.MethodPost, f.token,
		&apicommon.ProcessCensusCheckoutRequest{CensusSize: censusSize, ReturnURL: "https://example.com/r"},
		"processes", f.pid, "census", "checkout")
	qt.Assert(t, resp.SessionID, qt.Not(qt.Equals), "")
	metadata := f.fake.created[len(f.fake.created)-1].Metadata
	return headroomCheckout{resp, checkoutSessionObject(resp.SessionID, "paid", resp.AmountCents, metadata)}
}

// deliver posts the paid webhook of the checkout and returns its status code.
func (headroomFixture) deliver(t *testing.T, eventID string, h headroomCheckout) int {
	t.Helper()
	return postSignedStripeEvent(t, testWebhookSecret, eventID, "checkout.session.completed", h.session)
}

// paidCents is what the process has paid now.
func (f headroomFixture) paidCents(c *qt.C) pricing.Cents {
	paid, err := testAPI.processPaidState(f.oid, f.org)
	c.Assert(err, qt.IsNil)
	return paid.cents()
}

// followUp is the outcome recorded on the top-up's ledger row.
func (f headroomFixture) followUp(c *qt.C, sessionID string) *db.TopUpFollowUp {
	entry, err := testDB.WalletEntry(f.org, sessionID)
	c.Assert(err, qt.IsNil)
	return entry.FollowUp
}

// growthRefusal adds n members through the bulk import and returns its 402.
func (f headroomFixture) growthRefusal(t *testing.T, n int) censusGrowthRefusal {
	t.Helper()
	return requestAndParseWithAssertCode[censusGrowthRefusal](http.StatusPaymentRequired, t, http.MethodPost,
		f.token, &apicommon.AddMembersRequest{Members: newOrgMembers(n)}, organizationMembersURL(f.org.String()))
}

// TestHeadroomTopUpDebitsOnFirstDelivery reproduces #908: one member added through the memberbase
// is refused, the 402's census size is bought by card, and the first webhook delivery debits the
// headroom. The retried member add then lands with no second checkout.
func TestHeadroomTopUpDebitsOnFirstDelivery(t *testing.T) {
	c := qt.New(t)
	f := newHeadroomFixture(t, "headroom908first")
	member := newOrgMember()
	apiErr := putOrgMemberAndExpectError(t, f.token, f.org, member)
	c.Assert(apiErr.Code, qt.Equals, errors.ErrPaymentRequired.Code)
	refusal := f.growthRefusal(t, 1)
	c.Assert(refusal.Data.CensusSize, qt.Equals, int64(growthTierEnd+1))

	h := f.checkout(t, refusal.Data.CensusSize)
	c.Assert(f.deliver(t, "evt_908_first", h), qt.Equals, http.StatusOK)
	c.Assert(f.paidCents(c), qt.Equals, f.paid+refusal.Data.DueCents)
	c.Assert(f.followUp(c, h.SessionID), qt.DeepEquals,
		&db.TopUpFollowUp{Status: db.GrowthOpApplied, DebitedCents: refusal.Data.DueCents})

	checkouts := len(f.fake.created)
	putOrgMember(t, f.token, f.org, member)
	c.Assert(f.fake.created, qt.HasLen, checkouts)

	// a replay debits nothing and leaves the recorded outcome
	c.Assert(f.deliver(t, "evt_908_first_replay", h), qt.Equals, http.StatusOK)
	c.Assert(f.followUp(c, h.SessionID).DebitedCents, qt.Equals, refusal.Data.DueCents)
}

// TestHeadroomTopUpEnvelopeMovedIsRefused: the envelope moved before the webhook (another headroom
// purchase from the wallet), so the session's base no longer holds. A genuine race: the credit
// stays and the refusal says why.
func TestHeadroomTopUpEnvelopeMovedIsRefused(t *testing.T) {
	c := qt.New(t)
	f := newHeadroomFixture(t, "headroom908envelope")
	refusal := f.growthRefusal(t, 1)
	h := f.checkout(t, refusal.Data.CensusSize)

	vp, err := testDB.VotingProcess(f.oid)
	c.Assert(err, qt.IsNil)
	org, err := testDB.Organization(f.org)
	c.Assert(err, qt.IsNil)
	fundWallet(t, f.org, 33)
	from := f.paid
	_, err = testAPI.chargeProcessWallet(processCharge{
		vp: vp, org: org, quote: pricing.Quote{TotalCents: f.paid + 33}, fromCents: &from,
	})
	c.Assert(err, qt.IsNil)

	c.Assert(f.deliver(t, "evt_908_envelope", h), qt.Equals, http.StatusOK)
	c.Assert(f.paidCents(c), qt.Equals, f.paid+33)
	got := f.followUp(c, h.SessionID)
	c.Assert(got.Status, qt.Equals, db.GrowthOpRefused)
	c.Assert(got.Refusal.Code, qt.Equals, errors.ErrPaymentSessionConflict.Code)
	wallet, err := testDB.Wallet(f.org)
	c.Assert(err, qt.IsNil)
	c.Assert(wallet.BalanceCents, qt.Equals, h.AmountCents)
}

// TestHeadroomTopUpBalanceMovedIsRefused: the wallet was spent elsewhere between the checkout and
// the webhook, so the credit no longer covers the headroom. A genuine race: nothing is debited, and
// the refusal is the wallet-short one.
func TestHeadroomTopUpBalanceMovedIsRefused(t *testing.T) {
	c := qt.New(t)
	f := newHeadroomFixture(t, "headroom908balance")
	refusal := f.growthRefusal(t, 7)
	fundWallet(t, f.org, 200)
	h := f.checkout(t, refusal.Data.CensusSize)
	c.Assert(h.AmountCents, qt.Equals, refusal.Data.DueCents-200)

	// another process spends the 200 the checkout counted on
	c.Assert(testDB.DebitWalletForProcess(db.WalletDebit{
		OrgAddress: f.org, ProcessID: bson.NewObjectID(), ProcessOrgAddress: f.org, AmountCents: 200, PriceCents: 200,
	}), qt.IsNil)

	c.Assert(f.deliver(t, "evt_908_balance", h), qt.Equals, http.StatusOK)
	c.Assert(f.paidCents(c), qt.Equals, f.paid)
	got := f.followUp(c, h.SessionID)
	c.Assert(got.Status, qt.Equals, db.GrowthOpRefused)
	c.Assert(got.Refusal.Code, qt.Equals, errors.ErrPaymentRequired.Code)
}

// TestHeadroomTopUpBusyWalletRedelivers: the first delivery meets a busy wallet lock. It answers
// 500 and records the pending outcome with its error; Stripe's redelivery debits.
func TestHeadroomTopUpBusyWalletRedelivers(t *testing.T) {
	c := qt.New(t)
	f := newHeadroomFixture(t, "headroom908busy")
	refusal := f.growthRefusal(t, 1)
	h := f.checkout(t, refusal.Data.CensusSize)

	shortenOrgTxLockWait(t)
	held, err := testAPI.walletLocks.lockOrBusy(context.Background(), f.org)
	c.Assert(err, qt.IsNil)
	c.Assert(f.deliver(t, "evt_908_busy", h), qt.Equals, http.StatusInternalServerError)
	held.Unlock()
	got := f.followUp(c, h.SessionID)
	c.Assert(got.Status, qt.Equals, db.GrowthOpPending)
	c.Assert(got.LastError, qt.Not(qt.Equals), "")
	c.Assert(f.paidCents(c), qt.Equals, f.paid)

	// Stripe redelivers the same event: it was not marked processed
	c.Assert(f.deliver(t, "evt_908_busy", h), qt.Equals, http.StatusOK)
	c.Assert(f.paidCents(c), qt.Equals, f.paid+refusal.Data.DueCents)
	c.Assert(f.followUp(c, h.SessionID), qt.DeepEquals,
		&db.TopUpFollowUp{Status: db.GrowthOpApplied, DebitedCents: refusal.Data.DueCents})
}

// TestHeadroomTopUpBelowTheRefusedSize: a checkout for less than the 402's census size debits what
// it bought, and the retried growth is refused again for the rest.
func TestHeadroomTopUpBelowTheRefusedSize(t *testing.T) {
	c := qt.New(t)
	f := newHeadroomFixture(t, "headroom908below")
	refusal := f.growthRefusal(t, 7)
	h := f.checkout(t, growthTierEnd+3)
	c.Assert(f.deliver(t, "evt_908_below", h), qt.Equals, http.StatusOK)
	bought := growthCents(t, growthTierEnd+3) - f.paid
	c.Assert(f.followUp(c, h.SessionID), qt.DeepEquals,
		&db.TopUpFollowUp{Status: db.GrowthOpApplied, DebitedCents: bought})

	again := f.growthRefusal(t, 7)
	c.Assert(again.Data.PaidCents, qt.Equals, f.paid+bought)
	c.Assert(again.Data.DueCents, qt.Equals, refusal.Data.DueCents-bought)
}

// TestHeadroomTopUpRecordsAnEarlierDebit: the first delivery debits and fails before recording its
// outcome; the redelivery finds the envelope covered and records that earlier debit, not 0.
func TestHeadroomTopUpRecordsAnEarlierDebit(t *testing.T) {
	c := qt.New(t)
	f := newHeadroomFixture(t, "headroom908lost1")
	refusal := f.growthRefusal(t, 1)
	due := refusal.Data.DueCents
	h := f.checkout(t, refusal.Data.CensusSize)

	failed := false
	moneyStepHook = func(s moneyStep, _ bson.ObjectID) error {
		if s == moneyStepCache && !failed {
			failed = true
			return fmt.Errorf("simulated crash after the debit")
		}
		return nil
	}
	t.Cleanup(func() { moneyStepHook = nil })

	c.Assert(f.deliver(t, "evt_908_lost", h), qt.Equals, http.StatusInternalServerError)
	c.Assert(f.followUp(c, h.SessionID).Status, qt.Equals, db.GrowthOpPending)
	c.Assert(f.paidCents(c), qt.Equals, f.paid+due)

	c.Assert(f.deliver(t, "evt_908_lost", h), qt.Equals, http.StatusOK)
	c.Assert(f.followUp(c, h.SessionID), qt.DeepEquals, &db.TopUpFollowUp{Status: db.GrowthOpApplied, DebitedCents: due})
	c.Assert(f.paidCents(c), qt.Equals, f.paid+due)
	wallet, err := testDB.Wallet(f.org)
	c.Assert(err, qt.IsNil)
	c.Assert(wallet.BalanceCents, qt.Equals, h.AmountCents-due)
}

// TestHeadroomTopUpCoveredByAnotherPurchase: the same size bought from the wallet while the checkout
// was open covers it; the top-up claims no debit and its credit stays in the wallet.
func TestHeadroomTopUpCoveredByAnotherPurchase(t *testing.T) {
	c := qt.New(t)
	f := newHeadroomFixture(t, "headroom908other")
	refusal := f.growthRefusal(t, 1)
	due := refusal.Data.DueCents
	h := f.checkout(t, refusal.Data.CensusSize)

	fundWallet(t, f.org, due)
	bought := requestAndParse[apicommon.ProcessCheckoutResponse](t, http.MethodPost, f.token,
		&apicommon.ProcessCensusCheckoutRequest{CensusSize: refusal.Data.CensusSize, ReturnURL: "https://example.com/r"},
		"processes", f.pid, "census", "checkout")
	c.Assert(bought.AmountCents, qt.Equals, due)
	c.Assert(bought.SessionID, qt.Equals, "")

	c.Assert(f.deliver(t, "evt_908_other", h), qt.Equals, http.StatusOK)
	c.Assert(f.followUp(c, h.SessionID), qt.DeepEquals, &db.TopUpFollowUp{Status: db.GrowthOpApplied, DebitedCents: 0})
	c.Assert(f.paidCents(c), qt.Equals, f.paid+due)
	wallet, err := testDB.Wallet(f.org)
	c.Assert(err, qt.IsNil)
	c.Assert(wallet.BalanceCents, qt.Equals, h.AmountCents)
}
