package api

import (
	"net/http"

	"github.com/ethereum/go-ethereum/common"
	"github.com/vocdoni/saas-backend/account"
	"github.com/vocdoni/saas-backend/api/apicommon"
	"github.com/vocdoni/saas-backend/db"
	"github.com/vocdoni/saas-backend/errors"
	"github.com/vocdoni/saas-backend/internal"
	"github.com/vocdoni/saas-backend/orgtx"
	"go.vocdoni.io/dvote/crypto/ethereum"
	"go.vocdoni.io/dvote/log"
	"go.vocdoni.io/proto/build/go/models"
)

// prepareTxFailed is the entry error of a target whose tx could not be built or funded.
const prepareTxFailed = "could not prepare the transaction"

// parentNotFollowing is the parent entry error of a status change whose parent election stays put
// because one of its questions' txs was not taken.
const parentNotFollowing = "not sent: a question's change was not taken"

// ledgerJob is a request's job whose txs go out through the org tx ledger.
type ledgerJob struct {
	jobID   string
	jobType db.JobType
	org     common.Address
	// result is the job's full result: one entry per target, pending for those in batch
	result *db.JobResult
	batch  orgtx.Batch
	// then, when set, returns a batch to send once batch was sent, from its outcomes, or nil and the
	// error of the entries it would have sent: a parent election follows its questions this way
	then func([]orgtx.Outcome) (*orgtx.Batch, string)
}

// submitLedgerJob creates j's job, submits its batch and answers 202 with the job, which the ledger
// finishes once its txs settle. A refused submit (409 40905, 503 50303) sent nothing: the job is
// deleted and the refusal answered. Any other failure fails the batch's entries inside the job.
func (a *API) submitLedgerJob(w http.ResponseWriter, r *http.Request, j ledgerJob) {
	if err := a.db.CreateTxJobWithResult(j.jobID, j.jobType, j.org, j.result); err != nil {
		errors.ErrGenericInternalServerError.WithErr(err).Write(w)
		return
	}
	a.heldTxJobs.hold(j.jobID)
	if j.then != nil {
		a.ledgerFollowUps.Store(j.jobID, struct{}{})
	}
	sent := len(j.batch.Txs) > 0
	out, err := a.ledger.Submit(r.Context(), j.batch)
	if err != nil {
		if errors.Is(err, errors.ErrQuestionChangePending) || errors.Is(err, errors.ErrOrgTxBusy) ||
			errors.Is(err, orgtx.ErrDraining) {
			a.heldTxJobs.release(j.jobID)
			a.ledgerFollowUps.Delete(j.jobID)
			if e := a.db.DeleteJob(j.jobID); e != nil {
				log.Warnw("could not delete the job of a refused org tx batch", "jobId", j.jobID, "error", e)
			}
			writeAPIError(w, err)
			return
		}
		// a chain or storage failure is reported in the job, like a tx the chain rejects, not as a 500
		log.Warnw("could not send an org tx batch", "jobId", j.jobID, "error", err)
		sent = false
		a.failJobEntries(j.jobID, j.batch.Txs, orgtx.NotSentError)
		if j.result.Parent != nil && j.then != nil {
			a.failJobParent(j.jobID, orgtx.NotSentError)
		}
	} else if j.then != nil {
		next, reason := j.then(out)
		if next == nil {
			a.failJobParent(j.jobID, reason)
		} else if _, err := a.ledger.Submit(r.Context(), *next); err != nil {
			log.Warnw("could not send a follow-up org tx batch", "jobId", j.jobID, "error", err)
			a.failJobEntries(j.jobID, next.Txs, "not sent: "+err.Error())
		} else {
			sent = true
		}
	}
	a.ledgerFollowUps.Delete(j.jobID)
	// a job with nothing sent (no txs, or the send failed) is final now; if that write fails, no
	// record will finish it, so drop the hold and let the stale sweep close it
	if err := a.ledger.FinishJob(j.jobID); err != nil {
		log.Warnw("could not finish an org tx job", "jobId", j.jobID, "error", err)
		if !sent {
			a.heldTxJobs.release(j.jobID)
		}
	}
	apicommon.HTTPWriteJSONStatus(w, http.StatusAccepted, &apicommon.EnqueuedResponse{JobID: j.jobID})
}

// failJobEntries fails the job entries of txs, never sent, with msg.
func (a *API) failJobEntries(jobID string, txs []orgtx.PreparedTx, msg string) {
	for _, tx := range txs {
		if tx.Kind == db.OrgTxParentStatus {
			a.failJobParent(jobID, msg)
			continue
		}
		id := tx.QuestionID.Hex()
		entry := db.QuestionJobResult{QuestionID: id, Status: db.JobStatusFailed, Error: msg}
		if e := a.db.SetJobQuestionEntry(jobID, entry); e != nil {
			log.Warnw("could not fail a job entry", "jobId", jobID, "question", id, "error", e)
		}
	}
}

// failJobParent fails the job's parent election entry with msg.
func (a *API) failJobParent(jobID, msg string) {
	entry := db.QuestionJobResult{Status: db.JobStatusFailed, Error: msg}
	if e := a.db.SetJobParentEntry(jobID, entry); e != nil {
		log.Warnw("could not fail a job's parent entry", "jobId", jobID, "error", e)
	}
}

// signAt is the orgtx.SignFunc of funded txs: it sets the nonce the ledger hands out and signs.
func (a *API) signAt(signer *ethereum.SignKeys, txs []*models.Tx) orgtx.SignFunc {
	return func(i int, nonce uint32) ([]byte, error) {
		if err := account.SetTxNonce(txs[i], nonce); err != nil {
			return nil, err
		}
		return a.account.SignTransaction(txs[i], signer)
	}
}

// ledgerChain is the ledger's chain: the account, with publishSubmitFault in front of its sends and
// ledgerTxMinedFault in front of its lookups.
type ledgerChain struct {
	*account.Account
	a *API
}

// SubmitSignedTxBatch fails as publishSubmitFault says, else sends stxs.
func (c ledgerChain) SubmitSignedTxBatch(stxs [][]byte) ([]account.BatchItemResult, error) {
	if fault := c.a.publishSubmitFault.Load(); fault != nil {
		if err := (*fault)(); err != nil {
			return nil, err
		}
	}
	return c.Account.SubmitSignedTxBatch(stxs)
}

// TxMined fails as ledgerTxMinedFault says, else looks hash up.
func (c ledgerChain) TxMined(hash internal.HexBytes) (bool, error) {
	if fault := c.a.ledgerTxMinedFault.Load(); fault != nil {
		if err := (*fault)(hash); err != nil {
			return false, err
		}
	}
	return c.Account.TxMined(hash)
}
