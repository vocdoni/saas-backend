package api

import (
	"context"
	"fmt"
	"net/http"
	"slices"

	"github.com/ethereum/go-ethereum/common"
	"github.com/vocdoni/saas-backend/api/apicommon"
	"github.com/vocdoni/saas-backend/db"
	"github.com/vocdoni/saas-backend/errors"
	"github.com/vocdoni/saas-backend/pricing"
)

// errGrowthWalletShort is debitGrowthBill's answer when the payer's wallet does not cover the
// whole bill: nothing was debited.
var errGrowthWalletShort = fmt.Errorf("the wallet does not cover the census growth")

// growthChargeAuth refuses a charge the caller may not make: only an admin of org spends its
// wallet (401), and an API key needs the voting:write scope on top of the write's own (403).
func growthChargeAuth(r *http.Request, user *db.User, org common.Address) error {
	if !user.HasRoleFor(org, db.AdminRole) {
		return errors.ErrUnauthorized.Withf("only an admin of the organization can charge its census growth")
	}
	if key, isKey := apicommon.APIKeyFromContext(r.Context()); isKey && !slices.Contains(key.Scopes, ScopeVotingWrite) {
		return errors.ErrAPIKeyNotAllowed.Withf("charging census growth needs the %s scope", ScopeVotingWrite)
	}
	return nil
}

// payGrowth pays bill, the growth of a write sent with charge, before that write: nothing for an
// empty bill, otherwise every line from the payer's wallet at once (debitGrowthBill). The caller
// holds censusGrowthLocks and authorized the charge (growthChargeAuth). A wallet that falls short
// refuses with the 402 the write answers without charge. It returns what it debited.
func (a *API) payGrowth(ctx context.Context, bill growthBill) (pricing.Cents, error) {
	if len(bill.Lines) == 0 {
		return 0, nil
	}
	debited, err := a.debitGrowthBill(ctx, bill)
	if errors.Is(err, errGrowthWalletShort) {
		return 0, a.growthBillError(bill)
	}
	var total pricing.Cents
	for _, d := range debited {
		total += d.DueCents
	}
	return total, err
}

// debitGrowthBill debits bill from the payer's wallet in one hold of its lock, only when the balance
// covers it all (errGrowthWalletShort otherwise) and after a managed organization's spend cap; each line
// only while its process still paid what it was billed from. Returns what it debited, even on failure.
func (a *API) debitGrowthBill(ctx context.Context, bill growthBill) ([]db.GrowthOpCharge, error) {
	org := bill.Lines[0].org
	payer := walletPayer(org)
	walletLock, err := a.walletLocks.lockOrBusy(ctx, payer)
	if err != nil {
		return nil, err
	}
	defer walletLock.Unlock()
	wallet, err := a.db.Wallet(payer)
	if err != nil {
		return nil, fmt.Errorf("failed to read the wallet: %w", err)
	}
	if org.ManagedBy != (common.Address{}) {
		if err := spendCapError(wallet.ManagedOrgSpend(org.Address), bill.TotalDueCents); err != nil {
			return nil, err
		}
	}
	if wallet.BalanceCents < bill.TotalDueCents {
		return nil, errGrowthWalletShort
	}
	var debited []db.GrowthOpCharge
	for _, line := range bill.Lines {
		from := line.FromCents
		cents, err := a.chargeProcessWallet(processCharge{
			vp: line.vp, org: line.org, quote: pricing.Quote{TotalCents: line.TargetCents},
			fromCents: &from, walletLocked: true,
		})
		// a charge can fail after its debit (what follows it is redone by a retry): it still counts
		if cents > 0 {
			debited = append(debited, db.GrowthOpCharge{
				ProcessID: line.ProcessID, FromCents: line.FromCents, TargetCents: line.TargetCents, DueCents: cents,
			})
		}
		if err != nil {
			return debited, err
		}
	}
	return debited, nil
}

// createMemberWithGrowth writes member (db.PrepareNewOrgMember) and adds it to the auto group's
// censuses, also when already written: a retry must finish a failed write, and the addition skips
// members present. The caller holds censusGrowthLocks and paid the growth.
func (a *API) createMemberWithGrowth(
	org *db.Organization, member *db.OrgMember, autoCensuses []string,
) (censusPropagation, error) {
	if _, err := a.db.InsertPreparedOrgMember(org, member); err != nil {
		if errors.Is(err, db.ErrInvalidData) {
			return censusPropagation{}, errors.ErrInvalidData.WithErr(err)
		}
		return censusPropagation{}, err
	}
	return a.propagateMembersToCensuses(org.Address, autoCensuses, []string{member.ID.Hex()}), nil
}
