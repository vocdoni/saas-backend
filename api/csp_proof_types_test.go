package api

import (
	"encoding/hex"
	"net/http"
	"testing"

	qt "github.com/frankban/quicktest"
	"github.com/vocdoni/saas-backend/csp/handlers"
	"github.com/vocdoni/saas-backend/errors"
	"github.com/vocdoni/saas-backend/internal"
	"go.vocdoni.io/dvote/crypto/ethereum"
	"go.vocdoni.io/proto/build/go/models"
)

// legacyProofTypes is what a client that predates the per-election origins could declare.
var legacyProofTypes = []string{models.ProofCA_ECDSA_PIDSALTED.String(), models.ProofCA_ECDSA_BLIND_PIDSALTED.String()}

// newVoterAddress returns a fresh voter address.
func newVoterAddress(c *qt.C) internal.HexBytes {
	key := ethereum.SignKeys{}
	c.Assert(key.Generate(), qt.IsNil)
	return key.Address().Bytes()
}

// TestCSPProofTypeGate checks that a per-election question is signed only for a request whose
// proofTypes lists the question's proof type, and that a refused request arms, pins and consumes
// nothing: the same voter is signed afterwards, for another address, once the request declares it.
func TestCSPProofTypeGate(t *testing.T) {
	t.Run("sign", func(t *testing.T) {
		c := qt.New(t)
		v := setupRefusalVoter(t, false, false)
		election := v.elections[1]
		for _, proofTypes := range [][]string{nil, legacyProofTypes} {
			got := postRefused(t, http.StatusBadRequest, &handlers.SignRequest{
				ProofTypes: proofTypes, AuthToken: v.authToken, ProcessID: election,
				Payload: hex.EncodeToString(newVoterAddress(c)),
			}, v.pid, "sign")
			c.Assert(got.Code, qt.Equals, errors.ErrCSPProofTypeUnsupported.Code)
			c.Assert(got.Error, qt.Contains, "list ECDSA in proofTypes")
		}
		assertNoBlindRow(c, v.authToken, election)
		c.Assert(testCSPSign(t, v.pid, v.authToken, election, v.voter.Address().Bytes()), qt.Not(qt.HasLen), 0)
	})

	t.Run("sign-batch", func(t *testing.T) {
		c := qt.New(t)
		v := setupRefusalVoter(t, false, false)
		election := v.elections[1]
		got := requestAndParse[handlers.SignBatchResponse](t, http.MethodPost, "", &handlers.SignBatchRequest{
			ProofTypes: legacyProofTypes, AuthToken: v.authToken,
			Ballots: []handlers.SignBatchBallot{{UpstreamID: election, Address: newVoterAddress(c)}},
		}, "processes", v.pid, "sign-batch")
		c.Assert(got.Signatures, qt.HasLen, 1)
		c.Assert(got.Signatures[0].Code, qt.Equals, "proof_type_unsupported")
		c.Assert(got.Signatures[0].Signature, qt.HasLen, 0)
		assertNoBlindRow(c, v.authToken, election)

		signed := requestAndParse[handlers.SignBatchResponse](t, http.MethodPost, "", &handlers.SignBatchRequest{
			ProofTypes: testProofTypes, AuthToken: v.authToken, Ballots: v.ballots(1),
		}, "processes", v.pid, "sign-batch")
		c.Assert(signed.Signatures, qt.HasLen, 1)
		c.Assert(signed.Signatures[0].Code, qt.Equals, "", qt.Commentf("sign error: %s", signed.Signatures[0].Error))
		c.Assert(signed.Signatures[0].ProofType, qt.Equals, models.ProofCA_ECDSA.String())
	})

	t.Run("blind", func(t *testing.T) {
		c := qt.New(t)
		v := setupRefusalVoter(t, true, false)
		election := v.elections[1]
		points := requestAndParse[handlers.BlindPointResponse](t, http.MethodPost, "", &handlers.BlindPointRequest{
			ProofTypes: legacyProofTypes, AuthToken: v.authToken, Elections: []internal.HexBytes{election},
		}, "processes", v.pid, "blind-point")
		c.Assert(points.Points, qt.HasLen, 1)
		c.Assert(points.Points[0].Code, qt.Equals, "proof_type_unsupported")
		c.Assert(points.Points[0].TokenR, qt.HasLen, 0)
		assertNoBlindRow(c, v.authToken, election)

		// round 2 refuses an undeclared request before it looks for the nonce, armed or not
		blindSign := func() handlers.SignBatchResult {
			res := requestAndParse[handlers.BlindSignResponse](t, http.MethodPost, "", &handlers.BlindSignRequest{
				AuthToken: v.authToken, Ballots: v.blindBallots(1),
			}, "processes", v.pid, "blind-sign")
			c.Assert(res.Signatures, qt.HasLen, 1)
			return res.Signatures[0]
		}
		c.Assert(blindSign().Code, qt.Equals, "proof_type_unsupported")
		assertNoBlindRow(c, v.authToken, election)
		c.Assert(requestBlindPoint(t, v.pid, v.authToken, election).Code, qt.Equals, "")
		c.Assert(blindSign().Code, qt.Equals, "proof_type_unsupported")
		auth, err := testDB.CSPAuth(v.authToken)
		c.Assert(err, qt.IsNil)
		row, err := testDB.CSPProcessByUserAndProcess(auth.UserID, election)
		c.Assert(err, qt.IsNil)
		c.Assert(row.Used, qt.IsFalse)
		c.Assert(row.BlindSecret, qt.Not(qt.HasLen), 0)

		proof := testBlindSignBallot(t, v.pid, v.authToken, election, v.voter.Address().Bytes())
		c.Assert(proof.GetCa().GetType(), qt.Equals, models.ProofCA_ECDSA_BLIND)
	})
}
