package db

import (
	"context"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	qt "github.com/frankban/quicktest"
	"github.com/vocdoni/saas-backend/internal"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func setupVotingProcessOrg(c *qt.C, org common.Address) {
	err := testDB.SetOrganization(&Organization{Address: org, CreatedAt: time.Now()})
	c.Assert(err, qt.IsNil)
}

func TestVotingProcessCRUD(t *testing.T) {
	c := qt.New(t)
	org := common.Address{0x11}
	setupVotingProcessOrg(c, org)

	vp := &VotingProcess{OrgAddress: org, Title: MultiLangString{"default": "P"}}
	id, err := testDB.SetVotingProcess(vp)
	c.Assert(err, qt.IsNil)
	c.Assert(id.IsZero(), qt.IsFalse)

	got, err := testDB.VotingProcess(id)
	c.Assert(err, qt.IsNil)
	c.Assert(got.OrgAddress, qt.Equals, org)
	c.Assert(got.Published, qt.IsFalse)

	// two questions in order
	q1 := &VotingProcessQuestion{ProcessID: id, OrgAddress: org, Order: 0, Type: VotingTypeSingleChoice}
	q2 := &VotingProcessQuestion{ProcessID: id, OrgAddress: org, Order: 1, Type: VotingTypeMultiChoice}
	q1ID, err := testDB.SetQuestion(q1)
	c.Assert(err, qt.IsNil)
	_, err = testDB.SetQuestion(q2)
	c.Assert(err, qt.IsNil)

	_, questions, err := testDB.ProcessWithQuestions(id)
	c.Assert(err, qt.IsNil)
	c.Assert(questions, qt.HasLen, 2)
	c.Assert(questions[0].Order, qt.Equals, 0)
	c.Assert(questions[1].Order, qt.Equals, 1)

	// draft count
	n, err := testDB.CountVotingProcesses(org, DraftOnly)
	c.Assert(err, qt.IsNil)
	c.Assert(n, qt.Equals, int64(1))

	// publish one question, reverse lookup, then reset
	upstream := internal.HexBytes("election-1")
	c.Assert(testDB.SetQuestionPublished(QuestionPublishedParams{
		ID: q1ID, UpstreamID: upstream, MetadataURL: "url", Status: QuestionStatusReady,
	}), qt.IsNil)
	byUp, err := testDB.QuestionByUpstreamID(upstream)
	c.Assert(err, qt.IsNil)
	c.Assert(byUp.ID, qt.Equals, q1ID)
	c.Assert(byUp.Status, qt.Equals, QuestionStatusReady)

	// abandon keeps already-mined questions (a re-publish resumes the rest), so a mined
	// question's on-chain id survives ResetQuestionsPublish and the reverse lookup still resolves.
	c.Assert(testDB.ResetQuestionsPublish(id), qt.IsNil)
	byUp, err = testDB.QuestionByUpstreamID(upstream)
	c.Assert(err, qt.IsNil)
	c.Assert(byUp.ID, qt.Equals, q1ID)

	// publish flips draft count and published flag, and backfills the chain-resolved start date
	startDate := time.Now().Truncate(time.Millisecond)
	c.Assert(testDB.SetVotingProcessPublished(id, "", startDate), qt.IsNil)
	got, err = testDB.VotingProcess(id)
	c.Assert(err, qt.IsNil)
	c.Assert(got.Published, qt.IsTrue)
	c.Assert(got.StartDate.Equal(startDate), qt.IsTrue)
	n, err = testDB.CountVotingProcesses(org, DraftOnly)
	c.Assert(err, qt.IsNil)
	c.Assert(n, qt.Equals, int64(0))
	n, err = testDB.CountVotingProcesses(org, PublishedOnly)
	c.Assert(err, qt.IsNil)
	c.Assert(n, qt.Equals, int64(1))
}

func TestClaimVotingProcessForPublish(t *testing.T) {
	c := qt.New(t)
	org := common.Address{0x12}
	setupVotingProcessOrg(c, org)
	id, err := testDB.SetVotingProcess(&VotingProcess{OrgAddress: org})
	c.Assert(err, qt.IsNil)

	// first claim wins, second loses (until cleared)
	_, claimed, err := testDB.ClaimVotingProcessForPublish(id, time.Time{})
	c.Assert(err, qt.IsNil)
	c.Assert(claimed, qt.IsTrue)
	_, claimed, err = testDB.ClaimVotingProcessForPublish(id, time.Time{})
	c.Assert(err, qt.IsNil)
	c.Assert(claimed, qt.IsFalse)

	c.Assert(testDB.ClearVotingProcessPublishing(id, ""), qt.IsNil)
	_, claimed, err = testDB.ClaimVotingProcessForPublish(id, time.Time{})
	c.Assert(err, qt.IsNil)
	c.Assert(claimed, qt.IsTrue)
}

// TestReclaimVotingProcessInSameMillisecond pins that reclaiming a stale marker reports the win it
// actually was. Mongo stores dates to the millisecond, so a reclaim landing in the same millisecond
// as the marker it replaces writes an identical value and the server reports nothing modified —
// while the filter, which is what decides the claim, matched. Claiming in a tight loop lands inside
// one millisecond within a few iterations.
func TestReclaimVotingProcessInSameMillisecond(t *testing.T) {
	c := qt.New(t)
	org := common.Address{0x12, 0x9a}
	setupVotingProcessOrg(c, org)
	id, err := testDB.SetVotingProcess(&VotingProcess{OrgAddress: org})
	c.Assert(err, qt.IsNil)

	// every marker is stale, so every claim must win
	restore := PublishStaleAfter
	PublishStaleAfter = -time.Minute
	defer func() { PublishStaleAfter = restore }()

	for i := range 200 {
		_, claimed, err := testDB.ClaimVotingProcessForPublish(id, time.Time{})
		c.Assert(err, qt.IsNil)
		c.Assert(claimed, qt.IsTrue, qt.Commentf("reclaim %d of a stale marker must win", i))
	}
}

// TestQuestionStatusSyncMethods covers the status-syncer DB methods: the org-scoped syncable-
// candidate projection (only {READY,PAUSED,ENDED} with an upstreamId, backing the delete guard) and
// the conditional reconcile write (status + syncedAt, applied only while the stored status still
// equals prev so a concurrent write is never clobbered).
func TestQuestionStatusSyncMethods(t *testing.T) {
	c := qt.New(t)
	// unique org so the org-scoped query is unaffected by other tests sharing the database.
	org := common.Address{0x99, 0x5, 0x42}
	setupVotingProcessOrg(c, org)

	vpID, err := testDB.SetVotingProcess(&VotingProcess{
		OrgAddress: org, Published: true, Title: MultiLangString{"default": "S"},
	})
	c.Assert(err, qt.IsNil)

	// upstreamIds are prefixed to stay unique across the shared test database.
	up := func(s string) internal.HexBytes { return internal.HexBytes("ssm-" + s) }
	seed := func(order int, upstream, status string) bson.ObjectID {
		id, err := testDB.SetQuestion(&VotingProcessQuestion{
			ProcessID: vpID, OrgAddress: org, Order: order,
			UpstreamID: up(upstream), Status: status,
		})
		c.Assert(err, qt.IsNil)
		return id
	}
	ready := seed(0, "ready", QuestionStatusReady)
	paused := seed(1, "paused", QuestionStatusPaused)
	seed(2, "ended", QuestionStatusEnded)
	seed(3, "results", QuestionStatusResults)   // terminal → excluded from syncable
	seed(4, "canceled", QuestionStatusCanceled) // terminal → excluded from syncable
	// a draft (no upstreamId) is excluded from the syncable set
	_, err = testDB.SetQuestion(&VotingProcessQuestion{ProcessID: vpID, OrgAddress: org, Order: 5})
	c.Assert(err, qt.IsNil)

	// org-scoped syncable candidates: exactly our {ready, paused, ended}; terminal/draft excluded.
	refs, err := testDB.SyncableQuestionsByOrg(org)
	c.Assert(err, qt.IsNil)
	c.Assert(refs, qt.HasLen, 3)
	got := map[string]string{}
	for _, r := range refs {
		got[r.UpstreamID.String()] = r.Status
	}
	c.Assert(got[up("ready").String()], qt.Equals, QuestionStatusReady)
	c.Assert(got[up("paused").String()], qt.Equals, QuestionStatusPaused)
	c.Assert(got[up("ended").String()], qt.Equals, QuestionStatusEnded)

	// conditional reconcile: ready→ended matches (stored == prev) and stamps syncedAt.
	matched, err := testDB.SetQuestionStatusSynced(up("ready"), QuestionStatusReady, QuestionStatusEnded)
	c.Assert(err, qt.IsNil)
	c.Assert(matched, qt.IsTrue)
	gotReady, err := testDB.Question(ready)
	c.Assert(err, qt.IsNil)
	c.Assert(gotReady.Status, qt.Equals, QuestionStatusEnded)
	c.Assert(gotReady.SyncedAt.IsZero(), qt.IsFalse)

	// a stale prev (no longer the stored value) does not match → the stored status is not clobbered.
	matched, err = testDB.SetQuestionStatusSynced(up("paused"), QuestionStatusReady, QuestionStatusCanceled)
	c.Assert(err, qt.IsNil)
	c.Assert(matched, qt.IsFalse)
	gotPaused, err := testDB.Question(paused)
	c.Assert(err, qt.IsNil)
	c.Assert(gotPaused.Status, qt.Equals, QuestionStatusPaused)

	// prev == next just refreshes syncedAt (the confirm-success stamp path).
	matched, err = testDB.SetQuestionStatusSynced(up("paused"), QuestionStatusPaused, QuestionStatusPaused)
	c.Assert(err, qt.IsNil)
	c.Assert(matched, qt.IsTrue)
	gotPaused, err = testDB.Question(paused)
	c.Assert(err, qt.IsNil)
	c.Assert(gotPaused.SyncedAt.IsZero(), qt.IsFalse)

	// unknown upstreamId → no match, no error; empty upstreamId → ErrInvalidData.
	matched, err = testDB.SetQuestionStatusSynced(up("nonexistent"), QuestionStatusReady, QuestionStatusEnded)
	c.Assert(err, qt.IsNil)
	c.Assert(matched, qt.IsFalse)
	_, err = testDB.SetQuestionStatusSynced(nil, QuestionStatusReady, QuestionStatusEnded)
	c.Assert(err, qt.ErrorIs, ErrInvalidData)
}

// TestVotingProcessPublishingMarker pins the two properties the publish-window guard rests on: a
// zero marker is absent from the document (or the duplicate-publish guard, which matches on the
// field being missing, would treat every draft ever created as a crashed publish), and a live
// marker survives SetVotingProcess's whole-document ReplaceOne.
func TestVotingProcessPublishingMarker(t *testing.T) {
	c := qt.New(t)
	org := common.Address{0x13}
	setupVotingProcessOrg(c, org)
	id, err := testDB.SetVotingProcess(&VotingProcess{OrgAddress: org})
	c.Assert(err, qt.IsNil)

	rawDoc := func() bson.M {
		var doc bson.M
		c.Assert(testDB.votingProcesses.FindOne(t.Context(), bson.M{"_id": id}).Decode(&doc), qt.IsNil)
		return doc
	}

	// a draft carries no marker at all
	_, present := rawDoc()["publishing"]
	c.Assert(present, qt.IsFalse)

	vp, err := testDB.VotingProcess(id)
	c.Assert(err, qt.IsNil)
	c.Assert(vp.PublishInProgress(), qt.IsFalse)

	// claiming sets it, and a read reports the process as held
	_, claimed, err := testDB.ClaimVotingProcessForPublish(id, time.Time{})
	c.Assert(err, qt.IsNil)
	c.Assert(claimed, qt.IsTrue)

	vp, err = testDB.VotingProcess(id)
	c.Assert(err, qt.IsNil)
	c.Assert(vp.Publishing.IsZero(), qt.IsFalse)
	c.Assert(vp.PublishInProgress(), qt.IsTrue)

	// a read-modify-write no longer wipes the live claim
	vp.Title = MultiLangString{"default": "edited"}
	_, err = testDB.SetVotingProcess(vp)
	c.Assert(err, qt.IsNil)
	vp, err = testDB.VotingProcess(id)
	c.Assert(err, qt.IsNil)
	c.Assert(vp.PublishInProgress(), qt.IsTrue)

	// ...and writing the zero value clears it rather than persisting a zero date
	vp.Publishing = time.Time{}
	_, err = testDB.SetVotingProcess(vp)
	c.Assert(err, qt.IsNil)
	_, present = rawDoc()["publishing"]
	c.Assert(present, qt.IsFalse)

	// a marker older than PublishStaleAfter counts as released
	vp, err = testDB.VotingProcess(id)
	c.Assert(err, qt.IsNil)
	vp.Publishing = time.Now().Add(-PublishStaleAfter - time.Minute)
	_, err = testDB.SetVotingProcess(vp)
	c.Assert(err, qt.IsNil)
	vp, err = testDB.VotingProcess(id)
	c.Assert(err, qt.IsNil)
	c.Assert(vp.Publishing.IsZero(), qt.IsFalse)
	c.Assert(vp.PublishInProgress(), qt.IsFalse)
}

// TestSetVotingProcessDraft covers the conditional write behind the optimistic-concurrency token:
// it applies while the stored updatedAt still matches what the caller read, and refuses with
// ErrConflict once anything else has written. The draft preconditions it also enforces are pinned
// by TestSetVotingProcessDraftRefusesPublish.
func TestSetVotingProcessDraft(t *testing.T) {
	c := qt.New(t)
	org := common.Address{0x61, 0x14, 0x03}
	setupVotingProcessOrg(c, org)

	vp := &VotingProcess{OrgAddress: org, Title: MultiLangString{"default": "P"}}
	id, err := testDB.SetVotingProcess(vp)
	c.Assert(err, qt.IsNil)

	read, err := testDB.VotingProcess(id)
	c.Assert(err, qt.IsNil)
	seen := read.UpdatedAt

	read.Title = MultiLangString{"default": "edited"}
	c.Assert(testDB.SetVotingProcessDraft(read, seen), qt.IsNil)
	got, err := testDB.VotingProcess(id)
	c.Assert(err, qt.IsNil)
	c.Assert(got.Title["default"], qt.Equals, "edited")
	c.Assert(got.UpdatedAt.After(seen), qt.IsTrue)

	// the same token again is now stale: refused, and the stored document is left alone
	stale := &VotingProcess{ID: id, OrgAddress: org, Title: MultiLangString{"default": "clobbered"}}
	c.Assert(testDB.SetVotingProcessDraft(stale, seen), qt.Equals, ErrConflict)
	got, err = testDB.VotingProcess(id)
	c.Assert(err, qt.IsNil)
	c.Assert(got.Title["default"], qt.Equals, "edited")

	// an unknown id is a conflict, never an insert
	orphan := &VotingProcess{ID: bson.NewObjectID(), OrgAddress: org}
	c.Assert(testDB.SetVotingProcessDraft(orphan, got.UpdatedAt), qt.Equals, ErrConflict)

	// a process whose organization no longer exists is refused, exactly as SetVotingProcess does:
	// nothing deletes votingProcesses when an org is torn down, so drafts do outlive their org
	noOrg := &VotingProcess{ID: id, OrgAddress: common.Address{0x61, 0x14, 0x04}, Title: got.Title}
	c.Assert(testDB.SetVotingProcessDraft(noOrg, got.UpdatedAt), qt.ErrorMatches,
		"failed to get organization .*")
}

// TestSetVotingProcessDraftRefusesPublish pins the precondition that makes the draft write safe
// against a publish that starts while the request is still running. The handler reads the process,
// then resolves a census and validates every question before it writes — and it clears Publishing on
// the way out, so a plain replace would take a live claim with it and let a second publish through.
//
// The token is deliberately not sent here: the guarantee must not depend on a client opting into
// optimistic concurrency, since updatedAt is optional on the wire.
func TestSetVotingProcessDraftRefusesPublish(t *testing.T) {
	c := qt.New(t)
	org := common.Address{0x61, 0x14, 0x06}
	setupVotingProcessOrg(c, org)

	id, err := testDB.SetVotingProcess(&VotingProcess{OrgAddress: org, Title: MultiLangString{"default": "P"}})
	c.Assert(err, qt.IsNil)

	// the read the handler works from: taken before anything claims the process
	read, err := testDB.VotingProcess(id)
	c.Assert(err, qt.IsNil)
	c.Assert(read.PublishInProgress(), qt.IsFalse)

	// ...and the claim lands during the census/question work that follows
	_, claimed, err := testDB.ClaimVotingProcessForPublish(id, time.Time{})
	c.Assert(err, qt.IsNil)
	c.Assert(claimed, qt.IsTrue)

	read.Title = MultiLangString{"default": "edited"}
	read.Publishing = time.Time{} // exactly what the handler does before writing
	c.Assert(testDB.SetVotingProcessDraft(read, time.Time{}), qt.Equals, ErrConflict)

	// the claim survived and the edit did not land
	got, err := testDB.VotingProcess(id)
	c.Assert(err, qt.IsNil)
	c.Assert(got.PublishInProgress(), qt.IsTrue)
	c.Assert(got.Title["default"], qt.Equals, "P")

	// a stale marker is still overwritten: that is the release the handler intends
	got.Publishing = time.Now().Add(-PublishStaleAfter - time.Minute)
	_, err = testDB.SetVotingProcess(got)
	c.Assert(err, qt.IsNil)
	got.Title = MultiLangString{"default": "edited"}
	got.Publishing = time.Time{}
	c.Assert(testDB.SetVotingProcessDraft(got, time.Time{}), qt.IsNil)

	// and a published process is refused whatever its marker says
	published, err := testDB.VotingProcess(id)
	c.Assert(err, qt.IsNil)
	published.Published = true
	_, err = testDB.SetVotingProcess(published)
	c.Assert(err, qt.IsNil)
	published.Title = MultiLangString{"default": "clobbered"}
	c.Assert(testDB.SetVotingProcessDraft(published, time.Time{}), qt.Equals, ErrConflict)
}

// TestSetVotingProcessQuestionIDs covers the targeted question-ids write: it records the ids without
// disturbing the rest of the document, reports an unknown process, and — the regression for the
// conditional-update token — never moves updatedAt backwards, which a whole-document rewrite with a
// fresh timestamp would do when it lands in the same millisecond as the token a client is holding.
func TestSetVotingProcessQuestionIDs(t *testing.T) {
	c := qt.New(t)
	org := common.Address{0x61, 0x14, 0x05}
	setupVotingProcessOrg(c, org)

	id, err := testDB.SetVotingProcess(&VotingProcess{
		OrgAddress: org, Title: MultiLangString{"default": "P"}, Header: "h",
	})
	c.Assert(err, qt.IsNil)

	ids := []bson.ObjectID{bson.NewObjectID(), bson.NewObjectID()}
	c.Assert(testDB.SetVotingProcessQuestionIDs(id, ids), qt.IsNil)
	got, err := testDB.VotingProcess(id)
	c.Assert(err, qt.IsNil)
	c.Assert(got.QuestionIDs, qt.DeepEquals, ids)
	c.Assert(got.Title["default"], qt.Equals, "P") // the rest of the document is untouched
	c.Assert(got.Header, qt.Equals, "h")

	// a token ahead of the wall clock stands in for the forced-forward updatedAt a conditional
	// update leaves behind: this write must not pull it back, or the spent token would match again
	ahead := time.Now().Add(time.Hour).UTC().Truncate(time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()
	_, err = testDB.votingProcesses.UpdateOne(ctx,
		bson.M{"_id": id}, bson.M{"$set": bson.M{"updatedAt": ahead}})
	c.Assert(err, qt.IsNil)

	c.Assert(testDB.SetVotingProcessQuestionIDs(id, ids[:1]), qt.IsNil)
	got, err = testDB.VotingProcess(id)
	c.Assert(err, qt.IsNil)
	c.Assert(got.QuestionIDs, qt.HasLen, 1)
	c.Assert(got.UpdatedAt.Equal(ahead), qt.IsTrue,
		qt.Commentf("updatedAt moved backwards: %s < %s", got.UpdatedAt, ahead))

	c.Assert(testDB.SetVotingProcessQuestionIDs(bson.NewObjectID(), ids), qt.Equals, ErrNotFound)
}

func TestServedUpstreamIDs(t *testing.T) {
	c := qt.New(t)
	org := common.Address{0x12}
	setupVotingProcessOrg(c, org)
	id, err := testDB.SetVotingProcess(&VotingProcess{OrgAddress: org})
	c.Assert(err, qt.IsNil)
	qID, err := testDB.SetQuestion(&VotingProcessQuestion{ProcessID: id, OrgAddress: org, Type: VotingTypeSingleChoice})
	c.Assert(err, qt.IsNil)
	// an unpublished question carries no upstream id and must not match anything.
	_, err = testDB.SetQuestion(&VotingProcessQuestion{ProcessID: id, OrgAddress: org, Order: 1, Type: VotingTypeSingleChoice})
	c.Assert(err, qt.IsNil)
	served := internal.HexBytes("served-election")
	c.Assert(testDB.SetQuestionPublished(QuestionPublishedParams{
		ID: qID, UpstreamID: served, MetadataURL: "url", Status: QuestionStatusReady,
	}), qt.IsNil)

	got, err := testDB.ServedUpstreamIDs([]internal.HexBytes{served, internal.HexBytes("orphan-election")})
	c.Assert(err, qt.IsNil)
	c.Assert(got, qt.DeepEquals, map[string]bool{served.String(): true})

	got, err = testDB.ServedUpstreamIDs(nil)
	c.Assert(err, qt.IsNil)
	c.Assert(got, qt.HasLen, 0)
}

// TestSetQuestionPublishedCensusOrigin checks that a question published on a per-election census
// origin stores the origin and root, a legacy one stores neither, and an origin without a root (or
// the reverse) is refused.
func TestSetQuestionPublishedCensusOrigin(t *testing.T) {
	c := qt.New(t)
	org := common.Address{0x13}
	setupVotingProcessOrg(c, org)
	id, err := testDB.SetVotingProcess(&VotingProcess{OrgAddress: org})
	c.Assert(err, qt.IsNil)
	v3ID, err := testDB.SetQuestion(&VotingProcessQuestion{ProcessID: id, OrgAddress: org, Type: VotingTypeSingleChoice})
	c.Assert(err, qt.IsNil)
	legacyID, err := testDB.SetQuestion(&VotingProcessQuestion{
		ProcessID: id, OrgAddress: org, Order: 1, Type: VotingTypeSingleChoice,
	})
	c.Assert(err, qt.IsNil)
	root := internal.HexBytes{0x02, 0x01, 0x02, 0x03}

	c.Assert(testDB.SetQuestionPublished(QuestionPublishedParams{
		ID: v3ID, UpstreamID: internal.HexBytes("v3-election"), MetadataURL: "url", Status: QuestionStatusReady,
		CensusOrigin: "OFF_CHAIN_CA_V3_ECDSA", CensusRoot: root,
	}), qt.IsNil)
	got, err := testDB.Question(v3ID)
	c.Assert(err, qt.IsNil)
	c.Assert(got.CensusOrigin, qt.Equals, "OFF_CHAIN_CA_V3_ECDSA")
	c.Assert(got.CensusRoot, qt.DeepEquals, root)

	c.Assert(testDB.SetQuestionPublished(QuestionPublishedParams{
		ID: legacyID, UpstreamID: internal.HexBytes("legacy-election"), MetadataURL: "url", Status: QuestionStatusReady,
	}), qt.IsNil)
	got, err = testDB.Question(legacyID)
	c.Assert(err, qt.IsNil)
	c.Assert(got.CensusOrigin, qt.Equals, "")
	c.Assert(got.CensusRoot, qt.HasLen, 0)

	c.Assert(testDB.SetQuestionPublished(QuestionPublishedParams{
		ID: legacyID, UpstreamID: internal.HexBytes("legacy-election"), CensusOrigin: "OFF_CHAIN_CA_V3_ECDSA",
	}), qt.ErrorIs, ErrInvalidData)
	c.Assert(testDB.SetQuestionPublished(QuestionPublishedParams{
		ID: legacyID, UpstreamID: internal.HexBytes("legacy-election"), CensusRoot: root,
	}), qt.ErrorIs, ErrInvalidData)
}

// TestClaimVotingProcessPublishOwnerAndRevision pins the two guards added to the publish claim:
// the revision token, so a claim snapshot taken before a draft edit cannot publish the stale
// content, and the owner token, so renewal, release and completion only succeed for the worker
// that actually holds the claim — a stale worker whose claim was reclaimed cannot clobber it.
func TestClaimVotingProcessPublishOwnerAndRevision(t *testing.T) {
	c := qt.New(t)
	org := common.Address{0x14}
	setupVotingProcessOrg(c, org)
	id, err := testDB.SetVotingProcess(&VotingProcess{OrgAddress: org, Title: MultiLangString{"default": "v1"}})
	c.Assert(err, qt.IsNil)
	vp, err := testDB.VotingProcess(id)
	c.Assert(err, qt.IsNil)
	seen := vp.UpdatedAt

	// the draft is edited after the snapshot was read: the stale-revision claim loses
	vp.Title = MultiLangString{"default": "v2"}
	c.Assert(testDB.SetVotingProcessDraft(vp, seen), qt.IsNil)
	_, claimed, err := testDB.ClaimVotingProcessForPublish(id, seen)
	c.Assert(err, qt.IsNil)
	c.Assert(claimed, qt.IsFalse)

	// a claim against the current revision wins and yields an owner token
	vp, err = testDB.VotingProcess(id)
	c.Assert(err, qt.IsNil)
	owner, claimed, err := testDB.ClaimVotingProcessForPublish(id, vp.UpdatedAt)
	c.Assert(err, qt.IsNil)
	c.Assert(claimed, qt.IsTrue)
	c.Assert(owner, qt.Not(qt.Equals), "")

	// only the owner can renew the claim
	ok, err := testDB.RenewVotingProcessPublishClaim(id, owner, PublishStaleAfter)
	c.Assert(err, qt.IsNil)
	c.Assert(ok, qt.IsTrue)
	ok, err = testDB.RenewVotingProcessPublishClaim(id, "someone-else", PublishStaleAfter)
	c.Assert(err, qt.IsNil)
	c.Assert(ok, qt.IsFalse)
	// nor a claim that already went stale: it stopped guarding the process, so its worker stands down
	ok, err = testDB.RenewVotingProcessPublishClaim(id, owner, -time.Minute)
	c.Assert(err, qt.IsNil)
	c.Assert(ok, qt.IsFalse)

	// a non-owner release leaves the marker in place; the owner's removes it
	c.Assert(testDB.ClearVotingProcessPublishing(id, "someone-else"), qt.IsNil)
	got, err := testDB.VotingProcess(id)
	c.Assert(err, qt.IsNil)
	c.Assert(got.PublishInProgress(), qt.IsTrue)
	c.Assert(testDB.ClearVotingProcessPublishing(id, owner), qt.IsNil)
	got, err = testDB.VotingProcess(id)
	c.Assert(err, qt.IsNil)
	c.Assert(got.PublishInProgress(), qt.IsFalse)

	// completion is owner-conditional too: a worker that lost its claim gets ErrConflict
	owner, claimed, err = testDB.ClaimVotingProcessForPublish(id, time.Time{})
	c.Assert(err, qt.IsNil)
	c.Assert(claimed, qt.IsTrue)
	c.Assert(testDB.SetVotingProcessPublished(id, "someone-else", time.Now()), qt.Equals, ErrConflict)
	got, err = testDB.VotingProcess(id)
	c.Assert(err, qt.IsNil)
	c.Assert(got.Published, qt.IsFalse)
	c.Assert(testDB.SetVotingProcessPublished(id, owner, time.Now()), qt.IsNil)
	got, err = testDB.VotingProcess(id)
	c.Assert(err, qt.IsNil)
	c.Assert(got.Published, qt.IsTrue)
}

// TestSetVotingProcessDraftRefusesMinedProcess pins that a draft whose publish already mined an
// election cannot be replaced by a draft edit, even one that read the process before the election
// was recorded and carries no revision token: the edit would rewrite the questions and erase the
// stored election ids. The refusal is part of the draft write itself.
func TestSetVotingProcessDraftRefusesMinedProcess(t *testing.T) {
	c := qt.New(t)
	org := common.Address{0x15}
	setupVotingProcessOrg(c, org)
	id, err := testDB.SetVotingProcess(&VotingProcess{OrgAddress: org, Title: MultiLangString{"default": "v1"}})
	c.Assert(err, qt.IsNil)

	// the edit reads the process while nothing is mined yet...
	read, err := testDB.VotingProcess(id)
	c.Assert(err, qt.IsNil)
	c.Assert(read.HasMinedElections, qt.IsFalse)

	// ...a publish mines an election in the meantime...
	c.Assert(testDB.MarkVotingProcessMined(id), qt.IsNil)
	c.Assert(testDB.MarkVotingProcessMined(id), qt.IsNil) // idempotent

	// ...and the edit's write is refused, with or without a revision token
	read.Title = MultiLangString{"default": "v2"}
	c.Assert(testDB.SetVotingProcessDraft(read, time.Time{}), qt.Equals, ErrConflict)
	c.Assert(testDB.SetVotingProcessDraft(read, read.UpdatedAt), qt.Equals, ErrConflict)

	got, err := testDB.VotingProcess(id)
	c.Assert(err, qt.IsNil)
	c.Assert(got.HasMinedElections, qt.IsTrue)
	c.Assert(got.Title["default"], qt.Equals, "v1")

	c.Assert(testDB.MarkVotingProcessMined(bson.NewObjectID()), qt.Equals, ErrNotFound)
}

// TestReclaimStalePublishClaim pins that the stale-publish sweep takes over only the stale claim
// it found, by a compare-and-swap on its owner and marker: a claim reclaimed (or renewed) since the
// scan — by a publish or a sibling replica — is left alone, so the sweep never resets or reverses
// a publish that is minting.
func TestReclaimStalePublishClaim(t *testing.T) {
	c := qt.New(t)
	org := common.Address{0x16}
	setupVotingProcessOrg(c, org)
	id, err := testDB.SetVotingProcess(&VotingProcess{OrgAddress: org, Title: MultiLangString{"default": "v1"}})
	c.Assert(err, qt.IsNil)

	restore := PublishStaleAfter
	c.Cleanup(func() { PublishStaleAfter = restore })

	owner, claimed, err := testDB.ClaimVotingProcessForPublish(id, time.Time{})
	c.Assert(err, qt.IsNil)
	c.Assert(claimed, qt.IsTrue)

	// the claim goes stale and the scan reports it with its owner
	PublishStaleAfter = -time.Minute
	var found *StalePublishClaim
	stale, err := testDB.StaleVotingProcesses()
	c.Assert(err, qt.IsNil)
	for i := range stale {
		if stale[i].ID == id {
			found = &stale[i]
		}
	}
	c.Assert(found, qt.Not(qt.IsNil))
	c.Assert(found.Owner, qt.Equals, owner)

	// a sibling reclaims it before the release lands: the scanned claim is no longer there
	PublishStaleAfter = restore
	_, claimed, err = testDB.ClaimVotingProcessForPublish(id, time.Time{})
	c.Assert(err, qt.IsNil)
	c.Assert(claimed, qt.IsFalse) // fresh marker still held by owner; force the takeover below
	PublishStaleAfter = -time.Minute
	newOwner, claimed, err := testDB.ClaimVotingProcessForPublish(id, time.Time{})
	c.Assert(err, qt.IsNil)
	c.Assert(claimed, qt.IsTrue)
	_, reclaimed, err := testDB.ReclaimStalePublishClaim(*found)
	c.Assert(err, qt.IsNil)
	c.Assert(reclaimed, qt.IsFalse)
	got, err := testDB.VotingProcess(id)
	c.Assert(err, qt.IsNil)
	c.Assert(got.PublishingOwner, qt.Equals, newOwner)

	// a claim that is still the scanned one and still stale is taken over: a new owner holds it
	stale, err = testDB.StaleVotingProcesses()
	c.Assert(err, qt.IsNil)
	for i := range stale {
		if stale[i].ID == id {
			found = &stale[i]
		}
	}
	c.Assert(found.Owner, qt.Equals, newOwner)
	sweeper, reclaimed, err := testDB.ReclaimStalePublishClaim(*found)
	c.Assert(err, qt.IsNil)
	c.Assert(reclaimed, qt.IsTrue)
	got, err = testDB.VotingProcess(id)
	c.Assert(err, qt.IsNil)
	c.Assert(got.PublishingOwner, qt.Equals, sweeper)
	// the same scanned claim cannot be taken over twice
	_, reclaimed, err = testDB.ReclaimStalePublishClaim(*found)
	c.Assert(err, qt.IsNil)
	c.Assert(reclaimed, qt.IsFalse)
	c.Assert(testDB.ClearVotingProcessPublishing(id, sweeper), qt.IsNil)

	// a fresh (renewed) claim is never released, even by its own scanned owner
	PublishStaleAfter = restore
	owner, claimed, err = testDB.ClaimVotingProcessForPublish(id, time.Time{})
	c.Assert(err, qt.IsNil)
	c.Assert(claimed, qt.IsTrue)
	got, err = testDB.VotingProcess(id)
	c.Assert(err, qt.IsNil)
	_, reclaimed, err = testDB.ReclaimStalePublishClaim(StalePublishClaim{ID: id, Owner: owner, Publishing: got.Publishing})
	c.Assert(err, qt.IsNil)
	c.Assert(reclaimed, qt.IsFalse)
}

// TestSetVotingProcessEndDate pins that a new end date is only stored on a published process:
// a draft keeps its end date (drafts are edited through PUT /processes) and reports ErrNotFound.
func TestSetVotingProcessEndDate(t *testing.T) {
	c := qt.New(t)
	org := common.Address{0x12, 0xe0}
	setupVotingProcessOrg(c, org)
	draftEnd := time.Now().Add(24 * time.Hour).Truncate(time.Second).UTC()
	id, err := testDB.SetVotingProcess(&VotingProcess{OrgAddress: org, EndDate: draftEnd})
	c.Assert(err, qt.IsNil)
	newEnd := draftEnd.Add(48 * time.Hour)

	c.Assert(testDB.SetVotingProcessEndDate(id, newEnd), qt.Equals, ErrNotFound)
	got, err := testDB.VotingProcess(id)
	c.Assert(err, qt.IsNil)
	c.Assert(got.EndDate.Equal(draftEnd), qt.IsTrue)

	c.Assert(testDB.SetVotingProcessPublished(id, "", time.Now()), qt.IsNil)
	c.Assert(testDB.SetVotingProcessEndDate(id, newEnd), qt.IsNil)
	got, err = testDB.VotingProcess(id)
	c.Assert(err, qt.IsNil)
	c.Assert(got.EndDate.Equal(newEnd), qt.IsTrue)

	c.Assert(testDB.SetVotingProcessEndDate(id, time.Time{}), qt.Equals, ErrInvalidData)
	c.Assert(JobTypeSetProcessEndDate.IsValid(), qt.IsTrue)
}

// TestExtendVotingProcessEndDate pins that a stored end only moves later: an earlier end is a
// no-op, and a draft reports ErrNotFound.
func TestExtendVotingProcessEndDate(t *testing.T) {
	c := qt.New(t)
	org := common.Address{0x12, 0xe1}
	setupVotingProcessOrg(c, org)
	end := time.Now().Add(24 * time.Hour).Truncate(time.Second).UTC()
	id, err := testDB.SetVotingProcess(&VotingProcess{OrgAddress: org, EndDate: end})
	c.Assert(err, qt.IsNil)
	c.Assert(testDB.ExtendVotingProcessEndDate(id, end.Add(time.Hour)), qt.Equals, ErrNotFound)
	c.Assert(testDB.SetVotingProcessPublished(id, "", time.Now()), qt.IsNil)

	for _, tc := range []struct {
		name string
		set  time.Time
		want time.Time
	}{
		{name: "later", set: end.Add(48 * time.Hour), want: end.Add(48 * time.Hour)},
		{name: "earlier kept", set: end.Add(24 * time.Hour), want: end.Add(48 * time.Hour)},
		{name: "same", set: end.Add(48 * time.Hour), want: end.Add(48 * time.Hour)},
	} {
		c.Assert(testDB.ExtendVotingProcessEndDate(id, tc.set), qt.IsNil, qt.Commentf(tc.name))
		got, err := testDB.VotingProcess(id)
		c.Assert(err, qt.IsNil)
		c.Assert(got.EndDate.Equal(tc.want), qt.IsTrue, qt.Commentf("%s: got %s, want %s", tc.name, got.EndDate, tc.want))
	}
	c.Assert(testDB.ExtendVotingProcessEndDate(id, time.Time{}), qt.Equals, ErrInvalidData)
}
