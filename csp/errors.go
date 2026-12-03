package csp

import (
	"fmt"

	"github.com/vocdoni/saas-backend/csp/signers/saltedkey"
)

var (
	// ErrNoUserID is returned when no user ID is provided.
	ErrNoUserID = fmt.Errorf("no user ID provided for the user")
	// ErrNoAnchorID is returned when no anchor ID is provided.
	ErrNoAnchorID = fmt.Errorf("no anchor ID provided")
	// ErrNoProcessID is returned when no process ID is provided.
	ErrNoProcessID = fmt.Errorf("no process ID provided")
	// ErrTooManyAttempts is returned when no more verification attempts are
	// available for an authentication token (e.g. challenge code retries).
	ErrTooManyAttempts = fmt.Errorf("too many verification attempts")
	// ErrTokenExpired is returned when the authentication token has expired.
	ErrTokenExpired = fmt.Errorf("authentication token has expired")
	// ErrUserUnknown is returned if the userID is not found in the database.
	ErrUserUnknown = fmt.Errorf("user is unknown")
	// ErrUserAlreadyVerified is returned if the user is already verified when
	// trying to verify it.
	ErrUserAlreadyVerified = fmt.Errorf("user is already verified")
	// ErrUserNotBelongsToProcess is returned if the user does not has
	// participation rights.
	ErrUserNotBelongsToProcess = fmt.Errorf("user does not belong to process")
	// ErrInvalidAuthToken is returned if the authtoken does not match with the
	// process.
	ErrInvalidAuthToken = fmt.Errorf("invalid authentication token")
	// ErrInvalidSolution is returned if the solution does not meet the
	// requirements.
	ErrInvalidSolution = fmt.Errorf("invalid solution")
	// ErrChallengeCodeFailure is returned when the challenge code does not
	// match.
	ErrChallengeCodeFailure = fmt.Errorf("challenge code do not match")
	// ErrStorageFailure is returned when the storage service fails.
	ErrStorageFailure = fmt.Errorf("storage service failure")
	// ErrNotificationFailure is returned when the notification service fails.
	ErrNotificationFailure = fmt.Errorf("notification service failure")
	// ErrInvalidSignerType is returned when the signer type is invalid.
	ErrInvalidSignerType = fmt.Errorf("invalid signer type")
	// ErrAuthTokenNotVerified is returned when the token is not verified.
	ErrAuthTokenNotVerified = fmt.Errorf("the token is not verified")
	// ErrProcessAlreadyConsumed is returned when the user is already
	// identified in the process.
	ErrProcessAlreadyConsumed = fmt.Errorf("the user is already identified in the process")
	// ErrAddressMismatch is returned when a signature is requested for a different address
	// than the one the election was first consumed with (the slot is pinned to it).
	ErrAddressMismatch = fmt.Errorf("the election was already signed for a different address")
	// ErrProcessAlreadyVoted is returned when the user has already voted in
	// the process.
	ErrProcessAlreadyVoted = fmt.Errorf("the user has already voted in the process")
	// ErrPrepareSignature is returned when the signature preparation fails.
	ErrPrepareSignature = fmt.Errorf("error preparing the signature")
	// ErrSign is returned when the signature fails.
	ErrSign = fmt.Errorf("error signing the message")
	// ErrUserAlreadySigning is returned when the user is already signing and
	// is not expected to be.
	ErrUserAlreadySigning = fmt.Errorf("the user is already signing")
	// ErrUserIsNotAlreadySigning is returned when the user is not signing and
	// is expected to be.
	ErrUserIsNotAlreadySigning = fmt.Errorf("the user is not signing")
	// ErrInvalidSalt is returned when the salt is invalid.
	ErrInvalidSalt = fmt.Errorf("invalid salt, length must be %d bytes", saltedkey.SaltSize)
	// ErrBlindRequestNotFound is returned when a blind signature (round 2) is requested for an
	// election that has no round-1 blind point issued for this user.
	ErrBlindRequestNotFound = fmt.Errorf("no blind signature request in progress for this election")
	// ErrInvalidBlindedMessage is returned when the client-supplied blinded message is not a valid
	// blind-signature input (zero, not below the curve order, or not 32 bytes). It is a client
	// input error checked before the nonce is claimed, so the round-1 nonce stays armed for a retry.
	ErrInvalidBlindedMessage = fmt.Errorf("invalid blinded message")
	// ErrInvalidWeight is returned on a per-election (V3) origin when the weight cannot be signed
	// (zero, or wider than 32 bytes). It is checked before any nonce is armed or signing slot is
	// consumed, so the voter keeps their signature.
	ErrInvalidWeight = fmt.Errorf("invalid weight for a per-election signature")
	// ErrElectionMisconfigured is returned when a question's stored census origin, question id or
	// census root cannot be signed for. It is checked before any state change and no retry fixes it.
	ErrElectionMisconfigured = fmt.Errorf("the election cannot be signed with its stored census configuration")
)
