package db

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/mail"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/vocdoni/saas-backend/internal"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.vocdoni.io/dvote/log"
)

// SetOrgMember creates a new orgMembers for an organization
// requires an existing organization
func (ms *MongoStorage) SetOrgMember(salt string, orgMember *OrgMember) (string, error) {
	// create a context with a timeout
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()

	// check that the org exists
	org, err := ms.Organization(orgMember.OrgAddress)
	if err != nil {
		if err == ErrNotFound {
			return "", ErrInvalidData
		}
		return "", fmt.Errorf("organization not found: %w", err)
	}

	member, errs, err := prepareOrgMember(org, orgMember, salt, time.Now(), backgroundHasher)
	if err != nil {
		return "", err
	}
	if len(errs) != 0 {
		return "", fmt.Errorf("%w: %s", ErrInvalidData, strings.Join(errorsAsStrings(errs), ", "))
	}

	updateDoc, err := dynamicUpdateDocument(member, nil)
	if err != nil {
		return "", err
	}
	ms.keysLock.Lock()
	defer ms.keysLock.Unlock()
	filter := bson.M{"_id": member.ID}
	opts := options.UpdateOne().SetUpsert(true)
	_, err = ms.orgMembers.UpdateOne(ctx, filter, updateDoc, opts)
	if err != nil {
		return "", err
	}

	// Ensure the auto group exists now that at least one member is present.
	if err := ms.EnsureAutoMemberGroup(orgMember.OrgAddress); err != nil {
		log.Warnw("could not ensure auto member group after SetOrgMember", "error", err)
	}

	return member.ID.Hex(), nil
}

// DelOrgMember removes an orgMember and revokes them from every census they were part of.
// The returned questions are those whose eligibility list became empty, so their elections are now
// whole-census and undersized on chain; the caller resizes them.
func (ms *MongoStorage) DelOrgMember(id string) ([]VotingProcessQuestion, error) {
	objID, err := bson.ObjectIDFromHex(id)
	if err != nil {
		return nil, ErrInvalidData
	}

	// Fetch the member first so we know which org it belongs to (needed for auto group cleanup).
	ctxFetch, cancelFetch := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancelFetch()
	var existing OrgMember
	if err := ms.orgMembers.FindOne(ctxFetch, bson.M{"_id": objID}).Decode(&existing); err != nil {
		if err == mongo.ErrNoDocuments {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("could not fetch member before deletion: %w", err)
	}

	// revoke before the memberbase write, and outside keysLock, which is not reentrant
	// the participant-row count is the caller's own DeletedCount below, not this one
	_, emptied, err := ms.RevokeMembersEverywhere([]string{id})
	if err != nil {
		return nil, fmt.Errorf("could not revoke member from censuses: %w", err)
	}

	ms.keysLock.Lock()
	defer ms.keysLock.Unlock()
	// create a context with a timeout
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()

	// delete the orgMember from the database using the ID
	filter := bson.M{"_id": objID}
	_, err = ms.orgMembers.DeleteOne(ctx, filter)
	if err != nil {
		return nil, err
	}

	// Clean up the auto group if the org now has no members.
	if err := ms.DeleteAutoMemberGroupIfEmpty(existing.OrgAddress); err != nil {
		log.Warnw("could not clean up auto member group after DelOrgMember", "error", err)
	}
	return emptied, nil
}

// OrgMember retrieves a orgMember from the DB based on it ID
func (ms *MongoStorage) OrgMember(orgAddress common.Address, id string) (*OrgMember, error) {
	objID, err := bson.ObjectIDFromHex(id)
	if err != nil {
		return nil, ErrInvalidData
	}

	// create a context with a timeout
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()

	orgMember := &OrgMember{}
	if err = ms.orgMembers.FindOne(ctx, bson.M{"_id": objID, "orgAddress": orgAddress}).Decode(orgMember); err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("failed to get orgMember: %w", err)
	}

	return orgMember, nil
}

// OrgMemberByMemberNumber retrieves a orgMember from the DB based on organization address and member number
func (ms *MongoStorage) OrgMemberByMemberNumber(orgAddress common.Address, memberNumber string) (*OrgMember, error) {
	if len(memberNumber) == 0 {
		return nil, ErrInvalidData
	}
	// create a context with a timeout
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()

	orgMember := &OrgMember{}
	if err := ms.orgMembers.FindOne(
		ctx, bson.M{"orgAddress": orgAddress, "memberNumber": memberNumber},
	).Decode(orgMember); err != nil {
		if err == mongo.ErrNoDocuments {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("failed to get orgMember: %w", err)
	}

	return orgMember, nil
}

// BulkOrgMembersJob is returned by SetBulkOrgMembers to provide the output.
// Each entry in Errors is prefixed with "line N:", where N is the 1-based
// position of the offending member in the submitted list.
type BulkOrgMembersJob struct {
	Progress int
	Total    int
	Added    int
	Errors   []error
	// MemberIDs are the hex ids of the members actually inserted, so the caller can propagate
	// them to the censuses the organization's auto group backs.
	MemberIDs []string
}

// ErrorsAsStrings returns the errors as a slice of strings
func (j *BulkOrgMembersJob) ErrorsAsStrings() []string {
	return errorsAsStrings(j.Errors)
}

// bulkOrgMembersProgress holds the job state addOrgMemberBatches accumulates while its progress
// reporter ticks concurrently. The reporter must never publish the shared struct: a consumer reads
// the value it received while the batch loop is still writing, so every send is a snapshot taken
// under the mutex.
type bulkOrgMembersProgress struct {
	mu  sync.Mutex
	job BulkOrgMembersJob
}

// record folds one finished batch into the job state.
func (p *bulkOrgMembersProgress) record(memberIDs []string, errs []error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.job.Added += len(memberIDs)
	p.job.MemberIDs = append(p.job.MemberIDs, memberIDs...)
	p.job.Errors = append(p.job.Errors, errs...)
	p.job.Progress = int(float64(p.job.Added) / float64(p.job.Total) * 100)
}

// snapshot returns a copy that stays valid once the next batch starts writing.
func (p *bulkOrgMembersProgress) snapshot() *BulkOrgMembersJob {
	p.mu.Lock()
	defer p.mu.Unlock()
	snap := p.job
	snap.Errors = slices.Clone(p.job.Errors)
	snap.MemberIDs = slices.Clone(p.job.MemberIDs)
	return &snap
}

// HashMemberPassword returns the stored form of a member password: the argon2 hash of the client
// hash the member's password arrives as, salted with the service password salt followed by the
// member ID in hex. The member ID makes the salt unique per member, so members sharing a password
// (say, an initial one an organizer handed out) store different hashes, and one guess cannot be
// tried against all of them at once. Both the write path (prepareOrgMember) and the CSP check use
// it, so they cannot drift apart.
func HashMemberPassword(salt string, memberID bson.ObjectID, clientHash string) []byte {
	return internal.HashPassword(salt+memberID.Hex(), clientHash)
}

// memberHasher computes the argon2 hashes a member write stores: its phone and its password. Bulk
// writes use backgroundHasher, which never fails and holds at most one shared hashing slot for all
// of them; a write a request handler waits on uses requestHasher, which gives up with
// internal.ErrHashingBusy instead of waiting behind running imports.
type memberHasher struct {
	phone    func(phone string, org *Organization) (HashedPhone, error)
	password func(salt string, memberID bson.ObjectID, clientHash string) ([]byte, error)
}

// backgroundHasher is the memberHasher of bulk member writes (imports, census population).
var backgroundHasher = memberHasher{
	phone: func(phone string, org *Organization) (HashedPhone, error) {
		return hashPhoneWith(phone, org, func(addr common.Address, normalized string) ([]byte, error) {
			return internal.HashOrgDataBackground(addr, normalized), nil
		})
	},
	password: func(salt string, memberID bson.ObjectID, clientHash string) ([]byte, error) {
		return internal.HashPasswordBackground(salt+memberID.Hex(), clientHash), nil
	},
}

// requestHasher is the memberHasher of a member write a request handler waits on.
func requestHasher(ctx context.Context) memberHasher {
	return memberHasher{
		phone: func(phone string, org *Organization) (HashedPhone, error) {
			return NewHashedPhoneContext(ctx, phone, org)
		},
		password: func(salt string, memberID bson.ObjectID, clientHash string) ([]byte, error) {
			return HashMemberPasswordContext(ctx, salt, memberID, clientHash)
		},
	}
}

// HashMemberPasswordContext is HashMemberPassword for a request handler: the hash runs in the
// service-wide argon2 slots, and it gives up with internal.ErrHashingBusy when none frees up within
// internal.HashSlotWait or ctx ends first (see internal.HashPasswordContext).
func HashMemberPasswordContext(ctx context.Context, salt string, memberID bson.ObjectID, clientHash string) ([]byte, error) {
	return internal.HashPasswordContext(ctx, salt+memberID.Hex(), clientHash)
}

// prepareOrgMember processes a member for storage by:
//   - Normalizing the fields that feed the CSP login hash (OrgMember.Normalized)
//   - Setting the organization address
//   - Setting the creation timestamp
//   - Validating what Normalized only canonicalized (email, birthdate)
//   - Hashing sensitive data (email, phone, password) with hasher
//   - Not including original sensitive data
//
// The []error are the member's validation errors, which leave the offending field empty. The error
// is a hash that could not be computed (only a requestHasher's internal.ErrHashingBusy): then the
// member must not be stored at all.
func prepareOrgMember(org *Organization, m *OrgMember, salt string, currentTime time.Time, hasher memberHasher) (
	*OrgMember, []error, error,
) {
	// Normalize every field that can feed the login hash, so what is stored is
	// byte-identical to what the CSP recomputes from a login request. Whitespace
	// picked up from a spreadsheet or CSV import would otherwise make the member
	// impossible to authenticate.
	member := *m.Normalized()
	// named errs, not errors: this file imports the errors package
	var errs []error

	// Assign a new internal ID if not provided
	if member.ID == bson.NilObjectID {
		member.ID = bson.NewObjectID()
		member.CreatedAt = currentTime
	} else {
		member.UpdatedAt = currentTime
	}
	member.OrgAddress = org.Address

	// validate the (already normalized) email
	if member.Email != "" {
		if _, err := mail.ParseAddress(member.Email); err != nil {
			errs = append(errs, fmt.Errorf("invalid email %q: %w", member.Email, err))
			// If email is invalid, set it to empty and store the error
			member.Email = ""
		}
	}

	// Hash phone if present
	if member.PlaintextPhone != "" {
		phone, err := hasher.phone(member.PlaintextPhone, org)
		switch {
		case errors.Is(err, internal.ErrHashingBusy):
			return nil, nil, err
		case err != nil:
			// the error already identifies the offending phone number
			errs = append(errs, err)
		default:
			member.Phone = phone
		}
		member.PlaintextPhone = ""
	}

	// Hash password if present, with the member ID assigned above as part of its salt
	if member.Password != "" {
		hashed, err := hasher.password(salt, member.ID, member.Password)
		if err != nil {
			return nil, nil, err
		}
		member.HashedPass = hashed
		member.Password = ""
	}

	// Check that the birthdate is valid
	if len(member.BirthDate) > 0 {
		var err error
		member.ParsedBirthDate, member.BirthDate, err = internal.ParseBirthDate(member.BirthDate)
		if err != nil {
			errs = append(errs, err)
			member.BirthDate = "" // Reset invalid birthdate
			member.ParsedBirthDate = time.Time{}
		}
	}
	return &member, errs, nil
}

// createOrgMemberBulkOperations creates a batch of members using bulk write operations,
// and returns the hex ids of the members inserted plus any errors encountered.
// firstLine is the 1-based position of members[0] in the originally submitted list;
// validation errors are prefixed with the line each offending member sits at, so
// users can locate it in the imported file.
func (ms *MongoStorage) createOrgMemberBulkOperations(
	org *Organization,
	members []*OrgMember,
	salt string,
	currentTime time.Time,
	firstLine int,
) ([]string, []error) {
	var preparedMembers []any
	var errs []error

	for i, m := range members {
		// Prepare the member
		// a backgroundHasher never fails, so only validation errors can come back
		member, validationErrors, _ := prepareOrgMember(org, m, salt, currentTime, backgroundHasher)
		for _, err := range validationErrors {
			errs = append(errs, fmt.Errorf("line %d: %w", firstLine+i, err))
		}
		preparedMembers = append(preparedMembers, member)
	}

	if len(preparedMembers) == 0 {
		return nil, errs
	}

	// Only lock the mutex during the actual database operations
	ms.keysLock.Lock()
	defer ms.keysLock.Unlock()

	// Create a new context for the batch
	batchCtx, batchCancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer batchCancel()

	// Execute the bulk write operations
	result, err := ms.orgMembers.InsertMany(batchCtx, preparedMembers)
	if err != nil {
		log.Warnw("error during bulk addition of members batch", "error", err)
		errs = append(errs, fmt.Errorf("lines %d-%d: %w", firstLine, firstLine+len(members)-1, err))
	}
	if result == nil {
		return nil, errs
	}

	insertedIDs := make([]string, 0, len(result.InsertedIDs))
	for _, id := range result.InsertedIDs {
		oid, ok := id.(bson.ObjectID)
		if !ok {
			// InsertMany echoes back the _id prepareOrgMember set, so this cannot happen unless
			// that changes; dropping the id is better than propagating a wrong one to a census.
			log.Warnw("unexpected inserted id type in bulk member add", "id", id)
			continue
		}
		insertedIDs = append(insertedIDs, oid.Hex())
	}

	return insertedIDs, errs
}

// startOrgMemberProgressReporter starts a goroutine that reports progress periodically
func startOrgMemberProgressReporter(
	ctx context.Context,
	progressChan chan<- *BulkOrgMembersJob,
	progress *bulkOrgMembersProgress,
) {
	defer close(progressChan)

	if progress.snapshot().Total == 0 {
		return
	}

	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()

	// Send initial progress
	progressChan <- progress.snapshot()

	for {
		select {
		case <-ticker.C:
			progressChan <- progress.snapshot()
		case <-ctx.Done():
			// Send final progress (100%)
			progressChan <- progress.snapshot()
			return
		}
	}
}

// addOrgMemberBatches processes new members in batches and sends progress updates
func (ms *MongoStorage) addOrgMemberBatches(
	org *Organization,
	orgMembers []*OrgMember,
	salt string,
	progressChan chan<- *BulkOrgMembersJob,
) {
	if len(orgMembers) == 0 {
		close(progressChan)
		return
	}

	// Process members in batches of 200
	batchSize := 200
	total := len(orgMembers)
	currentTime := time.Now()

	progress := &bulkOrgMembersProgress{job: BulkOrgMembersJob{Total: total, Errors: []error{}}}

	// Create a context for the progress reporter
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Start progress reporter in a separate goroutine. It ticks while this loop runs, so the job
	// state it reads is only ever touched through progress.
	go startOrgMemberProgressReporter(
		ctx,
		progressChan,
		progress,
	)

	// Process members in batches
	for start := 0; start < total; start += batchSize {
		// Calculate end index for current batch
		end := min(start+batchSize, total)

		// Process the batch and get the ids of the members added
		memberIDs, errs := ms.createOrgMemberBulkOperations(
			org,
			orgMembers[start:end],
			salt,
			currentTime,
			start+1,
		)

		progress.record(memberIDs, errs)
	}

	// Ensure the auto group exists now that members have been added.
	if progress.snapshot().Added > 0 {
		ms.keysLock.Lock()
		defer ms.keysLock.Unlock()
		if err := ms.EnsureAutoMemberGroup(org.Address); err != nil {
			log.Warnw("could not ensure auto member group after bulk add", "error", err)
		}
	}
}

// AddBulkOrgMembers adds multiple organization members to the database in batches of 200 entries.
// Requires an existing organization.
// Returns a channel that sends the percentage of members processed every 10 seconds.
// This function must be called in a goroutine.
func (ms *MongoStorage) AddBulkOrgMembers(org *Organization, members []*OrgMember, salt string,
) (chan *BulkOrgMembersJob, error) {
	// Early returns for invalid input
	if len(members) == 0 {
		return nil, nil // Not an error, just no work to do
	}
	if org.Address.Cmp(common.Address{}) == 0 {
		return nil, ErrInvalidData
	}

	// Start processing in a goroutine
	progressChan := make(chan *BulkOrgMembersJob, 10)
	go ms.addOrgMemberBatches(org, members, salt, progressChan)
	return progressChan, nil
}

// UpsertOrgMemberAndCensusParticipants applies update to an organization member, creating the
// member if it does not exist yet, and recomputes the member's login hashes in every census they
// participate in. The update is applied over the stored member under the keys lock and the result
// is written whole, so every census hash is computed from the member as it is actually stored.
// The returned bool reports whether the member was created rather than updated, so callers can
// propagate a brand new member to the censuses of the organization's auto group. The member's phone
// and password are hashed for reqCtx, the waiting request (see requestHasher): when no hashing slot
// frees up in time it returns internal.ErrHashingBusy and writes nothing.
func (ms *MongoStorage) UpsertOrgMemberAndCensusParticipants(reqCtx context.Context, org *Organization,
	update *OrgMemberUpdate, salt string,
) (bson.ObjectID, bool, error) {
	if org.Address.Cmp(common.Address{}) == 0 {
		return bson.NilObjectID, false, ErrInvalidData
	}

	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()

	ms.keysLock.Lock()
	defer ms.keysLock.Unlock()

	// A read failure must not be swallowed: applying the update over an empty member would wipe
	// the stored data and lock the voter out of every census.
	created := false
	stored := OrgMember{Weight: 1}
	switch err := ms.orgMembers.FindOne(ctx, bson.M{"_id": update.ID}).Decode(&stored); {
	case err == nil:
		if stored.OrgAddress != org.Address {
			return bson.NilObjectID, false, fmt.Errorf("%w: modifying orgAddress is not allowed", ErrInvalidData)
		}
	case errors.Is(err, mongo.ErrNoDocuments):
		created = true
	default:
		return bson.NilObjectID, false, fmt.Errorf("failed to read stored org member: %w", err)
	}

	now := time.Now()
	preparedMember, validationErrors, err := prepareOrgMember(org, update.applyTo(stored), salt, now, requestHasher(reqCtx))
	if err != nil {
		return bson.NilObjectID, false, err
	}
	if len(validationErrors) > 0 {
		return bson.NilObjectID, false, fmt.Errorf("%w: %s", ErrInvalidData,
			strings.Join(errorsAsStrings(validationErrors), ", "))
	}
	// prepareOrgMember only stamps CreatedAt when it assigns the ID, not for a client-chosen one
	if created {
		preparedMember.CreatedAt = now
	}

	// Update the census participants first, to bail out early in case this would create any duplicates conflict
	if err := ms.updateCensusParticipantsForMember(ctx, preparedMember); err != nil {
		return bson.NilObjectID, false, fmt.Errorf("failed to update census participants: %w", err)
	}

	filter := bson.M{"_id": preparedMember.ID}
	opts := options.Replace().SetUpsert(true)
	if _, err := ms.orgMembers.ReplaceOne(ctx, filter, preparedMember, opts); err != nil {
		return bson.NilObjectID, false, fmt.Errorf("failed to upsert org member: %w", err)
	}

	// Ensure the auto group exists now that at least one member is present.
	if err := ms.EnsureAutoMemberGroup(org.Address); err != nil {
		log.Warnw("could not ensure auto member group after upsert", "error", err)
	}

	return preparedMember.ID, created, nil
}

// NewOrgMember is a member to prepare with PrepareNewOrgMember: Update for Org, hashed with Salt.
type NewOrgMember struct {
	Org    *Organization
	Update *OrgMemberUpdate
	Salt   string
}

// PrepareNewOrgMember prepares m.Update as a new member of m.Org for InsertPreparedOrgMember: it assigns
// a missing ID and hashes the phone, and the password with that ID for ctx (requestHasher), keeping no
// plaintext. Validation fails with ErrInvalidData, no hashing slot in time with internal.ErrHashingBusy.
func PrepareNewOrgMember(ctx context.Context, m NewOrgMember) (*OrgMember, error) {
	org, update, salt := m.Org, m.Update, m.Salt
	if org == nil || org.Address.Cmp(common.Address{}) == 0 || update == nil {
		return nil, ErrInvalidData
	}
	now := time.Now()
	member, validationErrors, err := prepareOrgMember(org, update.applyTo(OrgMember{Weight: 1}), salt, now, requestHasher(ctx))
	if err != nil {
		return nil, err
	}
	if len(validationErrors) > 0 {
		return nil, fmt.Errorf("%w: %s", ErrInvalidData, strings.Join(errorsAsStrings(validationErrors), ", "))
	}
	member.CreatedAt, member.UpdatedAt = now, time.Time{}
	member.PlaintextPhone, member.Password = "", ""
	return member, nil
}

// InsertPreparedOrgMember writes a member PrepareNewOrgMember prepared for org, and reports whether
// it created it: a member with its ID already in org is left as it is, so a retried write is a
// no-op. Its ID in another organization, or a duplicate of a unique field, is ErrInvalidData.
func (ms *MongoStorage) InsertPreparedOrgMember(org *Organization, member *OrgMember) (bool, error) {
	if org == nil || member == nil || member.ID.IsZero() || member.OrgAddress != org.Address ||
		org.Address.Cmp(common.Address{}) == 0 {
		return false, ErrInvalidData
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()

	ms.keysLock.Lock()
	defer ms.keysLock.Unlock()

	var stored struct {
		OrgAddress common.Address `bson:"orgAddress"`
	}
	err := ms.orgMembers.FindOne(ctx, bson.M{"_id": member.ID},
		options.FindOne().SetProjection(bson.M{"orgAddress": 1})).Decode(&stored)
	switch {
	case err == nil && stored.OrgAddress != org.Address:
		return false, fmt.Errorf("%w: the member id belongs to another organization", ErrInvalidData)
	case err == nil:
		return false, nil
	case !errors.Is(err, mongo.ErrNoDocuments):
		return false, fmt.Errorf("failed to read stored org member: %w", err)
	}
	if _, err := ms.orgMembers.InsertOne(ctx, member); err != nil {
		if mongo.IsDuplicateKeyError(err) {
			return false, fmt.Errorf("%w: %v", ErrInvalidData, err)
		}
		return false, fmt.Errorf("failed to insert org member: %w", err)
	}
	// as UpsertOrgMemberAndCensusParticipants: the auto group exists once a member does
	if err := ms.EnsureAutoMemberGroup(org.Address); err != nil {
		log.Warnw("could not ensure auto member group after insert", "error", err)
	}
	return true, nil
}

// ValidateOrgMembers returns ErrInvalidData unless every id names a member of orgAddress. A read
// error is returned as is, so a caller never takes a database failure for a bad request.
func (ms *MongoStorage) ValidateOrgMembers(orgAddress common.Address, memberIDs []string) error {
	if len(memberIDs) == 0 {
		return fmt.Errorf("%w: no members provided", ErrInvalidData)
	}
	owned, err := ms.FilterOrgMemberIDs(orgAddress, memberIDs)
	if err != nil {
		return err
	}
	ownedSet := make(map[string]bool, len(owned))
	for _, id := range owned {
		ownedSet[id] = true
	}
	for _, id := range memberIDs {
		if !ownedSet[id] {
			return fmt.Errorf("%w: %s is not a member of the organization", ErrInvalidData, id)
		}
	}
	return nil
}

// OrgMemberIDFree reports whether no member of any organization has id, so a client-chosen id
// can be refused before anything is charged.
func (ms *MongoStorage) OrgMemberIDFree(id bson.ObjectID) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()
	n, err := ms.orgMembers.CountDocuments(ctx, bson.M{"_id": id})
	if err != nil {
		return false, fmt.Errorf("failed to look up org member id: %w", err)
	}
	return n == 0, nil
}

// updateCensusParticipantsForMember updates all census participants where participantID == orgMemberID
func (ms *MongoStorage) updateCensusParticipantsForMember(ctx context.Context, member *OrgMember) error {
	// Find all census participants for this member
	cursor, err := ms.censusParticipants.Find(ctx, bson.M{"participantID": member.ID.Hex()})
	if err != nil {
		return fmt.Errorf("failed to find census participants: %w", err)
	}
	defer func() {
		if err := cursor.Close(ctx); err != nil {
			log.Warnw("error closing cursor", "error", err)
		}
	}()

	var participants []CensusParticipant
	if err := cursor.All(ctx, &participants); err != nil {
		return fmt.Errorf("failed to decode census participants: %w", err)
	}

	// Two phases: validate every census first, collecting the planned writes, and only then
	// apply them. Writing as we validate would leave the participants of the already-processed
	// censuses changed when a later census reports a duplicate conflict, so the member's hashes
	// would no longer match its stored data in some censuses but not others.
	type plannedWrite struct {
		filter bson.M
		update bson.M
	}
	writes := make([]plannedWrite, 0, len(participants))
	for _, participant := range participants {
		// Get the census to find AuthFields and TwoFaFields
		census, err := ms.Census(participant.CensusID)
		if err != nil {
			return fmt.Errorf("failed to get census %s: %w", participant.CensusID, err)
		}

		participantFilter := bson.M{
			"participantID": participant.ParticipantID,
			"censusId":      participant.CensusID,
		}
		// the edit left the member without the data to log in: drop its login hashes rather than
		// re-hash it, so it can neither log in nor clash with another participant
		if census.MemberMissingLoginData(member) {
			writes = append(writes, plannedWrite{
				filter: participantFilter,
				update: bson.M{
					"$unset": bson.M{"loginHash": "", "loginHashEmail": "", "loginHashPhone": ""},
					"$set":   bson.M{"updatedAt": time.Now()},
				},
			})
			continue
		}

		// Calculate new hashes based on census configuration
		hashes := calculateParticipantHashesBson(*census, *member)

		// First "simulate" the update, checks that no conflicts would arise when trying to
		// update all census participants where participantID == orgMemberID
		findFilter := loginHashesFilter(participant.CensusID, hashes,
			bson.M{"participantID": bson.M{"$ne": participant.ParticipantID}})
		count, err := ms.censusParticipants.CountDocuments(ctx, findFilter)
		if err != nil {
			return fmt.Errorf("error counting documents for member %s in census %s: %w",
				participant.ParticipantID, participant.CensusID, err)
		}
		if count > 0 {
			return fmt.Errorf("member %s in census %s: %w",
				participant.ParticipantID, participant.CensusID, ErrUpdateWouldCreateDuplicates)
		}

		// Prepare update document for census participant
		set := maps.Clone(hashes)
		set["updatedAt"] = time.Now()
		writes = append(writes, plannedWrite{filter: participantFilter, update: bson.M{"$set": set}})
	}

	// every census validated: apply the writes
	for _, w := range writes {
		if _, err := ms.censusParticipants.UpdateOne(ctx, w.filter, w.update); err != nil {
			return fmt.Errorf("failed to update census participant %v: %w", w.filter["participantID"], err)
		}
	}

	return nil
}

// OrgMemberSortField identifies the column an organization's member list is
// ordered by. Only the values declared as constants below are valid.
type OrgMemberSortField string

const (
	OrgMemberSortFieldName         OrgMemberSortField = "name"
	OrgMemberSortFieldSurname      OrgMemberSortField = "surname"
	OrgMemberSortFieldEmail        OrgMemberSortField = "email"
	OrgMemberSortFieldMemberNumber OrgMemberSortField = "memberNumber"
)

// orgMemberSortKeys maps each sort field to its full sort key, tie-breakers
// included so pages are stable. The member_sort_indexes migration creates one
// collated index per key; keep both in sync.
var orgMemberSortKeys = map[OrgMemberSortField][]string{
	OrgMemberSortFieldName:         {"name", "surname", "_id"},
	OrgMemberSortFieldSurname:      {"surname", "name", "_id"},
	OrgMemberSortFieldEmail:        {"email", "_id"},
	OrgMemberSortFieldMemberNumber: {"memberNumber", "_id"},
}

// IsValid reports whether the field is one of the supported sort fields.
func (f OrgMemberSortField) IsValid() bool {
	_, ok := orgMemberSortKeys[f]
	return ok
}

// orgMemberSortCollation orders member columns the way a person reads them:
// case- and accent-insensitive (ICU primary strength), with digit runs compared
// as numbers ("63" before "273"). Queries must use it to be served by the sort
// indexes.
var orgMemberSortCollation = &options.Collation{Locale: "en", Strength: 1, NumericOrdering: true}

// OrgMembersQuery selects a page of an organization's members. An empty
// SortBy orders by name.
type OrgMembersQuery struct {
	Page       int64
	Limit      int64
	Search     string
	SortBy     OrgMemberSortField
	Descending bool
}

// OrgMembers retrieves paginated orgMembers for an organization from the DB
func (ms *MongoStorage) OrgMembers(orgAddress common.Address, query OrgMembersQuery) (int64, []*OrgMember, error) {
	if orgAddress.Cmp(common.Address{}) == 0 {
		return 0, nil, ErrInvalidData
	}
	sortBy := query.SortBy
	if sortBy == "" {
		sortBy = OrgMemberSortFieldName
	}
	sortKeys, ok := orgMemberSortKeys[sortBy]
	if !ok {
		return 0, nil, fmt.Errorf("%w: unknown sort field %q", ErrInvalidData, sortBy)
	}
	// match the search term literally: a raw pattern can fail to compile or backtrack catastrophically
	search := regexp.QuoteMeta(query.Search)

	// Create filter
	filter := bson.M{
		"orgAddress": orgAddress,
	}
	if len(search) > 0 {
		filter["$or"] = []bson.M{
			{"email": bson.M{"$regex": search, "$options": "i"}},
			{"memberNumber": bson.M{"$regex": search, "$options": "i"}},
			{"nationalId": bson.M{"$regex": search, "$options": "i"}},
			{"name": bson.M{"$regex": search, "$options": "i"}},
			{"surname": bson.M{"$regex": search, "$options": "i"}},
			{"birthDate": bson.M{"$regex": search, "$options": "i"}},
		}
	}

	direction := 1
	if query.Descending {
		direction = -1
	}
	sort := make(bson.D, 0, len(sortKeys))
	for _, key := range sortKeys {
		sort = append(sort, bson.E{Key: key, Value: direction})
	}
	findOptions := options.Find().SetSort(sort).SetCollation(orgMemberSortCollation)

	return paginatedDocuments[*OrgMember](ms.orgMembers, query.Page, query.Limit, filter, findOptions)
}

// DeleteOrgMembers removes the given members and revokes them from every census they were part of.
// The returned questions are those whose eligibility list became empty, so their elections are now
// whole-census and undersized on chain; the caller resizes them.
func (ms *MongoStorage) DeleteOrgMembers(
	orgAddress common.Address, ids []string,
) (int, []VotingProcessQuestion, error) {
	if orgAddress.Cmp(common.Address{}) == 0 {
		return 0, nil, ErrInvalidData
	}
	if len(ids) == 0 {
		return 0, nil, nil
	}
	// Convert string IDs to ObjectIDs
	var oids []bson.ObjectID
	for _, id := range ids {
		objID, err := bson.ObjectIDFromHex(id)
		if err != nil {
			return 0, nil, fmt.Errorf("invalid member ID %s: %w", id, ErrInvalidData)
		}
		oids = append(oids, objID)
	}

	// Scope the ids to this organization before revoking anything. The delete below is org-scoped
	// but the revocation is not: it resolves the censuses to touch from the member ids alone, so an
	// id belonging to another organization would be revoked from that organization's censuses while
	// this delete matched nothing.
	scoped, err := ms.FilterOrgMemberIDs(orgAddress, ids)
	if err != nil {
		return 0, nil, fmt.Errorf("could not scope member ids to the organization: %w", err)
	}

	// revoke before the memberbase write, and outside keysLock, which is not reentrant
	_, emptied, err := ms.RevokeMembersEverywhere(scoped)
	if err != nil {
		return 0, nil, fmt.Errorf("could not revoke members from censuses: %w", err)
	}

	// create a context with a timeout
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// create the filter for the delete operation
	filter := bson.M{
		"orgAddress": orgAddress,
		"_id": bson.M{
			"$in": oids,
		},
	}

	deleted, err := ms.deleteOrgMembersLocked(ctx, orgAddress, filter, oids)
	if err != nil {
		return 0, nil, err
	}
	// the members are gone: revoke them once more to drop any participant a concurrent census
	// build wrote back between the first revocation and the delete
	emptied = append(emptied, ms.sweepRevokedMembers(scoped)...)
	return deleted, emptied, nil
}

// deleteOrgMembersLocked deletes the org members matching filter and unlinks the given ids from
// the organization's groups, under keysLock. It reports how many members were deleted.
func (ms *MongoStorage) deleteOrgMembersLocked(
	ctx context.Context, orgAddress common.Address, filter bson.M, oids []bson.ObjectID,
) (int, error) {
	ms.keysLock.Lock()
	defer ms.keysLock.Unlock()

	result, err := ms.orgMembers.DeleteMany(ctx, filter)
	if err != nil {
		return 0, fmt.Errorf("failed to delete orgMembers: %w", err)
	}

	// Convert ObjectIDs to string IDs for group updates (groups store member IDs as strings)
	var stringIDs []string
	for _, oid := range oids {
		stringIDs = append(stringIDs, oid.Hex())
	}

	// Update all groups to remove the deleted member IDs from their MemberIDs arrays
	groupFilter := bson.M{
		"orgAddress": orgAddress,
		"memberIds": bson.M{
			"$in": stringIDs,
		},
	}

	// Use $pull to remove the deleted member IDs from all groups that contain them
	groupUpdate := bson.M{
		"$pull": bson.M{
			"memberIds": bson.M{
				"$in": stringIDs,
			},
		},
		"$set": bson.M{
			"updatedAt": time.Now(),
		},
	}

	_, err = ms.orgMemberGroups.UpdateMany(ctx, groupFilter, groupUpdate)
	if err != nil {
		return 0, fmt.Errorf("failed to update groups after deleting orgMembers: %w", err)
	}

	// Clean up the auto group if the org now has no members.
	if err := ms.DeleteAutoMemberGroupIfEmpty(orgAddress); err != nil {
		log.Warnw("could not clean up auto member group after DeleteOrgMembers", "error", err)
	}

	return int(result.DeletedCount), nil
}

// sweepRevokedMembers revokes already deleted members from every census once more. Member deletion
// revokes before deleting, so a failed revocation leaves everything retryable; but a census build
// that read a member before that revocation can still write its participant afterwards, leaving a
// row for a member that no longer exists (counted in the census size and weight). The sweep drops
// those. It is best-effort: the members are already deleted, so a failure is only logged. It
// returns the questions the sweep emptied, if any.
func (ms *MongoStorage) sweepRevokedMembers(memberIDs []string) []VotingProcessQuestion {
	if afterMemberDeleteHook != nil {
		afterMemberDeleteHook(memberIDs)
	}
	_, emptied, err := ms.RevokeMembersEverywhere(memberIDs)
	if err != nil {
		log.Warnw("could not sweep census participants of deleted members", "members", len(memberIDs), "error", err)
		return nil
	}
	return emptied
}

// afterMemberDeleteHook, when set (tests only), runs between a member deletion and its revocation
// sweep, to simulate a concurrent census build writing a participant back.
var afterMemberDeleteHook func(memberIDs []string)

// DeleteAllOrgMembers removes all members from an organization, revoking them from every census
// they were part of. The returned questions are those whose eligibility list became empty.
func (ms *MongoStorage) DeleteAllOrgMembers(orgAddress common.Address) (int, []VotingProcessQuestion, error) {
	if orgAddress.Cmp(common.Address{}) == 0 {
		return 0, nil, ErrInvalidData
	}

	memberIDs, err := ms.GetAllOrgMemberIDs(orgAddress)
	if err != nil {
		return 0, nil, fmt.Errorf("could not list members before deletion: %w", err)
	}
	// revoke before the memberbase write, and outside keysLock, which is not reentrant
	_, emptied, err := ms.RevokeMembersEverywhere(memberIDs)
	if err != nil {
		return 0, nil, fmt.Errorf("could not revoke members from censuses: %w", err)
	}

	// create a context with a timeout
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// create the filter for the delete operation - only organization address
	filter := bson.M{
		"orgAddress": orgAddress,
	}

	deleted, err := ms.deleteAllOrgMembersLocked(ctx, orgAddress, filter)
	if err != nil {
		return 0, nil, err
	}
	// see DeleteOrgMembers: drop participants a concurrent census build wrote back meanwhile
	emptied = append(emptied, ms.sweepRevokedMembers(memberIDs)...)
	return deleted, emptied, nil
}

// deleteAllOrgMembersLocked deletes the org members matching filter and empties the
// organization's groups, under keysLock. It reports how many members were deleted.
func (ms *MongoStorage) deleteAllOrgMembersLocked(ctx context.Context, orgAddress common.Address, filter bson.M) (int, error) {
	ms.keysLock.Lock()
	defer ms.keysLock.Unlock()

	result, err := ms.orgMembers.DeleteMany(ctx, filter)
	if err != nil {
		return 0, fmt.Errorf("failed to delete all orgMembers: %w", err)
	}

	// Update all groups to remove the deleted member IDs
	groupFilter := bson.M{
		"orgAddress": orgAddress,
	}
	groupUpdate := bson.M{
		"$set": bson.M{
			"memberIds": []string{},
			"updatedAt": time.Now(),
		},
	}

	_, err = ms.orgMemberGroups.UpdateMany(ctx, groupFilter, groupUpdate)
	if err != nil {
		return 0, fmt.Errorf("failed to update groups after deleting all orgMembers: %w", err)
	}

	// All members are gone — remove the auto group too.
	if err := ms.deleteAutoMemberGroup(orgAddress); err != nil {
		log.Warnw("could not delete auto member group after DeleteAllOrgMembers", "error", err)
	}

	return int(result.DeletedCount), nil
}

// GetAllOrgMemberIDs retrieves all member IDs for an organization
func (ms *MongoStorage) GetAllOrgMemberIDs(orgAddress common.Address) ([]string, error) {
	if orgAddress.Cmp(common.Address{}) == 0 {
		return nil, ErrInvalidData
	}

	// create a context with a timeout
	ctx, cancel := context.WithTimeout(context.Background(), bulkTimeout)
	defer cancel()

	// Create filter for the organization
	filter := bson.M{
		"orgAddress": orgAddress,
	}

	// Only select the _id field for efficiency
	projection := bson.M{
		"_id": 1,
	}

	cursor, err := ms.orgMembers.Find(ctx, filter, options.Find().SetProjection(projection))
	if err != nil {
		return nil, fmt.Errorf("failed to find org members: %w", err)
	}
	defer func() {
		if err := cursor.Close(ctx); err != nil {
			log.Warnw("error closing cursor", "error", err)
		}
	}()

	var memberIDs []string
	for cursor.Next(ctx) {
		var member struct {
			ID bson.ObjectID `bson:"_id"`
		}
		if err := cursor.Decode(&member); err != nil {
			return nil, fmt.Errorf("failed to decode member ID: %w", err)
		}
		memberIDs = append(memberIDs, member.ID.Hex())
	}

	if err := cursor.Err(); err != nil {
		return nil, fmt.Errorf("cursor error: %w", err)
	}

	return memberIDs, nil
}

// CountOrgMembers  counts the number of the organization members
func (ms *MongoStorage) CountOrgMembers(orgAddress common.Address) (int64, error) {
	if orgAddress.Cmp(common.Address{}) == 0 {
		return 0, ErrInvalidData
	}

	// create a context with a timeout
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()

	// Create filter - draft processes have nil address, published processes have non-nil address
	filter := bson.M{
		"orgAddress": orgAddress,
	}

	// Count total documents
	return ms.orgMembers.CountDocuments(ctx, filter)
}

// FilterOrgMemberIDs returns, in input order, the subset of ids that identify members of
// orgAddress. Malformed, unknown and foreign ids are dropped rather than rejected: on the wire
// such an id has always deleted nothing, and the census cascade must see exactly the set the
// memberbase write will.
//
// The cascade derives the censuses to touch from the member ids themselves, so an id that reaches
// it unscoped revokes a member of another organization — participants, eligibility lists and CSP
// sessions included. Every caller must filter first.
func (ms *MongoStorage) FilterOrgMemberIDs(orgAddress common.Address, ids []string) ([]string, error) {
	if orgAddress.Cmp(common.Address{}) == 0 {
		return nil, ErrInvalidData
	}
	if len(ids) == 0 {
		return nil, nil
	}

	objectIDs := make([]bson.ObjectID, 0, len(ids))
	for _, id := range ids {
		objID, err := bson.ObjectIDFromHex(id)
		if err != nil {
			continue // an id that is not an ObjectID cannot name a member
		}
		objectIDs = append(objectIDs, objID)
	}
	if len(objectIDs) == 0 {
		return nil, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), bulkTimeout)
	defer cancel()

	cursor, err := ms.orgMembers.Find(ctx,
		bson.M{"_id": bson.M{"$in": objectIDs}, "orgAddress": orgAddress},
		options.Find().SetProjection(bson.M{"_id": 1}))
	if err != nil {
		return nil, fmt.Errorf("failed to query org members by id: %w", err)
	}
	defer func() {
		if err := cursor.Close(ctx); err != nil {
			log.Warnw("error closing cursor", "error", err)
		}
	}()

	var found []OrgMember
	if err := cursor.All(ctx, &found); err != nil {
		return nil, fmt.Errorf("failed to decode org members by id: %w", err)
	}
	owned := make(map[string]bool, len(found))
	for _, member := range found {
		owned[member.ID.Hex()] = true
	}

	scoped := make([]string, 0, len(found))
	for _, id := range ids {
		if owned[id] {
			scoped = append(scoped, id)
		}
	}
	return scoped, nil
}

// getOrgMembersByIDs retrieves organization members by their IDs
func (ms *MongoStorage) orgMembersByIDs(
	orgAddress common.Address,
	memberIDs []string,
	page, limit int64,
) (int64, []*OrgMember, error) {
	if len(memberIDs) == 0 {
		return 0, nil, nil // No members to retrieve
	}

	// Convert string IDs to ObjectIDs
	var objectIDs []bson.ObjectID
	for _, id := range memberIDs {
		objID, err := bson.ObjectIDFromHex(id)
		if err != nil {
			return 0, nil, fmt.Errorf("invalid ObjectID format: %s", id)
		}
		objectIDs = append(objectIDs, objID)
	}

	filter := bson.M{
		"_id":        bson.M{"$in": objectIDs},
		"orgAddress": orgAddress,
	}

	return paginatedDocuments[*OrgMember](ms.orgMembers, page, limit, filter, options.Find())
}

// OrgMemberLookupField identifies an OrgMember column that can be used as a
// unique-ish lookup key. Only the values declared as constants below are valid;
// any other value should be rejected by callers before reaching the DB layer.
type OrgMemberLookupField string

const (
	OrgMemberLookupFieldEmail        OrgMemberLookupField = "email"
	OrgMemberLookupFieldPhone        OrgMemberLookupField = "phone"
	OrgMemberLookupFieldMemberNumber OrgMemberLookupField = "memberNumber"
	OrgMemberLookupFieldNationalID   OrgMemberLookupField = "nationalId"
	OrgMemberLookupFieldName         OrgMemberLookupField = "name"
	OrgMemberLookupFieldSurname      OrgMemberLookupField = "surname"
)

// IsValid reports whether the field is one of the supported lookup fields.
func (f OrgMemberLookupField) IsValid() bool {
	switch f {
	case OrgMemberLookupFieldEmail,
		OrgMemberLookupFieldPhone,
		OrgMemberLookupFieldMemberNumber,
		OrgMemberLookupFieldNationalID,
		OrgMemberLookupFieldName,
		OrgMemberLookupFieldSurname:
		return true
	}
	return false
}

// bsonField returns the BSON field name corresponding to the lookup field.
func (f OrgMemberLookupField) bsonField() string {
	switch f {
	case OrgMemberLookupFieldEmail:
		return "email"
	case OrgMemberLookupFieldPhone:
		return "phone"
	case OrgMemberLookupFieldMemberNumber:
		return "memberNumber"
	case OrgMemberLookupFieldNationalID:
		return "nationalId"
	case OrgMemberLookupFieldName:
		return "name"
	case OrgMemberLookupFieldSurname:
		return "surname"
	}
	return ""
}

// OrgMembersByField retrieves all organization members for the given org whose
// `field` column equals `value`. The field must be one of the OrgMemberLookupField
// constants — invalid fields return ErrInvalidData.
//
// For OrgMemberLookupFieldPhone, the caller must pass an already-hashed value
// (HashedPhone bytes); for the other fields the value is matched verbatim as a
// string. Returns an empty slice (not an error) when there is no match.
func (ms *MongoStorage) OrgMembersByField(
	orgAddress common.Address,
	field OrgMemberLookupField,
	value any,
) ([]*OrgMember, error) {
	if !field.IsValid() {
		return nil, ErrInvalidData
	}
	switch v := value.(type) {
	case string:
		if v == "" {
			return nil, ErrInvalidData
		}
	case HashedPhone:
		if v.IsEmpty() {
			return nil, ErrInvalidData
		}
	case []byte:
		if len(v) == 0 {
			return nil, ErrInvalidData
		}
	case nil:
		return nil, ErrInvalidData
	default:
		return nil, ErrInvalidData
	}

	ctx, cancel := context.WithTimeout(context.Background(), bulkTimeout)
	defer cancel()

	filter := bson.M{
		"orgAddress":      orgAddress,
		field.bsonField(): value,
	}

	cur, err := ms.orgMembers.Find(ctx, filter)
	if err != nil {
		return nil, fmt.Errorf("failed to query org members by %s: %w", field, err)
	}
	defer func() { _ = cur.Close(ctx) }()

	var members []*OrgMember
	if err := cur.All(ctx, &members); err != nil {
		return nil, fmt.Errorf("failed to decode org members by %s: %w", field, err)
	}
	return members, nil
}
