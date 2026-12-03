package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/vocdoni/saas-backend/api/apicommon"
	"github.com/vocdoni/saas-backend/db"
	"github.com/vocdoni/saas-backend/errors"
	"github.com/vocdoni/saas-backend/internal"
	"github.com/vocdoni/saas-backend/notifications/mailtemplates"
	"github.com/vocdoni/saas-backend/pricing"
	"go.vocdoni.io/dvote/log"
	"go.vocdoni.io/dvote/util"
)

// MembersImportCompletionData represents the data structure for members import completion email template
type MembersImportCompletionData struct {
	OrganizationName string
	UserName         string
	Link             string
	TotalMembers     int
	AddedMembers     int
	ErrorCount       int
	Errors           []string
	CompletedAt      time.Time
}

// sendMembersImportCompletionEmail sends an email notification when members import is completed.
// It runs detached from the request, so ctx must come from
// context.WithoutCancel: NotificationLang needs the request values.
func (a *API) sendMembersImportCompletionEmail(ctx context.Context, user *db.User, org *db.Organization,
	progress *db.BulkOrgMembersJob,
) {
	if a.mail == nil {
		return // Email service not configured
	}

	link, err := a.buildWebAppURL("/admin/memberbase/", nil)
	if err != nil {
		log.Errorf("failed to build web app URL for members import completion email: %v", err)
	}

	data := MembersImportCompletionData{
		OrganizationName: org.DisplayName(),
		UserName:         user.FirstName + " " + user.LastName,
		TotalMembers:     progress.Total,
		AddedMembers:     progress.Added,
		Link:             link,
		ErrorCount:       len(progress.Errors),
		Errors:           progress.ErrorsAsStrings(),
		CompletedAt:      time.Now(),
	}

	if err := a.sendMail(ctx, org, user.Email, mailtemplates.MembersImportCompletionNotification,
		data, time.Time{}); err != nil {
		log.Errorf("failed to send members import completion email to %s for org %s: %v", user.Email, org.Address, err)
		return
	}

	log.Infow("members import completion email sent",
		"user", user.Email,
		"org", org.Address,
		"added", progress.Added,
		"total", progress.Total,
		"errors", len(progress.Errors))
}

// organizationMembersHandler godoc
//
//	@Summary		Get organization members
//	@Description	Retrieve all members of an organization with pagination support. Requires Manager/Admin role.
//	@Description
//	@Description	Also callable with a scoped API key (scope: `members:write`).
//	@Tags			organizations
//	@Accept			json
//	@Produce		json
//	@Security		BearerAuth
//	@Param			orgAddress	path		string	true	"Organization address"
//	@Param			page		query		integer	false	"Page number (default: 1)"
//	@Param			limit		query		integer	false	"Number of items per page (default: 10)"
//	@Param			search		query		string	false	"Search term for member properties"
//	@Param			sortBy		query		string	false	"Column to order by (default: name)"	Enums(name, surname, email, memberNumber)
//	@Param			sortOrder	query		string	false	"Sort direction (default: asc)"			Enums(asc, desc)
//	@Success		200			{object}	apicommon.OrganizationMembersResponse
//	@Failure		400			{object}	errors.Error	"Invalid input"
//	@Failure		401			{object}	errors.Error	"Unauthorized"
//	@Failure		500			{object}	errors.Error	"Internal server error"
//	@Router			/organizations/{orgAddress}/members [get]
func (a *API) organizationMembersHandler(w http.ResponseWriter, r *http.Request) {
	// get the organization info from the request context
	org, _, ok := a.organizationFromRequest(r)
	if !ok {
		errors.ErrNoOrganizationProvided.Write(w)
		return
	}
	// get the user from the request context
	user, ok := apicommon.UserFromContext(r.Context())
	if !ok {
		errors.ErrUnauthorized.Write(w)
		return
	}
	// check the user has the necessary permissions
	if !user.HasRoleFor(org.Address, db.ManagerRole) && !user.HasRoleFor(org.Address, db.AdminRole) {
		errors.ErrUnauthorized.Withf("user is not admin of organization").Write(w)
		return
	}

	search := "" // Default search term
	if searchStr := r.URL.Query().Get("search"); searchStr != "" {
		search = searchStr
	}

	params, err := parsePaginationParams(r.URL.Query().Get(ParamPage), r.URL.Query().Get(ParamLimit))
	if err != nil {
		errors.ErrMalformedURLParam.WithErr(err).Write(w)
		return
	}

	sortBy := db.OrgMemberSortField(r.URL.Query().Get(ParamSortBy))
	if sortBy != "" && !sortBy.IsValid() {
		errors.ErrMalformedURLParam.Withf("invalid %s %q", ParamSortBy, sortBy).Write(w)
		return
	}
	var descending bool
	switch sortOrder := r.URL.Query().Get(ParamSortOrder); sortOrder {
	case "", "asc":
	case "desc":
		descending = true
	default:
		errors.ErrMalformedURLParam.Withf("invalid %s %q", ParamSortOrder, sortOrder).Write(w)
		return
	}

	totalItems, members, err := a.db.OrgMembers(org.Address, db.OrgMembersQuery{
		Page:       params.Page,
		Limit:      params.Limit,
		Search:     search,
		SortBy:     sortBy,
		Descending: descending,
	})
	if err != nil {
		errors.ErrGenericInternalServerError.Withf("could not get org members: %v", err).Write(w)
		return
	}
	// convert the orgMembers to the response format
	membersResponse := make([]apicommon.OrgMember, 0, len(members))
	for _, p := range members {
		membersResponse = append(membersResponse, apicommon.OrgMemberFromDb(*p))
	}

	pagination, err := calculatePagination(params.Page, params.Limit, totalItems)
	if err != nil {
		errors.ErrMalformedURLParam.WithErr(err).Write(w)
		return
	}

	apicommon.HTTPWriteJSON(w, &apicommon.OrganizationMembersResponse{
		Pagination: pagination,
		Members:    membersResponse,
	})
}

// maxSyncMemberHashes is the most argon2 hashes (member phones and passwords) a synchronous member
// import may need. An import hashes one field after another in the one shared slot background work
// gets, at up to a few hundred milliseconds each on a small pod, so this keeps it well within the
// request timeouts of the server and the edge proxy; a larger import runs as a job.
const maxSyncMemberHashes = 150

// memberHashCount returns how many argon2 hashes importing members needs: one per phone and one
// per password.
func memberHashCount(members []apicommon.OrgMember) int {
	n := 0
	for i := range members {
		if members[i].Phone != "" {
			n++
		}
		if members[i].Password != "" {
			n++
		}
	}
	return n
}

// addOrganizationMembersHandler godoc
//
//	@Summary		Add members to an organization
//	@Description	Add multiple members to an organization. Requires Manager/Admin role; the organization's
//	@Description	memberbase is capped at 50 000 members (40145).
//	@Description	With `async=true` the import runs in the background and the response
//	@Description	carries a `jobId` to poll via GET /jobs/{jobId}; otherwise it
//	@Description	completes synchronously. A synchronous import whose members carry more than 150 phones and
//	@Description	passwords in total (each one is an expensive hash) runs as if `async=true` had been sent: the
//	@Description	response carries a `jobId` instead of the added count, so a client must check for one. An
//	@Description	empty members list is a no-op that returns added=0.
//	@Description
//	@Description	Also callable with a scoped API key (scope: `members:write`).
//	@Description
//	@Description	402 when the change would grow a published process's census beyond what it paid for:
//	@Description	40178 with the quote in data (its processId names the process to buy headroom for with
//	@Description	POST /processes/{processId}/census/checkout); for a managed organization, 40175 when its
//	@Description	integrator's wallet falls short (data: requiredCents, availableCents), or 40183 past the
//	@Description	spend cap its integrator set (data: capCents, spentCents, requiredCents).
//	@Description	422 when the grown census needs a custom quote.
//	@Description	409 (40903) while a process built on a census the change grows holds its publish claim:
//	@Description	nothing is written; retry once the claim is released: when its publish job ends, or up to 15
//	@Description	minutes after a service restart (PublishStaleAfter), as for POST /processes/{processId}/publish.
//	@Description	A checkout, a checkout cancel or an eligibility update of the draft holds the claim briefly too.
//	@Tags			organizations
//	@Accept			json
//	@Produce		json
//	@Security		BearerAuth
//	@Param			orgAddress	path		string													true	"Organization address"
//	@Param			async		query		boolean													false	"Process asynchronously and return job ID"
//	@Param			request		body		apicommon.AddMembersRequest								true	"Members to add"
//	@Success		200			{object}	apicommon.AddMembersResponse							"Added count (sync) or jobId (async)"
//	@Failure		400			{object}	errors.Error											"Invalid input data"
//	@Failure		401			{object}	errors.Error											"Unauthorized"
//	@Failure		403			{object}	errors.Error											"Organization members limit exceeded"
//	@Failure		402			{object}	errors.Error{data=apicommon.ProcessCensusGrowthQuote}	"Census growth beyond the price paid"
//	@Failure		409			{object}	errors.Error											"A process on the census is being published (40903)"
//	@Failure		422			{object}	errors.Error											"Census size requires a custom quote"
//	@Failure		500			{object}	errors.Error											"Internal server error"
//	@Failure		503			{object}	errors.Error											"Busy (50302), retry after Retry-After"
//	@Router			/organizations/{orgAddress}/members [post]
func (a *API) addOrganizationMembersHandler(w http.ResponseWriter, r *http.Request) {
	// get the organization info from the request context
	org, _, ok := a.organizationFromRequest(r)
	if !ok {
		errors.ErrNoOrganizationProvided.Write(w)
		return
	}
	// get the user from the request context
	user, ok := apicommon.UserFromContext(r.Context())
	if !ok {
		errors.ErrUnauthorized.Write(w)
		return
	}
	// get the async flag
	async := r.URL.Query().Get("async") == "true" //nolint:goconst

	// retrieve census
	// check the user has the necessary permissions
	if !user.HasRoleFor(org.Address, db.ManagerRole) && !user.HasRoleFor(org.Address, db.AdminRole) {
		errors.ErrUnauthorized.Withf("user is not admin of organization").Write(w)
		return
	}
	// decode the members from the request body
	members := &apicommon.AddMembersRequest{}
	if err := json.NewDecoder(r.Body).Decode(members); err != nil {
		log.Error(err)
		errors.ErrMalformedBody.Withf("missing members").Write(w)
		return
	}
	// every phone and password is an argon2 hash, and an import hashes them one after another in a
	// single shared slot: past maxSyncMemberHashes a synchronous import could outlast the request
	// timeouts, so it runs as a job instead
	if !async && memberHashCount(members.Members) > maxSyncMemberHashes {
		async = true
	}
	// check if there are members to add
	if len(members.Members) == 0 {
		apicommon.HTTPWriteJSON(w, &apicommon.AddMembersResponse{Added: 0})
		return
	}
	dbMembers, err := members.ToDB()
	if err != nil {
		errors.ErrInvalidData.WithErr(err).Write(w)
		return
	}
	// the member cap and growth checks and the writes they allow are one step (censusGrowthLocks),
	// so the lock is held until the imported members are propagated — by the goroutine, when async.
	// ponytail: an import holds the organization's census growth for its whole run; a lock per
	// census, if imports get long enough to stall other census changes. Released earlier, a second
	// import would pass the same checks against the same stored counts; every other request waits
	// for it a bounded time (lockOrBusy) and answers 503.
	growthLock, err := a.censusGrowthLocks.lockOrBusy(r.Context(), org.Address)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	handedOff := false
	defer func() {
		if !handedOff {
			growthLock.Unlock()
		}
	}()
	// check if the new members pass the organization members limit
	if err := a.subscriptions.OrgCanAddNMembers(org.Address, len(members.Members)); err != nil {
		writeAPIError(w, err)
		return
	}
	// the imported members join the auto "All members" group, so they join the censuses built from
	// it. Quota and signer are checked first: an over-quota import must not create the members
	// either. A failure to resolve those censuses is a real lookup error — abort before creating
	// anyone, since swallowing it would import silent non-voters behind a 200.
	autoCensuses, err := a.autoGroupCensuses(org.Address)
	if err != nil {
		errors.ErrGenericInternalServerError.WithErr(err).Write(w)
		return
	}
	if err := a.preflightCensusGrowth(org, autoCensuses, len(members.Members)); err != nil {
		writeAPIError(w, err)
		return
	}

	// add the org members to the database
	progressChan, err := a.db.AddBulkOrgMembers(org, dbMembers, passwordSalt)
	if err != nil {
		errors.ErrGenericInternalServerError.WithErr(err).Write(w)
		return
	}

	if !async {
		// Wait for the channel to be closed (100% completion)
		var lastProgress *db.BulkOrgMembersJob
		for p := range progressChan {
			lastProgress = p
			// Just drain the channel until it's closed
			log.Debugw("org add members",
				"org", org.Address,
				"progress", p.Progress,
				"added", p.Added,
				"total", p.Total,
				"errors", len(p.Errors))
		}

		// the members that were actually inserted join the auto group's censuses
		propagated := a.propagateMembersToCensuses(org.Address, autoCensuses, lastProgress.MemberIDs)

		// Return the number of members added
		apicommon.HTTPWriteJSON(w, &apicommon.AddMembersResponse{
			Added:        uint32(lastProgress.Added),
			Errors:       append(lastProgress.ErrorsAsStrings(), propagated.Errors...),
			CensusJobIDs: propagated.JobIDs,
		})
		return
	}

	// if async create a new job identifier
	jobID := internal.HexBytes(util.RandomBytes(16))

	// Create persistent job record
	if err := a.db.CreateJob(jobID.String(), db.JobTypeOrgMembers, org.Address, len(members.Members)); err != nil {
		log.Warnw("failed to create persistent job record", "error", err, "jobId", jobID.String())
		// Continue with in-memory only (fallback)
	}

	// the completion mail is sent after the handler returns, and needs the
	// request values to outlive it
	mailCtx := context.WithoutCancel(r.Context())

	handedOff = true
	go func() {
		defer growthLock.Unlock()
		var lastProgress *db.BulkOrgMembersJob
		for p := range progressChan {
			lastProgress = p
			// Persist progress live so GET /jobs reflects it.
			if err := a.db.UpdateJobProgress(jobID.String(), p.Added); err != nil {
				log.Warnw("failed to persist job progress", "error", err, "jobId", jobID.String())
			}
		}
		// The channel closes once every batch ran, so the job ends here even when some rows
		// failed to insert and Progress never reached 100.
		if lastProgress != nil {
			if err := a.db.CompleteJob(jobID.String(), lastProgress.Added, lastProgress.ErrorsAsStrings()); err != nil {
				log.Warnw("failed to persist job completion", "error", err, "jobId", jobID.String())
			}
		}

		// The members that were actually inserted join the auto group's censuses. Discarding the
		// result is deliberate: the import job has already been completed, and CompleteJob $sets
		// errors wholesale, so a second write would clobber the import errors rather than merge
		// the propagation ones — a failure here (a refused resize included) is logged by
		// propagateMembersToCensuses, not reported. #628 tracks surfacing it.
		if lastProgress != nil {
			a.propagateMembersToCensuses(org.Address, autoCensuses, lastProgress.MemberIDs)
		}

		// Send completion email notification when async job is done
		if lastProgress != nil {
			a.sendMembersImportCompletionEmail(mailCtx, user, org, lastProgress)
		}
	}()

	apicommon.HTTPWriteJSON(w, &apicommon.AddMembersResponse{JobID: jobID})
}

// upsertOrganizationMemberHandler godoc
//
//	@Summary		Create or update an organization member
//	@Description	Create or update an organization member. Requires Manager/Admin role.
//	@Description	Automatically updates census participant hashes when member data changes.
//	@Description
//	@Description	On an update, a field left out of the body keeps its stored value and a field sent as an
//	@Description	empty string is cleared. Phone and password are never returned in plaintext: leave them out
//	@Description	to keep them.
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
//	@Description	On a 202, id is the one the member will get: no member has it until the operation runs, and it is
//	@Description	guaranteed to exist once operation.status reads applied.
//	@Description	chargedCents covers every member sent that is not in the census yet, including one the census
//	@Description	leaves out (reported in errors); the size paid for stays available.
//	@Description	409 (40903) while a process built on a census the change grows holds its publish claim:
//	@Description	nothing is written (except for an edit turned into a creation, below); retry once the claim is
//	@Description	released: when its publish job ends, or up to 15 minutes after a service restart
//	@Description	(PublishStaleAfter), as for POST /processes/{processId}/publish. A checkout, a checkout cancel
//	@Description	or an eligibility update of the draft holds the claim briefly too.
//	@Description
//	@Description	An edit whose member was deleted concurrently turns into a creation. When that creation's
//	@Description	growth is refused (409, 402, 422 or a busy lock), the member is written anyway: the answer is
//	@Description	a 200 with its id and an error "member created but not added to its censuses", and it is in no
//	@Description	census. Re-sending the upsert will not add it: add it with PUT /processes/{processId}/census
//	@Description	{memberIds:[id]} for a published process, or by editing the draft's census (PUT
//	@Description	/processes/{processId}).
//	@Tags			organizations
//	@Accept			json
//	@Produce		json
//	@Security		BearerAuth
//	@Param			orgAddress	path		string													true	"Organization address"
//	@Param			request		body		apicommon.UpsertOrgMemberRequest						true	"Member data to insert or update"
//	@Success		200			{object}	apicommon.UpsertOrgMemberResponse						"Member id, plus any census resize jobs and errors"
//	@Success		202			{object}	apicommon.UpsertOrgMemberResponse						"Held for a checkout (payment)"
//	@Failure		400			{object}	errors.Error											"Invalid input data"
//	@Failure		401			{object}	errors.Error											"Unauthorized, or a non-admin charging a growth that is due"
//	@Failure		403			{object}	errors.Error											"API key without voting:write charging a growth that is due"
//	@Failure		402			{object}	errors.Error{data=apicommon.ProcessCensusGrowthQuote}	"Census growth beyond the price paid"
//	@Failure		409			{object}	errors.Error											"Census process being published (40903), or a newer charge replaced it (40901)"
//	@Failure		422			{object}	errors.Error											"Census size requires a custom quote"
//	@Failure		500			{object}	errors.Error											"Internal server error"
//	@Failure		503			{object}	errors.Error											"Server busy hashing or locked, retry after Retry-After (50302)"
//	@Router			/organizations/{orgAddress}/members [put]
func (a *API) upsertOrganizationMemberHandler(w http.ResponseWriter, r *http.Request) {
	// get the organization info from the request context
	org, _, ok := a.organizationFromRequest(r)
	if !ok {
		errors.ErrNoOrganizationProvided.Write(w)
		return
	}
	// get the user from the request context
	user, ok := apicommon.UserFromContext(r.Context())
	if !ok {
		errors.ErrUnauthorized.Write(w)
		return
	}
	// check the user has the necessary permissions
	if !user.HasRoleFor(org.Address, db.ManagerRole) && !user.HasRoleFor(org.Address, db.AdminRole) {
		errors.ErrUnauthorized.Withf("user is not admin of organization").Write(w)
		return
	}

	// decode the member data from the request body
	member := &apicommon.UpsertOrgMemberRequest{}
	if err := json.NewDecoder(r.Body).Decode(member); err != nil {
		log.Error(err)
		errors.ErrMalformedBody.Withf("invalid member data").Write(w)
		return
	}
	update, err := member.ToDB()
	if err != nil {
		errors.ErrMalformedBody.WithErr(err).Write(w)
		return
	}

	// A new member joins the auto "All members" group, so it joins the censuses built from it.
	// Quota and signer are checked first: an over-quota request must not create the member either.
	//
	// Only a creation grows the memberbase and a census, so only a creation is preflighted.
	// Checking unconditionally would refuse every edit of an existing member once the
	// organization sits at its limit, and an edit does not change its size. An id that names no member of this
	// organization counts as a creation, which is what the upsert will do with it.
	//
	// This read and the upsert are not atomic, and the upsert decides `created` from its own read
	// under the keys lock. A member deleted in between therefore turns an edit into a creation the
	// quota did not check, overshooting it by one: bounded and self-correcting, as the next request
	// is refused. Closing it would mean a quota-checked upsert in the db layer, which would have to
	// import subscriptions to do it. Its census growth is still guarded: before such a creation
	// joins the censuses it takes the growth lock and the census preflight (the publish 409 and the
	// price), and a refusal is reported in the response's errors, the member row already written.
	isUpdate := false
	if member.ID != "" {
		if _, err := a.db.OrgMember(org.Address, member.ID); err == nil {
			isUpdate = true
		}
	}
	// the growth check and the census write it allows are one step (censusGrowthLocks). Only a
	// creation runs that check, so an edit does not queue behind a bulk import holding the lock.
	var growthLock *orgTxLock
	if !isUpdate {
		if growthLock, err = a.censusGrowthLocks.lockOrBusy(r.Context(), org.Address); err != nil {
			writeAPIError(w, err)
			return
		}
		defer growthLock.Unlock()
	}
	// resolved before the write: a failure here is a real lookup error, and creating the member
	// anyway would leave a silent non-voter — no quota consumed, no propagation — behind a 200.
	autoCensuses, err := a.autoGroupCensuses(org.Address)
	if err != nil {
		errors.ErrGenericInternalServerError.WithErr(err).Write(w)
		return
	}
	if !isUpdate {
		// the same member-base quota the bulk POST enforces: a creation grows the member base by
		// one, while an edit of an existing member at the limit must stay allowed
		if err := a.subscriptions.OrgCanAddNMembers(org.Address, 1); err != nil {
			writeAPIError(w, err)
			return
		}
		if member.Charge != nil {
			a.createChargedMember(w, r, chargedMember{
				user: user, org: org, update: update, charge: member.Charge, autoCensuses: autoCensuses,
				growthLock: growthLock,
			})
			return
		}
		if err := a.preflightCensusGrowth(org, autoCensuses, 1); err != nil {
			writeAPIError(w, err)
			return
		}
	}

	// upsert the member in the database
	memberID, created, err := a.db.UpsertOrgMemberAndCensusParticipants(r.Context(), org, update, passwordSalt)
	switch {
	case errors.Is(err, internal.ErrHashingBusy):
		writeHashingBusy(w, err)
		return
	case errors.Is(err, db.ErrUpdateWouldCreateDuplicates), errors.Is(err, db.ErrInvalidData):
		errors.ErrInvalidData.WithErr(err).Write(w)
		return
	case err != nil:
		errors.ErrGenericInternalServerError.Withf("could not upsert org member: %v", err).Write(w)
		return
	default:
	}

	resp := apicommon.UpsertOrgMemberResponse{ID: memberID.Hex()}
	if member.Charge != nil {
		// an edit grows no census: nothing to charge
		resp.ChargedCents = new(pricing.Cents(0))
	}
	// Propagate on create only. AddCensusParticipantsByMemberIDs re-adds anything missing, so
	// running it on an ordinary member edit would silently undo every revocation.
	if created {
		if isUpdate {
			// an edit that turned into a creation (see above): guarded like one before it propagates
			growthLock, err := a.censusGrowthLocks.lockOrBusy(r.Context(), org.Address)
			if err == nil {
				defer growthLock.Unlock()
				err = a.preflightCensusGrowth(org, autoCensuses, 1)
			}
			if err != nil {
				resp.Errors = []string{fmt.Sprintf("member created but not added to its censuses: %v; "+
					"it is in no census, and re-sending the upsert will not add it: add it with "+
					"PUT /processes/{processId}/census {memberIds:[%s]} for a published process, "+
					"or by editing the draft's census (PUT /processes/{processId})", err, memberID.Hex())}
				apicommon.HTTPWriteJSON(w, resp)
				return
			}
		}
		propagated := a.propagateMembersToCensuses(org.Address, autoCensuses, []string{memberID.Hex()})
		resp.CensusJobIDs = propagated.JobIDs
		// reported rather than dropped, as the bulk and group paths already do. The member is
		// written either way, so this stays a 200 — but a create that could not join a live census,
		// or whose resize could not be enqueued, must not read the same as a clean one.
		resp.Errors = propagated.Errors
	}
	apicommon.HTTPWriteJSON(w, resp)
}

// chargedMember is a member creation sent with charge, under censusGrowthLocks.
type chargedMember struct {
	user         *db.User
	org          *db.Organization
	update       *db.OrgMemberUpdate
	charge       *apicommon.GrowthChargeRequest
	autoCensuses []string
	growthLock   *orgTxLock
}

// createChargedMember creates c's member and pays the growth of the censuses it joins
// (payGrowth). Everything that can refuse the creation runs before the payment: the member is
// prepared (validated and hashed) first, and written as prepared, or stored so when a checkout opens.
func (a *API) createChargedMember(w http.ResponseWriter, r *http.Request, c chargedMember) {
	// a new member is in no census yet, so a count of one is exact
	bill, err := a.censusGrowthBill(growthScope{org: c.org, censusIDs: c.autoCensuses, count: 1})
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if len(bill.Lines) > 0 {
		if err := growthChargeAuth(r, c.user, c.org.Address); err != nil {
			writeAPIError(w, err)
			return
		}
	}
	member, err := db.PrepareNewOrgMember(r.Context(), db.NewOrgMember{Org: c.org, Update: c.update, Salt: passwordSalt})
	switch {
	case errors.Is(err, internal.ErrHashingBusy):
		writeHashingBusy(w, err)
		return
	case errors.Is(err, db.ErrInvalidData):
		errors.ErrInvalidData.WithErr(err).Write(w)
		return
	case err != nil:
		errors.ErrGenericInternalServerError.Withf("could not prepare org member: %v", err).Write(w)
		return
	default:
	}
	// a client-chosen id another organization holds is refused before anything is paid
	if !c.update.ID.IsZero() {
		free, err := a.db.OrgMemberIDFree(member.ID)
		if err != nil {
			errors.ErrGenericInternalServerError.WithErr(err).Write(w)
			return
		}
		if !free {
			errors.ErrInvalidData.Withf("the member id belongs to another organization").Write(w)
			return
		}
	}
	if len(c.autoCensuses) > 0 {
		if err := a.signerPreflight(c.org); err != nil {
			writeAPIError(w, err)
			return
		}
	}
	charged, err := a.payGrowth(r.Context(), bill)
	if errors.Is(err, errGrowthCheckout) {
		payment, err := a.openGrowthCheckout(growthCheckout{
			user: c.user, org: c.org, charge: c.charge, bill: bill, growthLock: c.growthLock,
			op: &db.CensusGrowthOp{Kind: db.GrowthOpMemberCreate, Member: member},
		})
		if err != nil {
			writeAPIError(w, err)
			return
		}
		// the id the member gets once the checkout is paid
		apicommon.HTTPWriteJSONStatus(w, http.StatusAccepted,
			apicommon.UpsertOrgMemberResponse{GrowthChargeResponse: *payment, ID: member.ID.Hex()})
		return
	}
	if err != nil {
		writeAPIError(w, err)
		return
	}
	propagated, err := a.createMemberWithGrowth(c.org, member, c.autoCensuses)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	resp := apicommon.UpsertOrgMemberResponse{ID: member.ID.Hex(), CensusJobIDs: propagated.JobIDs, Errors: propagated.Errors}
	resp.ChargedCents = &charged
	apicommon.HTTPWriteJSON(w, resp)
}

// deleteOrganizationMembersHandler godoc
//
//	@Summary		Delete organization members
//	@Description	Delete specific members (by ID) or all members of an organization. Requires Manager/Admin
//	@Description	role. An empty ID list (without the `all` flag) is a no-op that returns count=0.
//	@Description
//	@Description	An id that names no member of **this** organization — unknown, malformed, or belonging to
//	@Description	another organization — is ignored rather than rejected, so `count` is the number of members
//	@Description	actually deleted and may be lower than the number of ids submitted.
//	@Description
//	@Description	Deletion is refused with 409 for any member the CSP has already signed for while a
//	@Description	question of a census they still participate in is READY or PAUSED; the offending ids come
//	@Description	back in `data.signedMemberIds`. Once voting closes on those questions the deletion succeeds.
//	@Description
//	@Description	Also callable with a scoped API key (scope: `members:write`).
//	@Tags			organizations
//	@Accept			json
//	@Produce		json
//	@Security		BearerAuth
//	@Param			orgAddress	path		string							true	"Organization address"
//	@Param			request		body		apicommon.DeleteMembersRequest	true	"Member IDs to delete or all flag"
//	@Success		200			{object}	apicommon.DeleteMembersResponse
//	@Failure		400			{object}	errors.Error	"Invalid input data"
//	@Failure		401			{object}	errors.Error	"Unauthorized"
//	@Failure		409			{object}	errors.Error	"A member has already been signed for in an ongoing process"
//	@Failure		500			{object}	errors.Error	"Internal server error"
//	@Router			/organizations/{orgAddress}/members [delete]
func (a *API) deleteOrganizationMembersHandler(w http.ResponseWriter, r *http.Request) {
	// get the organization info from the request context
	org, _, ok := a.organizationFromRequest(r)
	if !ok {
		errors.ErrNoOrganizationProvided.Write(w)
		return
	}
	// get the user from the request context
	user, ok := apicommon.UserFromContext(r.Context())
	if !ok {
		errors.ErrUnauthorized.Write(w)
		return
	}
	// check the user has the necessary permissions
	if !user.HasRoleFor(org.Address, db.ManagerRole) && !user.HasRoleFor(org.Address, db.AdminRole) {
		errors.ErrUnauthorized.Withf("user is not admin of organization").Write(w)
		return
	}
	// get memberIds from the request body
	members := &apicommon.DeleteMembersRequest{}
	if err := json.NewDecoder(r.Body).Decode(members); err != nil {
		errors.ErrMalformedBody.Withf("error decoding member request").Write(w)
		return
	}

	var deleted int
	var emptied []db.VotingProcessQuestion
	var err error

	// The ids at stake, and the censuses they would leave: the refusal below has to happen before
	// any write, so a blocked member keeps both their membership and their census participation.
	//
	// The submitted ids are scoped to this organization first. They reach the guard and the
	// revocation cascade, neither of which is org-aware — a foreign id would otherwise revoke a
	// member of another organization, or raise a 409 naming a voter this caller cannot even see.
	//
	// Every id then travels as one $in filter, and the `all` path materializes the whole
	// memberbase to do it — the guard needs the exact set, and the delete re-derives it. Chunk
	// both if organizations ever reach the hundreds of thousands of members.
	var targetIDs []string
	if members.All {
		// already org-scoped by construction; filtering it again would only cost a second query
		targetIDs, err = a.db.GetAllOrgMemberIDs(org.Address)
		if err != nil {
			errors.ErrGenericInternalServerError.Withf("could not list org members: %v", err).Write(w)
			return
		}
	} else {
		targetIDs, err = a.db.FilterOrgMemberIDs(org.Address, members.IDs)
		if err != nil {
			errors.ErrGenericInternalServerError.Withf("could not resolve org members: %v", err).Write(w)
			return
		}
	}
	if len(targetIDs) == 0 {
		apicommon.HTTPWriteJSON(w, &apicommon.DeleteMembersResponse{Count: 0})
		return
	}
	censusIDs, err := a.db.CensusesForMembers(targetIDs)
	if err != nil {
		errors.ErrGenericInternalServerError.Withf("could not resolve member censuses: %v", err).Write(w)
		return
	}
	if a.refuseBlockedVoters(w, censusIDs, targetIDs) {
		return
	}

	// check if we should delete all members
	if members.All {
		// delete all org members from the database
		deleted, emptied, err = a.db.DeleteAllOrgMembers(org.Address)
		if err != nil {
			errors.ErrGenericInternalServerError.Withf("could not delete all org members: %v", err).Write(w)
			return
		}
		log.Infow("deleted all organization members",
			"org", org.Address.Hex(),
			"count", deleted,
			"user", user.Email)
	} else {
		// delete specific org members from the database
		deleted, emptied, err = a.db.DeleteOrgMembers(org.Address, targetIDs)
		if err != nil {
			errors.ErrGenericInternalServerError.Withf("could not delete org members: %v", err).Write(w)
			return
		}
	}

	// pruning a question's eligibility list to empty opens it to the whole census, so its election
	// needs the room.
	resp := &apicommon.DeleteMembersResponse{Count: deleted}
	jobID, resizeErrs := a.resizeEmptiedQuestions(org.Address, emptied)
	if jobID != "" {
		resp.CensusJobIDs = []string{jobID}
	}
	resp.Errors = resizeErrs
	apicommon.HTTPWriteJSON(w, resp)
}
