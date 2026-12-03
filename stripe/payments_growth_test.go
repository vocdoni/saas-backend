package stripe

import (
	"encoding/json"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	qt "github.com/frankban/quicktest"
	stripeapi "github.com/stripe/stripe-go/v87"
	"github.com/vocdoni/saas-backend/pricing"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// TestGrowthTopUpRouting: a top-up opened for a census growth op is credited and handed to
// OnGrowthTopUp, never to OnProcessTopUp; its failed checkout goes to OnGrowthCheckoutDropped, and a
// malformed op id is a permanent event that still keeps the credit.
func TestGrowthTopUpRouting(t *testing.T) {
	c := qt.New(t)
	ms := newTestStorage(t)
	org, opID := common.Address{0x31}, bson.NewObjectID()
	var applied []GrowthTopUp
	var dropped []string
	s := &Service{
		db:            ms,
		OnGrowthTopUp: func(g GrowthTopUp) error { applied = append(applied, g); return nil },
		OnProcessTopUp: func(ProcessTopUp) error {
			c.Fatal("a growth top-up reached OnProcessTopUp")
			return nil
		},
		OnGrowthCheckoutDropped: func(id bson.ObjectID, sessionID string) error {
			c.Assert(id, qt.Equals, opID)
			dropped = append(dropped, sessionID)
			return nil
		},
	}
	session := func(sessionID, growthOpID string) *stripeapi.CheckoutSession {
		c.Helper()
		raw, err := json.Marshal(map[string]any{
			"id": sessionID, "object": "checkout.session", "payment_status": "paid",
			"amount_subtotal": 500, "amount_total": 605,
			"metadata": map[string]string{
				MetadataKeyWalletTopUpOrg: org.Hex(), MetadataKeyGrowthOpID: growthOpID,
				MetadataKeyProcessID: bson.NewObjectID().Hex(),
			},
		})
		c.Assert(err, qt.IsNil)
		var cs stripeapi.CheckoutSession
		c.Assert(json.Unmarshal(raw, &cs), qt.IsNil)
		return &cs
	}

	c.Assert(s.creditWalletTopUp(session("cs_growth", opID.Hex())), qt.IsNil)
	c.Assert(applied, qt.DeepEquals, []GrowthTopUp{{OpID: opID, SessionID: "cs_growth", OrgAddress: org}})

	c.Assert(s.creditWalletTopUp(session("cs_bad", "not-an-id")), qt.ErrorIs, errPermanentEvent)
	wallet, err := ms.Wallet(org)
	c.Assert(err, qt.IsNil)
	c.Assert(wallet.BalanceCents, qt.Equals, pricing.Cents(1000))
	c.Assert(applied, qt.HasLen, 1)

	expired := &stripeapi.Event{Type: "checkout.session.expired", Data: &stripeapi.EventData{}}
	expired.Data.Raw, err = json.Marshal(session("cs_growth", opID.Hex()))
	c.Assert(err, qt.IsNil)
	c.Assert(s.handleCheckoutSessionFailed(expired), qt.IsNil)
	c.Assert(dropped, qt.DeepEquals, []string{"cs_growth"})
}
