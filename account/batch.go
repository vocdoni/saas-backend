package account

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/vocdoni/saas-backend/internal"
	dvoteapi "go.vocdoni.io/dvote/api"
	"go.vocdoni.io/dvote/apiclient"
	dvotetypes "go.vocdoni.io/dvote/types"
)

// BatchItemStatus is the submission outcome of a single transaction in a batch.
type BatchItemStatus string

const (
	// BatchSubmitted means the mempool accepted the broadcast (NOT block-confirmed).
	BatchSubmitted BatchItemStatus = "submitted"
	// BatchFailed means the tx failed to be submitted (fail-fast stops the batch here).
	BatchFailed BatchItemStatus = "failed"
	// BatchPending means the tx was not sent (it followed the failed one).
	BatchPending BatchItemStatus = "pending"
)

// BatchItemResult is the per-input outcome of SubmitSignedTxBatch, returned in the same
// order as the input transactions. For submitted NewProcess items UpstreamID holds the
// predicted on-chain process id and Hash the tx hash (for confirmation).
type BatchItemResult struct {
	Status     BatchItemStatus
	UpstreamID internal.HexBytes
	Hash       internal.HexBytes
	Err        string
	// InCache marks a failed item the node refused because it already holds the same tx bytes
	// (cometbft's mempool.ErrTxInCache): those bytes may still be mined.
	InCache bool
}

// ErrBatchRefused is a batch the node refused as a whole (a 4xx answer) before sending any of it.
var ErrBatchRefused = fmt.Errorf("node refused the tx batch")

// SubmitSignedTxBatch submits several already-signed transactions at once, in order, via
// the node's batch endpoint (POST /chain/transactions/batch). The transactions must carry
// contiguous account nonces. It returns a per-input result in input order; "submitted" means
// mempool-accepted, not confirmed. A 4xx answer is ErrBatchRefused: nothing was sent. Any other
// error may have reached the node.
func (a *Account) SubmitSignedTxBatch(stxs [][]byte) ([]BatchItemResult, error) {
	txs := make([]dvoteapi.TransactionPayload, len(stxs))
	for i, stx := range stxs {
		txs[i] = dvoteapi.TransactionPayload{Payload: stx}
	}
	// apiclient.SendTxBatch folds the status into its error text, so the request is made here
	resp, code, err := a.client.Request(apiclient.HTTPPOST, &dvoteapi.TransactionBatch{Transactions: txs},
		"chain", "transactions", "batch")
	if err != nil {
		return nil, fmt.Errorf("could not submit signed tx batch: %w", err)
	}
	if code >= http.StatusBadRequest && code < http.StatusInternalServerError {
		return nil, fmt.Errorf("%w: status %d (%s)", ErrBatchRefused, code, resp)
	}
	if code != http.StatusOK {
		return nil, fmt.Errorf("could not submit signed tx batch: status %d (%s)", code, resp)
	}
	res := &dvoteapi.TransactionBatchResult{}
	if err := json.Unmarshal(resp, res); err != nil {
		return nil, fmt.Errorf("could not decode the tx batch answer: %w", err)
	}
	return mapBatchResults(res), nil
}

// mapBatchResults flattens a node batch response into per-input results aligned with the input
// order. The node groups items by outcome while preserving input order: submitted first, then
// the single failed item, then the pending remainder. Concatenating in that order reconstructs
// the per-input results aligned with the input slice — the positional contract confirmBatch
// relies on (results[i] ↔ pending[i]).
func mapBatchResults(res *dvoteapi.TransactionBatchResult) []BatchItemResult {
	out := make([]BatchItemResult, 0, len(res.Submitted)+len(res.Failed)+len(res.Pending))
	for _, t := range res.Submitted {
		out = append(out, BatchItemResult{
			Status:     BatchSubmitted,
			UpstreamID: internal.HexBytes(t.ProcessID),
			Hash:       internal.HexBytes(t.Hash),
		})
	}
	for _, t := range res.Failed {
		out = append(out, BatchItemResult{Status: BatchFailed, Err: t.Error, InCache: strings.Contains(t.Error, txInCacheMsg)})
	}
	for range res.Pending {
		out = append(out, BatchItemResult{Status: BatchPending})
	}
	return out
}

// AccountNonce returns the current on-chain nonce of an organization account: the org tx ledger
// never hands out a lower one, and publish resolution reads it before any hash lookup.
func (a *Account) AccountNonce(org common.Address) (uint32, error) {
	acc, err := a.client.Account(org.String())
	if err != nil {
		return 0, fmt.Errorf("could not fetch organization account: %w", err)
	}
	return acc.Nonce, nil
}

// WaitTxMined blocks (up to 40s) until the transaction with the given hash is mined,
// used to confirm a batch item that was accepted by the mempool.
func (a *Account) WaitTxMined(hash internal.HexBytes) error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second*40)
	defer cancel()
	if err := waitTxMined(ctx, a.client, dvotetypes.HexBytes(hash)); err != nil {
		return fmt.Errorf("could not wait for tx to be mined: %w", err)
	}
	return nil
}

// sendTxFailedPrefix and errorCodePrefix start the batch item errors that carry a CheckTx refusal
// (dvote api ErrVochainSendTxFailed, and ErrVochainReturnedErrorCode on vocone).
const (
	sendTxFailedPrefix = "vochain SendTx failed: "
	errorCodePrefix    = "vochain replied with error code: "
)

// notCheckTx are the cometbft mempool and broadcast errors dvote also reports as SendTx failures:
// the node never judged the tx, so a copy it holds may still mine.
var notCheckTx = []string{
	"mempool is full", "mempool is still rechecking", "already exists in cache", "already in mempool",
	"already received from the same sender", "Tx too large", "tx pre check", "appConn mempool",
	"broadcast confirmation not received", "broadcast error on transaction validation",
	"endpoint is closed while node is catching up", "no result returned from broadcast tx",
	"context deadline exceeded", "context canceled",
}

// CheckTxRejected reports whether a batch item error is the node's CheckTx refusing the tx itself;
// any other error (a full mempool, an overloaded or unreachable node) leaves it undecided.
func CheckTxRejected(msg string) bool {
	if strings.HasPrefix(msg, errorCodePrefix) {
		return true
	}
	rest, ok := strings.CutPrefix(msg, sendTxFailedPrefix)
	return ok && !slices.ContainsFunc(notCheckTx, func(s string) bool { return strings.Contains(rest, s) })
}
