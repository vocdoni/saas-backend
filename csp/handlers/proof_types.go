package handlers

import (
	"fmt"
	"slices"

	"github.com/vocdoni/saas-backend/csp"
	"github.com/vocdoni/saas-backend/csp/signers/electionkey"
)

// requiredProofType is the ProofCA type a client must declare in proofTypes to be signed a ballot
// of election, or "" for a legacy question, which every client can vote.
func requiredProofType(election csp.Election) string {
	if required, ok := electionkey.ProofType(election.CensusOrigin); ok {
		return required.String()
	}
	return ""
}

// unsupportedProofType returns the proof type election needs when proofTypes lacks it, or "". An
// older client would build a legacy proof the chain rejects after the nonce is claimed or the
// address pinned, so the request is refused before signing.
func unsupportedProofType(proofTypes []string, election csp.Election) string {
	required := requiredProofType(election)
	if required == "" || slices.Contains(proofTypes, required) {
		return ""
	}
	return required
}

// proofTypeMessage is the public message of a proof_type_unsupported refusal.
func proofTypeMessage(required string) string {
	return fmt.Sprintf("this election needs %s proofs: upgrade the voting client and list %s in proofTypes",
		required, required)
}
