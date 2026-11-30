package account

import (
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	qt "github.com/frankban/quicktest"
	"github.com/vocdoni/vocdoni-sequencer/apiclient"
)

func TestNodeToken(t *testing.T) {
	c := qt.New(t)
	t.Cleanup(func() { nodeToken.Store(nil) })

	req := httptest.NewRequest("GET", "/", nil)
	setNodeAuth(req)
	c.Assert(req.Header.Get("Authorization"), qt.Equals, "") // unset: no header, as before

	c.Assert(SetNodeToken("not-a-uuid"), qt.ErrorMatches, ".*not a UUID.*")
	c.Assert(SetNodeToken(""), qt.IsNil)
	c.Assert(nodeToken.Load(), qt.IsNil)

	const tok = "11111111-2222-3333-4444-555555555555"
	c.Assert(SetNodeToken(tok), qt.IsNil)
	setNodeAuth(req)
	c.Assert(req.Header.Get("Authorization"), qt.Equals, "Bearer "+tok)
}

// The node token reaches a plaintext endpoint on a non-loopback address, like setNodeAuth sends it.
func TestNewAPIClientSendsTokenOverPlaintext(t *testing.T) {
	c := qt.New(t)
	ip := nonLoopbackIP(c)
	t.Cleanup(func() { nodeToken.Store(nil) })
	const tok = "11111111-2222-3333-4444-555555555555"
	c.Assert(SetNodeToken(tok), qt.IsNil)

	var auth atomic.Value
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth.Store(r.Header.Get("Authorization"))
		http.Error(w, "not found", http.StatusNotFound)
	}))
	l, err := net.Listen("tcp", net.JoinHostPort(ip.String(), "0"))
	c.Assert(err, qt.IsNil)
	srv.Listener = l
	srv.Start()
	c.Cleanup(srv.Close)

	// the trailing slash matters: see TestVoteByNullifier
	cli, err := NewAPIClient(srv.URL + "/")
	c.Assert(err, qt.IsNil)
	_, _, err = cli.Request(apiclient.HTTPGET, nil, "chain", "info")
	c.Assert(err, qt.IsNil)
	c.Assert(auth.Load(), qt.Equals, "Bearer "+tok)
}

// nonLoopbackIP returns an IPv4 address of this host that is not a loopback one, skipping the test
// when there is none.
func nonLoopbackIP(c *qt.C) net.IP {
	addrs, err := net.InterfaceAddrs()
	c.Assert(err, qt.IsNil)
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && !n.IP.IsLoopback() && n.IP.To4() != nil {
			return n.IP
		}
	}
	c.Skip("no non-loopback IPv4 address")
	return nil
}
