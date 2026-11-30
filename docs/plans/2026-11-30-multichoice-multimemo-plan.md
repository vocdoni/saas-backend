# Multichoice multi-memo: implementation plan

Spec: inline below
Class: bounded
Repos and branches: saas-backend → feature/multichoice-multimemo (base 9c1056cb3120dbe43aad8c70ab76630dcbd83b60)
Issue: #918 (`Closes #918`)

### Spec

**Problem.** A question accepts at most one `openValue` choice, so a multichoice voter can write in
only one free-text answer. Packing several names into one memo lets a vote exceed `maxChoices`
unnoticed, and the open choice's tally counts votes, not names.

**Goal.** A multichoice question may mark several choices `openValue` ("Other 1", "Other 2"...).
The voter selects one open choice per written name and casts a single memo (its content is the
integrator's business). `maxChoices` then bounds the names on chain and the open choices' tally
equals the number of written names. No protocol change: the chain memo stays one field per vote.

**Acceptance criteria.**
1. `POST /processes` and `PUT /processes/{id}` (both via `buildQuestions`, `api/processes.go:194`)
   accept more than one `openValue` choice on a multichoice question (named type or a raw
   `ballotProtocol` whose shape resolves to multichoice).
2. Singlechoice and cumulative keep the one-open-choice limit → 400 `ErrInvalidData`.
   Ranked and unnamed protocols still reject any `openValue` (unchanged).
3. `account.OpenChoiceMatcher` reports a match when the vote selected **any** open choice; a vote
   that selects several open choices yields its memo **once** (the memo is per vote).
4. Godoc of `db.Choice.OpenValue`, `QuestionResults.Memos` and the memo-resolution comments no
   longer say "the one open choice"; `docs/swagger.yaml` regenerated.

5. `POST /votes` rejects (400 `ErrInvalidData`, whole batch, before enqueueing) a plaintext vote whose
   package breaks its question's ballot protocol (more fields than `maxCount`, a value over
   `maxValue`, repeated values under `uniqueValues`, cost over `maxTotalCost`), e.g. a multichoice
   vote selecting more than `maxChoices`. Why: the Vochain never checks the package at cast time
   (dvote `vochain/transaction/vote_tx.go`); `results.AddVote` (`vochain/results/results.go:117`)
   drops it at tally, after the tx was mined and the voter's nullifier spent. The check mirrors
   `AddVote` exactly and is never stricter: `minChoices` is not on chain, so it is not checked.
   Encrypted packages (`secretUntilTheEnd`), `costFromWeight` and legacy `/process` elections are
   relayed unchecked, as today.

**Non-goals.** Several memos per vote; enforcing `minChoices`; checking encrypted ballots; per-open-choice memo attribution; multiple open choices on
cumulative/singlechoice; any migration (`openValue` is already per choice in storage).

## Global Constraints
- Commit convention: conventional commits `type(scope): lowercase summary`, header ≤100 chars, no AI
  attribution, no `Co-Authored-By` trailer. Never sign: `git -c commit.gpgsign=false commit ...`.
- Never push; commit with explicit paths only (`git commit -m … -- <paths>`), never `git add -A`.
- Subagents never dispatch subagents.
- Errors via `errors.ErrInvalidData.Withf(...)`, lowercase messages; `gofumpt`, line length 130.
- Tests use quicktest matchers (`qt.IsTrue`, `qt.HasLen`...), see `scripts/check-qt-patterns.sh`.
- Only unit tests run locally (`go test ./account/`); the `./api` integration suite runs in CI.
- Comments: 1–3 lines carrying the why (vocdoni-comments skill).
- Unchanged: one memo per vote; memo resolution only for published questions, manager-gated.

## Review Focus
- `account/ballot.go:142` `OpenChoiceMatcher`: per-layout "selected" semantics stay correct for
  every type; out-of-range indexes never panic on a short/foreign vote package.
- `api/processes.go:262-283`: the open-count rule keys on `shape.Type` (resolved), not `q.Type`, so
  a raw protocol cannot bypass it.
- `account.CheckVoteValues` vs dvote `results.AddVote`: rule for rule, never stricter (a vote the chain
  would count must still relay); negative values behave as `uint32(v)` does there.
- `api/process_vote.go:386` `parseRelayVote`: the check runs only for a question (not legacy), only on
  a plaintext package; one bad vote fails the whole batch before anything is enqueued.

## Task order and parallelism
| Task | Depends on | Repo/files | May run in parallel with |
|---|---|---|---|
| 1 | — | account/ballot.go, account/ballot_test.go, account/process.go | 2 (disjoint files) |
| 2 | — | api/processes.go, api/processes_test.go, db/types.go, docs/swagger.yaml | 1 |
| 3 | 1, 2 | account/ballot.go, account/ballot_test.go, api/process_vote.go, api/process_vote_test.go, docs/swagger.yaml | — |

## Tasks

### Task 1: match a vote that selected any open choice
Model: standard   Repo: saas-backend   Files: account/ballot.go, account/ballot_test.go, account/process.go
Goal: criterion 3.

Step 1: failing test — add to `TestOpenChoiceMatcher` (`account/ballot_test.go`):
```go
	c.Run("multichoice matches any of several open choices", func(c *qt.C) {
		choices := []db.Choice{
			{Value: 0},
			{Value: 1, OpenValue: true},
			{Value: 2, OpenValue: true},
		}
		match := OpenChoiceMatcher(db.VotingTypeMultiChoice, choices)
		c.Assert(match, qt.Not(qt.IsNil))
		c.Assert(match([]int{0, 1, 0}), qt.IsTrue)  // first open choice
		c.Assert(match([]int{0, 0, 1}), qt.IsTrue)  // second open choice
		c.Assert(match([]int{0, 1, 1}), qt.IsTrue)  // both: still one memo per vote
		c.Assert(match([]int{1, 0, 0}), qt.IsFalse) // closed choice only
		c.Assert(match([]int{0, 0}), qt.IsFalse)    // second open index past the end
	})
```
Run: `go test -run TestOpenChoiceMatcher ./account/` → Expected: FAIL on `match([]int{0, 0, 1})`.

Step 2: implement — collect every open index and match any of them, for every layout (the
validator still limits singlechoice/cumulative to one, but the matcher need not depend on it):
```go
func OpenChoiceMatcher(qType string, choices []db.Choice) func(votes []int) bool {
	var open []int
	for i := range choices {
		if choices[i].OpenValue {
			open = append(open, i)
		}
	}
	if len(open) == 0 {
		return nil
	}
	// selected reports whether the vote marked any open choice, given the field test for one index
	anyOpen := func(votes []int, selected func(i int) bool) bool {
		return slices.ContainsFunc(open, func(i int) bool { return i < len(votes) && selected(i) })
	}
	switch qType {
	case db.VotingTypeSingleChoice:
		return func(votes []int) bool {
			return len(votes) == 1 && slices.ContainsFunc(open, func(i int) bool {
				return votes[0] == int(choices[i].Value)
			})
		}
	case db.VotingTypeMultiChoice:
		return func(votes []int) bool { return anyOpen(votes, func(i int) bool { return votes[i] == 1 }) }
	case db.VotingTypeCumulative:
		return func(votes []int) bool { return anyOpen(votes, func(i int) bool { return votes[i] > 0 }) }
	default:
		return nil
	}
}
```
Update its godoc ("selected the question's open-value choice" → "selected any of the question's
open-value choices") and the `ElectionMemos` comment at `account/process.go:388` ("the open
choice" → "an open choice").
Run: `go test -run TestOpenChoiceMatcher ./account/` → Expected: `ok`.

Step 3: `git -c commit.gpgsign=false commit -m "feat(account): match memos against any open choice" -- account/ballot.go account/ballot_test.go account/process.go`

### Task 2: accept several open choices on multichoice
Model: standard   Repo: saas-backend   Files: api/processes.go, api/processes_test.go, db/types.go, docs/swagger.yaml
Goal: criteria 1, 2, 4.

Step 1: tests in `api/processes_test.go` (around line 317). Keep `twoOpen` (Questions[0] is
singlechoice → 400; fix its comment), and add:
```go
	// two openValue choices on cumulative -> 400 (only multichoice takes several)
	cumulativeTwoOpen := newVotingProcessRequest(orgAddress, ids)
	cumulativeTwoOpen.Questions[0].Type = db.VotingTypeCumulative
	cumulativeTwoOpen.Questions[0].TypeSetup = db.QuestionTypeSetup{Budget: 10, CostExponent: 1}
	cumulativeTwoOpen.Questions[0].Choices = twoOpen.Questions[0].Choices
	requestAndAssertError(errors.ErrInvalidData, t, http.MethodPost, adminToken, cumulativeTwoOpen, processesCreateEndpoint)

	// two openValue choices on multichoice -> accepted, one per written-in name
	multiTwoOpen := newVotingProcessRequest(orgAddress, ids)
	multiTwoOpen.Questions[1].Choices = twoOpen.Questions[0].Choices
	created := requestAndParse[apicommon.CreateVotingProcessResponse](
		t, http.MethodPost, adminToken, multiTwoOpen, processesCreateEndpoint)
	c.Assert(created.ProcessID, qt.Not(qt.Equals), "")
```
(Pick a variable name that does not shadow an existing `created` in that test.)

Step 2: implement in `buildQuestions` (`api/processes.go:262-283`):
```go
		// a multichoice voter marks one open choice per written-in name, so maxChoices bounds the
		// names on chain; the other layouts keep a single open choice per question.
		if open > 1 && shape.Type != db.VotingTypeMultiChoice {
			return nil, errors.ErrInvalidData.Withf(
				"question %d: only a multichoice question can have more than one openValue choice", i)
		}
		...
		if open > 0 {   // was: open == 1
```
Update godoc: `db.Choice.OpenValue` (`db/types.go:604`: "marks a choice that accepts a free-text
voter memo... several allowed on multichoice, at most one otherwise"), `QuestionResults.Memos`
(`db/types.go:1150`: "cast alongside an openValue choice"), `resolveQuestionMemos`
(`api/processes.go:1084`). Then `make swagger` (see AGENTS.md gotcha on `swag` PATH).
Run: `go build ./... && go vet ./api/` → Expected: no output. `./api` tests: CI only.

Step 3: `git -c commit.gpgsign=false commit -m "feat(processes): allow several open-value choices on multichoice questions" -- api/processes.go api/processes_test.go db/types.go docs/swagger.yaml`

### Task 3: reject an out-of-protocol plaintext vote at relay
Model: strong   Repo: saas-backend   Files: account/ballot.go, account/ballot_test.go, api/process_vote.go, api/process_vote_test.go, docs/swagger.yaml
Goal: criterion 5.

Step 1: failing unit test `TestCheckVoteValues` in `account/ballot_test.go`, table-driven, using the
multichoice protocol of 3 choices with `maxChoices` 2 (`BallotProtocolFromType`): `{1,1,0}` ok,
`{1,0}` ok (shorter than maxCount is accepted on chain), `{1,1,1}` error (cost 3 > 2), `{2,0,0}` error
(max value), `{1,0,0,0}` error (max count), `{-1,0,0}` error; ranked `{0,1,1}` error (unique); cumulative
budget 4 exponent 2 `{2,0,0}` ok, `{2,1,0}` error.
Run: `go test -run TestCheckVoteValues ./account/` → Expected: FAIL (undefined: CheckVoteValues).

Step 2: implement in `account/ballot.go`:
```go
// CheckVoteValues applies the checks the Vochain runs on a vote package only at tally (dvote
// results.AddVote), so a relay can refuse a vote the chain would mine and then silently drop.
// It must never be stricter than AddVote. A weight-based cost (CostFromWeight) is not checked.
func CheckVoteValues(bp *db.BallotProtocol, votes []int) error {
	if len(votes) > int(bp.MaxCount) {
		return fmt.Errorf("vote has %d values, the question takes at most %d", len(votes), bp.MaxCount)
	}
	if bp.UniqueValues {
		seen := make(map[int]bool, len(votes))
		for _, v := range votes {
			if seen[v] {
				return fmt.Errorf("vote repeats value %d", v)
			}
			seen[v] = true
		}
	}
	if bp.MaxValue > 0 {
		for _, v := range votes {
			if uint32(v) > bp.MaxValue { // uint32 as in AddVote, so a negative value overflows too
				return fmt.Errorf("vote value %d exceeds the maximum %d", v, bp.MaxValue)
			}
		}
	}
	if bp.MaxTotalCost > 0 && !bp.CostFromWeight {
		cost, maxCost := new(big.Int), new(big.Int).SetUint64(uint64(bp.MaxTotalCost))
		exp := new(big.Int).SetUint64(uint64(bp.CostExponent))
		for _, v := range votes {
			cost.Add(cost, new(big.Int).Exp(new(big.Int).SetUint64(uint64(v)), exp, nil))
		}
		if cost.Cmp(maxCost) > 0 {
			return fmt.Errorf("vote costs %s, the question allows at most %d", cost, bp.MaxTotalCost)
		}
	}
	return nil
}
```
(The implementer checks the real `db.BallotProtocol` field names at `db/types.go:751` and adapts.)

In `parseRelayVote`, keep the resolved `question` and, before returning, for a non-legacy target with
`len(vote.EncryptionKeyIndexes) == 0` and a non-nil `question.BallotProtocol`:
```go
		// the chain only checks the package at tally, dropping a bad vote after spending its nullifier
		pkg := &state.VotePackage{}
		if err := pkg.Decode(vote.VotePackage); err != nil {
			return nil, errors.Ptr(errors.ErrInvalidData.Withf("could not decode vote package: %v", err))
		}
		if err := account.CheckVoteValues(question.BallotProtocol, pkg.Votes); err != nil {
			return nil, errors.Ptr(errors.ErrInvalidData.WithErr(err))
		}
```
(An undecodable plaintext package is also dropped by the chain at tally, so rejecting it is not stricter.)
Add a `POST /votes` case to `api/process_vote_test.go` reusing its existing vote-building helpers: a
plaintext multichoice vote selecting `maxChoices+1` choices → 400 `ErrInvalidData` and no job created.
Update the `POST /votes` swag `@Description`/`@Failure 400` and run `make swagger`.
Run: `go test -run TestCheckVoteValues ./account/ && go build ./... && go vet ./api/` → Expected: `ok`, no output. `./api` tests: CI only.

Step 3: `git -c commit.gpgsign=false commit -m "feat(votes): reject a plaintext vote that breaks its ballot protocol at relay" -- account/ballot.go account/ballot_test.go api/process_vote.go api/process_vote_test.go docs/swagger.yaml`

## Merge and release
1. Local: `go test ./account/ ./db/`, `./scripts/check-qt-patterns.sh`, local golangci-lint
   `--new-from-rev=9c1056cb`. `./api` suite: CI.
2. One PR `feature/multichoice-multimemo → main`, `Closes #918`.
3. PR description records docs/SDK impact as pending: vocdoni.io (voting-processes and results
   pages, casting-votes page for the new 400 on `POST /votes`, `stage` branch) and integrator-sdk
   `@vocdoni/api-types` (`Choice.openValue` doc) / `@vocdoni/api-voting` (surface the 400). Suggest,
   don't open.
4. **Owner OK required before:** push; opening the PR.
