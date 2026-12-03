package handlers

//revive:disable:max-public-structs

import (
	"time"

	"github.com/vocdoni/saas-backend/internal"
)

// AuthRequest defines the payload for the authentication request. It includes
// the participant ID, the email, the phone, and the password. Not all
// fields are required for all types of authentication, for example, the
// password is required for password-based authentication, but not for OTP
// authentication. For OTP authentication, the email or phone is required.
type AuthRequest struct {
	Name         string `json:"name"`
	Surname      string `json:"surname"`
	MemberNumber string `json:"memberNumber"`
	NationalID   string `json:"nationalId"`
	BirthDate    string `json:"birthDate"`
	Email        string `json:"email"`
	Phone        string `json:"phone"`
	// Password is the member password as its client hash, 64 lowercase hex characters:
	// lowercase_hex(SHA-256(UTF-8("vocdoni-member-password:" + org address as 0x + 40 lowercase hex +
	// ":" + trim(password).normalize("NFC")))), as in apicommon.OrgMember.Password. Only read when the
	// census auth fields include "password".
	Password string `json:"password,omitempty"`
	// CertCode is the single-use code the certificate gateway returned to the voting page, for a
	// census with certAuth (43 base64url characters). It replaces every typed login field.
	CertCode string `json:"certCode,omitempty"`
	// CodeVerifier is the PKCE verifier (43 to 128 base64url characters) whose
	// base64url(sha256(...)) the voting page sent to the certificate gateway as codeChallenge.
	CodeVerifier string `json:"codeVerifier,omitempty"`
}

// AuthResendRequest defines the payload for the 2FA resend request.
type AuthResendRequest struct {
	AuthToken internal.HexBytes `json:"authToken" swaggertype:"string" format:"hex" example:"deadbeef"`
	Email     string            `json:"email"`
	Phone     string            `json:"phone"`
}

// AuthResponse defines the payload for the authentication response, including
// the authToken and the signature. It is used during the authentication
// process for both steps: the challenge request and the challenge validation.
type AuthResponse struct {
	AuthToken internal.HexBytes `json:"authToken,omitempty" swaggertype:"string" format:"hex" example:"deadbeef"`
	Signature internal.HexBytes `json:"signature,omitempty" swaggertype:"string" format:"hex" example:"deadbeef"`
	Weight    internal.HexBytes `json:"weight,omitempty" swaggertype:"string" format:"hex" example:"2a"`
	// VoterRef identifies the voter of a certificate census on the process, the same on every login:
	// lowercase hex of an HMAC-SHA256, keyed from the service secret, of
	// "vocdoni-voter-ref:" + process id + ":" + member id. Step 0 only.
	VoterRef string `json:"voterRef,omitempty"`
	// ProofType is the ProofCA.Type name of the proof to build with Signature (ECDSA or
	// ECDSA_PIDSALTED). Set with Signature.
	ProofType string `json:"proofType,omitempty" example:"ECDSA"`
}

// AuthRequest defines the payload for finishing the authentication process.
// It includes the auth token to verify and the solution to the challenge in
// the authData field.
type AuthChallengeRequest struct {
	AuthToken internal.HexBytes `json:"authToken,omitempty" swaggertype:"string" format:"hex" example:"deadbeef"`
	AuthData  []string          `json:"authData,omitempty"` // reserved for the auth handler
}

// SignRequest defines the payload for the signature request. It includes the
// tokenR, the authToken, the payload to sign, and the processID (election ID)
// if applicable. Not all fields are required for all types of signatures.
type SignRequest struct {
	TokenR    internal.HexBytes `json:"tokenR" swaggertype:"string" format:"hex" example:"deadbeef"`
	AuthToken internal.HexBytes `json:"authToken" swaggertype:"string" format:"hex" example:"deadbeef"`
	Payload   string            `json:"payload,omitempty"`
	ProcessID internal.HexBytes `json:"electionId,omitempty" swaggertype:"string" format:"hex" example:"deadbeef"`
	// ProofTypes lists the ProofCA types the client can build. A question on a per-election census
	// origin is signed only when its type is listed: ECDSA for OFF_CHAIN_CA_V3_ECDSA, ECDSA_BLIND for
	// OFF_CHAIN_CA_V3_BLIND. Legacy questions need none.
	ProofTypes []string `json:"proofTypes,omitempty" enums:"ECDSA,ECDSA_PIDSALTED,ECDSA_BLIND,ECDSA_BLIND_PIDSALTED"`
}

// SignBatchRequest is the batch form of SignRequest: one auth token and one ballot per
// question of a voting process, signed in a single call. It follows the /processes naming
// (upstreamId, address) rather than SignRequest's legacy electionId/payload.
type SignBatchRequest struct {
	AuthToken internal.HexBytes `json:"authToken" swaggertype:"string" format:"hex" example:"deadbeef"`
	Ballots   []SignBatchBallot `json:"ballots"`
	// ProofTypes lists the ProofCA types the client can build. A question on a per-election census
	// origin is signed only when its type is listed: ECDSA for OFF_CHAIN_CA_V3_ECDSA, ECDSA_BLIND for
	// OFF_CHAIN_CA_V3_BLIND. Legacy questions need none.
	ProofTypes []string `json:"proofTypes,omitempty" enums:"ECDSA,ECDSA_PIDSALTED,ECDSA_BLIND,ECDSA_BLIND_PIDSALTED"`
}

// SignBatchBallot is one ballot of a SignBatchRequest: the question's on-chain election id
// and the voter address to sign for it.
type SignBatchBallot struct {
	UpstreamID internal.HexBytes `json:"upstreamId" swaggertype:"string" format:"hex" example:"deadbeef"`
	Address    internal.HexBytes `json:"address" swaggertype:"string" format:"hex" example:"deadbeef"`
}

// SignBatchResponse holds one result per requested ballot, in request order.
type SignBatchResponse struct {
	Signatures []SignBatchResult `json:"signatures"`
}

// SignBatchResult is one ballot's outcome: the signature and the weight it was signed with, or
// the reason that election could not be signed. On failure, Code is a stable machine-readable
// reason — one of the signCode* constants in processes.go, which are the source of truth — and
// Error is a sanitized message, never the raw signer detail, which is logged server-side.
// Exactly one of Signature and Code is set.
type SignBatchResult struct {
	UpstreamID internal.HexBytes `json:"upstreamId" swaggertype:"string" format:"hex" example:"deadbeef"`
	Signature  internal.HexBytes `json:"signature,omitempty" swaggertype:"string" format:"hex" example:"deadbeef"`
	Weight     internal.HexBytes `json:"weight,omitempty" swaggertype:"string" format:"hex" example:"2a"`
	// ProofType is the ProofCA.Type name of the proof to build with Signature: ECDSA,
	// ECDSA_PIDSALTED, ECDSA_BLIND or ECDSA_BLIND_PIDSALTED. Set with Signature.
	ProofType string `json:"proofType,omitempty" example:"ECDSA_BLIND"`
	// WeightKey and WeightCertificate are set on a blind signature of an OFF_CHAIN_CA_V3_BLIND
	// election: the compressed public key that blind-signed the ballot, and the 65-byte certificate
	// of that key for this election and weight. The client puts both in ProofCA.weightCertificate.
	WeightKey         internal.HexBytes `json:"weightKey,omitempty" swaggertype:"string" format:"hex" example:"02a1b2"`
	WeightCertificate internal.HexBytes `json:"weightCertificate,omitempty" swaggertype:"string" format:"hex" example:"deadbeef"`
	Code              string            `json:"code,omitempty"`
	Error             string            `json:"error,omitempty"`
}

// BlindPointRequest is round 1 of the blind (anonymous) signing flow of a voting process: for each
// named on-chain election the CSP returns a fresh blind point R the client uses to blind its CA
// bundle before round 2. One verified auth token covers every election of the process.
type BlindPointRequest struct {
	AuthToken internal.HexBytes   `json:"authToken" swaggertype:"string" format:"hex" example:"deadbeef"`
	Elections []internal.HexBytes `json:"electionIds" swaggertype:"array,string" format:"hex" example:"deadbeef"`
	// ProofTypes lists the ProofCA types the client can build. A question on a per-election census
	// origin is signed only when its type is listed: ECDSA for OFF_CHAIN_CA_V3_ECDSA, ECDSA_BLIND for
	// OFF_CHAIN_CA_V3_BLIND. Legacy questions need none.
	ProofTypes []string `json:"proofTypes,omitempty" enums:"ECDSA,ECDSA_PIDSALTED,ECDSA_BLIND,ECDSA_BLIND_PIDSALTED"`
}

// BlindPointResponse holds one blind point per requested election, in request order.
type BlindPointResponse struct {
	Points []BlindPointResult `json:"points"`
}

// BlindPointResult is one election's round-1 outcome: the blind point R (compressed, 33 bytes) and
// the CSP-authorized weight the client must carry in its CA bundle, or a stable code plus message
// when the point could not be issued (same signCode* vocabulary as signing). Exactly one of TokenR
// and Code is set.
type BlindPointResult struct {
	UpstreamID internal.HexBytes `json:"upstreamId" swaggertype:"string" format:"hex" example:"deadbeef"`
	TokenR     internal.HexBytes `json:"tokenR,omitempty" swaggertype:"string" format:"hex" example:"deadbeef"`
	Weight     internal.HexBytes `json:"weight,omitempty" swaggertype:"string" format:"hex" example:"2a"`
	Code       string            `json:"code,omitempty"`
	Error      string            `json:"error,omitempty"`
}

// BlindSignRequest is round 2 of the blind signing flow: for each election the client sends the
// blinded CA-bundle hash (blinded with the round-1 R). The voter address is never sent — that is
// what keeps the ballot unlinkable — so the CSP blind-signs bytes it cannot read.
type BlindSignRequest struct {
	AuthToken internal.HexBytes `json:"authToken" swaggertype:"string" format:"hex" example:"deadbeef"`
	Ballots   []BlindSignBallot `json:"ballots"`
	// ProofTypes lists the ProofCA types the client can build. A question on a per-election census
	// origin is signed only when its type is listed: ECDSA for OFF_CHAIN_CA_V3_ECDSA, ECDSA_BLIND for
	// OFF_CHAIN_CA_V3_BLIND. Legacy questions need none.
	ProofTypes []string `json:"proofTypes,omitempty" enums:"ECDSA,ECDSA_PIDSALTED,ECDSA_BLIND,ECDSA_BLIND_PIDSALTED"`
}

// BlindSignBallot is one ballot of a BlindSignRequest: the on-chain election id and the blinded
// message to blind-sign for it.
type BlindSignBallot struct {
	UpstreamID     internal.HexBytes `json:"upstreamId" swaggertype:"string" format:"hex" example:"deadbeef"`
	BlindedMessage internal.HexBytes `json:"blindedMessage" swaggertype:"string" format:"hex" example:"deadbeef"`
}

// BlindSignResponse holds one result per requested ballot, in request order. Each entry carries the
// raw blind-signature scalar (the client unblinds it into the final ProofCA signature) or a stable
// code plus message; it reuses SignBatchResult, the same shape as the ECDSA sign-batch.
type BlindSignResponse struct {
	Signatures []SignBatchResult `json:"signatures"`
}

// UserWeightRequest defines the payload for the request to get the
// weight of a user for a given process. It includes the authToken to query
// the information.
type UserWeightRequest struct {
	AuthToken internal.HexBytes `json:"authToken" swaggertype:"string" format:"hex" example:"deadbeef"`
}

// UserWeightResponse defines the payload for the response to the
// request to get the weight of a user for a given process. It includes
// the weight of the user.
type UserWeightResponse struct {
	Weight internal.HexBytes `json:"weight,omitempty" swaggertype:"string" format:"hex" example:"2a"`
}

// CheckMembershipRequest defines the payload for the request to check whether
// the user behind a CSP auth token belongs to a process's census. The user is
// identified solely by the authToken; the optional electionId (process ID)
// scopes the hasVoted result to that process.
type CheckMembershipRequest struct {
	AuthToken internal.HexBytes `json:"authToken" swaggertype:"string" format:"hex" example:"deadbeef"`
	ProcessID internal.HexBytes `json:"electionId,omitempty" swaggertype:"string" format:"hex" example:"deadbeef"`
}

// ProcessCheckResponse is the voter status/eligibility response of the new /processes
// flow. BelongsToProcess reports whether the token's member is in the process census;
// Weight is the member weight; Questions carries per-question eligibility and vote status.
type ProcessCheckResponse struct {
	BelongsToProcess bool                    `json:"belongsToProcess"`
	Weight           internal.HexBytes       `json:"weight,omitempty" swaggertype:"string" format:"hex" example:"2a"`
	Questions        []ProcessQuestionStatus `json:"questions"`
}

// ProcessQuestionStatus is the per-question voter status within a ProcessCheckResponse.
// HasSigned is true once the CSP signed the voter's ballot for the question; the vote may still
// not be on chain, and in an anonymous (blind) census it is the only signal the backend has.
// HasVoted is true only when the vote is on chain; it is always false in a blind census, where
// the CSP never learns the voting address.
type ProcessQuestionStatus struct {
	QuestionID string            `json:"questionId"`
	UpstreamID internal.HexBytes `json:"upstreamId,omitempty" swaggertype:"string" format:"hex" example:"deadbeef"`
	// CanVote means eligible: in the census, in the question's eligibility list, and the process
	// has not ended. It ignores pause, start date, weight and signature budget. When it is false,
	// Reason is not_in_census, not_eligible or closed.
	CanVote bool `json:"canVote"`
	// VotableNow is true when a sign request for this question, made now with this token, would
	// pass every authorization check the CSP runs; Reason says why not otherwise.
	VotableNow bool `json:"votableNow"`
	// Reason is set only when VotableNow is false; the first matching value wins, permanent before temporary.
	// paused covers an unknown status; closed covers a process past its end. unavailable means anonymous voting
	// is temporarily off on this server; signature_limit_reached means the voter has no signature left (one for a blind census).
	Reason    VoteReason `json:"reason,omitempty"`
	HasSigned bool       `json:"hasSigned"`
	HasVoted  bool       `json:"hasVoted"`
}

// VoteReason says why a question cannot be voted right now.
type VoteReason string

const (
	// VoteReasonNotInCensus means the voter is not in the process census.
	VoteReasonNotInCensus VoteReason = "not_in_census"
	// VoteReasonNotEligible means the question's eligibility list excludes the voter.
	VoteReasonNotEligible VoteReason = "not_eligible"
	// VoteReasonZeroWeight means the voter's weight in a weighted census is zero.
	VoteReasonZeroWeight VoteReason = "zero_weight"
	// VoteReasonNotPublished means the question is not on chain yet.
	VoteReasonNotPublished VoteReason = "not_published"
	// VoteReasonCanceled means the question was canceled.
	VoteReasonCanceled VoteReason = "canceled"
	// VoteReasonClosed means the question ended or the process is past its end.
	VoteReasonClosed VoteReason = "closed"
	// VoteReasonSignatureLimitReached means the voter spent the question's signature budget.
	VoteReasonSignatureLimitReached VoteReason = "signature_limit_reached"
	// VoteReasonNotStarted means the process has not started yet.
	VoteReasonNotStarted VoteReason = "not_started"
	// VoteReasonPaused means the question is not open (paused).
	VoteReasonPaused VoteReason = "paused"
	// VoteReasonUnavailable means anonymous voting is temporarily switched off on this server.
	VoteReasonUnavailable VoteReason = "unavailable"
	// VoteReasonUnknownElection means the ballot names no election of this process. Sign refusals only; /check never returns it.
	VoteReasonUnknownElection VoteReason = "unknown_election"
)

// SignRefusal is one ballot refused by a sign request's authorization pass.
type SignRefusal struct {
	Index      int               `json:"index"`
	UpstreamID internal.HexBytes `json:"upstreamId" swaggertype:"string" format:"hex" example:"deadbeef"`
	Reason     VoteReason        `json:"reason"`
}

// SignRefusalData is the data of a refused sign request: Reason for a whole-request refusal,
// Ballots for refused ballots, never both.
type SignRefusalData struct {
	Reason  VoteReason    `json:"reason,omitempty"`
	Ballots []SignRefusal `json:"ballots,omitempty"`
}

// ConsumedAddressRequest defines the payload for the request to get the
// if a token was used and which address was used. It includes the
// authToken to query the information.
type ConsumedAddressRequest struct {
	AuthToken internal.HexBytes `json:"authToken" swaggertype:"string" format:"hex" example:"deadbeef"`
}

// QuestionConsumedAddress is one question's consumed voting info for a voter: the address that
// consumed that question's election, its nullifier, and when. Only questions the voter has voted
// are included.
type QuestionConsumedAddress struct {
	QuestionID string            `json:"questionId"`
	UpstreamID internal.HexBytes `json:"upstreamId" swaggertype:"string" format:"hex" example:"deadbeef"`
	// Address and Nullifier are omitted for a blind (anonymous) census: the CSP never learns the
	// voter address, so it reports neither — the voter derives its own nullifier from its address.
	Address   internal.HexBytes `json:"address,omitempty" swaggertype:"string" format:"hex" example:"deadbeef"`
	Nullifier internal.HexBytes `json:"nullifier,omitempty" swaggertype:"string" format:"hex" example:"deadbeef"`
	At        time.Time         `json:"at"`
}

// ProcessSignInfoResponse is the per-question consumed-address view for a voter across a voting
// process (the /processes replacement of the single-election ConsumedAddressResponse).
type ProcessSignInfoResponse struct {
	Consumed []QuestionConsumedAddress `json:"consumed"`
}
