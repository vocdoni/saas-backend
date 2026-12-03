package api

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	qt "github.com/frankban/quicktest"
	"github.com/vocdoni/saas-backend/api/apicommon"
	"github.com/vocdoni/saas-backend/db"
	"github.com/vocdoni/saas-backend/errors"
	"github.com/vocdoni/saas-backend/pricing"
)

// chargedOrgMember is a member upsert body sent with charge.
type chargedOrgMember struct {
	apicommon.OrgMember
	Charge *apicommon.GrowthChargeRequest `json:"charge,omitempty"`
}

// withCharge sends m with charge, returning to returnURL when a checkout opens.
func withCharge(m apicommon.OrgMember) chargedOrgMember {
	return chargedOrgMember{OrgMember: m, Charge: &apicommon.GrowthChargeRequest{ReturnURL: "https://example.com/r"}}
}

// oneVoterCents is what one more voter costs a growth-test process paid for growthTierEnd voters.
func oneVoterCents(t *testing.T) pricing.Cents {
	return growthCents(t, growthTierEnd+1) - growthCents(t, growthTierEnd)
}

// walletCents is the balance of a wallet.
func walletCents(c *qt.C, wallet common.Address) pricing.Cents {
	got, err := testDB.Wallet(wallet)
	c.Assert(err, qt.IsNil)
	return got.BalanceCents
}

// newIntegratorAPIKey mints a key of the integrator with scopes.
func newIntegratorAPIKey(t *testing.T, token string, integrator common.Address, scopes ...string) string {
	t.Helper()
	return requestAndParse[apicommon.CreateAPIKeyResponse](t, http.MethodPost, token,
		&apicommon.CreateAPIKeyRequest{Label: "growth", Scopes: scopes},
		"integrator", "organizations", integrator.String(), "apikeys").Secret
}

// TestChargedMemberCreateDebitsTheWallet (AC3, AC6): with charge and a wallet that covers it, a new
// member reaching two live processes is written and both envelopes are raised in the same request.
func TestChargedMemberCreateDebitsTheWallet(t *testing.T) {
	c := qt.New(t)
	fake := installFakePaymentGW(t)
	token := testCreateUser(t, "chargedcreate123")
	org := testCreateProvisionedOrganization(t, token)
	ids := memberIDs(postOrgMembers(t, token, org, newOrgMembers(growthTierEnd)...))
	first := publishPaidGrowthProcess(t, token, org, ids, growthProcess{})
	second := publishPaidGrowthProcess(t, token, org, ids, growthProcess{})
	paid := processPaidCents(c, org, first)
	due := oneVoterCents(t)
	fundWallet(t, org, 2*due+10)

	resp := requestAndParse[apicommon.UpsertOrgMemberResponse](t, http.MethodPut, token,
		withCharge(newOrgMember()), organizationMembersURL(org.String()))
	c.Assert(*resp.ChargedCents, qt.Equals, 2*due)
	c.Assert(resp.Errors, qt.HasLen, 0)
	c.Assert(resp.CensusJobIDs, qt.Not(qt.HasLen), 0)
	_, err := testDB.OrgMember(org, resp.ID)
	c.Assert(err, qt.IsNil)
	c.Assert(processPaidCents(c, org, first), qt.Equals, paid+due)
	c.Assert(processPaidCents(c, org, second), qt.Equals, paid+due)
	c.Assert(walletCents(c, org), qt.Equals, pricing.Cents(10))
	c.Assert(fake.created, qt.HasLen, 0)
}

// TestChargeChangesNothingWhenNothingIsDue (AC20): charge on an edit, or on a growth nothing is due
// for, answers as without it, plus chargedCents 0.
func TestChargeChangesNothingWhenNothingIsDue(t *testing.T) {
	c := qt.New(t)
	token := testCreateUser(t, "chargenothing123")
	org := testCreateProvisionedOrganization(t, token)

	created := requestAndParse[apicommon.UpsertOrgMemberResponse](t, http.MethodPut, token,
		withCharge(newOrgMember()), organizationMembersURL(org.String()))
	c.Assert(*created.ChargedCents, qt.Equals, pricing.Cents(0))

	edit := apicommon.OrgMember{ID: created.ID, Name: "Renamed"}
	edited := requestAndParse[apicommon.UpsertOrgMemberResponse](t, http.MethodPut, token,
		withCharge(edit), organizationMembersURL(org.String()))
	c.Assert(edited.ID, qt.Equals, created.ID)
	c.Assert(*edited.ChargedCents, qt.Equals, pricing.Cents(0))
}

// TestChargeNeedsAnAdmin (AC9, request): a charged write with nothing due needs only the write's
// permission; one with a growth due needs an admin.
func TestChargeNeedsAnAdmin(t *testing.T) {
	c := qt.New(t)
	token := testCreateUser(t, "chargeadmin12345")
	org := testCreateProvisionedOrganization(t, token)
	ids := memberIDs(postOrgMembers(t, token, org, newOrgMembers(growthTierEnd)...))
	publishPaidGrowthProcess(t, token, org, ids, growthProcess{})
	fundWallet(t, org, oneVoterCents(t))
	manager := testAddOrgManager(t, org)

	edited := requestAndParse[apicommon.UpsertOrgMemberResponse](t, http.MethodPut, manager,
		withCharge(apicommon.OrgMember{ID: ids[0], Name: "Renamed"}), organizationMembersURL(org.String()))
	c.Assert(*edited.ChargedCents, qt.Equals, pricing.Cents(0))
	c.Assert(walletCents(c, org), qt.Equals, oneVoterCents(t))

	apiErr := requestAndExpectError(t, http.MethodPut, manager, withCharge(newOrgMember()),
		organizationMembersURL(org.String()))
	c.Assert(apiErr.Code, qt.Equals, errors.ErrUnauthorized.Code)
	c.Assert(walletCents(c, org), qt.Equals, oneVoterCents(t))
}

// TestChargeWithAPIKeys (AC13, AC19): a key needs voting:write to charge; with it, a managed
// organization's growth is debited from the integrator's wallet, and a short wallet gets 40175 with
// no checkout opened.
func TestChargeWithAPIKeys(t *testing.T) {
	c := qt.New(t)
	fake := installFakePaymentGW(t)
	token := testCreateUser(t, "chargekeys123456")
	integrator, managed := newIntegratorWithManagedOrg(t, token)
	ids := memberIDs(postOrgMembers(t, token, managed, newOrgMembers(growthTierEnd)...))
	pid := publishPaidGrowthProcess(t, token, managed, ids, growthProcess{})
	paid := processPaidCents(c, integrator, pid)
	due := oneVoterCents(t)

	// short: 40175, nothing written and no checkout
	apiErr := requestAndExpectError(t, http.MethodPut, token, withCharge(newOrgMember()),
		organizationMembersURL(managed.String()))
	c.Assert(apiErr.Code, qt.Equals, errors.ErrInsufficientWalletBalance.Code)
	c.Assert(fake.created, qt.HasLen, 0)

	fundWallet(t, integrator, due)
	membersOnly := newIntegratorAPIKey(t, token, integrator, ScopeMembersWrite)
	edited := requestAndParse[apicommon.UpsertOrgMemberResponse](t, http.MethodPut, membersOnly,
		withCharge(apicommon.OrgMember{ID: ids[0], Name: "Renamed"}), organizationMembersURL(managed.String()))
	c.Assert(*edited.ChargedCents, qt.Equals, pricing.Cents(0))
	c.Assert(walletCents(c, integrator), qt.Equals, due)
	apiErr = requestAndExpectError(t, http.MethodPut, membersOnly, withCharge(newOrgMember()),
		organizationMembersURL(managed.String()))
	c.Assert(apiErr.Code, qt.Equals, errors.ErrAPIKeyNotAllowed.Code)
	c.Assert(walletCents(c, integrator), qt.Equals, due)

	both := newIntegratorAPIKey(t, token, integrator, ScopeMembersWrite, ScopeVotingWrite)
	resp := requestAndParse[apicommon.UpsertOrgMemberResponse](t, http.MethodPut, both,
		withCharge(newOrgMember()), organizationMembersURL(managed.String()))
	c.Assert(*resp.ChargedCents, qt.Equals, due)
	c.Assert(walletCents(c, integrator), qt.Equals, pricing.Cents(0))
	c.Assert(processPaidCents(c, integrator, pid), qt.Equals, paid+due)

	// a key with a short wallet gets the 402 too, and never a checkout
	apiErr = requestAndExpectError(t, http.MethodPut, both, withCharge(newOrgMember()),
		organizationMembersURL(managed.String()))
	c.Assert(apiErr.Code, qt.Equals, errors.ErrInsufficientWalletBalance.Code)
	c.Assert(fake.created, qt.HasLen, 0)
}

// TestChargedGroupUpdateValidatesFirst (AC21): a charged group update naming an id that is no
// member is refused before anything is debited.
func TestChargedGroupUpdateValidatesFirst(t *testing.T) {
	c := qt.New(t)
	token := testCreateUser(t, "chargedgroup1234")
	org := testCreateProvisionedOrganization(t, token)
	ids := memberIDs(postOrgMembers(t, token, org, newOrgMembers(growthTierEnd)...))
	group := postGroup(t, token, org, ids[:5]...)
	publishPaidGrowthProcess(t, token, org, ids[:5], growthProcess{census: &apicommon.CensusSpec{GroupID: group.ID}})
	fundWallet(t, org, 100_000)

	apiErr := requestAndExpectError(t, http.MethodPut, token, &apicommon.UpdateOrganizationMemberGroupsRequest{
		AddMembers: []string{ids[5], "0123456789abcdef01234567"},
		Charge:     &apicommon.GrowthChargeRequest{},
	}, "organizations", org.String(), "groups", group.ID)
	c.Assert(apiErr.Code, qt.Equals, errors.ErrInvalidData.Code)
	c.Assert(walletCents(c, org), qt.Equals, pricing.Cents(100_000))

	// the same update without the unknown id is paid and lands
	resp := requestAndParse[apicommon.UpdateOrganizationMemberGroupResponse](t, http.MethodPut, token,
		&apicommon.UpdateOrganizationMemberGroupsRequest{AddMembers: ids[5:], Charge: &apicommon.GrowthChargeRequest{}},
		"organizations", org.String(), "groups", group.ID)
	c.Assert(*resp.ChargedCents, qt.Equals, growthCents(t, growthTierEnd)-growthCents(t, 5))
}

// TestChargedGroupUpdateBillsTheNetGrowth: the members a charged group update removes from a paid
// census offset those it adds, so swapping one for another charges nothing.
func TestChargedGroupUpdateBillsTheNetGrowth(t *testing.T) {
	c := qt.New(t)
	token := testCreateUser(t, "chargednetgroup1")
	org := testCreateProvisionedOrganization(t, token)
	ids := memberIDs(postOrgMembers(t, token, org, newOrgMembers(growthTierEnd+1)...))
	group := postGroup(t, token, org, ids[:growthTierEnd]...)
	publishPaidGrowthProcess(t, token, org, ids[:growthTierEnd],
		growthProcess{census: &apicommon.CensusSpec{GroupID: group.ID}})

	resp := requestAndParse[apicommon.UpdateOrganizationMemberGroupResponse](t, http.MethodPut, token,
		&apicommon.UpdateOrganizationMemberGroupsRequest{
			AddMembers: ids[growthTierEnd:], RemoveMembers: ids[:1], Charge: &apicommon.GrowthChargeRequest{},
		}, "organizations", org.String(), "groups", group.ID)
	c.Assert(*resp.ChargedCents, qt.Equals, pricing.Cents(0))
}

// TestChargedProcessCensusAdd (AC14 with charge): a charged add to the census of a live process
// debits the growth; once the process ended, the same add is free.
func TestChargedProcessCensusAdd(t *testing.T) {
	c := qt.New(t)
	token := testCreateUser(t, "chargedcensus123")
	org := testCreateProvisionedOrganization(t, token)
	ids := memberIDs(postOrgMembers(t, token, org, newOrgMembers(growthTierEnd+2)...))
	pid := publishPaidGrowthProcess(t, token, org, ids[:growthTierEnd],
		growthProcess{census: &apicommon.CensusSpec{MemberIDs: ids[:growthTierEnd]}})
	fundWallet(t, org, oneVoterCents(t))

	resp := requestAndParseWithAssertCode[apicommon.UpdateProcessCensusResponse](http.StatusAccepted, t,
		http.MethodPut, token, &apicommon.AddCensusParticipantsRequest{
			MemberIDs: ids[growthTierEnd : growthTierEnd+1], Charge: &apicommon.GrowthChargeRequest{},
		}, "processes", pid, "census")
	c.Assert(*resp.ChargedCents, qt.Equals, oneVoterCents(t))
	c.Assert(resp.JobID, qt.Not(qt.Equals), "")

	endProcess(c, pid)
	resp = requestAndParseWithAssertCode[apicommon.UpdateProcessCensusResponse](http.StatusOK, t,
		http.MethodPut, token, &apicommon.AddCensusParticipantsRequest{
			MemberIDs: ids[growthTierEnd+1:], Charge: &apicommon.GrowthChargeRequest{},
		}, "processes", pid, "census")
	c.Assert(*resp.ChargedCents, qt.Equals, pricing.Cents(0))
	c.Assert(resp.JobID, qt.Equals, "")
}

// TestChargedMemberCreateRefusesAForeignID: a charged create whose id names a member of another
// organization is refused before anything is debited.
func TestChargedMemberCreateRefusesAForeignID(t *testing.T) {
	c := qt.New(t)
	token := testCreateUser(t, "chargedforeign12")
	org := testCreateProvisionedOrganization(t, token)
	other := testCreateOrganization(t, token)
	foreign := postOrgMembers(t, token, other, newOrgMember())[0]
	ids := memberIDs(postOrgMembers(t, token, org, newOrgMembers(growthTierEnd)...))
	publishPaidGrowthProcess(t, token, org, ids, growthProcess{})
	fundWallet(t, org, oneVoterCents(t))

	member := newOrgMember()
	member.ID = foreign.ID
	apiErr := requestAndExpectError(t, http.MethodPut, token, withCharge(member), organizationMembersURL(org.String()))
	c.Assert(apiErr.Code, qt.Equals, errors.ErrInvalidData.Code)
	c.Assert(walletCents(c, org), qt.Equals, oneVoterCents(t))
}

// TestChargePastTheSpendCap: a bill past a managed organization's spend cap is refused whole, even
// when its first line alone would fit, so nothing is debited.
func TestChargePastTheSpendCap(t *testing.T) {
	c := qt.New(t)
	installFakePaymentGW(t)
	token := testCreateUser(t, "chargecap1234567")
	integrator, managed := newIntegratorWithManagedOrg(t, token)
	ids := memberIDs(postOrgMembers(t, token, managed, newOrgMembers(growthTierEnd)...))
	first := publishPaidGrowthProcess(t, token, managed, ids, growthProcess{})
	second := publishPaidGrowthProcess(t, token, managed, ids, growthProcess{})
	paid := processPaidCents(c, integrator, first)
	due := oneVoterCents(t)
	fundWallet(t, integrator, 2*due)
	wallet, err := testDB.Wallet(integrator)
	c.Assert(err, qt.IsNil)
	capCents := wallet.ManagedOrgSpend(managed).SpentCents + due
	requestAndParse[apicommon.ManagedOrganizationInfo](t, http.MethodPut, token,
		&apicommon.UpdateManagedOrganizationRequest{SpendCapCents: &capCents},
		"integrator", "organizations", managed.String())
	members, err := testDB.CountOrgMembers(managed)
	c.Assert(err, qt.IsNil)

	key := newIntegratorAPIKey(t, token, integrator, ScopeMembersWrite, ScopeVotingWrite)
	apiErr := requestAndExpectError(t, http.MethodPut, key, withCharge(newOrgMember()),
		organizationMembersURL(managed.String()))
	c.Assert(apiErr.Code, qt.Equals, errors.ErrManagedOrgSpendCapReached.Code)
	c.Assert(walletCents(c, integrator), qt.Equals, 2*due)
	c.Assert(processPaidCents(c, integrator, first), qt.Equals, paid)
	c.Assert(processPaidCents(c, integrator, second), qt.Equals, paid)
	got, err := testDB.CountOrgMembers(managed)
	c.Assert(err, qt.IsNil)
	c.Assert(got, qt.Equals, members)
	user := requestAndParse[apicommon.UserInfo](t, http.MethodGet, token, nil, usersMeEndpoint)
	pending, err := testDB.DropPendingCensusGrowthOps(db.DropPendingParams{
		Org: managed, RequestedBy: user.Email, Kind: db.GrowthOpMemberCreate,
	})
	c.Assert(err, qt.IsNil)
	c.Assert(pending, qt.HasLen, 0)
}

// TestChargedWritesCapTheMemberIDs: a charged census or group write adding more than
// db.MaxGrowthOpMemberIDs ids is refused by the cap, before the ids are checked as members.
func TestChargedWritesCapTheMemberIDs(t *testing.T) {
	c := qt.New(t)
	token := testCreateUser(t, "chargedcap123456")
	org := testCreateProvisionedOrganization(t, token)
	ids := memberIDs(postOrgMembers(t, token, org, newOrgMembers(5)...))
	group := postGroup(t, token, org, ids[:2]...)
	pid := publishPaidGrowthProcess(t, token, org, ids[:2], growthProcess{census: &apicommon.CensusSpec{GroupID: group.ID}})
	fundWallet(t, org, 100_000)

	tooMany := make([]string, db.MaxGrowthOpMemberIDs+1)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("%024x", i+1)
	}
	charge := &apicommon.GrowthChargeRequest{}

	requestAndAssertError(errors.ErrInvalidData, t, http.MethodPut, token,
		&apicommon.AddCensusParticipantsRequest{MemberIDs: tooMany, Charge: charge}, "processes", pid, "census")
	requestAndAssertError(errors.ErrInvalidData, t, http.MethodPut, token,
		&apicommon.UpdateOrganizationMemberGroupsRequest{AddMembers: tooMany, Charge: charge},
		"organizations", org.String(), "groups", group.ID)
	c.Assert(walletCents(c, org), qt.Equals, pricing.Cents(100_000))
}
