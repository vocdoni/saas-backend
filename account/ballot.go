package account

import (
	"fmt"
	"math"
	"math/bits"
	"slices"

	"github.com/vocdoni/saas-backend/db"
)

// A question describes its ballot twice: as a named type (singlechoice, multichoice, ranked,
// cumulative) with its TypeSetup, and as a raw BallotProtocol. This file keeps the two halves
// in step.
//
// BallotProtocolFromType is the single mapping table, and the reverse direction is defined as
// equality against it — QuestionTypeFromBallotProtocol asks "which named type would produce
// exactly this protocol?". So the two can never drift apart, and ResolveBallotShape can fill in
// whichever half a client left out. What is stored obeys, for any question with choices:
//
//	Type != "" ⇒ BallotProtocolFromType(Type, TypeSetup, Choices) == *BallotProtocol
//
// A question with no choices yet is the one carve-out: there is no ballot to derive either half
// from, so a draft can be stored with neither a protocol nor a satisfied invariant. It cannot be
// published (publish validation rejects a choiceless question), and adding its choices reconciles
// it.
//
// Which matters because a question is immutable once published: a stored shape that disagreed
// with the election it minted would go on disagreeing forever, and the API would keep serving
// the half that was not used.

// VoteTypeFromQuestion translates a question's ballot specification into the on-chain vote
// options (db.VoteType). Questions written since the two halves were reconciled always carry a
// BallotProtocol, and it is authoritative; a legacy question carrying only Type/TypeSetup is
// translated through BallotProtocolFromType.
//
// Note that path never turns TypeSetup.UniqueChoices into an on-chain uniqueValues flag, unlike
// the mapping it replaces: on the dense multichoice layout that combination admits no valid
// ballot at all and tallies silently to zero (issue #619).
func VoteTypeFromQuestion(q *db.VotingProcessQuestion) (db.VoteType, error) {
	bp := q.BallotProtocol
	if bp == nil {
		derived, err := BallotProtocolFromType(q.Type, q.TypeSetup, q.Choices)
		if err != nil {
			return db.VoteType{}, err
		}
		bp = derived
	}
	return db.VoteType{
		MaxCount:          bp.MaxCount,
		MaxValue:          bp.MaxValue,
		MaxVoteOverwrites: bp.MaxVoteOverwrites,
		CostFromWeight:    bp.CostFromWeight,
		CostExponent:      bp.CostExponent,
		UniqueChoices:     bp.UniqueValues,
		MaxTotalCost:      bp.MaxTotalCost,
		MinValue:          bp.MinValue,
		MinTotalCost:      bp.MinTotalCost,
	}, nil
}

// BallotProtocolFromType derives the canonical on-chain ballot parameters of a named question
// type:
//   - singlechoice picks one of N choices (one field, value = the chosen Choice.Value). Its cost
//     exponent is 0, so a ballot costs its number of fields (v^0 = 1, 0^0 included): MinTotalCost
//     1 rejects the empty ballot [] while still admitting the choice valued 0;
//   - multichoice is approval-style (one field per choice, each 0/1, with MaxTotalCost and
//     MinTotalCost bounding the number of selections);
//   - ranked assigns every choice a distinct rank (one field per choice holding its rank 0..N-1,
//     so uniqueValues holds); the convention is highest-value-wins;
//   - cumulative spreads a budget across the choices (maxValue 0 is the "amounts" marker; the
//     per-value cap comes from MaxTotalCost and CostExponent, 1 for a linear budget or 2 for
//     quadratic).
//
// setup.MinChoices maps onto MinTotalCost for singlechoice (capped at 1) and multichoice; ranked
// and cumulative take no minimum. setup.UniqueChoices is ignored: the only named type that uses
// uniqueValues is ranked, and it derives the flag from the type, not from this field. Callers
// reject a multichoice that sets it at the API boundary rather than silently dropping it.
//
// MaxVoteOverwrites and CostFromWeight are always zero here: QuestionTypeSetup has no field that
// could express them, so a protocol carrying either is simply not a named shape.
func BallotProtocolFromType(
	qType string, setup db.QuestionTypeSetup, choices []db.Choice,
) (*db.BallotProtocol, error) {
	if len(choices) == 0 {
		return nil, fmt.Errorf("question has no choices")
	}
	switch qType {
	case db.VotingTypeSingleChoice:
		// MaxValue must cover the highest client-supplied Choice.Value, which need not be a
		// contiguous 0..n-1 range, so derive it from the actual values rather than the count.
		return &db.BallotProtocol{
			MaxCount:     1,
			MaxValue:     MaxChoiceValue(choices),
			MinTotalCost: min(setup.MinChoices, 1),
		}, nil
	case db.VotingTypeMultiChoice:
		// the minimum is clamped to what a ballot can select, so the derived protocol always
		// admits a vote: MaxChoices when bounded, otherwise every choice.
		reachable := setup.MaxChoices
		if reachable == 0 {
			reachable = uint32(len(choices))
		}
		return &db.BallotProtocol{
			MaxCount:     uint32(len(choices)),
			MaxValue:     1,
			CostExponent: 1,
			MaxTotalCost: setup.MaxChoices,
			MinTotalCost: min(setup.MinChoices, reachable),
		}, nil
	case db.VotingTypeRanked:
		// Ranking needs at least two choices to mean anything. maxValue reaches N-1 so the N
		// distinct ranks (0..N-1) fit, which is also what makes uniqueValues satisfiable.
		if len(choices) < 2 {
			return nil, fmt.Errorf("ranked ballot requires at least two choices")
		}
		return &db.BallotProtocol{
			MaxCount:     uint32(len(choices)),
			MaxValue:     uint32(len(choices) - 1),
			UniqueValues: true,
		}, nil
	case db.VotingTypeCumulative:
		// maxValue 0 is the protocol's "values are aggregable amounts" marker: each field holds a
		// credit, bounded in total by MaxTotalCost (the budget) raised to CostExponent. CostExponent
		// 1 is a linear budget, 2 is quadratic.
		if setup.Budget == 0 {
			return nil, fmt.Errorf("cumulative ballot requires a budget greater than zero")
		}
		if setup.CostExponent != 1 && setup.CostExponent != 2 {
			return nil, fmt.Errorf("cumulative ballot costExponent must be 1 (linear) or 2 (quadratic)")
		}
		return &db.BallotProtocol{
			MaxCount:     uint32(len(choices)),
			CostExponent: setup.CostExponent,
			MaxTotalCost: setup.Budget,
		}, nil
	default:
		return nil, fmt.Errorf("unsupported question type %q", qType)
	}
}

// MaxChoiceValue returns the highest Choice.Value among the choices (0 for none): the value a
// single-field ballot must reach to express every choice, since values need not be a contiguous
// 0..n-1 range.
func MaxChoiceValue(choices []db.Choice) uint32 {
	var maxValue uint32
	for i := range choices {
		maxValue = max(maxValue, choices[i].Value)
	}
	return maxValue
}

// OpenChoiceMatcher returns a predicate reporting whether a decoded vote package (its votes values)
// selected the question's open-value choice, or nil when the question has no open choice or its
// ballot layout gives "selected" no meaning: ranked ranks every choice on every ballot, and an
// unnamed protocol has no defined layout. Layouts follow BallotProtocolFromType — singlechoice's
// single field holds the chosen Choice.Value; multichoice and cumulative carry one field per choice
// (by position in the choices slice), holding a 0/1 selection flag and a credit amount respectively.
func OpenChoiceMatcher(qType string, choices []db.Choice) func(votes []int) bool {
	open := slices.IndexFunc(choices, func(c db.Choice) bool { return c.OpenValue })
	if open == -1 {
		return nil
	}
	switch qType {
	case db.VotingTypeSingleChoice:
		want := int(choices[open].Value)
		return func(votes []int) bool { return len(votes) == 1 && votes[0] == want }
	case db.VotingTypeMultiChoice:
		return func(votes []int) bool { return open < len(votes) && votes[open] == 1 }
	case db.VotingTypeCumulative:
		return func(votes []int) bool { return open < len(votes) && votes[open] > 0 }
	default:
		return nil
	}
}

// QuestionTypeFromBallotProtocol recognises the named question type, and the canonical TypeSetup
// that goes with it, encoded by a raw ballot protocol over the given choices. A shape is
// recognised only when BallotProtocolFromType reproduces the protocol exactly, so a recognised
// type is guaranteed to re-derive the same on-chain parameters.
//
// ok is false for the shapes that have no named type — anything using vote overwrites or weighted
// cost, or a cumulative/ranked protocol a client hand-crafted away from its canonical shape —
// which stay expressible as a raw protocol.
//
// The choices are part of the question: a protocol whose MaxValue cannot carry the highest
// Choice.Value is not singlechoice over those choices, however much it looks like one.
func QuestionTypeFromBallotProtocol(
	bp *db.BallotProtocol, choices []db.Choice,
) (string, db.QuestionTypeSetup, bool) {
	if bp == nil || len(choices) == 0 {
		return "", db.QuestionTypeSetup{}, false
	}
	// At most one candidate can ever match, whatever the order: each named type maps to a protocol
	// image no other named type produces, so recognition is a function rather than a first-match
	// heuristic. No single field is unique to one type — cumulative shares maxCount 1 with
	// singlechoice at one choice, and maxValue 0 with singlechoice when its only choice is valued 0
	// — but the full 7-field image is distinct for every pair (costExponent and maxTotalCost settle
	// those degenerate cases), pinned by TestBallotShapeUnambiguous.
	candidates := []struct {
		qType string
		setup db.QuestionTypeSetup
	}{
		{db.VotingTypeSingleChoice, db.QuestionTypeSetup{MinChoices: bp.MinTotalCost, MaxChoices: 1}},
		{db.VotingTypeMultiChoice, db.QuestionTypeSetup{
			MinChoices: bp.MinTotalCost,
			MaxChoices: bp.MaxTotalCost,
		}},
		{db.VotingTypeRanked, db.QuestionTypeSetup{}},
		{db.VotingTypeCumulative, db.QuestionTypeSetup{
			Budget:       bp.MaxTotalCost,
			CostExponent: bp.CostExponent,
		}},
	}
	for _, candidate := range candidates {
		derived, err := BallotProtocolFromType(candidate.qType, candidate.setup, choices)
		if err == nil && *derived == *bp {
			return candidate.qType, candidate.setup, true
		}
	}
	return "", db.QuestionTypeSetup{}, false
}

// MaxMinCostExponent is the highest costExponent the chain accepts on an election that sets
// minTotalCost (voconed NewProcessTx), which bounds the cost of checking the minimum.
const MaxMinCostExponent = 8

// ValidateBallotProtocol reports why a raw ballot protocol could never yield a countable ballot.
//
// It checks unsatisfiability only, never plausibility: shapes with no named type are exactly what
// the raw protocol is for, so anything a voter could actually satisfy has to stay expressible. A
// protocol that fails here mints an election that accepts votes and tallies them to zero, which
// nothing downstream reports as an error.
func ValidateBallotProtocol(bp *db.BallotProtocol) error {
	if bp == nil {
		return nil
	}
	if bp.MaxCount == 0 {
		return fmt.Errorf("maxCount must be greater than zero")
	}
	// The chain's NewProcessTx consistency rules for the minimums: an election breaking them is
	// rejected at publish, or admits no ballot on a node that does not check them.
	if bp.MaxValue > 0 && bp.MinValue > bp.MaxValue {
		return fmt.Errorf("minValue %d greater than maxValue %d", bp.MinValue, bp.MaxValue)
	}
	if bp.MaxTotalCost > 0 && bp.MinTotalCost > bp.MaxTotalCost {
		return fmt.Errorf("minTotalCost %d greater than maxTotalCost %d", bp.MinTotalCost, bp.MaxTotalCost)
	}
	if bp.MinTotalCost > 0 && bp.CostExponent > MaxMinCostExponent {
		return fmt.Errorf("costExponent %d greater than %d with minTotalCost set", bp.CostExponent, MaxMinCostExponent)
	}
	// a ballot costs at most maxCount·maxValue^costExponent, so a larger minimum admits no ballot
	if bp.MinTotalCost > 0 && bp.MaxValue > 0 {
		if reach := maxBallotCost(bp); uint64(bp.MinTotalCost) > reach {
			return fmt.Errorf("minTotalCost %d unreachable: a ballot costs at most %d (maxCount·maxValue^costExponent)",
				bp.MinTotalCost, reach)
		}
	}
	// uniqueValues demands every field of the ballot hold a distinct value, so there have to be
	// at least as many legal values (0..maxValue) as there are fields. A dense layout with
	// maxValue 1 and more than two fields is the #619 shape: unsatisfiable by pigeonhole, for
	// any ballot a voter could send. Widened to uint64 so maxValue = MaxUint32 does not wrap.
	if bp.UniqueValues && uint64(bp.MaxValue)+1 < uint64(bp.MaxCount) {
		return fmt.Errorf(
			"uniqueValues requires maxValue+1 (%d) to be at least maxCount (%d): no ballot can "+
				"fill %d fields with distinct values drawn from 0..%d",
			uint64(bp.MaxValue)+1, bp.MaxCount, bp.MaxCount, bp.MaxValue,
		)
	}
	// maxValue 0 is the protocol's "values are aggregable amounts" marker: the per-value cap then
	// comes from maxTotalCost (raised to costExponent) or, for a weighted election, the census
	// weight (costFromWeight). With neither set the chain imposes no limit at all — a voter can put
	// any uint32 on any field — so refuse it. Scoped to MaxCount > 1: at one field, maxValue 0 is
	// also what a singlechoice over a single 0-valued choice derives, which is a legitimate ballot
	// rather than the amounts-mode evasion this catches.
	if bp.MaxValue == 0 && bp.MaxTotalCost == 0 && !bp.CostFromWeight && bp.MaxCount > 1 {
		return fmt.Errorf(
			"maxValue 0 with maxTotalCost 0 and costFromWeight false leaves every field unbounded: " +
				"a cumulative ballot needs a budget (maxTotalCost > 0) or costFromWeight",
		)
	}
	return nil
}

// BallotShapeInput is a question's ballot specification as a client supplied it: either half may
// be missing, and when both are present they may disagree.
type BallotShapeInput struct {
	Type      string
	TypeSetup db.QuestionTypeSetup
	Protocol  *db.BallotProtocol
	Choices   []db.Choice
}

// maxBallotCost is maxCount·maxValue^costExponent, saturating at MaxUint64.
func maxBallotCost(bp *db.BallotProtocol) uint64 {
	cost := uint64(bp.MaxCount)
	for range bp.CostExponent {
		hi, lo := bits.Mul64(cost, uint64(bp.MaxValue))
		if hi != 0 {
			return math.MaxUint64
		}
		cost = lo
	}
	return cost
}

// BallotShape is a reconciled ballot specification, safe to store: Protocol is set, and when Type
// is non-empty it re-derives Protocol exactly.
//
// Both hold for every question that has choices. For a choiceless one there is nothing to derive a
// ballot from, so ResolveBallotShape passes the input through and Protocol stays whatever the
// caller had — nil, if they supplied none.
type BallotShape struct {
	Type      string
	TypeSetup db.QuestionTypeSetup
	Protocol  *db.BallotProtocol
}

// ResolveBallotShape reconciles a question's named type with its raw ballot protocol so the two
// halves cannot disagree in storage.
//
// A supplied protocol is authoritative: Type and TypeSetup are re-derived from it, and both go
// empty when it encodes no named shape. Otherwise the protocol is derived from Type/TypeSetup.
// Either way the result round-trips — which is what lets a client edit a question through either
// half alone, and what keeps the API's answer equal to what the election will be.
//
// Supplying both halves is only allowed when they agree, or when the protocol has no named shape
// at all (vote overwrites, weighted cost, or a hand-crafted non-canonical shape). Two named shapes
// that disagree are an error rather than a silent win for the protocol: a client editing a
// question through its TypeSetup would otherwise get a 200 and none of its edit.
//
// The minimums (MinValue, MinTotalCost) may be stated on either half: a supplied protocol that
// states none takes the ones typeSetup declares, so echoing a stored draft does not erase its
// minChoices, while one that states any keeps its own only when typeSetup is empty. Both halves
// stating different ones is an error, a filled-in typeSetup with minChoices 0 included.
//
// A singlechoice authored through its type always requires a selection (minChoices 1, on chain
// minTotalCost 1): its ballot is the single field a voter fills. One that accepts the empty ballot
// is expressible only through a protocol with minTotalCost 0, which reads back as minChoices 0.
//
// A question with no choices yet is returned untouched: it cannot be published (publish
// validation rejects it) and there is nothing to derive a protocol from.
func ResolveBallotShape(in BallotShapeInput) (BallotShape, error) {
	if len(in.Choices) == 0 {
		return BallotShape{Type: in.Type, TypeSetup: in.TypeSetup, Protocol: in.Protocol}, nil
	}
	protocol := in.Protocol
	if protocol == nil {
		setup := in.TypeSetup
		if in.Type == db.VotingTypeSingleChoice {
			setup.MinChoices = 1
		}
		derived, err := BallotProtocolFromType(in.Type, setup, in.Choices)
		if err != nil {
			return BallotShape{}, err
		}
		protocol = derived
	}
	var stated *db.BallotProtocol
	if in.Protocol != nil && in.Type != "" {
		if derived, err := BallotProtocolFromType(in.Type, in.TypeSetup, in.Choices); err == nil {
			stated = derived
		}
	}
	if stated != nil && !hasMinimums(*in.Protocol) && withoutMinimums(*stated) == *in.Protocol {
		if err := ValidateBallotProtocol(stated); err != nil {
			return BallotShape{}, err
		}
		protocol = stated
	}
	// Both halves state minimums, or a filled-in typeSetup says minChoices 0 (a minimum lowered on an
	// echoed draft): which one the client edited is unknowable, and either winning would drop the other's edit.
	if stated != nil && hasMinimums(*in.Protocol) && (hasMinimums(*stated) || statesMinimum(in)) &&
		(stated.MinValue != in.Protocol.MinValue || stated.MinTotalCost != in.Protocol.MinTotalCost) {
		return BallotShape{}, fmt.Errorf(
			"ballotProtocol minimums (minValue %d, minTotalCost %d) contradict the ones typeSetup states "+
				"(minValue %d, minTotalCost %d); change both, or omit ballotProtocol",
			in.Protocol.MinValue, in.Protocol.MinTotalCost, stated.MinValue, stated.MinTotalCost,
		)
	}
	qType, setup, ok := QuestionTypeFromBallotProtocol(protocol, in.Choices)
	if !ok {
		return BallotShape{Protocol: protocol}, nil
	}
	// Both halves supplied and both name a ballot: they have to name the same one, minimums aside.
	// The protocol wins, so without this a client that reads a draft, edits its typeSetup and PUTs
	// the whole body back would lose the edit silently — responses always carry a protocol now.
	if stated != nil && withoutMinimums(*stated) != withoutMinimums(*protocol) {
		return BallotShape{}, fmt.Errorf(
			"ballotProtocol describes a %s ballot, which contradicts the stated type %q and its typeSetup; "+
				"omit ballotProtocol to define the ballot through type/typeSetup", qType, in.Type,
		)
	}
	return BallotShape{Type: qType, TypeSetup: setup, Protocol: protocol}, nil
}

// statesMinimum reports whether typeSetup speaks for the minimum: its type maps minChoices on chain
// and the client filled typeSetup in, so minChoices 0 there is a value rather than an omission.
func statesMinimum(in BallotShapeInput) bool {
	return (in.Type == db.VotingTypeSingleChoice || in.Type == db.VotingTypeMultiChoice) &&
		in.TypeSetup != (db.QuestionTypeSetup{})
}

func hasMinimums(bp db.BallotProtocol) bool {
	return bp.MinValue > 0 || bp.MinTotalCost > 0
}

func withoutMinimums(bp db.BallotProtocol) db.BallotProtocol {
	bp.MinValue, bp.MinTotalCost = 0, 0
	return bp
}

// ElectionTypeFromQuestion builds the on-chain election flags for a question. autostart and
// interruptible are always on, dynamicCensus off; secretUntilTheEnd comes from the question.
func ElectionTypeFromQuestion(q *db.VotingProcessQuestion) db.ElectionType {
	return db.ElectionType{
		Autostart:         true,
		Interruptible:     true,
		DynamicCensus:     false,
		SecretUntilTheEnd: q.SecretUntilTheEnd,
	}
}

// ComputeMaxCensusSize returns the census size to stamp on a question's election: the size
// of its eligibility subset when set, otherwise the parent census size.
func ComputeMaxCensusSize(eligibleMemberIDs []string, parentCensusSize int64) uint64 {
	if n := len(eligibleMemberIDs); n > 0 {
		return uint64(n)
	}
	if parentCensusSize > 0 {
		return uint64(parentCensusSize)
	}
	return 0
}
