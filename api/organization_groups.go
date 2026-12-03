package api

import (
	"encoding/json"
	stderrors "errors"
	"net/http"
	"slices"

	"github.com/go-chi/chi/v5"
	"github.com/vocdoni/saas-backend/api/apicommon"
	"github.com/vocdoni/saas-backend/db"
	"github.com/vocdoni/saas-backend/errors"
	"github.com/vocdoni/saas-backend/pricing"
	"go.vocdoni.io/dvote/log"
)

// organizationMemberGroupsHandler godoc
//
//	@Summary		Get organization member groups
//	@Description	Get the list of groups and their info of the organization
//	@Description	Does not return the members of the groups, only the groups themselves.
//	@Description	Needs admin or manager role.
//	@Description
//	@Description	Also callable with a scoped API key (scope: `members:write`).
//	@Tags			organizations
//	@Accept			json
//	@Produce		json
//	@Security		BearerAuth
//	@Param			orgAddress	path		string	true	"Organization address"
//	@Param			page		query		integer	false	"Page number (default: 1)"
//	@Param			limit		query		integer	false	"Number of items per page (default: 10)"
//	@Success		200			{object}	apicommon.OrganizationMemberGroupsResponse
//	@Failure		400			{object}	errors.Error	"Invalid input data, or organization not found"
//	@Failure		401			{object}	errors.Error	"Unauthorized"
//	@Failure		500			{object}	errors.Error	"Internal server error"
//	@Router			/organizations/{orgAddress}/groups [get]
func (a *API) organizationMemberGroupsHandler(w http.ResponseWriter, r *http.Request) {
	// get the user from the request context
	user, ok := apicommon.UserFromContext(r.Context())
	if !ok {
		errors.ErrUnauthorized.Write(w)
		return
	}
	// get the organization info from the request context
	org, _, ok := a.organizationFromRequest(r)
	if !ok {
		errors.ErrNoOrganizationProvided.Write(w)
		return
	}
	if !user.HasRoleFor(org.Address, db.AdminRole) && !user.HasRoleFor(org.Address, db.ManagerRole) {
		// if the user is not admin or manager of the organization, return an error
		errors.ErrUnauthorized.Withf("user is not admin of organization").Write(w)
		return
	}
	params, err := parsePaginationParams(r.URL.Query().Get(ParamPage), r.URL.Query().Get(ParamLimit))
	if err != nil {
		errors.ErrMalformedURLParam.WithErr(err).Write(w)
		return
	}
	// send the organization back to the user
	totalItems, groups, err := a.db.OrganizationMemberGroups(org.Address, params.Page, params.Limit)
	if err != nil {
		errors.ErrGenericInternalServerError.Withf("could not get organization members: %v", err).Write(w)
		return
	}
	pagination, err := calculatePagination(params.Page, params.Limit, totalItems)
	if err != nil {
		errors.ErrMalformedURLParam.WithErr(err).Write(w)
		return
	}

	memberGroups := apicommon.OrganizationMemberGroupsResponse{
		Pagination: pagination,
		Groups:     make([]*apicommon.OrganizationMemberGroupInfo, 0, len(groups)),
	}
	for _, group := range groups {
		memberGroups.Groups = append(memberGroups.Groups, &apicommon.OrganizationMemberGroupInfo{
			ID:           group.ID.Hex(),
			Title:        group.Title,
			Description:  group.Description,
			CreatedAt:    group.CreatedAt,
			UpdatedAt:    group.UpdatedAt,
			CensusIDs:    group.CensusIDs,
			MembersCount: len(group.MemberIDs),
			IsAutoGroup:  group.IsAutoGroup,
		})
	}
	apicommon.HTTPWriteJSON(w, memberGroups)
}

// organizationMemberGroupHandler godoc
//
//	@Summary		Get the information of an organization member group
//	@Description	Get the information of an organization member group by its ID
//	@Description	Needs admin or manager role.
//	@Description
//	@Description	Also callable with a scoped API key (scope: `members:write`).
//	@Tags			organizations
//	@Accept			json
//	@Produce		json
//	@Security		BearerAuth
//	@Param			orgAddress	path		string	true	"Organization address"
//	@Param			groupId		path		string	true	"Group ID"
//	@Success		200			{object}	apicommon.OrganizationMemberGroupInfo
//	@Failure		400			{object}	errors.Error	"Invalid input data, or organization/group not found"
//	@Failure		401			{object}	errors.Error	"Unauthorized"
//	@Failure		500			{object}	errors.Error	"Internal server error"
//	@Router			/organizations/{orgAddress}/groups/{groupId} [get]
func (a *API) organizationMemberGroupHandler(w http.ResponseWriter, r *http.Request) {
	// get the group ID from the request path
	groupID := chi.URLParam(r, "groupId")
	if groupID == "" {
		errors.ErrInvalidData.Withf("group ID is required").Write(w)
		return
	}
	// get the user from the request context
	user, ok := apicommon.UserFromContext(r.Context())
	if !ok {
		errors.ErrUnauthorized.Write(w)
		return
	}
	// get the organization info from the request context
	org, _, ok := a.organizationFromRequest(r)
	if !ok {
		errors.ErrNoOrganizationProvided.Write(w)
		return
	}
	if !user.HasRoleFor(org.Address, db.AdminRole) && !user.HasRoleFor(org.Address, db.ManagerRole) {
		// if the user is not admin or manager of the organization, return an error
		errors.ErrUnauthorized.Withf("user is not admin of organization").Write(w)
		return
	}

	group, err := a.db.OrganizationMemberGroup(groupID, org.Address)
	if err != nil {
		if err == db.ErrNotFound {
			errors.ErrInvalidData.Withf("group not found").Write(w)
			return
		}
		errors.ErrGenericInternalServerError.Withf("could not get organization member group: %v", err).Write(w)
		return
	}

	info := &apicommon.OrganizationMemberGroupInfo{
		ID:          group.ID.Hex(),
		Title:       group.Title,
		Description: group.Description,
		CensusIDs:   group.CensusIDs,
		CreatedAt:   group.CreatedAt,
		UpdatedAt:   group.UpdatedAt,
		IsAutoGroup: group.IsAutoGroup,
	}
	// Auto groups store no member IDs in the document; expose the live count
	// instead, consistent with the groups-listing response.
	if group.IsAutoGroup {
		count, err := a.db.CountOrgMembers(org.Address)
		if err != nil {
			errors.ErrGenericInternalServerError.WithErr(err).Write(w)
			return
		}
		info.MembersCount = int(count)
	} else {
		info.MemberIDs = group.MemberIDs
	}
	apicommon.HTTPWriteJSON(w, info)
}

// createOrganizationMemberGroupHandler godoc
//
//	@Summary		Create an organization member group
//	@Description	Create an organization member group with the given members, or with all members when
//	@Description	`includeAllMembers` is set. Needs admin or manager role.
//	@Description
//	@Description	Also callable with a scoped API key (scope: `members:write`).
//	@Tags			organizations
//	@Accept			json
//	@Produce		json
//	@Security		BearerAuth
//	@Param			orgAddress	path		string											true	"Organization address"
//	@Param			group		body		apicommon.CreateOrganizationMemberGroupRequest	true	"Group info to create"
//	@Success		200			{object}	apicommon.OrganizationMemberGroupInfo
//	@Failure		400			{object}	errors.Error	"Invalid input data, or organization not found"
//	@Failure		401			{object}	errors.Error	"Unauthorized"
//	@Failure		500			{object}	errors.Error	"Internal server error"
//	@Router			/organizations/{orgAddress}/groups [post]
func (a *API) createOrganizationMemberGroupHandler(w http.ResponseWriter, r *http.Request) {
	// get the user from the request context
	user, ok := apicommon.UserFromContext(r.Context())
	if !ok {
		errors.ErrUnauthorized.Write(w)
		return
	}
	// get the organization info from the request context
	org, _, ok := a.organizationFromRequest(r)
	if !ok {
		errors.ErrNoOrganizationProvided.Write(w)
		return
	}
	if !user.HasRoleFor(org.Address, db.AdminRole) && !user.HasRoleFor(org.Address, db.ManagerRole) {
		// if the user is not admin or manager of the organization, return an error
		errors.ErrUnauthorized.Withf("user is not admin of organization").Write(w)
		return
	}

	var toCreate apicommon.CreateOrganizationMemberGroupRequest
	if err := json.NewDecoder(r.Body).Decode(&toCreate); err != nil {
		errors.ErrMalformedBody.Write(w)
		return
	}

	var memberIDs []string
	var err error

	// Check if we should include all members
	if toCreate.IncludeAllMembers {
		// Get all member IDs from the database
		memberIDs, err = a.db.GetAllOrgMemberIDs(org.Address)
		if err != nil {
			errors.ErrGenericInternalServerError.Withf("could not get all org member IDs: %v", err).Write(w)
			return
		}
		log.Infow("creating group with all organization members",
			"org", org.Address.Hex(),
			"count", len(memberIDs),
			"user", user.Email,
			"title", toCreate.Title)
	} else {
		// Use the provided member IDs
		memberIDs = toCreate.MemberIDs
	}

	newMemberGroup := &db.OrganizationMemberGroup{
		Title:       toCreate.Title,
		Description: toCreate.Description,
		MemberIDs:   memberIDs,
		OrgAddress:  org.Address,
	}

	groupID, err := a.db.CreateOrganizationMemberGroup(newMemberGroup)
	if err != nil {
		if err == db.ErrNotFound {
			errors.ErrInvalidData.Withf("organization not found").Write(w)
			return
		}
		errors.ErrGenericInternalServerError.Withf("could not create organization member group: %v", err).Write(w)
		return
	}
	apicommon.HTTPWriteJSON(w, &apicommon.OrganizationMemberGroupInfo{
		ID: groupID,
	})
}

// updateOrganizationMemberGroupHandler godoc
//
//	@Summary		Update an organization member group
//	@Description	Update an organization member group changing the info, and adding or removing members.
//	@Description	Needs admin or manager role. The auto-generated "All members" group cannot have its
//	@Description	membership modified.
//	@Description
//	@Description	Also callable with a scoped API key (scope: `members:write`).
//	@Description
//	@Description	402 when the change would grow a published process's census beyond what it paid for:
//	@Description	40178 with the quote in data (its processId names the process to buy headroom for with
//	@Description	POST /processes/{processId}/census/checkout); for a managed organization, 40175 when its
//	@Description	integrator's wallet falls short (data: requiredCents, availableCents), or 40183 past the
//	@Description	spend cap its integrator set (data: capCents, spentCents, requiredCents).
//	@Description	422 when the grown census needs a custom quote.
//	@Description	With charge, the census growth is debited from the payer's wallet instead of refused, in one
//	@Description	step for every process it reaches, and checked before anything is debited: chargedCents is what
//	@Description	was debited (0 when nothing was due). Only a growth that is due needs more than the write's own
//	@Description	permission: an admin (401 otherwise) and, for an API key, the `voting:write` scope too (403
//	@Description	otherwise). A wallet that falls short gets the 402 above for an API key or a managed
//	@Description	organization; otherwise the write is held and a 202 carries payment (a wallet top-up checkout)
//	@Description	and operationId: once paid, the webhook debits the growth and runs the write, and GET
//	@Description	/wallet/checkout/{sessionId} reports the outcome under operation.
//	@Description	One pending checkout per user and kind: a newer one replaces it, and its operation then reads dropped.
//	@Description	With charge, at most 10 000 of addMembers may be new to the group (400 otherwise), even if the wallet covers it.
//	@Description	chargedCents covers every member sent that is not in the census yet, including one the census
//	@Description	leaves out (reported in errors); the size paid for stays available.
//	@Description	A group update held for a checkout may only add members: with removeMembers, title or
//	@Description	description it is refused with 400.
//	@Description	409 (40903) while a process built on a census the change grows holds its publish claim:
//	@Description	nothing is written; retry once the claim is released: when its publish job ends, or up to 15
//	@Description	minutes after a service restart (PublishStaleAfter), as for POST /processes/{processId}/publish.
//	@Description	A checkout, a checkout cancel or an eligibility update of the draft holds the claim briefly too.
//	@Tags			organizations
//	@Accept			json
//	@Produce		json
//	@Security		BearerAuth
//	@Param			orgAddress	path		string													true	"Organization address"
//	@Param			groupId		path		string													true	"Group ID"
//	@Param			group		body		apicommon.UpdateOrganizationMemberGroupsRequest			true	"Group info to update"
//	@Success		200			{object}	apicommon.UpdateOrganizationMemberGroupResponse			"Census resize jobs and errors; bare OK if neither"
//	@Success		202			{object}	apicommon.UpdateOrganizationMemberGroupResponse			"Held for a checkout (payment)"
//	@Failure		400			{object}	errors.Error											"Invalid input data, or organization/group not found"
//	@Failure		401			{object}	errors.Error											"Unauthorized, or a non-admin charging a growth that is due"
//	@Failure		403			{object}	errors.Error											"Auto-generated group, or an API key without voting:write for a due growth"
//	@Failure		402			{object}	errors.Error{data=apicommon.ProcessCensusGrowthQuote}	"Census growth beyond the price paid"
//	@Failure		409			{object}	errors.Error											"Census process being published (40903), or a newer charge replaced it (40901)"
//	@Failure		422			{object}	errors.Error											"Census size requires a custom quote"
//	@Failure		500			{object}	errors.Error											"Internal server error"
//	@Failure		503			{object}	errors.Error											"Busy (50302), retry after Retry-After"
//	@Router			/organizations/{orgAddress}/groups/{groupId} [put]
func (a *API) updateOrganizationMemberGroupHandler(w http.ResponseWriter, r *http.Request) {
	// get the group ID from the request path
	groupID := chi.URLParam(r, "groupId")
	if groupID == "" {
		errors.ErrInvalidData.Withf("group ID is required").Write(w)
		return
	}
	// get the user from the request context
	user, ok := apicommon.UserFromContext(r.Context())
	if !ok {
		errors.ErrUnauthorized.Write(w)
		return
	}
	// get the organization info from the request context
	org, _, ok := a.organizationFromRequest(r)
	if !ok {
		errors.ErrNoOrganizationProvided.Write(w)
		return
	}
	if !user.HasRoleFor(org.Address, db.AdminRole) && !user.HasRoleFor(org.Address, db.ManagerRole) {
		// if the user is not admin or manager of the organization, return an error
		errors.ErrUnauthorized.Withf("user is not admin of organization").Write(w)
		return
	}

	var toUpdate apicommon.UpdateOrganizationMemberGroupsRequest
	if err := json.NewDecoder(r.Body).Decode(&toUpdate); err != nil {
		errors.ErrMalformedBody.Write(w)
		return
	}
	// a member in both lists is ambiguous: the removal revokes it from the group censuses while
	// the addition keeps it in the group, so it would end up a group member that cannot vote.
	// Refuse the request before anything is touched.
	for _, id := range toUpdate.AddMembers {
		if slices.Contains(toUpdate.RemoveMembers, id) {
			errors.ErrInvalidData.Withf("member %s is in both addMembers and removeMembers", id).Write(w)
			return
		}
	}

	group, err := a.db.OrganizationMemberGroup(groupID, org.Address)
	if err != nil {
		if stderrors.Is(err, db.ErrNotFound) {
			errors.ErrInvalidData.Withf("group not found").Write(w)
			return
		}
		errors.ErrGenericInternalServerError.Withf("could not load organization member group: %v", err).Write(w)
		return
	}
	// members leaving the group leave its censuses too, so the refusal has to happen before any
	// write: otherwise a blocked member is dropped from the group but stays in the census. Only
	// the ids the group actually holds are considered — the rest change nothing, and matching the
	// set the DB layer revokes keeps the guard from answering 409 for a member it will not touch.
	removedInGroup := make([]string, 0, len(toUpdate.RemoveMembers))
	for _, id := range toUpdate.RemoveMembers {
		if slices.Contains(group.MemberIDs, id) {
			removedInGroup = append(removedInGroup, id)
		}
	}
	if a.refuseBlockedVoters(w, group.CensusIDs, removedInGroup) {
		return
	}
	// read-only checks that must refuse before the group is touched, so an over-quota request
	// leaves the member in neither the group nor the census.
	//
	// Net of the group's current members, mirroring removedInGroup above. The same set is used for
	// the quota preflight (AddCensusParticipantsByMemberIDs skips anyone already in the census, so a
	// re-submitted id grows nothing and must not consume quota) and for the propagation below — a
	// member revoked from a process census stays in group.MemberIDs, so propagating a still-listed
	// id would re-add it and silently undo the revocation, exactly what the create-only rule on the
	// member-edit path guards against. Group membership is a proxy for census membership rather than
	// the same thing — a census can hold participants added by other paths — so this narrows the
	// over-count rather than eliminating it, in the direction that stops refusing requests which
	// would have fit.
	addedMembers := make([]string, 0, len(toUpdate.AddMembers))
	for _, id := range toUpdate.AddMembers {
		if !slices.Contains(group.MemberIDs, id) {
			addedMembers = append(addedMembers, id)
		}
	}
	// the growth check and the census write it allows are one step (censusGrowthLocks)
	growthLock, err := a.censusGrowthLocks.lockOrBusy(r.Context(), org.Address)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	defer growthLock.Unlock()
	var charged *pricing.Cents
	if toUpdate.Charge == nil {
		if err := a.preflightCensusGrowth(org, group.CensusIDs, len(addedMembers)); err != nil {
			writeAPIError(w, err)
			return
		}
	} else {
		paid, err := a.chargeGroupUpdate(r, chargedGroupUpdate{
			user: user, org: org, group: group, req: &toUpdate, added: addedMembers, removed: removedInGroup,
			growthLock: growthLock,
		})
		if err != nil {
			writeAPIError(w, err)
			return
		}
		if paid.Payment != nil {
			apicommon.HTTPWriteJSONStatus(w, http.StatusAccepted,
				apicommon.UpdateOrganizationMemberGroupResponse{GrowthChargeResponse: *paid})
			return
		}
		charged = paid.ChargedCents
	}

	resp, err := a.applyGroupUpdate(org, group, groupUpdate{
		title: toUpdate.Title, description: toUpdate.Description,
		add: toUpdate.AddMembers, remove: toUpdate.RemoveMembers, propagate: addedMembers,
	})
	if err != nil {
		writeAPIError(w, err)
		return
	}
	resp.ChargedCents = charged
	// nothing to report: keep the bare OK existing clients expect
	if charged == nil && len(resp.CensusJobIDs) == 0 && len(resp.Errors) == 0 {
		apicommon.HTTPWriteOK(w)
		return
	}
	apicommon.HTTPWriteJSON(w, resp)
}

// chargedGroupUpdate is a group update sent with charge, under censusGrowthLocks: added and removed
// are the members it adds that the group does not hold yet and removes that it holds.
type chargedGroupUpdate struct {
	user       *db.User
	org        *db.Organization
	group      *db.OrganizationMemberGroup
	req        *apicommon.UpdateOrganizationMemberGroupsRequest
	added      []string
	removed    []string
	growthLock *orgTxLock
}

// chargeGroupUpdate pays the growth of a charged group update (payGrowth): the added members not in
// each census yet, less the removed ones it holds, after every check that can refuse the update. A short wallet opens a checkout
// for the addition alone (Payment set), so the update may then not also remove members or edit it.
func (a *API) chargeGroupUpdate(r *http.Request, c chargedGroupUpdate) (*apicommon.GrowthChargeResponse, error) {
	if c.group.IsAutoGroup && (len(c.req.AddMembers) > 0 || len(c.req.RemoveMembers) > 0) {
		return nil, errors.ErrAutoGroupMembersCannotBeModified
	}
	if len(c.added) > db.MaxGrowthOpMemberIDs {
		return nil, errors.ErrInvalidData.Withf("a charged group update adds at most %d members", db.MaxGrowthOpMemberIDs)
	}
	if len(c.req.AddMembers) > 0 {
		if err := a.validateOrgMembers(c.org.Address, c.req.AddMembers); err != nil {
			return nil, err
		}
	}
	bill, err := a.censusGrowthBill(growthScope{
		org: c.org, censusIDs: c.group.CensusIDs, memberIDs: c.added, removedIDs: c.removed,
	})
	if err != nil {
		return nil, err
	}
	if len(bill.Lines) > 0 {
		if err := growthChargeAuth(r, c.user, c.org.Address); err != nil {
			return nil, err
		}
	}
	if len(c.added) > 0 && len(c.group.CensusIDs) > 0 {
		if err := a.signerPreflight(c.org); err != nil {
			return nil, err
		}
	}
	charged, err := a.payGrowth(r.Context(), bill)
	if !errors.Is(err, errGrowthCheckout) {
		return &apicommon.GrowthChargeResponse{ChargedCents: &charged}, err
	}
	if len(c.req.RemoveMembers) > 0 || c.req.Title != "" || c.req.Description != "" {
		return nil, errors.ErrInvalidData.Withf("an update paid by checkout may only add members: " +
			"send removeMembers, title and description on their own")
	}
	return a.openGrowthCheckout(growthCheckout{
		user: c.user, org: c.org, charge: c.req.Charge, bill: bill, growthLock: c.growthLock,
		op: &db.CensusGrowthOp{Kind: db.GrowthOpGroupAdd, GroupID: c.group.ID.Hex(), MemberIDs: c.added},
	})
}

// groupUpdate is a group write: its info, the members it adds and removes, and propagate, the
// added members that join its censuses (net of the group's members, see the update handler).
type groupUpdate struct {
	title, description string
	add, remove        []string
	propagate          []string
}

// applyGroupUpdate applies u to group, resizes the questions its removals opened to the whole census
// and propagates u.propagate to its censuses, drafts included. The caller holds censusGrowthLocks;
// errors are errors.Error values.
func (a *API) applyGroupUpdate(
	org *db.Organization, group *db.OrganizationMemberGroup, u groupUpdate,
) (*apicommon.UpdateOrganizationMemberGroupResponse, error) {
	groupID := group.ID.Hex()
	emptied, err := a.db.UpdateOrganizationMemberGroup(groupID, org.Address, u.title, u.description, u.add, u.remove)
	if err != nil {
		switch err {
		case db.ErrNotFound, db.ErrInvalidData:
			return nil, errors.ErrInvalidData.Withf("group not found")
		case db.ErrAutoGroupMembersCannotBeModified:
			return nil, errors.ErrAutoGroupMembersCannotBeModified
		default:
			return nil, errors.ErrGenericInternalServerError.Withf("could not update organization member group: %v", err)
		}
	}
	resp := &apicommon.UpdateOrganizationMemberGroupResponse{}
	jobID, resizeErrs := a.resizeEmptiedQuestions(org.Address, emptied)
	if jobID != "" {
		resp.CensusJobIDs = append(resp.CensusJobIDs, jobID)
	}
	resp.Errors = append(resp.Errors, resizeErrs...)
	if len(u.propagate) > 0 {
		propagated := a.propagateMembersToCensuses(org.Address, group.CensusIDs, u.propagate)
		resp.CensusJobIDs = append(resp.CensusJobIDs, propagated.JobIDs...)
		resp.Errors = append(resp.Errors, propagated.Errors...)
	}
	return resp, nil
}

// deleteOrganizationMemberGroupHandler godoc
//
//	@Summary		Delete an organization member group
//	@Description	Delete an organization member group by its ID. Needs admin or manager role. The
//	@Description	auto-generated "All members" group cannot be deleted.
//	@Description
//	@Description	Also callable with a scoped API key (scope: `members:write`).
//	@Tags			organizations
//	@Accept			json
//	@Produce		json
//	@Security		BearerAuth
//	@Param			orgAddress	path		string											true	"Organization address"
//	@Param			groupId		path		string											true	"Group ID"
//	@Success		200			{object}	apicommon.UpdateOrganizationMemberGroupResponse	"Census resize job, if needed; bare OK otherwise"
//	@Failure		400			{object}	errors.Error									"Invalid input data, or organization/group not found"
//	@Failure		401			{object}	errors.Error									"Unauthorized"
//	@Failure		403			{object}	errors.Error									"Auto-generated group cannot be deleted"
//	@Failure		500			{object}	errors.Error									"Internal server error"
//	@Router			/organizations/{orgAddress}/groups/{groupId} [delete]
func (a *API) deleteOrganizationMemberGroupHandler(w http.ResponseWriter, r *http.Request) {
	// get the member ID from the request path
	groupID := chi.URLParam(r, "groupId")
	if groupID == "" {
		errors.ErrInvalidData.Withf("group ID is required").Write(w)
		return
	}
	// get the user from the request context
	user, ok := apicommon.UserFromContext(r.Context())
	if !ok {
		errors.ErrUnauthorized.Write(w)
		return
	}
	// get the organization info from the request context
	org, _, ok := a.organizationFromRequest(r)
	if !ok {
		errors.ErrNoOrganizationProvided.Write(w)
		return
	}
	if !user.HasRoleFor(org.Address, db.AdminRole) && !user.HasRoleFor(org.Address, db.ManagerRole) {
		// if the user is not admin or manager of the organization, return an error
		errors.ErrUnauthorized.Withf("user is not admin of organization").Write(w)
		return
	}
	// deleting a group empties the censuses built from it, so every one of its members has to be
	// removable — checked before the delete, which is not undoable.
	group, err := a.db.OrganizationMemberGroup(groupID, org.Address)
	switch {
	case err == nil:
		if a.refuseBlockedVoters(w, group.CensusIDs, group.MemberIDs) {
			return
		}
	case stderrors.Is(err, db.ErrNotFound):
		// preserve the handler's existing behaviour: deleting a missing group succeeds
	default:
		errors.ErrGenericInternalServerError.Withf("could not load organization member group: %v", err).Write(w)
		return
	}

	emptied, err := a.db.DeleteOrganizationMemberGroup(groupID, org.Address)
	if err != nil {
		switch err {
		case db.ErrNotFound:
			errors.ErrInvalidData.Withf("group not found").Write(w)
		case db.ErrAutoGroupCannotBeDeleted:
			errors.ErrAutoGroupCannotBeDeleted.Write(w)
		default:
			errors.ErrGenericInternalServerError.Withf("could not delete organization member group: %v", err).Write(w)
		}
		return
	}
	// deleting a group can open its questions to the whole census, which needs the on-chain room —
	// reported like every other path that causes a resize, failures included. Bare OK when there
	// is nothing to report, as the group PUT already does.
	jobID, resizeErrs := a.resizeEmptiedQuestions(org.Address, emptied)
	if jobID != "" || len(resizeErrs) > 0 {
		resp := &apicommon.UpdateOrganizationMemberGroupResponse{Errors: resizeErrs}
		if jobID != "" {
			resp.CensusJobIDs = []string{jobID}
		}
		apicommon.HTTPWriteJSON(w, resp)
		return
	}
	apicommon.HTTPWriteOK(w)
}

// listOrganizationMemberGroupsHandler godoc
//
//	@Summary		Get the list of members with details of an organization member group
//	@Description	Get the paginated list of members with details of an organization member group.
//	@Description	Needs admin or manager role.
//	@Description
//	@Description	Also callable with a scoped API key (scope: `members:write`).
//	@Tags			organizations
//	@Accept			json
//	@Produce		json
//	@Security		BearerAuth
//	@Param			orgAddress	path		string	true	"Organization address"
//	@Param			groupId		path		string	true	"Group ID"
//	@Param			page		query		int		false	"Page number for pagination"
//	@Param			limit		query		int		false	"Number of items per page"
//	@Success		200			{object}	apicommon.ListOrganizationMemberGroupResponse
//	@Failure		400			{object}	errors.Error	"Invalid input data, or organization/group not found"
//	@Failure		401			{object}	errors.Error	"Unauthorized"
//	@Failure		500			{object}	errors.Error	"Internal server error"
//	@Router			/organizations/{orgAddress}/groups/{groupId}/members [get]
func (a *API) listOrganizationMemberGroupsHandler(w http.ResponseWriter, r *http.Request) {
	// get the group ID from the request path
	groupID := chi.URLParam(r, "groupId")
	if groupID == "" {
		errors.ErrInvalidData.Withf("group ID is required").Write(w)
		return
	}
	// get the user from the request context
	user, ok := apicommon.UserFromContext(r.Context())
	if !ok {
		errors.ErrUnauthorized.Write(w)
		return
	}
	// get the organization info from the request context
	org, _, ok := a.organizationFromRequest(r)
	if !ok {
		errors.ErrNoOrganizationProvided.Write(w)
		return
	}
	if !user.HasRoleFor(org.Address, db.AdminRole) && !user.HasRoleFor(org.Address, db.ManagerRole) {
		// if the user is not admin or manager of the organization, return an error
		errors.ErrUnauthorized.Withf("user is not admin of organization").Write(w)
		return
	}

	params, err := parsePaginationParams(r.URL.Query().Get(ParamPage), r.URL.Query().Get(ParamLimit))
	if err != nil {
		errors.ErrMalformedURLParam.WithErr(err).Write(w)
		return
	}
	totalItems, members, err := a.db.ListOrganizationMemberGroup(groupID, org.Address,
		params.Page, params.Limit)
	if err != nil {
		if err == db.ErrNotFound {
			errors.ErrInvalidData.Withf("group not found").Write(w)
			return
		}
		errors.ErrGenericInternalServerError.Withf("could not get organization member group members: %v", err).Write(w)
		return
	}
	// convert the members to the response format
	membersResponse := make([]apicommon.OrgMember, 0, len(members))
	for _, m := range members {
		membersResponse = append(membersResponse, apicommon.OrgMemberFromDb(*m))
	}

	pagination, err := calculatePagination(params.Page, params.Limit, totalItems)
	if err != nil {
		errors.ErrMalformedURLParam.WithErr(err).Write(w)
		return
	}

	apicommon.HTTPWriteJSON(w, &apicommon.ListOrganizationMemberGroupResponse{
		Pagination: pagination,
		Members:    membersResponse,
	})
}
