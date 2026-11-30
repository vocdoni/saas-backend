package account

import (
	"net/http"
	"net/http/httptest"
	"testing"

	qt "github.com/frankban/quicktest"
	"github.com/vocdoni/vocdoni-sequencer/crypto/ethereum"
)

// A node that does not report its chain ID (apiclient keeps a client without one on a 503 or
// another non-200 /chain/info) must stop the startup: every signed tx would name the wrong chain.
func TestNewRequiresChainID(t *testing.T) {
	c := qt.New(t)
	srv := httptest.NewServer(http.NotFoundHandler())
	c.Cleanup(srv.Close)
	signer := ethereum.NewSignKeys()
	c.Assert(signer.Generate(), qt.IsNil)
	_, privKey := signer.HexString()

	_, err := New(privKey, srv.URL+"/")
	c.Assert(err, qt.ErrorMatches, `.*did not report its chain ID.*`)
}
