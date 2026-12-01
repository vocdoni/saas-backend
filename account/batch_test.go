package account

import (
	"errors"
	"net/http"
	"testing"

	qt "github.com/frankban/quicktest"
	dvoteapi "go.vocdoni.io/dvote/api"
	dvotetypes "go.vocdoni.io/dvote/types"
)

// TestMapBatchResults pins the fail-fast ordering contract of SubmitSignedTxBatch: the node
// groups a batch into submitted / failed / pending, and mapBatchResults must flatten them back
// into per-input order (submitted…, then the failed one, then pending…) so confirmBatch's
// positional results[i] ↔ pending[i] mapping holds.
func TestMapBatchResults(t *testing.T) {
	c := qt.New(t)

	res := &dvoteapi.TransactionBatchResult{
		Submitted: []dvoteapi.TransactionBatchItem{
			{ProcessID: dvotetypes.HexBytes{0x01}, Hash: dvotetypes.HexBytes{0xaa}},
			{ProcessID: dvotetypes.HexBytes{0x02}, Hash: dvotetypes.HexBytes{0xbb}},
		},
		Failed:  []dvoteapi.TransactionBatchItem{{Error: "bad nonce"}},
		Pending: []dvoteapi.TransactionBatchItem{{}, {}},
	}

	out := mapBatchResults(res)

	// 2 submitted + 1 failed + 2 pending, in that exact order
	c.Assert(out, qt.HasLen, 5)
	c.Assert(out[0].Status, qt.Equals, BatchSubmitted)
	c.Assert(out[1].Status, qt.Equals, BatchSubmitted)
	c.Assert(out[2].Status, qt.Equals, BatchFailed)
	c.Assert(out[3].Status, qt.Equals, BatchPending)
	c.Assert(out[4].Status, qt.Equals, BatchPending)

	// submitted items carry the predicted upstream id + hash, in input order
	c.Assert([]byte(out[0].UpstreamID), qt.DeepEquals, []byte{0x01})
	c.Assert([]byte(out[0].Hash), qt.DeepEquals, []byte{0xaa})
	c.Assert([]byte(out[1].UpstreamID), qt.DeepEquals, []byte{0x02})
	c.Assert(out[2].Err, qt.Equals, "bad nonce")

	// all-submitted (happy path) preserves order and length
	allOK := &dvoteapi.TransactionBatchResult{
		Submitted: []dvoteapi.TransactionBatchItem{
			{ProcessID: dvotetypes.HexBytes{0x0a}},
			{ProcessID: dvotetypes.HexBytes{0x0b}},
			{ProcessID: dvotetypes.HexBytes{0x0c}},
		},
	}
	got := mapBatchResults(allOK)
	c.Assert(got, qt.HasLen, 3)
	for i := range got {
		c.Assert(got[i].Status, qt.Equals, BatchSubmitted)
	}
	c.Assert([]byte(got[2].UpstreamID), qt.DeepEquals, []byte{0x0c})
}

// TestMapBatchResultsInCache: a failed item the node refused as already cached is marked InCache,
// any other failure is not.
func TestMapBatchResultsInCache(t *testing.T) {
	c := qt.New(t)
	out := mapBatchResults(&dvoteapi.TransactionBatchResult{
		Failed: []dvoteapi.TransactionBatchItem{{Error: "tx already exists in cache"}},
	})
	c.Assert(out, qt.HasLen, 1)
	c.Assert(out[0].InCache, qt.IsTrue)
	out = mapBatchResults(&dvoteapi.TransactionBatchResult{
		Failed: []dvoteapi.TransactionBatchItem{{Error: "bad nonce"}},
	})
	c.Assert(out[0].InCache, qt.IsFalse)
}

// TestSubmitSignedTxBatchStatus pins the status split: a 4xx is a refusal (nothing was sent), any
// other failure, a 5xx or an undecodable 200 body, may have reached the node.
func TestSubmitSignedTxBatchStatus(t *testing.T) {
	tests := []struct {
		name        string
		code        int
		body        string
		wantRefused bool
		wantErr     bool
	}{
		{name: "bad request", code: http.StatusBadRequest, body: "bad", wantRefused: true, wantErr: true},
		{name: "not found", code: http.StatusNotFound, body: "x", wantRefused: true, wantErr: true},
		{name: "internal error", code: http.StatusInternalServerError, body: "boom", wantErr: true},
		{name: "bad gateway", code: http.StatusBadGateway, body: "gw", wantErr: true},
		{name: "undecodable body", code: http.StatusOK, body: "{", wantErr: true},
		{name: "submitted", code: http.StatusOK, body: `{"submitted":[{"processId":"01","hash":"aa"}]}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := qt.New(t)
			a := newLookupNode(c, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/chain/transactions/batch" {
					http.Error(w, "no", http.StatusNotFound)
					return
				}
				w.WriteHeader(tc.code)
				_, _ = w.Write([]byte(tc.body))
			})
			out, err := a.SubmitSignedTxBatch([][]byte{{0x01}})
			if tc.wantErr {
				c.Assert(err, qt.IsNotNil)
				c.Assert(errors.Is(err, ErrBatchRefused), qt.Equals, tc.wantRefused)
				return
			}
			c.Assert(err, qt.IsNil)
			c.Assert(out, qt.HasLen, 1)
			c.Assert(out[0].Status, qt.Equals, BatchSubmitted)
		})
	}
}
