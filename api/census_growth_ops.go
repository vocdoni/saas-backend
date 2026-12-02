package api

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/vocdoni/saas-backend/db"
	"github.com/vocdoni/saas-backend/errors"
	"github.com/vocdoni/saas-backend/stripe"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.vocdoni.io/dvote/log"
)

// applyGrowthOp runs the op a credited top-up paid for (stripe OnGrowthTopUp); one gone, of another
// organization or bound to another session is left alone, the credit kept. An error answers 500 so
// Stripe redelivers: a claim held by another delivery, or a failure a retry can clear.
func (a *API) applyGrowthOp(t stripe.GrowthTopUp) error {
	op, err := a.db.CensusGrowthOp(t.OpID)
	if errors.Is(err, db.ErrNotFound) {
		log.Warnw("census growth top-up names no op; credit kept", "operationId", t.OpID.Hex(), "sessionId", t.SessionID)
		return nil
	}
	if err != nil {
		return err
	}
	if op.OrgAddress != t.OrgAddress {
		log.Warnw("census growth top-up credited another organization; credit kept", "operationId", op.ID.Hex(),
			"sessionId", t.SessionID, "organization", op.OrgAddress.Hex(), "wallet", t.OrgAddress.Hex())
		return nil
	}
	// a webhook may beat the request that binds the session
	bound, err := a.db.SetCensusGrowthOpSession(op.ID, t.SessionID)
	if err != nil {
		return err
	}
	if !bound {
		log.Warnw("census growth op is not pending or is bound to another checkout; credit kept", "operationId", op.ID.Hex(),
			"sessionId", t.SessionID)
		return nil
	}
	op, claimed, err := a.db.ClaimCensusGrowthOp(op.ID, time.Now())
	if err != nil {
		return err
	}
	if !claimed {
		if op.Status == db.GrowthOpApplying {
			return fmt.Errorf("census growth op %s is being applied by another delivery", op.ID.Hex())
		}
		if op.Status == db.GrowthOpDropped {
			log.Warnw("census growth op paid after it was dropped; credit kept", "operationId", op.ID.Hex(),
				"sessionId", t.SessionID)
		}
		return nil // a replay of an op already applied, refused or dropped
	}
	outcome, err := a.runGrowthOp(op)
	if err != nil {
		if rerr := a.db.ReleaseCensusGrowthOp(op.ID, err.Error()); rerr != nil {
			log.Warnw("cannot release census growth op", "operationId", op.ID.Hex(), "error", rerr)
		}
		return fmt.Errorf("failed to apply census growth op %s: %w", op.ID.Hex(), err)
	}
	if _, err := a.db.FinishCensusGrowthOp(op.ID, outcome); err != nil {
		return err
	}
	fields := []any{"operationId", op.ID.Hex(), "kind", op.Kind, "status", outcome.Status}
	if outcome.Refusal != nil {
		fields = append(fields, "refusalCode", outcome.Refusal.Code, "refusalMessage", outcome.Refusal.Message)
	}
	log.Infow("census growth op finished", fields...)
	return nil
}

// growthOpRefused reports whether err refuses an op for good, to be recorded: an API error below
// 500, except a publish in progress (40903), which clears on its own.
func growthOpRefused(err error) bool {
	var apiErr errors.Error
	return errors.As(err, &apiErr) && apiErr.HTTPstatus < http.StatusInternalServerError &&
		!errors.Is(err, errors.ErrPublishInProgress)
}

// runGrowthOp re-authorizes the claimed op, debits what its growth still leaves due, as agreed,
// and runs its write, all under censusGrowthLocks. It returns the outcome to record, or an error a
// retry may clear: every step is idempotent, so a retry resumes where this one stopped.
func (a *API) runGrowthOp(op *db.CensusGrowthOp) (db.GrowthOpOutcome, error) {
	var debited []db.GrowthOpCharge
	if op.Result != nil {
		debited = op.Result.Debited
	}
	// what an earlier attempt debited raised real envelopes: recorded, though the refused op never runs again
	refuse := func(err error) (db.GrowthOpOutcome, error) {
		refusal := topUpRefusal(err)
		return db.GrowthOpOutcome{
			Status: db.GrowthOpRefused, Refusal: &refusal, Result: &db.GrowthOpResult{Debited: debited},
		}, nil
	}
	refuseOr := func(err error) (db.GrowthOpOutcome, error) {
		if growthOpRefused(err) {
			return refuse(err)
		}
		return db.GrowthOpOutcome{}, err
	}
	org, err := a.db.Organization(op.OrgAddress)
	if errors.Is(err, db.ErrNotFound) {
		return refuse(errors.ErrOrganizationNotFound)
	}
	if err != nil {
		return db.GrowthOpOutcome{}, err
	}
	user, err := a.db.UserByEmail(op.RequestedBy)
	if err != nil && !errors.Is(err, db.ErrNotFound) {
		return db.GrowthOpOutcome{}, err
	}
	if err != nil || !user.HasRoleFor(org.Address, db.AdminRole) {
		return refuse(errors.ErrUnauthorized.Withf("the user who opened the checkout is no longer an admin"))
	}
	growthLock, err := a.censusGrowthLocks.lockOrBusy(context.Background(), org.Address)
	if err != nil {
		return db.GrowthOpOutcome{}, err
	}
	defer growthLock.Unlock()
	write, err := a.prepareGrowthOpWrite(op, org, growthLock)
	if err != nil {
		return refuseOr(err)
	}
	bill, err := a.censusGrowthBill(write.scope)
	if err != nil {
		return refuseOr(err)
	}
	due, err := agreedGrowthLines(op, bill)
	if err != nil {
		return refuse(err)
	}
	if len(due.Lines) > 0 {
		paid, err := a.debitGrowthBill(context.Background(), due)
		debited = append(debited, paid...)
		if rerr := a.db.AddCensusGrowthOpDebits(op.ID, paid); rerr != nil {
			// the retry finds these lines covered; only the report misses them
			log.Warnw("cannot record census growth op debits", "operationId", op.ID.Hex(), "error", rerr)
		}
		if errors.Is(err, errGrowthWalletShort) {
			return refuseOr(a.growthBillError(due))
		}
		if err != nil {
			return refuseOr(err)
		}
	}
	result, err := write.run()
	if err != nil {
		return refuseOr(err)
	}
	result.Debited = debited
	return db.GrowthOpOutcome{Status: db.GrowthOpApplied, Result: result}, nil
}

// agreedGrowthLines is the part of bill the op agreed to pay: every line must be in the stored bill,
// from the same paid amount and to a target no higher, and their sum within op.DueCents. A process
// covered meanwhile (debited by an earlier attempt, ended, bought) is not in bill at all.
func agreedGrowthLines(op *db.CensusGrowthOp, bill growthBill) (growthBill, error) {
	for _, line := range bill.Lines {
		i := slices.IndexFunc(op.Bill, func(c db.GrowthOpCharge) bool { return c.ProcessID == line.ProcessID })
		if i < 0 || op.Bill[i].FromCents != line.FromCents || line.TargetCents > op.Bill[i].TargetCents {
			return growthBill{}, errors.ErrPaymentSessionConflict.Withf(
				"the census growth of process %s costs more than the checkout agreed; send the write again",
				line.ProcessID.Hex())
		}
	}
	if bill.TotalDueCents > op.DueCents {
		return growthBill{}, errors.ErrPaymentSessionConflict.Withf(
			"the census growth costs more than the checkout agreed; send the write again")
	}
	return bill, nil
}

// growthOpWrite is an op's write: scope bills it, and run performs it through the core the
// request path uses. run may release the growth lock before an on-chain enqueue.
type growthOpWrite struct {
	scope growthScope
	run   func() (*db.GrowthOpResult, error)
}

// prepareGrowthOpWrite re-validates op's write against the organization as it stands now, refusing what
// the request checked before the checkout and no longer holds, and builds it.
func (a *API) prepareGrowthOpWrite(op *db.CensusGrowthOp, org *db.Organization, growthLock *orgTxLock) (growthOpWrite, error) {
	switch op.Kind {
	case db.GrowthOpMemberCreate:
		return a.memberCreateWrite(op, org)
	case db.GrowthOpGroupAdd:
		return a.groupAddWrite(op, org)
	case db.GrowthOpProcessCensusAdd:
		return a.processCensusAddWrite(op, org, growthLock)
	default:
		return growthOpWrite{}, errors.ErrInvalidData.Withf("unknown census growth op kind %q", op.Kind)
	}
}

// memberCreateWrite writes the prepared member and adds it to the auto group's censuses. Once an
// earlier attempt wrote it, its growth is exact and it no longer counts against the quota.
func (a *API) memberCreateWrite(op *db.CensusGrowthOp, org *db.Organization) (growthOpWrite, error) {
	if op.Member == nil {
		return growthOpWrite{}, errors.ErrInvalidData.Withf("census growth op holds no member")
	}
	autoCensuses, err := a.autoGroupCensuses(org.Address)
	if err != nil {
		return growthOpWrite{}, err
	}
	memberID := op.Member.ID.Hex()
	scope := growthScope{org: org, censusIDs: autoCensuses, memberIDs: []string{memberID}}
	_, err = a.db.OrgMember(org.Address, memberID)
	switch {
	case errors.Is(err, db.ErrNotFound):
		if err := a.subscriptions.OrgCanAddNMembers(org.Address, 1); err != nil {
			return growthOpWrite{}, err
		}
		scope.memberIDs, scope.count = nil, 1
	case err != nil:
		return growthOpWrite{}, err
	default: // written by an earlier attempt
	}
	if len(autoCensuses) > 0 {
		if err := a.signerPreflight(org); err != nil {
			return growthOpWrite{}, err
		}
	}
	return growthOpWrite{scope: scope, run: func() (*db.GrowthOpResult, error) {
		propagated, err := a.createMemberWithGrowth(org, op.Member, autoCensuses)
		if err != nil {
			return nil, err
		}
		if propagated.failed != nil {
			return nil, fmt.Errorf("census propagation incomplete: %w", propagated.failed)
		}
		return &db.GrowthOpResult{MemberID: memberID, CensusJobIDs: propagated.JobIDs, Errors: propagated.Errors}, nil
	}}, nil
}

// groupAddWrite adds op's members to its group and the group's censuses. Every id propagates on
// every attempt, since an earlier one may have stopped between the group write and the censuses.
func (a *API) groupAddWrite(op *db.CensusGrowthOp, org *db.Organization) (growthOpWrite, error) {
	group, err := a.db.OrganizationMemberGroup(op.GroupID, org.Address)
	if errors.Is(err, db.ErrNotFound) {
		return growthOpWrite{}, errors.ErrInvalidData.Withf("group not found")
	}
	if err != nil {
		return growthOpWrite{}, err
	}
	if group.IsAutoGroup {
		return growthOpWrite{}, errors.ErrAutoGroupMembersCannotBeModified
	}
	if err := a.validateOrgMembers(org.Address, op.MemberIDs); err != nil {
		return growthOpWrite{}, err
	}
	if len(group.CensusIDs) > 0 {
		if err := a.signerPreflight(org); err != nil {
			return growthOpWrite{}, err
		}
	}
	scope := growthScope{org: org, censusIDs: group.CensusIDs, memberIDs: op.MemberIDs}
	return growthOpWrite{scope: scope, run: func() (*db.GrowthOpResult, error) {
		resp, err := a.applyGroupUpdate(org, group, groupUpdate{add: op.MemberIDs})
		if err != nil {
			return nil, err
		}
		propagated := a.propagateMembersToCensuses(org.Address, group.CensusIDs, op.MemberIDs)
		if propagated.failed != nil {
			return nil, fmt.Errorf("census propagation incomplete: %w", propagated.failed)
		}
		return &db.GrowthOpResult{
			Added: len(op.MemberIDs), CensusJobIDs: append(resp.CensusJobIDs, propagated.JobIDs...),
			Errors: append(resp.Errors, propagated.Errors...),
		}, nil
	}}, nil
}

// processCensusAddWrite adds op's members to the census of its published process and enqueues the
// resize, releasing growthLock before it as the request path does.
func (a *API) processCensusAddWrite(
	op *db.CensusGrowthOp, org *db.Organization, growthLock *orgTxLock,
) (growthOpWrite, error) {
	vp, err := a.db.VotingProcess(op.ProcessID)
	if errors.Is(err, db.ErrNotFound) || (err == nil && vp.OrgAddress != org.Address) {
		return growthOpWrite{}, errors.ErrProcessNotFound
	}
	if err != nil {
		return growthOpWrite{}, err
	}
	if !vp.Published {
		return growthOpWrite{}, errors.ErrDuplicateConflict.Withf("process is not published")
	}
	if err := a.validateOrgMembers(org.Address, op.MemberIDs); err != nil {
		return growthOpWrite{}, err
	}
	questions, err := a.db.QuestionsByProcess(vp.ID)
	if err != nil {
		return growthOpWrite{}, err
	}
	return growthOpWrite{scope: growthScope{vp: vp, memberIDs: op.MemberIDs}, run: func() (*db.GrowthOpResult, error) {
		resp, err := a.growProcessCensus(censusAdd{vp: vp, questions: questions, memberIDs: op.MemberIDs, growthLock: growthLock})
		if err != nil {
			return nil, err
		}
		result := &db.GrowthOpResult{Added: len(op.MemberIDs), Errors: resp.Errors}
		if resp.JobID != "" {
			result.CensusJobIDs = []string{resp.JobID}
		}
		return result, nil
	}}, nil
}

// dropGrowthOp drops the op whose checkout expired or failed (stripe OnGrowthCheckoutDropped), unless
// it is bound to another session. Only a pending op drops: one applying or done is left alone.
func (a *API) dropGrowthOp(opID bson.ObjectID, sessionID string) error {
	op, err := a.db.CensusGrowthOp(opID)
	if errors.Is(err, db.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if op.SessionID != "" && op.SessionID != sessionID {
		return nil
	}
	_, err = a.db.DropCensusGrowthOp(opID)
	return err
}
