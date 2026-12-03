package db

import (
	"context"
	"fmt"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/vocdoni/saas-backend/internal"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// SetVotingProcess creates or replaces a voting process document. It assigns an ID and
// CreatedAt on first insert and always refreshes UpdatedAt. The referenced questions are
// stored separately (see SetQuestion); this only persists the container and its ordered
// QuestionIDs.
func (ms *MongoStorage) SetVotingProcess(vp *VotingProcess) (bson.ObjectID, error) {
	if (vp.OrgAddress.Cmp(common.Address{}) == 0) {
		return bson.NilObjectID, ErrInvalidData
	}
	ms.keysLock.Lock()
	defer ms.keysLock.Unlock()

	if _, err := ms.Organization(vp.OrgAddress); err != nil {
		return bson.NilObjectID, fmt.Errorf("failed to get organization %s: %w", vp.OrgAddress, err)
	}

	now := time.Now()
	if vp.ID.IsZero() {
		vp.ID = bson.NewObjectID()
		vp.CreatedAt = now
	}
	vp.UpdatedAt = now

	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()
	filter := bson.M{"_id": vp.ID} //nolint:goconst
	opts := options.Replace().SetUpsert(true)
	if _, err := ms.votingProcesses.ReplaceOne(ctx, filter, vp, opts); err != nil {
		return bson.NilObjectID, fmt.Errorf("failed to create or update voting process: %w", err)
	}
	return vp.ID, nil
}

// SetVotingProcessDraft replaces a voting process only while it is still an unpublished draft that
// no publish worker holds, and — when seen is non-zero — only while its stored UpdatedAt still
// equals it, i.e. nothing has written the document since the caller read it. It reports ErrConflict
// otherwise, leaving the stored document untouched. It enforces the same organization invariant as
// SetVotingProcess but never creates: an unknown id is a conflict, not an insert.
//
// The publish precondition is part of the write rather than a check the caller makes beforehand
// because the caller's read is minutes stale by the time it writes: updateVotingProcessHandler
// resolves a census and validates every question in between, and it clears Publishing on the way
// out. A claim landing inside that window used to be replaced away, letting a second publish claim
// a process the first worker was already putting on chain, with its census repointed and its
// questions rewritten underneath it. A stale marker is still overwritten, which is the intended
// release — ClaimVotingProcessForPublish would reclaim it anyway.
//
// A process with mined elections or with a submitted publish tx not resolved yet
// (PublishSubmitted) is refused too: replacing its questions would orphan an election that exists
// or may still mine.
//
// The caller cannot tell the refusals apart from ErrConflict alone; re-read the process to see
// which precondition failed.
func (ms *MongoStorage) SetVotingProcessDraft(vp *VotingProcess, seen time.Time) error {
	if vp.ID.IsZero() || (vp.OrgAddress.Cmp(common.Address{}) == 0) {
		return ErrInvalidData
	}
	ms.keysLock.Lock()
	defer ms.keysLock.Unlock()

	// the organization may have been torn down since the caller read the process, so this is
	// checked here exactly as in SetVotingProcess rather than assumed from the caller
	if _, err := ms.Organization(vp.OrgAddress); err != nil {
		return fmt.Errorf("failed to get organization %s: %w", vp.OrgAddress, err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()
	filter := bson.M{
		"_id": vp.ID, "published": false, "hasMinedElections": bson.M{"$ne": true},
		"publishSubmitted": bson.M{"$ne": true},
		"$or": bson.A{
			bson.M{"publishing": bson.M{"$exists": false}},
			bson.M{"publishing": bson.M{"$lt": time.Now().Add(-PublishStaleAfter)}},
		},
	}
	now := time.Now()
	if !seen.IsZero() {
		// mongo stores datetimes with millisecond precision, so the token the client echoes back
		// can only ever match a truncated value — compare against, and advance past, the same
		// truncation
		seen = seen.UTC().Truncate(time.Millisecond)
		if !now.Truncate(time.Millisecond).After(seen) {
			// two writes inside the same millisecond would leave the token unchanged, and the
			// second client's already-consumed token would still match. Force it forward instead.
			now = seen.Add(time.Millisecond)
		}
		filter["updatedAt"] = seen
	}
	prev := vp.UpdatedAt
	vp.UpdatedAt = now
	res, err := ms.votingProcesses.ReplaceOne(ctx, filter, vp)
	if err != nil {
		vp.UpdatedAt = prev
		return fmt.Errorf("failed to update voting process: %w", err)
	}
	if res.MatchedCount == 0 {
		vp.UpdatedAt = prev
		return ErrConflict
	}
	return nil
}

// SetVotingProcessQuestionIDs records the process's ordered question ids. It touches only that
// field, so it cannot undo a concurrent edit of the rest of the document the way a whole-document
// replace would, and it advances updatedAt without ever moving it backwards: the conditional-update
// token of SetVotingProcessDraft has to stay monotonic, and this write can land inside the same
// millisecond as the one that produced the token a client is holding.
func (ms *MongoStorage) SetVotingProcessQuestionIDs(id bson.ObjectID, questionIDs []bson.ObjectID) error {
	if id == bson.NilObjectID {
		return ErrInvalidData
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()
	// $max ignores a missing operand, so a document written before updatedAt existed just gets now
	update := mongo.Pipeline{{{Key: "$set", Value: bson.M{
		"questionIds": questionIDs,
		"updatedAt":   bson.M{"$max": bson.A{"$updatedAt", time.Now()}},
	}}}}
	res, err := ms.votingProcesses.UpdateOne(ctx, bson.M{"_id": id}, update)
	if err != nil {
		return fmt.Errorf("failed to set voting process question ids: %w", err)
	}
	if res.MatchedCount == 0 {
		return ErrNotFound
	}
	return nil
}

// MarkVotingProcessMined records that the process has an on-chain election, its parent's or a
// question's (see VotingProcess.HasMinedElections). It is idempotent.
func (ms *MongoStorage) MarkVotingProcessMined(id bson.ObjectID) error {
	if id == bson.NilObjectID {
		return ErrInvalidData
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()
	res, err := ms.votingProcesses.UpdateOne(ctx, bson.M{"_id": id}, bson.M{"$set": bson.M{"hasMinedElections": true}})
	if err != nil {
		return fmt.Errorf("failed to mark voting process mined: %w", err)
	}
	if res.MatchedCount == 0 {
		return ErrNotFound
	}
	return nil
}

// VotingProcess returns a voting process by its hex ObjectID.
func (ms *MongoStorage) VotingProcess(id bson.ObjectID) (*VotingProcess, error) {
	if id == bson.NilObjectID {
		return nil, ErrInvalidData
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()
	vp := &VotingProcess{}
	if err := ms.votingProcesses.FindOne(ctx, bson.M{"_id": id}).Decode(vp); err != nil {
		if err == mongo.ErrNoDocuments {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("failed to get voting process: %w", err)
	}
	return vp, nil
}

// ProcessWithQuestions returns a voting process together with its questions ordered by
// their Order field.
func (ms *MongoStorage) ProcessWithQuestions(id bson.ObjectID) (*VotingProcess, []VotingProcessQuestion, error) {
	vp, err := ms.VotingProcess(id)
	if err != nil {
		return nil, nil, err
	}
	questions, err := ms.QuestionsByProcess(id)
	if err != nil {
		return nil, nil, err
	}
	return vp, questions, nil
}

// DeleteVotingProcess removes a voting process and all of its questions. On-chain
// elections already created are immutable and are not affected.
func (ms *MongoStorage) DeleteVotingProcess(id bson.ObjectID) error {
	if id == bson.NilObjectID {
		return ErrInvalidData
	}
	ms.keysLock.Lock()
	defer ms.keysLock.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), bulkTimeout)
	defer cancel()
	if _, err := ms.processesQuestions.DeleteMany(ctx, bson.M{"processId": id}); err != nil { //nolint:goconst
		return fmt.Errorf("failed to delete voting process questions: %w", err)
	}
	if _, err := ms.votingProcesses.DeleteOne(ctx, bson.M{"_id": id}); err != nil {
		return fmt.Errorf("failed to delete voting process: %w", err)
	}
	return nil
}

// ListVotingProcesses returns a paginated list of voting processes for an organization, filtered by
// draft state (PublishedOnly serves the public/non-manager view; AllProcesses the manager view).
// When questionStatus is non-empty, only processes that have at least one question in that status
// are returned.
func (ms *MongoStorage) ListVotingProcesses(
	orgAddress common.Address, questionStatus string, draft DraftFilter, page, limit int64,
) (int64, []VotingProcess, error) {
	if orgAddress.Cmp(common.Address{}) == 0 {
		return 0, nil, ErrInvalidData
	}
	filter := bson.M{"orgAddress": orgAddress} //nolint:goconst
	switch draft {
	case DraftOnly:
		filter["published"] = false
	case PublishedOnly:
		filter["published"] = true
	default:
		// AllProcesses — no published filter
	}
	if questionStatus != "" {
		ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
		defer cancel()
		var ids []any
		if err := ms.processesQuestions.Distinct(ctx, "processId", bson.M{
			"orgAddress": orgAddress,
			"status":     questionStatus, //nolint:goconst
		}).Decode(&ids); err != nil {
			return 0, nil, fmt.Errorf("failed to filter processes by question status: %w", err)
		}
		filter["_id"] = bson.M{"$in": ids} //nolint:goconst
	}
	return paginatedDocuments[VotingProcess](ms.votingProcesses, page, limit, filter, options.Find())
}

// CountVotingProcesses counts the voting processes of an organization, filtered by draft
// state (DraftOnly counts unpublished drafts — used to enforce the MaxDrafts limit
// against the new collection). Mirrors CountProcesses but keys on the published flag.
func (ms *MongoStorage) CountVotingProcesses(orgAddress common.Address, draft DraftFilter) (int64, error) {
	if orgAddress.Cmp(common.Address{}) == 0 {
		return 0, ErrInvalidData
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()
	filter := bson.M{"orgAddress": orgAddress}
	switch draft {
	case DraftOnly:
		filter["published"] = false
	case PublishedOnly:
		filter["published"] = true
	default:
		// no filter
	}
	return ms.votingProcesses.CountDocuments(ctx, filter)
}

// PublishStaleAfter bounds how long a process may stay in the transient "publishing" state
// before the marker is considered stale — left behind by a crashed or restarted publish
// worker — and becomes reclaimable by a new publish. It is a var so tests can shorten it.
var PublishStaleAfter = 15 * time.Minute

// ClaimVotingProcessForPublish atomically transitions an unpublished process into the
// publishing state (published stays false, but a "publishing" timestamp marker and a random
// owner token are set) so two concurrent publish requests cannot both proceed. It returns the
// owner token and true when this call won the claim; the token is what later owner-conditional
// operations (renew, clear, publish) use to prove the claim is still theirs. A marker older
// than PublishStaleAfter is treated as stale and reclaimable, so a crash/restart mid-publish
// cannot leave a process permanently unclaimable. A non-zero seen timestamp adds a revision
// precondition: the claim only succeeds if the process has not been updated since seen (same
// updatedAt token as SetVotingProcessDraft), so a publish cannot proceed on a snapshot made
// stale by a concurrent draft edit. It is the authoritative duplicate-publish guard for voting
// processes.
func (ms *MongoStorage) ClaimVotingProcessForPublish(id bson.ObjectID, seen time.Time) (string, bool, error) {
	if id == bson.NilObjectID {
		return "", false, ErrInvalidData
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()
	now := time.Now()
	cutoff := now.Add(-PublishStaleAfter)
	filter := bson.M{
		"_id":       id,
		"published": false, //nolint:goconst
		"$or": bson.A{ //nolint:goconst
			bson.M{"publishing": bson.M{"$exists": false}}, //nolint:goconst
			bson.M{"publishing": bson.M{"$lt": cutoff}},    //nolint:goconst
		},
	}
	if !seen.IsZero() {
		// Mongo stores dates to the millisecond; compare at the precision it stores.
		filter["updatedAt"] = seen.UTC().Truncate(time.Millisecond)
	}
	owner := internal.RandomHex(16)
	update := bson.M{"$set": bson.M{"publishing": now, "publishingOwner": owner}} //nolint:goconst
	res, err := ms.votingProcesses.UpdateOne(ctx, filter, update)
	if err != nil {
		return "", false, fmt.Errorf("failed to claim voting process for publish: %w", err)
	}
	// The filter is what decides the claim, so matching it is winning it. ModifiedCount would not
	// be: Mongo stores dates to the millisecond, so reclaiming a stale marker inside the same
	// millisecond could write values already there and the server would report nothing modified —
	// a won claim reported as lost.
	if res.MatchedCount != 1 {
		return "", false, nil
	}
	return owner, true, nil
}

// RenewVotingProcessPublishClaim refreshes the publishing marker of a claim still held by
// owner, so a legitimately long-running publish worker is not treated as stale and reclaimed
// from under it. It returns false when the claim is no longer owned (reclaimed by someone
// else, cleared, or the process got published) or has already gone stale, which tells the worker
// to stand down: once stale, the claim stopped guarding the process (PublishInProgress is false,
// so census growth went through) and the stale sweep or a new publish may take it over. staleAfter
// is the window the caller read PublishStaleAfter as when it started.
func (ms *MongoStorage) RenewVotingProcessPublishClaim(id bson.ObjectID, owner string, staleAfter time.Duration) (bool, error) {
	if id == bson.NilObjectID || owner == "" {
		return false, ErrInvalidData
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()
	now := time.Now()
	filter := bson.M{
		"_id": id, "published": false, "publishingOwner": owner,
		"publishing": bson.M{"$gte": now.Add(-staleAfter)},
	}
	res, err := ms.votingProcesses.UpdateOne(ctx, filter, bson.M{"$set": bson.M{"publishing": now}})
	if err != nil {
		return false, fmt.Errorf("failed to renew voting process publish claim: %w", err)
	}
	return res.MatchedCount == 1, nil
}

// StalePublishClaim identifies a stale publish claim: the process, the owner token of the claim
// as it was found (empty for a marker written before claims carried an owner) and its marker.
type StalePublishClaim struct {
	ID         bson.ObjectID `bson:"_id"`
	Owner      string        `bson:"publishingOwner,omitempty"`
	Publishing time.Time     `bson:"publishing"`
}

// StaleVotingProcesses returns the processes whose publishing marker is stale (older than
// PublishStaleAfter): a worker crashed or the service restarted mid-publish. The caller takes each
// claim over with ReclaimStalePublishClaim, resets the questions, credits the payment back and
// clears the claim (see the startup reconciliation).
func (ms *MongoStorage) StaleVotingProcesses() ([]StalePublishClaim, error) {
	ctx, cancel := context.WithTimeout(context.Background(), bulkTimeout)
	defer cancel()
	cutoff := time.Now().Add(-PublishStaleAfter)
	cur, err := ms.votingProcesses.Find(ctx,
		bson.M{"published": false, "publishing": bson.M{"$exists": true, "$lt": cutoff}},
		options.Find().SetProjection(bson.M{"_id": 1, "publishingOwner": 1, "publishing": 1}))
	if err != nil {
		return nil, fmt.Errorf("failed to query stale publishing processes: %w", err)
	}
	defer func() { _ = cur.Close(ctx) }()
	var out []StalePublishClaim
	for cur.Next(ctx) {
		var claim StalePublishClaim
		if err := cur.Decode(&claim); err != nil {
			return nil, fmt.Errorf("failed to decode stale process claim: %w", err)
		}
		out = append(out, claim)
	}
	return out, cur.Err()
}

// ReclaimStalePublishClaim takes over a claim found by StaleVotingProcesses, only if it is still
// that same claim — same owner, same marker — and still stale: a compare-and-swap that writes a
// fresh marker and a new owner token, returned with true. Between the scan and this write another
// replica or a publish may have reclaimed the process (a new owner and a fresh marker), or the
// worker may have renewed it; neither must be touched, so the caller resets, reverses and clears
// only what it holds the claim to (ClearVotingProcessPublishing with the returned owner).
func (ms *MongoStorage) ReclaimStalePublishClaim(claim StalePublishClaim) (string, bool, error) {
	if claim.ID == bson.NilObjectID {
		return "", false, ErrInvalidData
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()
	now := time.Now()
	filter := bson.M{
		"_id":       claim.ID,
		"published": false,
		"$and": bson.A{
			bson.M{"publishing": bson.M{"$lt": now.Add(-PublishStaleAfter)}},
			// Mongo stores dates to the millisecond; the scan read it back at that precision
			bson.M{"publishing": claim.Publishing.UTC().Truncate(time.Millisecond)},
		},
	}
	if claim.Owner != "" {
		filter["publishingOwner"] = claim.Owner
	} else {
		filter["publishingOwner"] = bson.M{"$exists": false}
	}
	owner := internal.RandomHex(16)
	update := bson.M{"$set": bson.M{"publishing": now, "publishingOwner": owner}} //nolint:goconst
	res, err := ms.votingProcesses.UpdateOne(ctx, filter, update)
	if err != nil {
		return "", false, fmt.Errorf("failed to reclaim stale publish claim: %w", err)
	}
	if res.MatchedCount != 1 {
		return "", false, nil
	}
	return owner, true, nil
}

// DeleteVotingProcessesByOrg removes every voting process of an organization and all their
// questions, returning how many processes went. It is the bulk step of an organization teardown,
// which must have deleted the drafts first the way a draft delete does, refunding the paid ones:
// this touches no payment, and the payment rows are kept as the audit trail.
func (ms *MongoStorage) DeleteVotingProcessesByOrg(orgAddress common.Address) (int64, error) {
	if orgAddress.Cmp(common.Address{}) == 0 {
		return 0, ErrInvalidData
	}
	ms.keysLock.Lock()
	defer ms.keysLock.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()
	if _, err := ms.processesQuestions.DeleteMany(ctx, bson.M{"orgAddress": orgAddress}); err != nil {
		return 0, fmt.Errorf("failed to delete voting process questions: %w", err)
	}
	res, err := ms.votingProcesses.DeleteMany(ctx, bson.M{"orgAddress": orgAddress})
	if err != nil {
		return 0, fmt.Errorf("failed to delete voting processes: %w", err)
	}
	return res.DeletedCount, nil
}

// ClearVotingProcessPublishing clears the transient publishing marker set by
// ClaimVotingProcessForPublish, so a publish that fails after claiming does not leave the
// process permanently unclaimable. With a non-empty owner it only clears a claim that owner
// still holds, so a worker whose stale claim was reclaimed cannot wipe the new claimant's
// marker; an empty owner clears unconditionally. Stale markers found by the sweep are first
// taken over with ReclaimStalePublishClaim.
// No-op once the process is published.
func (ms *MongoStorage) ClearVotingProcessPublishing(id bson.ObjectID, owner string) error {
	if id == bson.NilObjectID {
		return ErrInvalidData
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()
	filter := bson.M{"_id": id, "published": false}
	if owner != "" {
		filter["publishingOwner"] = owner
	}
	update := bson.M{"$unset": bson.M{"publishing": "", "publishingOwner": ""}} //nolint:goconst
	if _, err := ms.votingProcesses.UpdateOne(ctx, filter, update); err != nil {
		return fmt.Errorf("failed to clear voting process publishing state: %w", err)
	}
	return nil
}

// SetVotingProcessPublished marks a process as published and clears the publishing marker.
// Called once, atomically, after every question of the process has been confirmed on-chain.
// A non-empty owner makes the write conditional on the publish claim still being held by that
// owner (ErrConflict otherwise), so a worker whose claim was reclaimed cannot flip the flag; an
// empty owner writes unconditionally (ErrNotFound when the process does not exist). startDate
// is the actual start of the on-chain elections (the chain assigns one when the process was
// created without a start date, meaning "start immediately"); a non-zero value replaces the
// stored date so reads expose when the process really started, while a zero value leaves the
// stored date untouched.
func (ms *MongoStorage) SetVotingProcessPublished(id bson.ObjectID, owner string, startDate time.Time) error {
	if id == bson.NilObjectID {
		return ErrInvalidData
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()
	set := bson.M{"published": true, "updatedAt": time.Now()}
	if !startDate.IsZero() {
		set["startDate"] = startDate
	}
	filter := bson.M{"_id": id}
	if owner != "" {
		filter["publishingOwner"] = owner
	}
	// every question has its election: no submitted tx is left to resolve
	update := bson.M{
		"$set":   set,
		"$unset": bson.M{"publishing": "", "publishingOwner": "", "publishSubmitted": ""}, //nolint:goconst
	}
	res, err := ms.votingProcesses.UpdateOne(ctx, filter, update)
	if err != nil {
		return fmt.Errorf("failed to mark voting process published: %w", err)
	}
	if res.MatchedCount == 0 {
		if owner != "" {
			return ErrConflict
		}
		return ErrNotFound
	}
	return nil
}

// ExtendVotingProcessEndDate stores endDate on a published voting process unless a later end is
// already stored, which it keeps: a late job retry never moves the end backwards. It returns
// ErrNotFound when no published process has that id.
func (ms *MongoStorage) ExtendVotingProcessEndDate(id bson.ObjectID, endDate time.Time) error {
	if id == bson.NilObjectID || endDate.IsZero() {
		return ErrInvalidData
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()
	published := bson.M{"_id": id, "published": true}
	res, err := ms.votingProcesses.UpdateOne(ctx,
		bson.M{"_id": id, "published": true, "endDate": bson.M{"$lte": endDate}},
		bson.M{"$set": bson.M{"endDate": endDate, "updatedAt": time.Now()}})
	if err != nil {
		return fmt.Errorf("failed to extend voting process end date: %w", err)
	}
	if res.MatchedCount > 0 {
		return nil
	}
	n, err := ms.votingProcesses.CountDocuments(ctx, published)
	if err != nil {
		return fmt.Errorf("failed to read voting process: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// SetVotingProcessEndDate stores endDate on a published voting process unconditionally, even
// backwards; the API stores ends with ExtendVotingProcessEndDate. It returns ErrNotFound when no
// published process has that id.
func (ms *MongoStorage) SetVotingProcessEndDate(id bson.ObjectID, endDate time.Time) error {
	if id == bson.NilObjectID || endDate.IsZero() {
		return ErrInvalidData
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()
	res, err := ms.votingProcesses.UpdateOne(ctx,
		bson.M{"_id": id, "published": true},
		bson.M{"$set": bson.M{"endDate": endDate, "updatedAt": time.Now()}})
	if err != nil {
		return fmt.Errorf("failed to set voting process end date: %w", err)
	}
	if res.MatchedCount == 0 {
		return ErrNotFound
	}
	return nil
}

// ProcessParentPublication is the on-chain outcome of publishing a process's parent election: its
// election id, the metadata document it points to and the hash committed for it, and the status it
// was created with.
type ProcessParentPublication struct {
	ID           bson.ObjectID
	UpstreamID   internal.HexBytes
	MetadataURL  string
	MetadataHash internal.HexBytes
	Status       string
}

// SetVotingProcessParentPublished records the parent election of a process once it is mined, in
// one targeted update that leaves the rest of the document untouched.
func (ms *MongoStorage) SetVotingProcessParentPublished(p *ProcessParentPublication) error {
	if p == nil || p.ID == bson.NilObjectID || len(p.UpstreamID) == 0 {
		return ErrInvalidData
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()
	set := bson.M{
		"upstreamId":     p.UpstreamID,   //nolint:goconst
		"metadataURL":    p.MetadataURL,  //nolint:goconst
		"metadataHash":   p.MetadataHash, //nolint:goconst
		"upstreamStatus": p.Status,       //nolint:goconst
	}
	res, err := ms.votingProcesses.UpdateOne(ctx, bson.M{"_id": p.ID}, bson.M{"$set": set})
	if err != nil {
		return fmt.Errorf("failed to set voting process parent election: %w", err)
	}
	if res.MatchedCount == 0 {
		return ErrNotFound
	}
	return nil
}

// SetVotingProcessUpstreamStatus sets the stored status of a process's parent election (targeted
// update), after a status change was submitted for it.
func (ms *MongoStorage) SetVotingProcessUpstreamStatus(id bson.ObjectID, status string) error {
	if id == bson.NilObjectID {
		return ErrInvalidData
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()
	update := bson.M{"$set": bson.M{"upstreamStatus": status}} //nolint:goconst
	res, err := ms.votingProcesses.UpdateOne(ctx, bson.M{"_id": id}, update)
	if err != nil {
		return fmt.Errorf("failed to set voting process upstream status: %w", err)
	}
	if res.MatchedCount == 0 {
		return ErrNotFound
	}
	return nil
}

// SetVotingProcessUpstreamStatusSynced is SetQuestionStatusSynced for a process's parent election:
// it reconciles the stored parent status (by on-chain id) to next, stamping upstreamSyncedAt, only
// while the stored status still equals prev. Used by the status syncer.
func (ms *MongoStorage) SetVotingProcessUpstreamStatusSynced(upstreamID internal.HexBytes, prev, next string) (bool, error) {
	if len(upstreamID) == 0 {
		return false, ErrInvalidData
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()
	filter := bson.M{"upstreamId": upstreamID, "upstreamStatus": prev}                       //nolint:goconst
	update := bson.M{"$set": bson.M{"upstreamStatus": next, "upstreamSyncedAt": time.Now()}} //nolint:goconst
	res, err := ms.votingProcesses.UpdateOne(ctx, filter, update)
	if err != nil {
		return false, fmt.Errorf("failed to set synced parent election status: %w", err)
	}
	return res.MatchedCount > 0, nil
}

// SyncableParentElectionsByOrg is SyncableQuestionsByOrg for the parent elections of an
// organization's processes: the refs of those whose stored status can still change on chain
// (READY|PAUSED|ENDED), for the managed-org delete guard to read live.
func (ms *MongoStorage) SyncableParentElectionsByOrg(orgAddress common.Address) ([]QuestionStatusRef, error) {
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()
	filter := bson.M{
		"orgAddress":     orgAddress,                                                                              //nolint:goconst
		"upstreamId":     bson.M{"$exists": true},                                                                 //nolint:goconst
		"upstreamStatus": bson.M{"$in": []string{QuestionStatusReady, QuestionStatusPaused, QuestionStatusEnded}}, //nolint:goconst
	}
	proj := options.Find().SetProjection(bson.M{"upstreamId": 1, "orgAddress": 1, "upstreamStatus": 1}) //nolint:goconst
	cur, err := ms.votingProcesses.Find(ctx, filter, proj)
	if err != nil {
		return nil, fmt.Errorf("failed to list syncable parent elections: %w", err)
	}
	var docs []struct {
		UpstreamID     internal.HexBytes `bson:"upstreamId"`
		OrgAddress     common.Address    `bson:"orgAddress"`
		UpstreamStatus string            `bson:"upstreamStatus"`
	}
	if err := cur.All(ctx, &docs); err != nil {
		return nil, fmt.Errorf("failed to decode syncable parent elections: %w", err)
	}
	refs := make([]QuestionStatusRef, 0, len(docs))
	for _, d := range docs {
		refs = append(refs, QuestionStatusRef{UpstreamID: d.UpstreamID, OrgAddress: d.OrgAddress, Status: d.UpstreamStatus})
	}
	return refs, nil
}
