// Package orgtx is the organization tx ledger: it hands out the account nonces of organizations,
// records every tx signed with them (db.OrgTx) and confirms them against the chain, so txs are
// pipelined instead of waiting for each other to mine. See AGENTS.md for the flow.
package orgtx

import (
	"cmp"
	"context"
	"crypto/sha256"
	"fmt"
	"slices"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/vocdoni/saas-backend/account"
	"github.com/vocdoni/saas-backend/db"
	"github.com/vocdoni/saas-backend/errors"
	"github.com/vocdoni/saas-backend/internal"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.vocdoni.io/dvote/log"
)

// maxBatchTxs is the most txs the node takes in one batch (dvote api maxTransactionBatchSize).
const maxBatchTxs = 100

// holdTimeout is how long Submit and Resubmit go on sending under the organization's lock: it is
// checked before Submit stores its records and before each send, never during a call, so a chain or
// storage call under way runs to its own timeout (the node client's).
var holdTimeout = 10 * time.Second

// ErrDraining refuses a Submit while the organization recovers a tx that will never mine.
var ErrDraining = errors.ErrOrgTxBusy.With("organization is recovering a dropped transaction, retry later")

// DrainRetryAfter is the Retry-After of an ErrDraining answer: a drain lasts until its records
// expire (15 to 30 min), so clients need not poll at the busy lock's pace.
const DrainRetryAfter = time.Minute

// IsDraining reports whether err is ErrDraining, which errors.Is cannot tell from ErrOrgTxBusy: an
// errors.Error matches by code.
func IsDraining(err error) bool {
	var e errors.Error
	return errors.As(err, &e) && e.Err == ErrDraining.Err
}

// errResubmitStale refuses a Resubmit of a record that settled meanwhile: nothing was sent.
var errResubmitStale = fmt.Errorf("a resubmitted tx is no longer live")

// Chain is what the ledger asks the Vochain: *account.Account in production.
type Chain interface {
	AccountNonce(org common.Address) (uint32, error)
	ChainHeight() (uint32, error)
	TxMined(hash internal.HexBytes) (bool, error)
	SubmitSignedTxBatch(stxs [][]byte) ([]account.BatchItemResult, error)
}

// Config wires a Ledger.
type Config struct {
	DB    *db.MongoStorage
	Chain Chain
	// Lock takes an organization's tx lock or gives up with errors.ErrOrgTxBusy; unlock frees it.
	Lock func(ctx context.Context, org common.Address) (unlock func(), err error)
	// Confirm, when set, asks the status syncer to confirm a question's status once its tx mined.
	Confirm func(upstreamID internal.HexBytes, status string)
	// Reconcile, when set, asks the status syncer to compare a question's stored status with the chain
	// once its status tx died; known is the stored status, which guards the syncer's write.
	Reconcile func(upstreamID internal.HexBytes, known string)
	// ResendCensus, when set, prepares again and submits (Attempt 2) a census resize that died
	// behind a gap; without it such a resize fails its entry.
	ResendCensus func(rec db.OrgTx) error
	// Paused, when set, reports a maintenance window: the background senders (SubmitWhenFree, the census
	// resend, the stall resend) wait it out. The confirmer runs on: a chain read error or a height that
	// does not move settles nothing.
	Paused func() bool
	// FollowingUp, when set, reports a job whose submitter has a follow-up batch still to send
	// (a parent status after its questions'): FinishJob waits for it.
	FollowingUp func(jobID string) bool
	// Hold and Release count the jobs this process will finish, so they are heartbeated meanwhile.
	// The creator of a ledger job holds it; FinishJob releases it.
	Hold, Release func(jobID string)
}

// Ledger hands out organization account nonces and records every tx sent with them.
type Ledger struct {
	cfg Config
	// notFound marks records whose hashes the last pass found unmined past their nonce; unfinished
	// marks jobs whose outcome is still to write; resends counts the resends of stalled records.
	// Only the confirmer goroutine uses them.
	notFound   map[bson.ObjectID]bool
	unfinished map[string]bool
	resends    map[bson.ObjectID]stallResend
}

// New returns a ledger.
func New(cfg Config) *Ledger {
	return &Ledger{
		cfg: cfg, notFound: map[bson.ObjectID]bool{}, unfinished: map[string]bool{},
		resends: map[bson.ObjectID]stallResend{},
	}
}

// paused reports whether the background senders must wait (Config.Paused).
func (l *Ledger) paused() bool {
	return l.cfg.Paused != nil && l.cfg.Paused()
}

// PreparedTx is what a tx of a Batch is about; the caller holds the funded tx itself.
type PreparedTx struct {
	Kind       db.OrgTxKind
	JobID      string
	ProcessID  bson.ObjectID
	QuestionID bson.ObjectID
	Target     string
	// Attempt is 2 for a census resize sent again after a gap, else 1 (or 0).
	Attempt int
}

// SignFunc returns the i-th tx of a batch signed at nonce. It must not do I/O: it runs under the lock.
type SignFunc func(i int, nonce uint32) ([]byte, error)

// Batch is a set of txs of one organization sent together.
type Batch struct {
	Org  common.Address
	Txs  []PreparedTx
	Sign SignFunc
	// BeforeSend, when set, runs under the lock once the records are stored and before anything
	// is sent; an error sends nothing.
	BeforeSend func(recs []db.OrgTx) error
}

// Outcome is what came of one tx of a batch: its record and the node's answer (BatchPending when
// it was never sent).
type Outcome struct {
	Record db.OrgTx
	Result account.BatchItemResult
}

// Submit reserves the next nonces of b.Org for b.Txs, records them live, signs and sends them under
// the organization's lock. An error means nothing was sent: errors.ErrOrgTxBusy, ErrDraining,
// errors.ErrQuestionChangePending, or a chain or storage failure.
func (l *Ledger) Submit(ctx context.Context, b Batch) ([]Outcome, error) {
	if len(b.Txs) == 0 {
		return nil, nil
	}
	unlock, err := l.cfg.Lock(ctx, b.Org)
	if err != nil {
		return nil, err
	}
	defer unlock()
	hold, cancel := context.WithTimeout(context.WithoutCancel(ctx), holdTimeout)
	defer cancel()
	if err := l.refuseBusy(b); err != nil {
		return nil, err
	}
	// the chain nonce is never trusted below what the ledger knows was taken: the node can answer
	// a tx mined before its state shows the new nonce
	chainNonce, err := l.cfg.Chain.AccountNonce(b.Org)
	if err != nil {
		return nil, fmt.Errorf("could not read the account nonce: %w", err)
	}
	floor, err := l.cfg.DB.OrgTxNonceFloor(b.Org)
	if err != nil {
		return nil, err
	}
	next := max(chainNonce, floor)
	height, err := l.cfg.Chain.ChainHeight()
	if err != nil {
		return nil, fmt.Errorf("could not read the chain height: %w", err)
	}
	recs := make([]db.OrgTx, len(b.Txs))
	now := time.Now()
	for i, tx := range b.Txs {
		stx, err := b.Sign(i, next+uint32(i))
		if err != nil {
			return nil, fmt.Errorf("could not sign tx: %w", err)
		}
		recs[i] = db.OrgTx{
			ID: bson.NewObjectID(), OrgAddress: b.Org, Nonce: next + uint32(i), Hashes: []internal.HexBytes{txHash(stx)},
			SignedTx: stx, SubmittedHeight: height, SubmittedAt: now, Kind: tx.Kind, JobID: tx.JobID, ProcessID: tx.ProcessID,
			QuestionID: tx.QuestionID, Target: tx.Target, State: db.OrgTxLive, Attempt: cmp.Or(tx.Attempt, 1),
		}
	}
	// out of time under the lock: nothing is stored or sent
	if err := hold.Err(); err != nil {
		return nil, errors.ErrOrgTxBusy.WithErr(err)
	}
	// stored without their bytes: the confirmer resends only what send stores right before sending
	unsent := slices.Clone(recs)
	for i := range unsent {
		unsent[i].SignedTx = nil
	}
	if err := l.cfg.DB.InsertOrgTxs(unsent); err != nil {
		if errors.Is(err, db.ErrConflict) {
			return nil, errors.ErrOrgTxBusy.WithErr(err)
		}
		return nil, err
	}
	if b.BeforeSend != nil {
		if err := b.BeforeSend(recs); err != nil {
			l.reject(recs, db.OrgTxNotSent, "")
			return nil, err
		}
	}
	return l.send(hold, b, recs), nil
}

// pendingOutcomes returns an outcome of every record, still BatchPending.
func pendingOutcomes(recs []db.OrgTx) []Outcome {
	out := make([]Outcome, len(recs))
	for i := range recs {
		out[i] = Outcome{Record: recs[i], Result: account.BatchItemResult{Status: account.BatchPending}}
	}
	return out
}

// refuseBusy refuses b while its organization drains or one of its questions has a change not
// applied yet (HasUnappliedOrgTx).
func (l *Ledger) refuseBusy(b Batch) error {
	draining, err := l.cfg.DB.OrgTxDraining(b.Org)
	if err != nil {
		return err
	}
	if draining {
		return ErrDraining
	}
	var questions []bson.ObjectID
	publish := false
	for _, tx := range b.Txs {
		if !tx.QuestionID.IsZero() {
			questions = append(questions, tx.QuestionID)
		}
		publish = publish || tx.Kind == db.OrgTxPublish
	}
	if len(questions) == 0 {
		return nil
	}
	busy, err := l.cfg.DB.HasUnappliedOrgTx(questions, publish)
	if err != nil {
		return err
	}
	if busy {
		return errors.ErrQuestionChangePending
	}
	return nil
}

// send sends recs in node batches, storing each chunk's SignedTx right before sending it. A refused
// item dies alone: the items after it were not sent, so they move down one nonce and go again (publish
// retries them in its own rounds instead). Items that cannot be sent die; those that may have reached
// the node stay live.
func (l *Ledger) send(ctx context.Context, b Batch, recs []db.OrgTx) []Outcome {
	out := pendingOutcomes(recs)
	for from := 0; from < len(recs); {
		if ctx.Err() != nil {
			l.rejectOutcomes(out[from:], db.OrgTxNotSent, "")
			break
		}
		to := min(from+maxBatchTxs, len(recs))
		stxs := make([][]byte, to-from)
		chunk := make([]db.OrgTx, to-from)
		for k := range stxs {
			stxs[k], chunk[k] = out[from+k].Record.SignedTx, out[from+k].Record
		}
		if err := l.cfg.DB.SetOrgTxsSignedTx(chunk); err != nil {
			log.Warnw("could not store org txs about to be sent", "org", b.Org.Hex(), "error", err)
			l.rejectOutcomes(out[from:], db.OrgTxNotSent, "")
			break
		}
		results, err := l.cfg.Chain.SubmitSignedTxBatch(stxs)
		if err != nil || len(results) != to-from {
			log.Warnw("could not send an org tx batch", "org", b.Org.Hex(), "error", err, "results", len(results))
			// a refused batch sent nothing; otherwise the chunk may be on the node, never the rest
			if errors.Is(err, account.ErrBatchRefused) {
				l.rejectOutcomes(out[from:to], db.OrgTxRejected, err.Error())
			}
			l.rejectOutcomes(out[to:], db.OrgTxNotSent, "")
			break
		}
		next := to
		for j := range results {
			i := from + j
			out[i].Result = results[j]
			if results[j].Status != account.BatchFailed {
				continue
			}
			next = i + 1
			if results[j].InCache {
				break // the node holds these very bytes: they may mine
			}
			if !account.CheckTxRejected(results[j].Err) {
				// undecided, so it may mine: it stays live for the stall resend, and nothing moves onto its nonce
				log.Warnw("node could not take an org tx", "org", b.Org.Hex(), "nonce", out[i].Record.Nonce, "error", results[j].Err)
				l.rejectOutcomes(out[i+1:], db.OrgTxNotSent, "")
				next = len(recs)
				break
			}
			log.Warnw("node refused an org tx", "org", b.Org.Hex(), "nonce", out[i].Record.Nonce, "error", results[j].Err)
			l.rejectOutcomes(out[i:i+1], db.OrgTxRejected, results[j].Err)
			if out[i].Record.Kind.IsPublish() || !l.resign(b, out[i+1:]) {
				l.rejectOutcomes(out[i+1:], db.OrgTxNotSent, "")
				next = len(recs)
			}
			break
		}
		from = next
	}
	return out
}

// resign moves the unsent items out down one nonce, re-signing them, reporting whether all moved.
// The nonce each takes was just freed by the item before it.
func (l *Ledger) resign(b Batch, out []Outcome) bool {
	base := len(b.Txs) - len(out)
	for k := range out {
		rec := &out[k].Record
		stx, err := b.Sign(base+k, rec.Nonce-1)
		if err != nil {
			log.Warnw("could not re-sign an org tx", "org", b.Org.Hex(), "error", err)
			return false
		}
		moved := *rec
		moved.Nonce, moved.Hashes, moved.SignedTx = rec.Nonce-1, []internal.HexBytes{txHash(stx)}, stx
		if ok, err := l.cfg.DB.ResignOrgTx(&moved); err != nil || !ok {
			log.Warnw("could not record a re-signed org tx", "org", b.Org.Hex(), "error", err)
			return false
		}
		*rec = moved
	}
	return true
}

// Resubmit re-signs live records (recs[i] is b.Txs[i]) at their own nonces and sends them,
// reserving nothing; each gains the new hash once BeforeSend passed (BeforeSend sees the send
// height), and the send height only once the node took it. A refusal leaves them live: an earlier
// version may still mine. An error means nothing was sent.
func (l *Ledger) Resubmit(ctx context.Context, b Batch, recs []db.OrgTx) ([]Outcome, error) {
	if len(recs) == 0 {
		return nil, nil
	}
	unlock, err := l.cfg.Lock(ctx, b.Org)
	if err != nil {
		return nil, err
	}
	defer unlock()
	hold, cancel := context.WithTimeout(context.WithoutCancel(ctx), holdTimeout)
	defer cancel()
	if err := l.refuseResubmitInDrain(b.Org, recs); err != nil {
		return nil, err
	}
	height, err := l.cfg.Chain.ChainHeight()
	if err != nil {
		return nil, fmt.Errorf("could not read the chain height: %w", err)
	}
	recs = append([]db.OrgTx(nil), recs...)
	stxs := make([][]byte, len(recs))
	sentAt := make([]uint32, len(recs))
	for i := range recs {
		if stxs[i], err = b.Sign(i, recs[i].Nonce); err != nil {
			return nil, fmt.Errorf("could not sign tx: %w", err)
		}
		recs[i].Hashes = append(slices.Clip(recs[i].Hashes), txHash(stxs[i]))
		sentAt[i], recs[i].SubmittedHeight = recs[i].SubmittedHeight, height
	}
	if b.BeforeSend != nil {
		if err := b.BeforeSend(recs); err != nil {
			return nil, err
		}
	}
	for i := range recs {
		// the hash goes in before the send: a version whose answer is lost may still mine
		ok, err := l.cfg.DB.AddOrgTxHash(recs[i].ID, recs[i].Hashes[len(recs[i].Hashes)-1])
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, errResubmitStale
		}
		recs[i].SubmittedHeight = sentAt[i]
	}
	out := pendingOutcomes(recs)
	// one by one, so a refusal does not hold back the rest (a node batch stops at its first failure)
	for i := range recs {
		if hold.Err() != nil {
			break // out of time under the lock: the rest stay live, unsent
		}
		results, err := l.cfg.Chain.SubmitSignedTxBatch(stxs[i : i+1])
		if err != nil || len(results) != 1 {
			log.Warnw("could not resend an org tx", "org", b.Org.Hex(), "nonce", recs[i].Nonce, "error", err)
			continue
		}
		out[i].Result = results[0]
		if results[0].Status == account.BatchFailed && !results[0].InCache {
			continue // refused: its expiry and stall still count from the last version the node took
		}
		if _, err := l.cfg.DB.SetOrgTxSent(recs[i].ID, height, stxs[i]); err != nil {
			log.Warnw("could not record a resent org tx", "org", b.Org.Hex(), "nonce", recs[i].Nonce, "error", err)
			continue
		}
		out[i].Record.SubmittedHeight, out[i].Record.SignedTx = height, stxs[i]
	}
	return out, nil
}

// refuseResubmitInDrain refuses, during a drain, a resend above the account's nonce: nothing fills the
// nonces under it while Submit is refused, so resending would only push its expiry, and the drain's
// end, further away.
func (l *Ledger) refuseResubmitInDrain(org common.Address, recs []db.OrgTx) error {
	draining, err := l.cfg.DB.OrgTxDraining(org)
	if err != nil || !draining {
		return err
	}
	chainNonce, err := l.cfg.Chain.AccountNonce(org)
	if err != nil {
		return fmt.Errorf("could not read the account nonce: %w", err)
	}
	lowest := recs[0].Nonce
	for i := range recs {
		lowest = min(lowest, recs[i].Nonce)
	}
	if lowest > chainNonce {
		return ErrDraining
	}
	return nil
}

// reject settles recs as dead for reason: never sent (OrgTxNotSent), or refused by the node
// (OrgTxRejected) for the reason detail.
func (l *Ledger) reject(recs []db.OrgTx, reason db.OrgTxDeadReason, detail string) {
	ids := make([]bson.ObjectID, len(recs))
	for i := range recs {
		ids[i] = recs[i].ID
	}
	if err := l.cfg.DB.RejectOrgTxs(ids, reason, detail); err != nil {
		// they stay live: the confirmer expires them, the same outcome later
		log.Warnw("could not reject unsent org txs", "error", err)
	}
}

// rejectOutcomes is reject for the records of out, which it marks dead too.
func (l *Ledger) rejectOutcomes(out []Outcome, reason db.OrgTxDeadReason, detail string) {
	if len(out) == 0 {
		return
	}
	recs := make([]db.OrgTx, len(out))
	for i := range out {
		out[i].Record.State, out[i].Record.DeadReason = db.OrgTxDead, reason
		out[i].Record.DeadDetail = detail
		recs[i] = out[i].Record
	}
	l.reject(recs, reason, detail)
}

// txHash is a signed tx's hash, as the node computes it.
func txHash(stx []byte) internal.HexBytes {
	h := sha256.Sum256(stx)
	return h[:]
}
