package db

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

const (
	// GrowthOpTTL is how long a census growth op is kept: past a checkout's 24h expiry and Stripe's
	// three days of redeliveries, so its outcome stays readable for a while.
	GrowthOpTTL = 8 * 24 * time.Hour
	// GrowthOpClaimStaleAfter is when an applying op's claim is taken over: its holder crashed.
	GrowthOpClaimStaleAfter = 10 * time.Minute
	// MaxGrowthOpMemberIDs caps the member ids one op stores.
	MaxGrowthOpMemberIDs = 10_000
)

// growthOpPayload is what an op carries for its write, cleared once it can no longer run.
var growthOpPayload = bson.M{"member": "", "memberIds": ""}

// InsertCensusGrowthOp stores op as pending, with no session yet, and sets its id, creation and
// expiry.
func (ms *MongoStorage) InsertCensusGrowthOp(op *CensusGrowthOp) error {
	if op == nil || (op.OrgAddress.Cmp(common.Address{}) == 0) || op.RequestedBy == "" || op.Kind == "" ||
		len(op.MemberIDs) > MaxGrowthOpMemberIDs {
		return ErrInvalidData
	}
	op.ID, op.Status, op.SessionID = bson.NewObjectID(), GrowthOpPending, ""
	op.CreatedAt = time.Now()
	op.ExpiresAt = op.CreatedAt.Add(GrowthOpTTL)
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()
	if _, err := ms.censusGrowthOps.InsertOne(ctx, op); err != nil {
		return fmt.Errorf("failed to insert census growth op: %w", err)
	}
	return nil
}

// CensusGrowthOp returns the op with id, or ErrNotFound.
func (ms *MongoStorage) CensusGrowthOp(id bson.ObjectID) (*CensusGrowthOp, error) {
	return ms.findCensusGrowthOp(bson.M{"_id": id})
}

// CensusGrowthOpBySession returns the op paid through the checkout session sessionID, or ErrNotFound.
func (ms *MongoStorage) CensusGrowthOpBySession(sessionID string) (*CensusGrowthOp, error) {
	if sessionID == "" {
		return nil, ErrInvalidData
	}
	return ms.findCensusGrowthOp(bson.M{"sessionId": sessionID})
}

func (ms *MongoStorage) findCensusGrowthOp(filter bson.M) (*CensusGrowthOp, error) {
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()
	op := &CensusGrowthOp{}
	err := ms.censusGrowthOps.FindOne(ctx, filter).Decode(op)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("failed to find census growth op: %w", err)
	}
	return op, nil
}

// SetCensusGrowthOpSession binds a pending op to its checkout session when it has none yet, and
// reports whether the op holds sessionID now: false when it is bound to another, no longer pending, or gone.
func (ms *MongoStorage) SetCensusGrowthOpSession(id bson.ObjectID, sessionID string) (bool, error) {
	if sessionID == "" {
		return false, ErrInvalidData
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()
	res, err := ms.censusGrowthOps.UpdateOne(ctx,
		bson.M{"_id": id, "status": GrowthOpPending, "sessionId": bson.M{"$exists": false}},
		bson.M{"$set": bson.M{"sessionId": sessionID}})
	if err != nil {
		return false, fmt.Errorf("failed to bind census growth op to its session: %w", err)
	}
	if res.MatchedCount > 0 {
		return true, nil
	}
	n, err := ms.censusGrowthOps.CountDocuments(ctx, bson.M{"_id": id, "sessionId": sessionID})
	if err != nil {
		return false, fmt.Errorf("failed to read census growth op session: %w", err)
	}
	return n > 0, nil
}

// DeleteCensusGrowthOp removes the op: its checkout could not be opened.
func (ms *MongoStorage) DeleteCensusGrowthOp(id bson.ObjectID) error {
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()
	if _, err := ms.censusGrowthOps.DeleteOne(ctx, bson.M{"_id": id}); err != nil {
		return fmt.Errorf("failed to delete census growth op: %w", err)
	}
	return nil
}

// DeleteCensusGrowthOpsOfOrg removes every growth op of orgAddress: its members go with it.
func (ms *MongoStorage) DeleteCensusGrowthOpsOfOrg(orgAddress common.Address) error {
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()
	if _, err := ms.censusGrowthOps.DeleteMany(ctx, bson.M{"orgAddress": orgAddress}); err != nil {
		return fmt.Errorf("failed to delete census growth ops: %w", err)
	}
	return nil
}

// ForgetCensusGrowthOpsRequester erases email from the growth ops it opened: a pending one is deleted
// before it can run, and the rest keep what their payment did with requestedBy emptied, which
// refuses one still applying on its next delivery (no user has an empty email).
func (ms *MongoStorage) ForgetCensusGrowthOpsRequester(email string) error {
	if email == "" {
		return ErrInvalidData
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()
	if _, err := ms.censusGrowthOps.DeleteMany(ctx, bson.M{"requestedBy": email, "status": GrowthOpPending}); err != nil {
		return fmt.Errorf("failed to delete pending census growth ops: %w", err)
	}
	if _, err := ms.censusGrowthOps.UpdateMany(ctx, bson.M{"requestedBy": email},
		bson.M{"$set": bson.M{"requestedBy": ""}}); err != nil {
		return fmt.Errorf("failed to remove the requester from census growth ops: %w", err)
	}
	return nil
}

// ClaimCensusGrowthOp moves the op to applying, from pending or from an applying claim older than
// GrowthOpClaimStaleAfter, and reports whether it did. Either way it returns the op as stored, so
// a caller that did not claim it can tell a replay (applied, refused, dropped) from a live claim.
func (ms *MongoStorage) ClaimCensusGrowthOp(id bson.ObjectID, now time.Time) (*CensusGrowthOp, bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()
	op := &CensusGrowthOp{}
	err := ms.censusGrowthOps.FindOneAndUpdate(ctx,
		bson.M{"_id": id, "$or": bson.A{
			bson.M{"status": GrowthOpPending},
			bson.M{"status": GrowthOpApplying, "claimedAt": bson.M{"$lt": now.Add(-GrowthOpClaimStaleAfter)}},
		}},
		bson.M{"$set": bson.M{"status": GrowthOpApplying, "claimedAt": now}},
		options.FindOneAndUpdate().SetReturnDocument(options.After)).Decode(op)
	if err == nil {
		return op, true, nil
	}
	if !errors.Is(err, mongo.ErrNoDocuments) {
		return nil, false, fmt.Errorf("failed to claim census growth op: %w", err)
	}
	op, err = ms.CensusGrowthOp(id)
	return op, false, err
}

// ReleaseCensusGrowthOp gives up an applying op's claim after a failure a retry can clear, recording
// it, so the next delivery takes the op over at once.
func (ms *MongoStorage) ReleaseCensusGrowthOp(id bson.ObjectID, lastError string) error {
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()
	if _, err := ms.censusGrowthOps.UpdateOne(ctx, bson.M{"_id": id, "status": GrowthOpApplying},
		bson.M{"$set": bson.M{"claimedAt": time.Time{}, "lastError": lastError}}); err != nil {
		return fmt.Errorf("failed to release census growth op: %w", err)
	}
	return nil
}

// AddCensusGrowthOpDebits records lines debited by the applying op, so a retry or a later refusal
// still reports what earlier attempts paid.
func (ms *MongoStorage) AddCensusGrowthOpDebits(id bson.ObjectID, debited []GrowthOpCharge) error {
	if len(debited) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()
	if _, err := ms.censusGrowthOps.UpdateOne(ctx, bson.M{"_id": id, "status": GrowthOpApplying},
		bson.M{"$push": bson.M{"result.debited": bson.M{"$each": debited}}}); err != nil {
		return fmt.Errorf("failed to record census growth op debits: %w", err)
	}
	return nil
}

// GrowthOpOutcome is how an applying op ends: applied with its result, or refused.
type GrowthOpOutcome struct {
	Status  GrowthOpStatus
	Refusal *TopUpRefusal
	Result  *GrowthOpResult
}

// FinishCensusGrowthOp records the outcome of the applying op, clearing lastError and the member
// data it no longer needs, and reports whether it did: false when the op is no longer applying.
func (ms *MongoStorage) FinishCensusGrowthOp(id bson.ObjectID, o GrowthOpOutcome) (bool, error) {
	if o.Status != GrowthOpApplied && o.Status != GrowthOpRefused {
		return false, ErrInvalidData
	}
	unset := bson.M{"lastError": ""}
	maps.Copy(unset, growthOpPayload)
	update := bson.M{"$set": bson.M{"status": o.Status, "refusal": o.Refusal, "result": o.Result}, "$unset": unset}
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()
	res, err := ms.censusGrowthOps.UpdateOne(ctx, bson.M{"_id": id, "status": GrowthOpApplying}, update)
	if err != nil {
		return false, fmt.Errorf("failed to finish census growth op: %w", err)
	}
	return res.MatchedCount > 0, nil
}

// DropCensusGrowthOp moves a pending op to dropped and clears its payload: its checkout expired or
// failed. Reports whether it did: an op already applying or done is left alone.
func (ms *MongoStorage) DropCensusGrowthOp(id bson.ObjectID) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()
	res, err := ms.censusGrowthOps.UpdateOne(ctx, bson.M{"_id": id, "status": GrowthOpPending},
		bson.M{"$set": bson.M{"status": GrowthOpDropped}, "$unset": growthOpPayload})
	if err != nil {
		return false, fmt.Errorf("failed to drop census growth op: %w", err)
	}
	return res.MatchedCount > 0, nil
}

// DropPendingParams selects the ops DropPendingCensusGrowthOps drops.
type DropPendingParams struct {
	Org         common.Address
	RequestedBy string
	Kind        GrowthOpKind
	// Except is the op that replaces them: only older ops are dropped; bson.NilObjectID drops every
	// pending op.
	Except bson.ObjectID
	// Keep are ops never dropped: their checkout completed and its payment may still be clearing.
	Keep []bson.ObjectID
}

func (p DropPendingParams) filter() bson.M {
	filter := bson.M{"orgAddress": p.Org, "requestedBy": p.RequestedBy, "kind": p.Kind, "status": GrowthOpPending}
	ids := bson.M{}
	if !p.Except.IsZero() {
		// shortcut: ObjectID order is request order only within one API instance, like the in-memory locks.
		ids["$lt"] = p.Except
	}
	if len(p.Keep) > 0 {
		ids["$nin"] = p.Keep
	}
	if len(ids) > 0 {
		filter["_id"] = ids
	}
	return filter
}

// PendingCensusGrowthOps returns the ids and sessions of the ops DropPendingCensusGrowthOps would drop.
func (ms *MongoStorage) PendingCensusGrowthOps(p DropPendingParams) ([]CensusGrowthOp, error) {
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()
	cursor, err := ms.censusGrowthOps.Find(ctx, p.filter(), options.Find().SetProjection(bson.M{"_id": 1, "sessionId": 1}))
	if err != nil {
		return nil, fmt.Errorf("failed to find pending census growth ops: %w", err)
	}
	var ops []CensusGrowthOp
	if err := cursor.All(ctx, &ops); err != nil {
		return nil, fmt.Errorf("failed to decode pending census growth ops: %w", err)
	}
	return ops, nil
}

// DropPendingCensusGrowthOps drops the pending ops of p.Kind that p.RequestedBy opened for p.Org
// before p.Except, but p.Keep, and returns them so the caller can expire their sessions.
func (ms *MongoStorage) DropPendingCensusGrowthOps(p DropPendingParams) ([]CensusGrowthOp, error) {
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()
	filter := p.filter()
	// The session is read with the drop, so a bind that lands first is expired by the caller and one
	// that lands after fails.
	update := bson.M{"$set": bson.M{"status": GrowthOpDropped}, "$unset": growthOpPayload}
	opts := options.FindOneAndUpdate().SetProjection(bson.M{"_id": 1, "sessionId": 1})
	var dropped []CensusGrowthOp
	for {
		var op CensusGrowthOp
		err := ms.censusGrowthOps.FindOneAndUpdate(ctx, filter, update, opts).Decode(&op)
		if errors.Is(err, mongo.ErrNoDocuments) {
			return dropped, nil
		}
		if err != nil {
			return dropped, fmt.Errorf("failed to drop pending census growth ops: %w", err)
		}
		dropped = append(dropped, op)
	}
}
