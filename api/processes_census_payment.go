package api

import (
	"encoding/json"
	stderrors "errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/vocdoni/saas-backend/api/apicommon"
	"github.com/vocdoni/saas-backend/db"
	"github.com/vocdoni/saas-backend/errors"
	"github.com/vocdoni/saas-backend/pricing"
	"github.com/vocdoni/saas-backend/stripe"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.vocdoni.io/dvote/log"
)

// quoteProcessAtCensusSize prices a paid process as if its census held size members. It
// prices the once-per-organization add-ons as its payments priced them, not as the draft reads
// now: the organization is stamped at fulfillment, so a fresh quote drops them right after the
// payment that charged them — comparing that against the paid amount would hand their price
// back as free census growth.
func quoteProcessAtCensusSize(p processCensusProjection, size int64) (pricing.Quote, error) {
	grown := *p.census
	grown.Size = size
	input := processQuoteInput(p.vp, &grown, p.org)
	input.Branding = p.paid.Charged(db.OrgAddOnBranding)
	input.CustomURL = p.paid.Charged(db.OrgAddOnCustomURL)
	quote, err := pricing.Compute(input)
	if err != nil {
		return pricing.Quote{}, errors.ErrMalformedBody.WithErr(err)
	}
	return quote, nil
}

// processCensusProjection is everything pricing a paid process at a census size other than
// its current one depends on.
type processCensusProjection struct {
	vp     *db.VotingProcess
	census *db.Census
	org    *db.Organization
	paid   processPaid
}

// paidProcessProjection loads that state for vp. projected is false when there is nothing to
// project against — a draft that paid nothing — in which case no size check applies. A published
// process always projects: it is given its non-wallet base when it has none. census must be vp's
// census as it stands, before any growth. org is vp's organization, or nil to load it.
func (a *API) paidProcessProjection(
	vp *db.VotingProcess, census *db.Census, org *db.Organization,
) (p processCensusProjection, projected bool, err error) {
	if org == nil || org.Address != vp.OrgAddress {
		if org, err = a.db.Organization(vp.OrgAddress); err != nil {
			return p, false, errors.ErrGenericInternalServerError.WithErr(err)
		}
	}
	paid, err := a.processPaidState(vp.ID, walletPayer(org))
	if err != nil {
		return p, false, errors.ErrGenericInternalServerError.WithErr(err)
	}
	// a published process with no base gets one: published before pay-per-process, or the
	// publish's own base write failed
	if vp.Published && !paid.hasBase() {
		if paid, err = a.grandfatherProcessPayment(processCensusProjection{vp: vp, census: census, org: org, paid: paid}); err != nil {
			return p, false, errors.ErrGenericInternalServerError.WithErr(err)
		}
	}
	if !paid.paid() {
		return p, false, nil // a draft: the publish gate prices it
	}
	return processCensusProjection{vp: vp, census: census, org: org, paid: paid}, true, nil
}

// grandfatherProcessPayment records the non-wallet base of a published process (p.vp, with p.census
// and p.org) that has none, and returns what it paid with it (p.paid, without the base). A process
// published before pay-per-process — published with no wallet movement and no base — gets the
// price it would have paid for its census as it stands: that much stays free, growth past it is
// charged like any other. One whose wallet paid for it (its publish's own base write failed) gets
// 0, since its ledger holds what it paid. It runs on the first growth check, which every census
// growth path goes through before writing, so the census it prices is the one the process was
// published with. The once-per-organization add-ons are left
// out, as the growth quote leaves out an unpaid add-on. A quote-only census gets a €0 base, which
// only records that it was published: censusGrowthPaymentError refuses every growth check of it.
func (a *API) grandfatherProcessPayment(p processCensusProjection) (processPaid, error) {
	vp, census, org, paid := p.vp, p.census, p.org, p.paid
	var baseCents pricing.Cents
	if paid.PaidCents == 0 {
		quote, err := quoteProcessAtCensusSize(processCensusProjection{
			vp: vp, census: census, org: org, paid: processPaid{ProcessLedgerState: &db.ProcessLedgerState{}},
		}, census.Size)
		if err != nil {
			return paid, err
		}
		baseCents = quote.TotalCents
	}
	if _, err := a.db.SetProcessPaymentBase(vp.ID, vp.OrgAddress, baseCents); err != nil {
		return paid, err
	}
	log.Infow("recorded the base of a published process", "processId", vp.ID.Hex(),
		"censusSize", census.Size, "baseCents", baseCents)
	// re-read rather than trust the write: a concurrent check may have written it first
	return a.processPaidState(vp.ID, paid.Payer)
}

// censusGrowthRefusal returns why adding memberIDs to vp's census is refused (growth past the
// price paid), or nil. Only ids not participants yet count, so re-sending a landed batch passes.
// Write the result with writeAPIError.
func (a *API) censusGrowthRefusal(vp *db.VotingProcess, memberIDs []string) error {
	bill, err := a.censusGrowthBill(growthScope{vp: vp, memberIDs: memberIDs})
	if err != nil {
		return err
	}
	return a.growthBillError(bill)
}

// censusGrowth is a proposed growth of a process's census, as censusGrowthLine prices it.
type censusGrowth struct {
	vp     *db.VotingProcess
	census *db.Census       // vp's census as it stands, before the growth
	org    *db.Organization // vp's organization, or nil to load it
	by     int64            // members added
	// size, when set, is the size to price instead of census.Size+by: what a resize pushes on
	// chain for one question, which for an eligibility subset is the subset, not the census
	size int64
}

// growthScope is a census write to bill: the censuses it reaches (censusIDs) or one process (vp).
// With memberIDs the growth is exact; otherwise count is an upper bound, to refuse but never charge.
// removedIDs leave the censuses in the same write, so the participants among them offset the growth.
type growthScope struct {
	org        *db.Organization
	censusIDs  []string
	vp         *db.VotingProcess
	memberIDs  []string
	removedIDs []string
	count      int
}

// growthBillLine is what one process reached by a growth leaves due: it paid FromCents, and the
// grown census costs TargetCents.
type growthBillLine struct {
	ProcessID   bson.ObjectID
	FromCents   pricing.Cents
	TargetCents pricing.Cents
	DueCents    pricing.Cents
	// what the 402 reports: the quote at censusSize; and what a charge debits: the process and its
	// organization
	quote      pricing.Quote
	censusSize int64
	vp         *db.VotingProcess
	org        *db.Organization
}

// growthBill is every process a growth reaches with something due, and their sum.
type growthBill struct {
	Lines         []growthBillLine
	TotalDueCents pricing.Cents
}

// growthTarget is a process a growth reaches, with its census as it stands.
type growthTarget struct {
	vp     *db.VotingProcess
	census *db.Census
}

// censusGrowthBill prices s in every process it reaches that takes votes and returns the lines due.
// It refuses what paying cannot clear: a custom-quote size (422) and a publish in flight (409).
// The caller holds censusGrowthLocks, so the bill holds until its write.
func (a *API) censusGrowthBill(s growthScope) (growthBill, error) {
	var bill growthBill
	// a memberbase or group write adding no one grows nothing
	if s.vp == nil && len(s.memberIDs) == 0 && s.count == 0 {
		return bill, nil
	}
	targets, err := a.growthTargets(s)
	if err != nil {
		return bill, err
	}
	for _, t := range targets {
		by := int64(s.count)
		if len(s.memberIDs) > 0 {
			if by, err = a.db.CountNewCensusParticipants(t.census, s.memberIDs); err != nil {
				return bill, fmt.Errorf("failed to count new census participants: %w", err)
			}
		}
		if len(s.removedIDs) > 0 {
			gone, err := a.db.CountListedCensusParticipants(t.census, s.removedIDs)
			if err != nil {
				return bill, err
			}
			by -= gone
		}
		line, err := a.censusGrowthLine(censusGrowth{vp: t.vp, census: t.census, org: s.org, by: by})
		if err != nil {
			return bill, err
		}
		if line.DueCents > 0 {
			bill.Lines = append(bill.Lines, line)
			bill.TotalDueCents += line.DueCents
		}
	}
	return bill, nil
}

// growthTargets resolves the processes s reaches that take votes, each with its census.
func (a *API) growthTargets(s growthScope) ([]growthTarget, error) {
	if s.vp != nil {
		return a.processGrowthTarget(s.vp)
	}
	// Only processes that take votes are priced: an ended election never grows (pricing it would refuse
	// every member), and a draft is priced by its own publish debit under this lock. Questions an earlier
	// publish mined take votes and are priced.
	processes, err := a.db.VotingProcessesByCensus(s.censusIDs)
	if err != nil {
		return nil, fmt.Errorf("could not resolve the processes of the censuses: %w", err)
	}
	// A publish in flight builds its unmined elections from the census it stored, and nothing resizes
	// them once mined; its claim holds until every question is live, so refuse while it is claimed.
	for i := range processes {
		if processes[i].PublishInProgress() {
			return nil, errors.ErrPublishInProgress.Withf(
				"a publish of process %s is in progress; retry once it completes", processes[i].ID.Hex())
		}
	}
	ongoing, err := a.db.OngoingQuestionsOfProcesses(processes)
	if err != nil {
		return nil, fmt.Errorf("could not resolve the ongoing questions of the censuses: %w", err)
	}
	live := make(map[bson.ObjectID]bool, len(ongoing))
	for _, q := range ongoing {
		live[q.ProcessID] = true
	}
	// a stored-ongoing question of a process past its end date (plus db.EndGrace) is not live: the
	// CSP signs no one there, and statussync only marks it ended when something reads it. A question
	// restricted to named members counts: the price follows the whole census.
	now := time.Now()
	priced := make(map[bson.ObjectID][]*db.VotingProcess, len(s.censusIDs))
	for i := range processes {
		if live[processes[i].ID] && processes[i].TakesVotes(now) {
			priced[processes[i].CensusID] = append(priced[processes[i].CensusID], &processes[i])
		}
	}
	var targets []growthTarget
	for _, censusID := range s.censusIDs {
		census, err := a.db.Census(censusID)
		if stderrors.Is(err, db.ErrNotFound) {
			// deleted while still linked (a draft reaped under a concurrent read): it cannot grow
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("could not load census %s: %w", censusID, err)
		}
		for _, vp := range priced[census.ID] {
			targets = append(targets, growthTarget{vp: vp, census: census})
		}
	}
	return targets, nil
}

// processGrowthTarget is the published process vp as a growth target, or none when it does not
// take votes: its census then grows for free and nothing is resized.
func (a *API) processGrowthTarget(vp *db.VotingProcess) ([]growthTarget, error) {
	if !vp.TakesVotes(time.Now()) {
		return nil, nil
	}
	ongoing, err := a.db.OngoingQuestionsOfProcesses([]db.VotingProcess{*vp})
	if err != nil {
		return nil, fmt.Errorf("could not resolve the ongoing questions of the process: %w", err)
	}
	if len(ongoing) == 0 {
		return nil, nil
	}
	census, err := a.db.Census(vp.CensusID.Hex())
	if err != nil {
		return nil, err
	}
	return []growthTarget{{vp: vp, census: census}}, nil
}

// censusGrowthLine prices growing g.vp's census by g.by members: what is due over what vp paid.
// A quote-only size is refused with ErrQuoteRequired whatever was paid, and so is an unreadable
// payment state: this is the only guard between published elections and free growth.
func (a *API) censusGrowthLine(g censusGrowth) (growthBillLine, error) {
	vp, census := g.vp, g.census
	line := growthBillLine{ProcessID: vp.ID}
	p, projected, err := a.paidProcessProjection(vp, census, g.org)
	if err != nil || !projected {
		return line, err
	}
	// no early exit at zero growth: the census may already have outgrown its price (grown by a
	// path this check does not guard), and the resizes that call this with zero growth push the
	// recounted size on chain even when nothing new is added
	size := census.Size + g.by
	if g.size > 0 {
		size = g.size
	}
	quote, err := quoteProcessAtCensusSize(p, size)
	if err != nil {
		return line, err
	}
	// quote-only has no price: its zero total is never "within what was paid"
	if quote.QuoteRequired {
		return line, errors.ErrQuoteRequired.Withf("the census of process %s would need a custom quote", vp.ID.Hex())
	}
	line.FromCents, line.TargetCents = p.paid.cents(), quote.TotalCents
	line.quote, line.censusSize, line.vp, line.org = quote, size, vp, p.org
	if quote.TotalCents > line.FromCents {
		line.DueCents = quote.TotalCents - line.FromCents
	}
	return line, nil
}

// censusGrowthPaymentError is the refusal of growing g.vp's census by g.by members past what vp
// was paid (growthBillError), and nil when the growth fits (censusGrowthLine).
func (a *API) censusGrowthPaymentError(g censusGrowth) error {
	// as growthTargets: a process past its end date never grows, so it is never priced
	if !g.vp.TakesVotes(time.Now()) {
		return nil
	}
	line, err := a.censusGrowthLine(g)
	if err != nil || line.DueCents == 0 {
		return err
	}
	return a.growthBillError(growthBill{Lines: []growthBillLine{line}, TotalDueCents: line.DueCents})
}

// growthBillError returns the 402 of a bill with something due (nil when empty), naming its first
// process. A managed organization has no checkout: past its spend cap it gets 40183, and when its
// integrator's wallet falls short of the whole bill, 40175.
func (a *API) growthBillError(bill growthBill) error {
	if len(bill.Lines) == 0 {
		return nil
	}
	first := bill.Lines[0]
	org := first.org
	wallet, err := a.db.Wallet(walletPayer(org))
	if err != nil {
		return errors.ErrGenericInternalServerError.WithErr(err)
	}
	if org.ManagedBy != (common.Address{}) {
		if err := spendCapError(wallet.ManagedOrgSpend(org.Address), bill.TotalDueCents); err != nil {
			return err
		}
		if wallet.BalanceCents < bill.TotalDueCents {
			return walletShortError(walletShort{
				org: org, quote: first.quote, dueCents: bill.TotalDueCents, balanceCents: wallet.BalanceCents,
			})
		}
	}
	processes := make([]apicommon.ProcessGrowthDue, len(bill.Lines))
	for i, line := range bill.Lines {
		processes[i] = apicommon.ProcessGrowthDue{
			ProcessID: line.ProcessID.Hex(), DueCents: line.DueCents, CensusSize: line.censusSize,
		}
	}
	return errors.ErrPaymentRequired.
		Withf("the census of process %s cannot grow beyond the size it was paid for; "+
			"buy the difference with POST /processes/{processId}/census/checkout", first.ProcessID.Hex()).
		WithData(apicommon.ProcessCensusGrowthQuote{
			ProcessID:      first.ProcessID.Hex(),
			Lines:          first.quote.Lines,
			TotalCents:     first.TargetCents,
			PaidCents:      first.FromCents,
			DueCents:       first.DueCents,
			CensusSize:     first.censusSize,
			Currency:       "eur",
			BalanceCents:   wallet.BalanceCents,
			ShortfallCents: max(bill.TotalDueCents-wallet.BalanceCents, 0),
			Processes:      processes,
			TotalDueCents:  bill.TotalDueCents,
		})
}

// createProcessCensusCheckoutHandler godoc
//
//	@Summary		Buy census headroom for a paid process
//	@Description	Debits the payer's wallet for the difference between what the process already paid
//	@Description	and what its census would cost at censusSize, so a census that outgrew its price can
//	@Description	be grown (or a paid draft republished) instead of being stuck behind a 402. Add-ons are
//	@Description	priced exactly as the original payment priced them, so a once-per-organization add-on
//	@Description	(branding, custom URL) is never charged twice. When the wallet covers it the paid
//	@Description	amount is raised at once and the response carries no checkout session (amountCents is
//	@Description	what was debited). When it does not: a managed organization gets 402 (40175); any other
//	@Description	gets a wallet top-up checkout for the shortfall (at least €1), and the headroom is
//	@Description	debited once that payment is verified by webhook — never before, so a published process's
//	@Description	census stays refused until then; if the process changed meanwhile the credit stays in the
//	@Description	wallet.
//	@Description	GET /wallet/checkout/{sessionId} reports that debit under operation (kind headroom):
//	@Description	applied with debitedCents, refused with the reason (the credit stays in the wallet), or
//	@Description	pending while a failed delivery is retried. After a refusal on a published process, retry
//	@Description	the growth; for a draft, publish it again: the publish debits the difference.
//	@Description	400 when the process has no completed payment, or when the target does not cost more
//	@Description	than was already paid. Requires Admin role.
//	@Description	Also callable with a scoped API key (scope: `voting:write`).
//	@Tags			processes
//	@Accept			json
//	@Produce		json
//	@Security		BearerAuth
//	@Param			processId	path		string									true	"Process ID"
//	@Param			request		body		apicommon.ProcessCensusCheckoutRequest	true	"Census headroom to buy"
//	@Success		200			{object}	apicommon.ProcessCheckoutResponse
//	@Failure		400			{object}	errors.Error	"No completed payment, or nothing left to buy"
//	@Failure		402			{object}	errors.Error	"Integrator wallet does not cover the difference (40175), or spend cap reached (40183)"
//	@Failure		401			{object}	errors.Error
//	@Failure		404			{object}	errors.Error
//	@Failure		409			{object}	errors.Error	"Payment changed or being refunded (40177), or organization being deleted (40901)"
//	@Failure		422			{object}	errors.Error	"Census size requires a custom quote"
//	@Failure		500			{object}	errors.Error
//	@Failure		503			{object}	errors.Error	"Busy (50302), retry after Retry-After"
//	@Router			/processes/{processId}/census/checkout [post]
func (a *API) createProcessCensusCheckoutHandler(w http.ResponseWriter, r *http.Request) {
	oid, ok := a.votingProcessID(w, r)
	if !ok {
		return
	}
	req := &apicommon.ProcessCensusCheckoutRequest{}
	if err := json.NewDecoder(r.Body).Decode(req); err != nil {
		errors.ErrMalformedBody.Write(w)
		return
	}
	if req.CensusSize < 1 {
		errors.ErrMalformedBody.Withf("censusSize must be a positive integer").Write(w)
		return
	}
	user, ok := apicommon.UserFromContext(r.Context())
	if !ok {
		errors.ErrUnauthorized.Write(w)
		return
	}
	vp, ok := a.loadVotingProcess(w, oid)
	if !ok {
		return
	}
	if !user.HasRoleFor(vp.OrgAddress, db.AdminRole) {
		errors.ErrUnauthorized.Withf("user is not admin of the organization").Write(w)
		return
	}
	if err := a.refuseRefundedDraft(vp); err != nil {
		writeAPIError(w, err)
		return
	}
	// a charged growth bills each process from what it paid and debits line by line under this lock:
	// moving a paid price under it would stop that charge halfway
	growthLock, err := a.censusGrowthLocks.lockOrBusy(r.Context(), vp.OrgAddress)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	defer growthLock.Unlock()
	census, err := a.db.Census(vp.CensusID.Hex())
	if err != nil {
		errors.ErrGenericInternalServerError.WithErr(err).Write(w)
		return
	}
	p, projected, err := a.paidProcessProjection(vp, census, nil)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if !projected {
		errors.ErrMalformedBody.
			Withf("process has no completed payment to extend; pay it through POST /processes/{processId}/checkout").
			Write(w)
		return
	}
	quote, err := quoteProcessAtCensusSize(p, req.CensusSize)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if quote.QuoteRequired {
		errors.ErrQuoteRequired.Write(w)
		return
	}
	paidCents := p.paid.cents()
	dueCents := quote.TotalCents - paidCents
	if dueCents <= 0 {
		// a covered charge debits nothing, but redoes the stamps and the display cache a charge
		// cut short after its debit left (its own failure is the one already logged)
		if _, err := a.chargeProcessWallet(processCharge{vp: vp, org: p.org, quote: quote, fromCents: &paidCents}); err != nil {
			log.Debugw("covered census charge not refreshed", "processId", oid.Hex(), "error", err)
		}
		errors.ErrMalformedBody.Withf("a census of %d is already covered by the %d eur cents paid",
			req.CensusSize, paidCents).Write(w)
		return
	}
	// Every payer pays from its wallet, the same debit a re-publish would have done, and it takes
	// effect at once. The caller named the target size, so — unlike the growth guard, which can
	// only project an upper bound — this charges for headroom that was actually asked for. It is
	// priced from what the process paid as read above and applies only while that still holds, and
	// prices in no add-on of its own, so it never stamps a new one.
	debited, err := a.chargeProcessWallet(processCharge{vp: vp, org: p.org, quote: quote, fromCents: &paidCents})
	growthLock.Unlock() // not held through Stripe
	if err == nil {
		log.Infow("census headroom debited from the wallet", "processId", oid.Hex(),
			"censusSize", req.CensusSize, "paidCents", paidCents, "targetCents", quote.TotalCents,
			"debitedCents", debited)
		apicommon.HTTPWriteJSON(w, &apicommon.ProcessCheckoutResponse{AmountCents: debited, Currency: "eur"})
		return
	}
	short, ok := walletShortfall(err)
	if !ok {
		// a managed organization's 40175, a payment that moved, or a failure
		writeAPIError(w, err)
		return
	}
	// The top-up covers the shortfall (at least the minimum charge); the webhook credits it and
	// then debits the headroom, only while the process still paid what it was priced from. Nothing
	// is stored: no add-on is claimed, and an abandoned top-up leaves no state to reconcile. Only this
	// needs Stripe: a wallet that covers the headroom, or a managed organization, never gets here.
	if a.paymentGW == nil {
		errors.ErrStripeError.Withf("stripe service not available").Write(w)
		return
	}
	chargeCents := max(short.ShortfallCents, pricing.MinimumChargeCents)
	shortfall := short.Shortfall
	// a top-up credited after the refused debit can leave it below zero: shown as nothing due
	shortfall.ShortfallCents = max(shortfall.ShortfallCents, 0)
	shortfall.Quote, shortfall.PaidCents, shortfall.CensusSize = quote, paidCents, req.CensusSize
	session, err := a.openWalletTopUp(walletTopUp{
		wallet:      *p.org,
		user:        user,
		amountCents: chargeCents,
		description: fmt.Sprintf("wallet top-up for census headroom up to %d voters", req.CensusSize),
		metadata: map[string]string{
			stripe.MetadataKeyProcessID:             oid.Hex(),
			stripe.MetadataKeyProcessTopUpCents:     strconv.FormatInt(int64(quote.TotalCents), 10),
			stripe.MetadataKeyProcessTopUpFromCents: strconv.FormatInt(int64(paidCents), 10),
		},
		// why this amount: the quote at the requested size, less what the process paid, against
		// the balance the refused debit found. The shortfall is totalCents - paidCents - balanceCents
		pricing:   &pricing.Breakdown{Shortfall: shortfall, Currency: "eur", ChargeCents: chargeCents},
		returnURL: req.ReturnURL,
		locale:    req.Locale,
	})
	if err != nil {
		errors.ErrStripeError.Withf("cannot create census headroom top-up checkout").WithErr(err).Write(w)
		return
	}
	log.Infow("census headroom top-up checkout opened", "processId", oid.Hex(), "censusSize", req.CensusSize,
		"paidCents", paidCents, "targetCents", quote.TotalCents, "chargedCents", chargeCents,
		"sessionId", session.ID)
	apicommon.HTTPWriteJSON(w, &apicommon.ProcessCheckoutResponse{
		ClientSecret: session.ClientSecret,
		SessionID:    session.ID,
		AmountCents:  chargeCents,
		Currency:     "eur",
	})
}

// walletShortfall returns the payload of an organization's wallet-short 402 (40178,
// walletShortError) when err is one: the balance the debit found and what it lacks. A managed
// organization's 40175 is not one: it cannot open a top-up.
func walletShortfall(err error) (*apicommon.ProcessPaymentRequired, bool) {
	var apiErr errors.Error
	if !errors.Is(err, errors.ErrPaymentRequired) || !errors.As(err, &apiErr) {
		return nil, false
	}
	short, ok := apiErr.Data.(*apicommon.ProcessPaymentRequired)
	return short, ok
}
