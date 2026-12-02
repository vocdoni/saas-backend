package db

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/vocdoni/saas-backend/internal"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// OrgTxKind is what an organization tx (OrgTx) does.
type OrgTxKind string

const (
	// OrgTxPublish is a NEW_PROCESS tx of a voting process publish.
	OrgTxPublish OrgTxKind = "publish"
	// OrgTxStatus is a SET_PROCESS_STATUS tx; Target is the status.
	OrgTxStatus OrgTxKind = "status"
	// OrgTxEndDate is a SET_PROCESS_DURATION tx; Target is the new end (RFC3339).
	OrgTxEndDate OrgTxKind = "endDate"
	// OrgTxCensusSize is a SET_PROCESS_CENSUS tx; Target is the new census size.
	OrgTxCensusSize OrgTxKind = "censusSize"
	// OrgTxParentPublish is the NEW_PROCESS tx of a process's metadata-only parent election; Target
	// is its metadata URL.
	OrgTxParentPublish OrgTxKind = "parentPublish"
	// OrgTxParentStatus is a SET_PROCESS_STATUS tx of a process's parent election; Target is the status.
	OrgTxParentStatus OrgTxKind = "parentStatus"
	// OrgTxMetadata is a SET_PROCESS_METADATA tx of a question's election or, keyed by the process's
	// own id, of its parent election; Target is the new metadata hash (hex).
	OrgTxMetadata OrgTxKind = "metadata"
)

// IsPublish reports whether the kind creates an election.
func (k OrgTxKind) IsPublish() bool {
	return k == OrgTxPublish || k == OrgTxParentPublish
}

// SettlesOwnJob reports whether the worker that sent a tx of this kind writes its job: the ledger
// only settles its nonce.
func (k OrgTxKind) SettlesOwnJob() bool {
	return k.IsPublish() || k == OrgTxMetadata
}

// OrgTxState is where an OrgTx is in its life: live until the chain settles it as mined or dead.
type OrgTxState string

const (
	// OrgTxLive is a tx that was or is about to be sent and may still mine.
	OrgTxLive OrgTxState = "live"
	// OrgTxMined is a tx one of whose hashes is in a block.
	OrgTxMined OrgTxState = "mined"
	// OrgTxDead is a tx that can never mine.
	OrgTxDead OrgTxState = "dead"
)

// OrgTxDeadReason says why an OrgTx is dead.
type OrgTxDeadReason string

const (
	// OrgTxRejected is a tx the node refused.
	OrgTxRejected OrgTxDeadReason = "rejected"
	// OrgTxNotSent is a tx never sent: its nonce is free, and sending the request again may succeed.
	OrgTxNotSent OrgTxDeadReason = "notSent"
	// OrgTxSuperseded is a tx whose nonce another tx consumed.
	OrgTxSuperseded OrgTxDeadReason = "superseded"
	// OrgTxExpired is a tx the mempool dropped: not mined long past its submit height.
	OrgTxExpired OrgTxDeadReason = "expired"
	// OrgTxGap is a tx that died behind an earlier dead one of its organization (a drain).
	OrgTxGap OrgTxDeadReason = "gap"
)

// OrgTx records one tx signed with an organization's key: the nonce it took and what came of it.
type OrgTx struct {
	ID         bson.ObjectID  `bson:"_id"`
	OrgAddress common.Address `bson:"orgAddress"`
	Nonce      uint32         `bson:"nonce"`
	// Hashes are the sha256 of each signed version, all at Nonce; the tx is mined when any is.
	Hashes []internal.HexBytes `bson:"hashes"`
	// SignedTx is the newest version the node took (or the first one sent): the confirmer resends
	// it unchanged when the record stalls. Empty until the record is sent, and on one adopted from a
	// publish tx.
	SignedTx []byte `bson:"signedTx,omitempty"`
	// SubmittedHeight is the chain height read before the latest send: its expiry counts from it.
	SubmittedHeight uint32        `bson:"submittedHeight"`
	SubmittedAt     time.Time     `bson:"submittedAt"`
	Kind            OrgTxKind     `bson:"kind"`
	JobID           string        `bson:"jobId,omitempty"`
	ProcessID       bson.ObjectID `bson:"processId,omitempty"`
	// QuestionID is the question whose election the tx changes, or the process's own id for its
	// parent election, so the pending-change checks cover the parent too.
	QuestionID bson.ObjectID `bson:"questionId,omitempty"`
	// Target is the value the tx sets, as its Kind says.
	Target     string          `bson:"target,omitempty"`
	State      OrgTxState      `bson:"state"`
	DeadReason OrgTxDeadReason `bson:"deadReason,omitempty"`
	// DeadDetail is the node's reason for refusing a rejected tx, when it gave one.
	DeadDetail string `bson:"deadDetail,omitempty"`
	// DrainCause marks the record that holds its organization in drain, until no record is live.
	DrainCause bool `bson:"drainCause,omitempty"`
	// Attempt is 1, or 2 for a census resize sent again after a gap.
	Attempt int `bson:"attempt"`
	// Adopted marks a publish record adopted from a question's publish txs: they may have been sent
	// although it has no SignedTx.
	Adopted   bool      `bson:"adopted,omitempty"`
	HandledAt time.Time `bson:"handledAt,omitempty"`
	// SettledAt starts the record's 30-day TTL. A mined record gets it only once a higher nonce of
	// its organization is mined, so the highest mined nonce is never forgotten.
	SettledAt time.Time `bson:"settledAt,omitempty"`
}

// InsertOrgTxs stores new records. ErrConflict means one of their nonces is taken by a live or mined
// record: none of recs is left stored then.
func (ms *MongoStorage) InsertOrgTxs(recs []OrgTx) error {
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()
	docs := make([]any, len(recs))
	ids := make([]bson.ObjectID, len(recs))
	for i := range recs {
		docs[i], ids[i] = recs[i], recs[i].ID
	}
	_, err := ms.orgTxs.InsertMany(ctx, docs)
	if err == nil {
		return nil
	}
	// an ordered insert stops at the first error: drop what it stored before it, on a fresh context
	dctx, dcancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer dcancel()
	if _, dErr := ms.orgTxs.DeleteMany(dctx, bson.M{"_id": bson.M{"$in": ids}}); dErr != nil {
		return fmt.Errorf("failed to insert org txs: %w (and to remove the partial insert: %v)", err, dErr)
	}
	if mongo.IsDuplicateKeyError(err) {
		return ErrConflict
	}
	return fmt.Errorf("failed to insert org txs: %w", err)
}

// AdoptPublishOrgTx stores rec, the live publish record of a question holding publish txs the ledger
// has no live record of, unless the question has a live or mined publish record, reporting whether it
// stored it. A dead one does not block it. ErrConflict means a live or mined record holds rec's nonce.
func (ms *MongoStorage) AdoptPublishOrgTx(rec OrgTx) (bool, error) {
	raw, err := bson.Marshal(rec)
	if err != nil {
		return false, fmt.Errorf("failed to encode org tx: %w", err)
	}
	doc := bson.M{}
	if err := bson.Unmarshal(raw, &doc); err != nil {
		return false, fmt.Errorf("failed to encode org tx: %w", err)
	}
	// an upsert takes questionId and kind from the filter, not state: it matches by $in
	delete(doc, "questionId")
	delete(doc, "kind")
	filter := bson.M{
		"questionId": rec.QuestionID, "kind": OrgTxPublish,
		"state": bson.M{"$in": bson.A{OrgTxLive, OrgTxMined}},
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()
	res, err := ms.orgTxs.UpdateOne(ctx, filter, bson.M{"$setOnInsert": doc}, options.UpdateOne().SetUpsert(true))
	if mongo.IsDuplicateKeyError(err) {
		return false, ErrConflict
	}
	if err != nil {
		return false, fmt.Errorf("failed to adopt a publish org tx: %w", err)
	}
	return res.UpsertedCount > 0, nil
}

// OrgTxNonceFloor returns the nonce after the highest live or mined record of org: no nonce below it
// may be handed out again. It is 0 when org has none.
func (ms *MongoStorage) OrgTxNonceFloor(org common.Address) (uint32, error) {
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()
	var rec OrgTx
	err := ms.orgTxs.FindOne(ctx,
		bson.M{"orgAddress": org, "state": bson.M{"$in": bson.A{OrgTxLive, OrgTxMined}}},
		options.FindOne().SetSort(bson.D{{Key: "nonce", Value: -1}}),
	).Decode(&rec)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("failed to read the highest org tx nonce: %w", err)
	}
	return rec.Nonce + 1, nil
}

// OrgTxDraining reports whether org is in drain: one of its records is a drain cause.
func (ms *MongoStorage) OrgTxDraining(org common.Address) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()
	n, err := ms.orgTxs.CountDocuments(ctx, bson.M{"orgAddress": org, "drainCause": true}, options.Count().SetLimit(1))
	if err != nil {
		return false, fmt.Errorf("failed to read the org tx drain: %w", err)
	}
	return n > 0, nil
}

// OrgTxDrainCauses returns the records holding their organization in drain.
func (ms *MongoStorage) OrgTxDrainCauses() ([]OrgTx, error) {
	return ms.findOrgTxs(bson.M{"drainCause": true})
}

// HasUnappliedOrgTx reports whether any of the questions has a record whose change is not applied
// yet: live, or mined with its settle handler still to run. Publish records count only withPublish:
// a question that has an election is past its publish tx, whatever the ledger knows.
//
//nolint:revive // flag-parameter: withPublish picks the records that count, it does not switch behaviour
func (ms *MongoStorage) HasUnappliedOrgTx(questionIDs []bson.ObjectID, withPublish bool) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()
	filter := bson.M{
		"questionId": bson.M{"$in": questionIDs},
		"$or": bson.A{
			bson.M{"state": OrgTxLive},
			bson.M{"state": OrgTxMined, "handledAt": bson.M{"$exists": false}},
		},
	}
	if !withPublish {
		filter["kind"] = bson.M{"$ne": OrgTxPublish}
	}
	n, err := ms.orgTxs.CountDocuments(ctx, filter, options.Count().SetLimit(1))
	if err != nil {
		return false, fmt.Errorf("failed to look for unapplied org txs: %w", err)
	}
	return n > 0, nil
}

// HasLaterMinedEndDate reports whether one of the questions has a mined end date record whose
// Target is after end. Targets are UTC RFC 3339 at whole seconds, so they sort as times.
func (ms *MongoStorage) HasLaterMinedEndDate(questionIDs []bson.ObjectID, end time.Time) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()
	n, err := ms.orgTxs.CountDocuments(ctx, bson.M{
		"questionId": bson.M{"$in": questionIDs},
		"state":      OrgTxMined,
		"kind":       OrgTxEndDate,
		"target":     bson.M{"$gt": end.UTC().Format(time.RFC3339)},
	}, options.Count().SetLimit(1))
	if err != nil {
		return false, fmt.Errorf("failed to look for later end date org txs: %w", err)
	}
	return n > 0, nil
}

// ParentPublishOrgTx returns the newest live or mined parent election record of a process, or nil:
// a publish waits for it instead of sending a second parent, which could mine too.
func (ms *MongoStorage) ParentPublishOrgTx(processID bson.ObjectID) (*OrgTx, error) {
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()
	var rec OrgTx
	err := ms.orgTxs.FindOne(ctx, bson.M{
		"questionId": processID, "kind": OrgTxParentPublish,
		"state": bson.M{"$in": bson.A{OrgTxLive, OrgTxMined}},
	}, options.FindOne().SetSort(bson.D{{Key: "nonce", Value: -1}})).Decode(&rec)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to find the parent publish org tx: %w", err)
	}
	return &rec, nil
}

// DeadParentPublishOrgTx returns the oldest dead parent election record of a process carrying
// metadataURL, or nil: one that expired in the indexer's lag may still have mined its election.
func (ms *MongoStorage) DeadParentPublishOrgTx(processID bson.ObjectID, metadataURL string) (*OrgTx, error) {
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()
	var rec OrgTx
	err := ms.orgTxs.FindOne(ctx, bson.M{
		"questionId": processID, "kind": OrgTxParentPublish, "state": OrgTxDead, "target": metadataURL,
	}, options.FindOne().SetSort(bson.D{{Key: "nonce", Value: 1}})).Decode(&rec)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to find a dead parent publish org tx: %w", err)
	}
	return &rec, nil
}

// LiveOrgTxs returns every live record, by organization and nonce.
func (ms *MongoStorage) LiveOrgTxs() ([]OrgTx, error) {
	return ms.findOrgTxs(bson.M{"state": OrgTxLive})
}

// LiveOrgTxsOfQuestions returns the live records of the questions, by organization and nonce.
func (ms *MongoStorage) LiveOrgTxsOfQuestions(questionIDs []bson.ObjectID) ([]OrgTx, error) {
	return ms.findOrgTxs(bson.M{"questionId": bson.M{"$in": questionIDs}, "state": OrgTxLive})
}

// UnhandledOrgTxs returns the settled records whose settle handler has not run, by organization and
// nonce. Equality on null matches the missing handledAt and uses its index.
func (ms *MongoStorage) UnhandledOrgTxs() ([]OrgTx, error) {
	return ms.findOrgTxs(bson.M{"state": bson.M{"$ne": OrgTxLive}, "handledAt": nil})
}

// OrgTxsByJob returns the records of a job, by nonce.
func (ms *MongoStorage) OrgTxsByJob(jobID string) ([]OrgTx, error) {
	return ms.findOrgTxs(bson.M{"jobId": jobID})
}

func (ms *MongoStorage) findOrgTxs(filter bson.M) ([]OrgTx, error) {
	ctx, cancel := context.WithTimeout(context.Background(), bulkTimeout)
	defer cancel()
	cur, err := ms.orgTxs.Find(ctx, filter,
		options.Find().SetSort(bson.D{{Key: "orgAddress", Value: 1}, {Key: "nonce", Value: 1}}))
	if err != nil {
		return nil, fmt.Errorf("failed to find org txs: %w", err)
	}
	var recs []OrgTx
	if err := cur.All(ctx, &recs); err != nil {
		return nil, fmt.Errorf("failed to decode org txs: %w", err)
	}
	return recs, nil
}

// liveOrgTxUpdate applies update to the record id while it is live, reporting whether it was.
func (ms *MongoStorage) liveOrgTxUpdate(id bson.ObjectID, update bson.M) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()
	res, err := ms.orgTxs.UpdateOne(ctx, bson.M{"_id": id, "state": OrgTxLive}, update)
	if err != nil {
		return false, fmt.Errorf("failed to update org tx: %w", err)
	}
	return res.MatchedCount > 0, nil
}

// AddOrgTxHash adds the hash of a new signed version of a live record, about to be sent, reporting
// whether it was live.
func (ms *MongoStorage) AddOrgTxHash(id bson.ObjectID, hash internal.HexBytes) (bool, error) {
	return ms.liveOrgTxUpdate(id, bson.M{"$push": bson.M{"hashes": hash}})
}

// SetOrgTxSent records that the node took the signed version stx of a live record at height,
// reporting whether it was live: its expiry and stall then count from height.
func (ms *MongoStorage) SetOrgTxSent(id bson.ObjectID, height uint32, stx []byte) (bool, error) {
	return ms.liveOrgTxUpdate(id, bson.M{"$set": bson.M{"submittedHeight": height, "signedTx": stx}})
}

// SetOrgTxsSignedTx stores the SignedTx of live records about to be sent: only then may the confirmer
// resend them. An error, or a record no longer live, means none must be sent.
func (ms *MongoStorage) SetOrgTxsSignedTx(recs []OrgTx) error {
	models := make([]mongo.WriteModel, len(recs))
	for i := range recs {
		models[i] = mongo.NewUpdateOneModel().SetFilter(bson.M{"_id": recs[i].ID, "state": OrgTxLive}).
			SetUpdate(bson.M{"$set": bson.M{"signedTx": recs[i].SignedTx}})
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()
	res, err := ms.orgTxs.BulkWrite(ctx, models)
	if err != nil {
		return fmt.Errorf("failed to store signed org txs: %w", err)
	}
	if res.MatchedCount != int64(len(recs)) {
		return fmt.Errorf("only %d of %d org txs to send are live", res.MatchedCount, len(recs))
	}
	return nil
}

// ResignOrgTx moves a live record that was never sent to rec's Nonce, with its Hashes there. Its
// SignedTx is dropped: the new version is stored once it is about to be sent (SetOrgTxsSignedTx).
// ErrConflict means a live or mined record holds that nonce.
func (ms *MongoStorage) ResignOrgTx(rec *OrgTx) (bool, error) {
	ok, err := ms.liveOrgTxUpdate(rec.ID, bson.M{
		"$set": bson.M{"nonce": rec.Nonce, "hashes": rec.Hashes}, "$unset": bson.M{"signedTx": ""},
	})
	if mongo.IsDuplicateKeyError(err) {
		return false, ErrConflict
	}
	return ok, err
}

// SettleOrgTx writes rec's State, DeadReason, DeadDetail and DrainCause while the stored record is still live
// (and, to die, still at the height rec was read with), reporting whether it was: one settler wins.
// A mined record starts the TTL of the mined ones below it.
func (ms *MongoStorage) SettleOrgTx(rec *OrgTx) (bool, error) {
	now := time.Now()
	set := bson.M{"state": rec.State}
	if rec.State == OrgTxDead {
		set["deadReason"], set["settledAt"] = rec.DeadReason, now
		if rec.DeadDetail != "" {
			set["deadDetail"] = rec.DeadDetail
		}
	}
	if rec.DrainCause {
		set["drainCause"] = true
	}
	filter := bson.M{"_id": rec.ID, "state": OrgTxLive}
	if rec.State == OrgTxDead {
		// a Resubmit since rec was read sent it again: it is not dead on what was read
		filter["submittedHeight"] = rec.SubmittedHeight
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()
	res, err := ms.orgTxs.UpdateOne(ctx, filter, bson.M{"$set": set})
	if err != nil {
		return false, fmt.Errorf("failed to settle org tx: %w", err)
	}
	if res.MatchedCount == 0 || rec.State != OrgTxMined {
		return res.MatchedCount > 0, nil
	}
	if _, err := ms.orgTxs.UpdateMany(ctx, bson.M{
		"orgAddress": rec.OrgAddress, "state": OrgTxMined, "nonce": bson.M{"$lt": rec.Nonce},
		"settledAt": bson.M{"$exists": false},
	}, bson.M{"$set": bson.M{"settledAt": now}}); err != nil {
		return true, fmt.Errorf("failed to start the ttl of older mined org txs: %w", err)
	}
	return true, nil
}

// RejectOrgTxs settles as dead for reason the records ids that are still live: never sent
// (OrgTxNotSent), or refused by the node (OrgTxRejected) for the reason detail (empty when it gave none).
func (ms *MongoStorage) RejectOrgTxs(ids []bson.ObjectID, reason OrgTxDeadReason, detail string) error {
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()
	set := bson.M{"state": OrgTxDead, "deadReason": reason, "settledAt": time.Now()}
	if detail != "" {
		set["deadDetail"] = detail
	}
	if _, err := ms.orgTxs.UpdateMany(ctx, bson.M{"_id": bson.M{"$in": ids}, "state": OrgTxLive},
		bson.M{"$set": set}); err != nil {
		return fmt.Errorf("failed to reject org txs: %w", err)
	}
	return nil
}

// SetOrgTxDrainCause makes a live record the cause of its organization's drain, reporting whether
// it was live.
func (ms *MongoStorage) SetOrgTxDrainCause(id bson.ObjectID) (bool, error) {
	return ms.liveOrgTxUpdate(id, bson.M{"$set": bson.M{"drainCause": true}})
}

// ClearOrgTxDrain ends org's drain.
func (ms *MongoStorage) ClearOrgTxDrain(org common.Address) error {
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()
	if _, err := ms.orgTxs.UpdateMany(ctx, bson.M{"orgAddress": org, "drainCause": true},
		bson.M{"$unset": bson.M{"drainCause": ""}}); err != nil {
		return fmt.Errorf("failed to clear the org tx drain: %w", err)
	}
	return nil
}

// MarkOrgTxHandled records that the settle handler of a settled record ran.
func (ms *MongoStorage) MarkOrgTxHandled(id bson.ObjectID) error {
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()
	if _, err := ms.orgTxs.UpdateOne(ctx, bson.M{"_id": id, "state": bson.M{"$ne": OrgTxLive}},
		bson.M{"$set": bson.M{"handledAt": time.Now()}}); err != nil {
		return fmt.Errorf("failed to mark org tx handled: %w", err)
	}
	return nil
}
