package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	qt "github.com/frankban/quicktest"
	stripeapi "github.com/stripe/stripe-go/v87"
	"github.com/vocdoni/saas-backend/api/apicommon"
	"github.com/vocdoni/saas-backend/db"
	"github.com/vocdoni/saas-backend/errors"
	"github.com/vocdoni/saas-backend/stripe"
)

// TestGetCheckoutSessionAuthorization pins the ownership rule of
// GET /wallet/checkout/{sessionId}: only an admin of the organization the session was
// created for may read it, and every refusal — another user's session, a session without an
// organization, a session that does not exist — is the same 404, so session existence is
// never revealed.
func TestGetCheckoutSessionAuthorization(t *testing.T) {
	c := qt.New(t)

	adminToken := testCreateUser(t, testPass)
	orgAddress := testCreateOrganization(t, adminToken)
	strangerToken := testCreateUser(t, testPass)

	service := newStripeService(t)
	previous := testAPI.stripeHandlers
	testAPI.stripeHandlers = NewStripeHandlers(service, testDB)
	t.Cleanup(func() { testAPI.stripeHandlers = previous })

	// serve the sessions from a stub Stripe backend: one stamped with the organization
	// address (as CreateCheckoutSession stamps them) and one without any organization
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/checkout/sessions/cs_mine":
			_, _ = w.Write([]byte(`{"id":"cs_mine","object":"checkout.session","status":"complete",` +
				`"payment_status":"paid","customer_details":{"email":"creator@example.com"},` +
				`"metadata":{"wallet_topup_org":"` + orgAddress.String() + `"}}`))
		case "/v1/checkout/sessions/cs_orphan":
			_, _ = w.Write([]byte(`{"id":"cs_orphan","object":"checkout.session","status":"complete",` +
				`"payment_status":"paid"}`))
		case "/v1/checkout/sessions/cs_outage":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"type":"api_error","message":"stripe internal detail"}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"type":"invalid_request_error","code":"resource_missing",` +
				`"message":"No such checkout.session: 'cs_missing'"}}`))
		}
	}))
	t.Cleanup(srv.Close)
	previousBackend := stripeapi.GetBackend(stripeapi.APIBackend)
	stripeapi.SetBackend(stripeapi.APIBackend, stripeapi.GetBackendWithConfig(stripeapi.APIBackend,
		&stripeapi.BackendConfig{URL: stripeapi.String(srv.URL), MaxNetworkRetries: stripeapi.Int64(0)}))
	t.Cleanup(func() { stripeapi.SetBackend(stripeapi.APIBackend, previousBackend) })

	// the organization admin reads the session status, without the org address leaking out
	status := requestAndParse[stripe.CheckoutSessionStatus](
		t, http.MethodGet, adminToken, nil, "wallet", "checkout", "cs_mine")
	c.Assert(status.Status, qt.Equals, "complete")
	c.Assert(status.CustomerEmail, qt.Equals, "creator@example.com")
	c.Assert(status.OrgAddress, qt.Equals, "")

	// another authenticated user is told the session does not exist
	requestAndAssertError(errors.ErrCheckoutSessionNotFound,
		t, http.MethodGet, strangerToken, nil, "wallet", "checkout", "cs_mine")

	// a session with no recorded organization is hidden even from the admin
	requestAndAssertError(errors.ErrCheckoutSessionNotFound,
		t, http.MethodGet, adminToken, nil, "wallet", "checkout", "cs_orphan")

	// a session that does not exist answers with the same error
	requestAndAssertError(errors.ErrCheckoutSessionNotFound,
		t, http.MethodGet, adminToken, nil, "wallet", "checkout", "cs_missing")

	// a Stripe failure other than a missing session is a generic 5xx, without Stripe's message
	outage, outageCode := testRequest(t, http.MethodGet, adminToken, nil, "wallet", "checkout", "cs_outage")
	c.Assert(outageCode, qt.Equals, errors.ErrStripeError.HTTPstatus)
	c.Assert(string(outage), qt.Not(qt.Contains), "stripe internal detail")

	// byte for byte: echoing Stripe's "No such checkout.session" would tell them apart
	foreign, foreignCode := testRequest(t, http.MethodGet, strangerToken, nil, "wallet", "checkout", "cs_mine")
	missing, missingCode := testRequest(t, http.MethodGet, strangerToken, nil, "wallet", "checkout", "cs_missing")
	c.Assert(foreignCode, qt.Equals, http.StatusNotFound)
	c.Assert(missingCode, qt.Equals, http.StatusNotFound)
	c.Assert(string(missing), qt.Equals, string(foreign))

	// no authentication at all is refused before reaching Stripe
	requestAndAssertCode(http.StatusUnauthorized,
		t, http.MethodGet, "", nil, "wallet", "checkout", "cs_mine")
}

// TestGetCheckoutSessionOperation (AC4, AC11): a top-up paying for a census growth op reports the
// op under operation, one buying census headroom reports its ledger follow-up, and a plain top-up
// reports none.
func TestGetCheckoutSessionOperation(t *testing.T) {
	c := qt.New(t)
	adminToken := testCreateUser(t, testPass)
	orgAddress := testCreateOrganization(t, adminToken)
	service := newStripeService(t)
	previous := testAPI.stripeHandlers
	testAPI.stripeHandlers = NewStripeHandlers(service, testDB)
	t.Cleanup(func() { testAPI.stripeHandlers = previous })
	stubStripeSessions(t, orgAddress, "cs_op_growth", "cs_op_headroom", "cs_op_plain")

	user := requestAndParse[apicommon.UserInfo](t, http.MethodGet, adminToken, nil, usersMeEndpoint)
	op := &db.CensusGrowthOp{
		OrgAddress: orgAddress, RequestedBy: user.Email, Kind: db.GrowthOpGroupAdd, GroupID: "g", MemberIDs: []string{"m"},
	}
	c.Assert(testDB.InsertCensusGrowthOp(op), qt.IsNil)
	_, err := testDB.SetCensusGrowthOpSession(op.ID, "cs_op_growth")
	c.Assert(err, qt.IsNil)
	_, _, err = testDB.ClaimCensusGrowthOp(op.ID, time.Now())
	c.Assert(err, qt.IsNil)
	_, err = testDB.FinishCensusGrowthOp(op.ID, db.GrowthOpOutcome{Status: db.GrowthOpApplied, Result: &db.GrowthOpResult{
		Added: 1, CensusJobIDs: []string{"job"}, Debited: []db.GrowthOpCharge{{DueCents: 40}, {DueCents: 26}},
	}})
	c.Assert(err, qt.IsNil)
	got := requestAndParse[CheckoutSessionResponse](t, http.MethodGet, adminToken, nil,
		"wallet", "checkout", "cs_op_growth")
	c.Assert(got.Status, qt.Equals, "complete")
	c.Assert(got.Operation, qt.DeepEquals, &apicommon.CheckoutOperation{
		ID: op.ID.Hex(), Kind: string(db.GrowthOpGroupAdd), Status: string(db.GrowthOpApplied),
		Result: &apicommon.CheckoutOperationResult{Added: 1, CensusJobIDs: []string{"job"}, DebitedCents: 66},
	})

	for _, session := range []string{"cs_op_headroom", "cs_op_plain"} {
		c.Assert(testDB.CreditWallet(db.WalletCredit{
			OrgAddress: orgAddress, AmountCents: 500, IdempotencyKey: session,
		}), qt.IsNil)
	}
	refusal := db.TopUpRefusal{Code: errors.ErrPaymentSessionConflict.Code, Message: "moved"}
	_, err = testDB.SetWalletTopUpFollowUp(orgAddress, "cs_op_headroom",
		db.TopUpFollowUp{Status: db.GrowthOpRefused, Refusal: &refusal})
	c.Assert(err, qt.IsNil)
	got = requestAndParse[CheckoutSessionResponse](t, http.MethodGet, adminToken, nil,
		"wallet", "checkout", "cs_op_headroom")
	c.Assert(got.Operation, qt.DeepEquals, &apicommon.CheckoutOperation{
		Kind: "headroom", Status: string(db.GrowthOpRefused), Refusal: &refusal,
	})

	got = requestAndParse[CheckoutSessionResponse](t, http.MethodGet, adminToken, nil,
		"wallet", "checkout", "cs_op_plain")
	c.Assert(got.Operation, qt.IsNil)
}

// stubStripeSessions serves each of sessionIDs from a stub Stripe backend as a paid top-up of org.
func stubStripeSessions(t *testing.T, org common.Address, sessionIDs ...string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, id := range sessionIDs {
			if r.URL.Path == "/v1/checkout/sessions/"+id {
				_, _ = w.Write([]byte(`{"id":"` + id + `","object":"checkout.session","status":"complete",` +
					`"payment_status":"paid","metadata":{"wallet_topup_org":"` + org.String() + `"}}`))
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"type":"invalid_request_error","code":"resource_missing"}}`))
	}))
	t.Cleanup(srv.Close)
	previous := stripeapi.GetBackend(stripeapi.APIBackend)
	stripeapi.SetBackend(stripeapi.APIBackend, stripeapi.GetBackendWithConfig(stripeapi.APIBackend,
		&stripeapi.BackendConfig{URL: stripeapi.String(srv.URL), MaxNetworkRetries: stripeapi.Int64(0)}))
	t.Cleanup(func() { stripeapi.SetBackend(stripeapi.APIBackend, previous) })
}
