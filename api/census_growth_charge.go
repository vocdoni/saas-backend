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
	"github.com/vocdoni/saas-backend/stripe"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.vocdoni.io/dvote/log"
)

// errGrowthWalletShort is debitGrowthBill's answer when the payer's wallet does not cover the
// whole bill: nothing was debited.
var errGrowthWalletShort = fmt.Errorf("the wallet does not cover the census growth")

// errGrowthCheckout is payGrowth's answer when the wallet falls short and the rest can be paid by
// card: the caller stores the write as an op and opens its checkout (openGrowthCheckout).
var errGrowthCheckout = fmt.Errorf("the census growth waits on a top-up checkout")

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

// validateOrgMembers refuses ids that are not members of org with 400.
func (a *API) validateOrgMembers(org common.Address, ids []string) error {
	err := a.db.ValidateOrgMembers(org, ids)
	if errors.Is(err, db.ErrInvalidData) {
		return errors.ErrInvalidData.WithErr(err)
	}
	return err
}

// payGrowth debits bill before the write sent with charge and returns what it debited. A short
// wallet is errGrowthCheckout for a user session of a self-paying organization, the uncharged 402
// otherwise. The caller holds censusGrowthLocks and, when bill has lines, passed growthChargeAuth.
func (a *API) payGrowth(ctx context.Context, bill growthBill) (pricing.Cents, error) {
	if len(bill.Lines) == 0 {
		return 0, nil
	}
	debited, err := a.debitGrowthBill(ctx, bill)
	if errors.Is(err, errGrowthWalletShort) {
		if _, isKey := apicommon.APIKeyFromContext(ctx); !isKey && bill.Lines[0].org.ManagedBy == (common.Address{}) {
			return 0, errGrowthCheckout
		}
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

// growthCheckout is a write sent with charge whose bill the wallet does not cover: op holds the
// write, prepared and validated, and gets the bill when stored. growthLock, the caller's
// censusGrowthLocks hold, is released once op is stored, before Stripe is called.
type growthCheckout struct {
	user       *db.User
	org        *db.Organization
	charge     *apicommon.GrowthChargeRequest
	bill       growthBill
	op         *db.CensusGrowthOp
	growthLock *orgTxLock
}

// openGrowthCheckout stores c's op and opens the top-up that pays for it, the bill less the balance
// (at least the minimum charge), then drops the user's earlier pending op of the same kind. Nothing
// is written: the webhook runs the op once paid (applyGrowthOp).
func (a *API) openGrowthCheckout(c growthCheckout) (*apicommon.GrowthChargeResponse, error) {
	if a.paymentGW == nil {
		return nil, errors.ErrStripeError.Withf("stripe service not available")
	}
	wallet, err := a.db.Wallet(c.org.Address)
	if err != nil {
		return nil, fmt.Errorf("failed to read the wallet: %w", err)
	}
	c.op.OrgAddress, c.op.RequestedBy, c.op.DueCents = c.org.Address, c.user.Email, c.bill.TotalDueCents
	for _, line := range c.bill.Lines {
		c.op.Bill = append(c.op.Bill, db.GrowthOpCharge{
			ProcessID: line.ProcessID, FromCents: line.FromCents, TargetCents: line.TargetCents, DueCents: line.DueCents,
		})
	}
	if err := a.db.InsertCensusGrowthOp(c.op); err != nil {
		return nil, err
	}
	c.growthLock.Unlock() // the op holds its bill, and applyGrowthOp re-bills under its own hold
	amount := max(c.bill.TotalDueCents-wallet.BalanceCents, pricing.MinimumChargeCents)
	session, err := a.openWalletTopUp(walletTopUp{
		wallet:      *c.org,
		user:        c.user,
		amountCents: amount,
		description: "wallet top-up for a census growth",
		metadata:    map[string]string{stripe.MetadataKeyGrowthOpID: c.op.ID.Hex()},
		returnURL:   c.charge.ReturnURL,
		locale:      c.charge.Locale,
	})
	if err != nil {
		a.discardGrowthOp(c.op.ID, "")
		return nil, errors.ErrStripeError.Withf("cannot create census growth top-up checkout").WithErr(err)
	}
	bound, err := a.db.SetCensusGrowthOpSession(c.op.ID, session.ID)
	if err != nil {
		a.discardGrowthOp(c.op.ID, session.ID)
		return nil, fmt.Errorf("failed to bind census growth op %s to its checkout: %w", c.op.ID.Hex(), err)
	}
	if !bound {
		// a newer request of the same kind dropped the op while its checkout was opening
		a.discardGrowthOp(c.op.ID, session.ID)
		return nil, errors.ErrDuplicateConflict.Withf("a newer request of the same kind replaced this one; nothing was written")
	}
	a.dropReplacedGrowthOps(c)
	log.Infow("census growth top-up checkout opened", "organization", c.org.Address.Hex(), "operationId", c.op.ID.Hex(),
		"kind", c.op.Kind, "dueCents", c.bill.TotalDueCents, "chargedCents", amount, "sessionId", session.ID)
	return &apicommon.GrowthChargeResponse{
		Payment: &apicommon.GrowthPayment{
			SessionID: session.ID, ClientSecret: session.ClientSecret, AmountCents: amount, Currency: "eur",
		},
		OperationID: c.op.ID.Hex(),
	}, nil
}

// dropReplacedGrowthOps drops the user's earlier pending ops of c's kind and expires their checkouts,
// only once c's own is bound, so a failed open keeps the previous checkout payable. Each checkout is
// expired before its op is dropped. Stripe expires only an open one: an op whose checkout is not
// expired by then (completed with a delayed payment still clearing, or unreadable) is kept, to run once paid.
func (a *API) dropReplacedGrowthOps(c growthCheckout) {
	params := db.DropPendingParams{Org: c.org.Address, RequestedBy: c.user.Email, Kind: c.op.Kind, Except: c.op.ID}
	pending, err := a.db.PendingCensusGrowthOps(params)
	if err != nil {
		log.Warnw("cannot list replaced census growth ops", "operationId", c.op.ID.Hex(), "error", err)
		return
	}
	expired := map[string]bool{}
	for _, old := range pending {
		if old.SessionID == "" {
			continue // still opening: once dropped, its bind fails and it expires its own session
		}
		err := a.paymentGW.ExpirePaymentSession(old.SessionID)
		if err == nil {
			expired[old.SessionID] = true
			continue
		}
		// Stripe expired it on its own and its webhook has not landed yet: drop the op
		session, rerr := a.paymentGW.GetPaymentSession(old.SessionID)
		if rerr == nil && session.Status == stripe.SessionStatusExpired {
			expired[old.SessionID] = true
			continue
		}
		log.Infow("replaced census growth checkout kept", "operationId", old.ID.Hex(), "sessionId", old.SessionID,
			"error", err, "readError", rerr)
		params.Keep = append(params.Keep, old.ID)
	}
	dropped, err := a.db.DropPendingCensusGrowthOps(params)
	if err != nil {
		log.Warnw("cannot drop replaced census growth ops", "operationId", c.op.ID.Hex(), "error", err)
		return
	}
	for _, old := range dropped {
		// bound after the listing; paid in between, its webhook keeps the credit
		if old.SessionID != "" && !expired[old.SessionID] {
			if err := a.paymentGW.ExpirePaymentSession(old.SessionID); err != nil {
				log.Warnw("cannot expire a replaced census growth checkout", "sessionId", old.SessionID, "error", err)
			}
		}
	}
}

// discardGrowthOp undoes an op whose checkout could not be opened or bound: the session, if one
// opened, is expired first, so it cannot be paid for an op that is gone.
func (a *API) discardGrowthOp(id bson.ObjectID, sessionID string) {
	if sessionID != "" {
		if err := a.paymentGW.ExpirePaymentSession(sessionID); err != nil {
			log.Warnw("cannot expire an unbound census growth checkout", "sessionId", sessionID, "error", err)
		}
	}
	if err := a.db.DeleteCensusGrowthOp(id); err != nil {
		log.Warnw("cannot delete an unbound census growth op", "operationId", id.Hex(), "error", err)
	}
}
