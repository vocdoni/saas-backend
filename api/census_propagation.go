package api

import (
	stderrors "errors"
	"fmt"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/vocdoni/saas-backend/account"
	"github.com/vocdoni/saas-backend/db"
	"github.com/vocdoni/saas-backend/errors"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.vocdoni.io/dvote/log"
)

// censusPropagation is the result of adding members to the censuses a memberbase change reaches:
// the resize jobs a client can poll, and the per-census problems that did not stop the write.
type censusPropagation struct {
	JobIDs []string
	Errors []string
}

// propagateMembersToCensuses adds members to every given census and raises the maxCensusSize of the
// published elections built on them.
//
// It is the additive half of keeping a census in step with the memberbase, and it is deliberately
// ordered so that a failure can only ever degrade in one direction:
//
//  1. resolve the target censuses     (read-only)
//  2. price paid                      (per process taking votes) — a refusal here means no
//     memberbase or census write; the only write it may make is grandfathering a pre-payg
//     process's payment, which is idempotent and records what any later check would record anyway
//  3. chain signer preflight          (read-only) — a failure here means zero writes
//  4. the memberbase write            (done by the caller, before calling this)
//  5. participants + census size      (additive and idempotent)
//  6. SET_PROCESS_CENSUS enqueue      (the only surviving failure window) — each process priced
//     again at the recounted size, a refusal reported and its questions left unresized
//
// Steps 2 and 3 therefore run before the caller's memberbase write, through
// preflightCensusGrowth; this function performs 5 and 6.
//
// Censuses backing nothing but drafts are propagated to as well: the census must track the
// memberbase regardless, and it is only the on-chain resize that is limited to published questions.
// A draft published without being edited again would otherwise go on chain missing the member.
func (a *API) propagateMembersToCensuses(
	orgAddress common.Address, censusIDs, memberIDs []string,
) censusPropagation {
	var out censusPropagation
	if len(censusIDs) == 0 || len(memberIDs) == 0 {
		return out
	}

	var targets []censusSizeTarget
	for _, censusID := range censusIDs {
		// idempotent: skips members already present, and recounts and persists the census size
		_, memberErrs, err := a.db.AddCensusParticipantsByMemberIDs(censusID, memberIDs)
		if err != nil {
			log.Warnw("could not add members to census", "census", censusID, "error", err)
			out.Errors = append(out.Errors, fmt.Sprintf("census %s: %v", censusID, err))
			continue
		}
		out.Errors = append(out.Errors, memberErrs...)

		// A failure past this point skips only the resize planning — the members are in the
		// census — but a question left without its target means an election the chain still
		// sizes for fewer voters, so it is reported like the addition errors above, not only
		// logged.
		census, err := a.db.Census(censusID)
		if err != nil {
			log.Warnw("could not reload census after adding members", "census", censusID, "error", err)
			out.Errors = append(out.Errors, fmt.Sprintf("census %s: %v", censusID, err))
			continue
		}
		questions, err := a.db.OngoingQuestionsByCensuses([]string{censusID})
		if err != nil {
			log.Warnw("could not resolve the questions of a census", "census", censusID, "error", err)
			out.Errors = append(out.Errors, fmt.Sprintf("census %s: %v", censusID, err))
			continue
		}
		// a census grown past what its process paid for is not put on chain, which the preflight
		// should already have kept from happening; the question stays at its size, reported.
		// Checked once per process, at the recounted size.
		refused := make(map[bson.ObjectID]error)
		for i := range questions {
			// a question restricted to a named subset is unaffected by who else joined the census
			if len(questions[i].EligibleMemberIDs) > 0 {
				continue
			}
			pid := questions[i].ProcessID
			refusal, checked := refused[pid]
			if !checked {
				refusal = a.resizePaymentError(pid, census)
				refused[pid] = refusal
			}
			// an ended process signs no one: its election is neither priced nor resized
			if stderrors.Is(refusal, errProcessTakesNoVotes) {
				continue
			}
			if refusal != nil {
				// logged too: the async import reports no propagation errors (#628)
				log.Warnw("census resize refused: process not paid for the size",
					"question", questions[i].ID.Hex(), "process", pid.Hex(), "error", refusal)
				out.Errors = append(out.Errors, fmt.Sprintf("question %s: %v", questions[i].ID.Hex(), refusal))
				continue
			}
			targets = append(targets, censusSizeTarget{
				question: questions[i], census: census, size: uint64(census.Size),
			})
		}
	}

	jobID, err := a.enqueueSetProcessCensus(orgAddress, targets)
	if err != nil {
		log.Warnw("could not enqueue the census resize after adding members",
			"org", orgAddress, "questions", len(targets), "error", err)
		out.Errors = append(out.Errors, err.Error())
		return out
	}
	if jobID != "" {
		out.JobIDs = append(out.JobIDs, jobID)
	}
	return out
}

// errProcessTakesNoVotes is resizePaymentError's answer for a process past its end date (plus
// db.EndGrace): there is nothing to resize.
var errProcessTakesNoVotes = fmt.Errorf("process no longer takes votes")

// resizePaymentError is censusGrowthPaymentError at census's current size for the process
// processID: the refusal of a resize pushing that size on chain, or errProcessTakesNoVotes.
func (a *API) resizePaymentError(processID bson.ObjectID, census *db.Census) error {
	vp, err := a.db.VotingProcess(processID)
	if err != nil {
		log.Warnw("could not load the process of an ongoing question", "process", processID.Hex(), "error", err)
		return err
	}
	if !vp.TakesVotes(time.Now()) {
		return errProcessTakesNoVotes
	}
	return a.censusGrowthPaymentError(censusGrowth{vp: vp, census: census})
}

// preflightCensusGrowth runs the read-only checks that must pass before the memberbase write:
// the price already paid for every process built on it that takes votes (pay-per-process), and
// restoring the organization's chain signer. All are refusals that have to leave the memberbase
// and the censuses untouched, so an underpaid request changes nothing at all.
//
// The signer is not returned: enqueueSetProcessCensus restores its own. This only proves it can be.
//
// Callers hold the organization's censusGrowthLocks from this check through the propagation, so
// the price check is hard: parallel changes cannot each pass it against the same census size.
//
// count is an upper bound on the growth, not the growth itself: adding a member who is already a
// census participant is a no-op, and callers that cannot cheaply tell (the bulk import, which
// learns what was net-new only from the insert) pass the submitted count. Erring toward refusal is
// the safe direction for the price check: it refuses, it never charges. Callers that already hold
// the current membership pass the net-new count instead — see the group update.
func (a *API) preflightCensusGrowth(org *db.Organization, censusIDs []string, count int) error {
	if len(censusIDs) == 0 || count == 0 {
		return nil
	}
	// the processes built on these censuses, and which still take votes, read once for all of them.
	// Only what the growth reaches on chain is priced: a process with a question accepting votes,
	// the ones propagation resizes. An ended election never grows, and pricing it would refuse
	// every member from then on. A draft — paid or not, held by a credit-back — is never priced
	// here: its publish debit prices the census it publishes, under this same lock, and charges the
	// difference from what it already paid (debitProcessWallet). Its mined questions, if an earlier
	// publish got that far, take votes and are priced.
	processes, err := a.db.VotingProcessesByCensus(censusIDs)
	if err != nil {
		return fmt.Errorf("could not resolve the processes of the censuses: %w", err)
	}
	// A publish in flight builds every election it has yet to mine from the census it stored
	// before releasing this lock, and nothing resizes those once mined: a member added now would be
	// in the census and the CSP, but not in their maxCensusSize. The worker only drops the claim
	// once every question is persisted live (SetVotingProcessPublished after the last
	// SetQuestionPublished), so "claimed" covers the whole window, mined questions included.
	for i := range processes {
		if processes[i].PublishInProgress() {
			return errors.ErrPublishInProgress.Withf(
				"a publish of process %s is in progress; retry once it completes", processes[i].ID.Hex())
		}
	}
	ongoing, err := a.db.OngoingQuestionsOfProcesses(processes)
	if err != nil {
		return fmt.Errorf("could not resolve the ongoing questions of the censuses: %w", err)
	}
	live := make(map[bson.ObjectID]bool, len(ongoing))
	for _, q := range ongoing {
		live[q.ProcessID] = true
	}
	// a stored-ongoing question of a process past its end date (plus db.EndGrace) is not live: the
	// CSP signs no one there, and statussync only marks it ended when something reads it
	now := time.Now()
	priced := make(map[bson.ObjectID][]*db.VotingProcess, len(censusIDs))
	for i := range processes {
		if live[processes[i].ID] && processes[i].TakesVotes(now) {
			priced[processes[i].CensusID] = append(priced[processes[i].CensusID], &processes[i])
		}
	}
	for _, censusID := range censusIDs {
		census, err := a.db.Census(censusID)
		if stderrors.Is(err, db.ErrNotFound) {
			// deleted while still linked (a draft reaped under a concurrent read): it cannot grow
			continue
		}
		if err != nil {
			return fmt.Errorf("could not load census %s: %w", censusID, err)
		}
		// the refusal is the 402 the census routes answer, naming the process: the organization
		// buys the headroom with POST /processes/{processId}/census/checkout and retries
		for _, vp := range priced[census.ID] {
			if err := a.censusGrowthPaymentError(censusGrowth{vp: vp, census: census, org: org, by: int64(count)}); err != nil {
				return err
			}
		}
	}
	if _, err := account.OrganizationSigner(a.secret, org.SignerSeedValue(), org.Nonce); err != nil {
		return fmt.Errorf("could not restore organization signer: %w", err)
	}
	return nil
}

// autoGroupCensuses returns the censuses backed by the organization's auto "All members" group,
// which is the group a newly created member implicitly joins. ErrNotFound — no auto group yet, or
// none of its censuses is group-backed — is the legitimate "nothing to propagate to" case and
// returns an empty slice with no error. Any other failure is a real lookup error and is returned:
// the caller must abort before writing the member, since swallowing it would create a silent
// non-voter (no quota consumed, no propagation) behind a 200.
func (a *API) autoGroupCensuses(orgAddress common.Address) ([]string, error) {
	group, err := a.db.AutoMemberGroup(orgAddress)
	if err != nil {
		if stderrors.Is(err, db.ErrNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("could not resolve the auto member group: %w", err)
	}
	return group.CensusIDs, nil
}
