package api

import (
	"net/http"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	qt "github.com/frankban/quicktest"
	"github.com/vocdoni/saas-backend/api/apicommon"
	"github.com/vocdoni/saas-backend/db"
	"github.com/vocdoni/saas-backend/errors"
	"github.com/vocdoni/saas-backend/pricing"
)

// growthProcess is a published process for the growth tests: its census (nil: the auto group) and
// the one question of newVotingProcessRequest it keeps (0: whole census, 1: restricted to ids[0]).
type growthProcess struct {
	census   *apicommon.CensusSpec
	question int
}

// publishPaidGrowthProcess publishes p over ids, paid for exactly its census, and returns its id.
func publishPaidGrowthProcess(t *testing.T, token string, org common.Address, ids []string, p growthProcess) string {
	t.Helper()
	c := qt.New(t)
	req := newVotingProcessRequest(org, ids)
	req.StartDate = "" // takes votes at once
	req.Questions = req.Questions[p.question : p.question+1]
	census := p.census
	if census == nil {
		autoGroup, err := testDB.AutoMemberGroup(org)
		c.Assert(err, qt.IsNil)
		census = &apicommon.CensusSpec{GroupID: autoGroup.ID.Hex()}
	}
	census.AuthFields = db.OrgMemberAuthFields{db.OrgMemberAuthFieldsMemberNumber}
	census.TwoFaFields = nil
	req.Census = *census
	pid := requestAndParse[apicommon.CreateVotingProcessResponse](
		t, http.MethodPost, token, req, processesCreateEndpoint).ProcessID
	markProcessPaid(t, pid)
	job := enqueueAndPollJob(t, http.MethodPost, token, nil, "processes", pid, "publish")
	c.Assert(job.Status, qt.Equals, db.JobStatusCompleted, qt.Commentf("publish job error: %s", job.Errors))
	return pid
}

// endProcess moves the stored end date past the CSP's grace, leaving the questions stored READY
// (statussync only reconciles on reads and status changes).
func endProcess(c *qt.C, pid string) {
	c.Assert(testDB.SetVotingProcessEndDate(objectID(c, pid), time.Now().Add(-2*db.EndGrace)), qt.IsNil)
}

// processPaidCents is what the process has paid now.
func processPaidCents(c *qt.C, org common.Address, pid string) pricing.Cents {
	paid, err := testAPI.processPaidState(objectID(c, pid), org)
	c.Assert(err, qt.IsNil)
	return paid.cents()
}

// TestMemberGrowthPastEndDateIsFree (AC1): the only process on the auto group ended, though its
// question is still stored READY. A new member grows its census for free and resizes nothing.
func TestMemberGrowthPastEndDateIsFree(t *testing.T) {
	c := qt.New(t)
	token := testCreateUser(t, "endedgrowth12345")
	org := testCreateProvisionedOrganization(t, token)
	ids := memberIDs(postOrgMembers(t, token, org, newOrgMembers(growthTierEnd)...))
	pid := publishPaidGrowthProcess(t, token, org, ids, growthProcess{})
	paid := processPaidCents(c, org, pid)
	endProcess(c, pid)

	resp := requestAndParse[apicommon.UpsertOrgMemberResponse](t, http.MethodPut, token, newOrgMember(),
		organizationMembersURL(org.String()))
	c.Assert(resp.CensusJobIDs, qt.HasLen, 0)
	c.Assert(resp.Errors, qt.HasLen, 0)
	c.Assert(processPaidCents(c, org, pid), qt.Equals, paid)
	got := requestAndParse[apicommon.VotingProcessResponse](t, http.MethodGet, token, nil, "processes", pid)
	c.Assert(got.Census.Size, qt.Equals, int64(growthTierEnd+1))
}

// TestRestrictedOnlyProcessStillPricesGrowth (AC12): a process whose only live question is
// restricted to named members is still priced for a memberbase growth that raises its price.
func TestRestrictedOnlyProcessStillPricesGrowth(t *testing.T) {
	c := qt.New(t)
	token := testCreateUser(t, "restrictedgrowth1")
	org := testCreateProvisionedOrganization(t, token)
	ids := memberIDs(postOrgMembers(t, token, org, newOrgMembers(growthTierEnd)...))
	pid := publishPaidGrowthProcess(t, token, org, ids, growthProcess{question: 1})

	refusal := requestAndParseWithAssertCode[censusGrowthRefusal](http.StatusPaymentRequired, t, http.MethodPut,
		token, newOrgMember(), organizationMembersURL(org.String()))
	c.Assert(refusal.Data.ProcessID, qt.Equals, pid)
}

// TestProcessCensusAddPastEndDateIsFree (AC14): adding members to the census of a published
// process past its end date is free and enqueues no resize.
func TestProcessCensusAddPastEndDateIsFree(t *testing.T) {
	c := qt.New(t)
	token := testCreateUser(t, "endedcensusadd12")
	org := testCreateProvisionedOrganization(t, token)
	ids := memberIDs(postOrgMembers(t, token, org, newOrgMembers(growthTierEnd+3)...))
	pid := publishPaidGrowthProcess(t, token, org, ids[:growthTierEnd],
		growthProcess{census: &apicommon.CensusSpec{MemberIDs: ids[:growthTierEnd]}})
	paid := processPaidCents(c, org, pid)
	endProcess(c, pid)

	resp := requestAndParseWithAssertCode[apicommon.UpdateProcessCensusResponse](http.StatusOK, t, http.MethodPut,
		token, &apicommon.AddCensusParticipantsRequest{MemberIDs: ids[growthTierEnd:]}, "processes", pid, "census")
	c.Assert(resp.Added, qt.Equals, uint32(3))
	c.Assert(resp.JobID, qt.Equals, "")
	c.Assert(processPaidCents(c, org, pid), qt.Equals, paid)
}

// TestSignedVoterGuardPastEndDate (AC18): the revocation guard still reads the stored status, so a
// member the CSP signed for cannot be deleted while the question is stored READY, even past the
// stored end date: the chain may still take that vote.
func TestSignedVoterGuardPastEndDate(t *testing.T) {
	c := qt.New(t)
	token := testCreateUser(t, "endedguard123456")
	org := testCreateProvisionedOrganization(t, token)
	members := postOrgMembers(t, token, org, newOrgMembers(3)...)
	ids := memberIDs(members)
	pid, got := publishedProcess(t, token, org, ids)
	c.Assert(signAs(t, pid, members[0], got.Questions[0].UpstreamID), qt.Equals, http.StatusOK)
	endProcess(c, pid)

	errResp := requestAndExpectError(t, http.MethodDelete, token, &apicommon.DeleteMembersRequest{IDs: ids[:1]},
		organizationMembersURL(org.String()))
	c.Assert(errResp.Code, qt.Equals, errors.ErrCensusMemberAlreadySignedFor.Code)
}

// TestGrowthRefusalListsEveryProcess (AC6, bill): a member added to the auto group reaches two
// live processes. The 402 still names the first, and lists both with their sum and what the wallet lacks for it.
func TestGrowthRefusalListsEveryProcess(t *testing.T) {
	c := qt.New(t)
	token := testCreateUser(t, "twoprocessgrowth")
	org := testCreateProvisionedOrganization(t, token)
	ids := memberIDs(postOrgMembers(t, token, org, newOrgMembers(growthTierEnd)...))
	first := publishPaidGrowthProcess(t, token, org, ids, growthProcess{})
	second := publishPaidGrowthProcess(t, token, org, ids, growthProcess{})
	due := growthCents(t, growthTierEnd+1) - growthCents(t, growthTierEnd)
	fundWallet(t, org, due)

	refusal := requestAndParseWithAssertCode[censusGrowthRefusal](http.StatusPaymentRequired, t, http.MethodPut,
		token, newOrgMember(), organizationMembersURL(org.String()))
	c.Assert(refusal.Data.Processes, qt.HasLen, 2)
	c.Assert(refusal.Data.ProcessID, qt.Equals, refusal.Data.Processes[0].ProcessID)
	got := []string{refusal.Data.Processes[0].ProcessID, refusal.Data.Processes[1].ProcessID}
	c.Assert(got, qt.ContentEquals, []string{first, second})
	for _, p := range refusal.Data.Processes {
		c.Assert(p.DueCents, qt.Equals, due)
		c.Assert(p.CensusSize, qt.Equals, int64(growthTierEnd+1))
	}
	c.Assert(refusal.Data.TotalDueCents, qt.Equals, 2*due)
	c.Assert(refusal.Data.BalanceCents, qt.Equals, due)
	c.Assert(refusal.Data.ShortfallCents, qt.Equals, due)
}
