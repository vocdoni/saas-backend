// Package errors provides custom error types and definitions for the application.
//
//nolint:lll
package errors

import (
	"fmt"
	"net/http"
)

// The custom Error type satisfies the error interface.
// Error() returns a human-readable description of the error.
//
// Error codes in the 40001-49999 range are the user's fault,
// and they return HTTP Status 400 or 404 (or even 204), whatever is most appropriate.
//
// Error codes 50001-59999 are the server's fault
// and they return HTTP Status 500 or 503, or something else if appropriate.
//
// The initial list of errors were more or less grouped by topic, but the list grows with time in a random fashion.
// NEVER change any of the current error codes, only append new errors after the current last 4XXX or 5XXX
// If you notice there's a gap (say, error code 4010, 4011 and 4013 exist, 4012 is missing) DON'T fill in the gap,
// that code was used in the past for some error (not anymore) and shouldn't be reused.
// There's no correlation between Code and HTTP Status,
// for example the fact that Code 4045 returns HTTP Status 404 Not Found is just a coincidence
//
// Do note that HTTPstatus 204 No Content implies the response body will be empty,
// so the Code and Message will actually be discarded, never sent to the client
var (
	// Authentication errors (401)
	ErrUnauthorized                          = Error{Code: 40001, HTTPstatus: http.StatusUnauthorized, Err: fmt.Errorf("authentication required"), LogLevel: "info"}
	ErrNonOauthAccount                       = Error{Code: 40101, HTTPstatus: http.StatusUnauthorized, Err: fmt.Errorf("account is not registered using OAuth"), LogLevel: "info"}
	ErrUserNoVerified                        = Error{Code: 40014, HTTPstatus: http.StatusUnauthorized, Err: fmt.Errorf("account email not verified"), LogLevel: "info"}
	ErrVerificationCodeExpired               = Error{Code: 40016, HTTPstatus: http.StatusUnauthorized, Err: fmt.Errorf("verification code has expired"), LogLevel: "info"}
	ErrInvitationExpired                     = Error{Code: 40019, HTTPstatus: http.StatusBadRequest, Err: fmt.Errorf("invitation code has expired"), LogLevel: "info"}
	ErrInvalidLoginCredentials               = Error{Code: 40102, HTTPstatus: http.StatusUnauthorized, Err: fmt.Errorf("invalid login credentials"), LogLevel: "info"}
	ErrAttemptCoolDownTime                   = Error{Code: 40103, HTTPstatus: http.StatusUnauthorized, Err: fmt.Errorf("attempt cooldown time not reached"), LogLevel: "info"}
	ErrInvalidOAuthProvider                  = Error{Code: 40039, HTTPstatus: http.StatusBadRequest, Err: fmt.Errorf("invalid or unsupported OAuth provider"), LogLevel: "info"}
	ErrOAuthUserCannotUsePasswordRecovery    = Error{Code: 40040, HTTPstatus: http.StatusBadRequest, Err: fmt.Errorf("OAuth users cannot use password recovery"), LogLevel: "info"}
	ErrCannotUnlinkLastAuthMethod            = Error{Code: 40041, HTTPstatus: http.StatusBadRequest, Err: fmt.Errorf("cannot unlink last authentication method"), LogLevel: "info"}
	ErrProviderAlreadyLinkedToThisAccount    = Error{Code: 40042, HTTPstatus: http.StatusBadRequest, Err: fmt.Errorf("OAuth provider already linked to this account"), LogLevel: "info"}
	ErrProviderNotLinked                     = Error{Code: 40043, HTTPstatus: http.StatusBadRequest, Err: fmt.Errorf("OAuth provider not linked to this account"), LogLevel: "info"}
	ErrProviderAlreadyLinkedToAnotherAccount = Error{Code: 40044, HTTPstatus: http.StatusBadRequest, Err: fmt.Errorf("OAuth provider already linked to another account"), LogLevel: "info"}
	ErrUserAlreadyHasPassword                = Error{Code: 40045, HTTPstatus: http.StatusConflict, Err: fmt.Errorf("user already has a password"), LogLevel: "info"}

	// Validation errors (400)
	ErrEmailMalformed          = Error{Code: 40002, HTTPstatus: http.StatusBadRequest, Err: fmt.Errorf("invalid email format")}
	ErrPasswordTooShort        = Error{Code: 40003, HTTPstatus: http.StatusBadRequest, Err: fmt.Errorf("password must be at least 8 characters")}
	ErrMalformedBody           = Error{Code: 40004, HTTPstatus: http.StatusBadRequest, Err: fmt.Errorf("invalid JSON request body")}
	ErrInvalidUserData         = Error{Code: 40005, HTTPstatus: http.StatusBadRequest, Err: fmt.Errorf("invalid user information provided")}
	ErrMalformedURLParam       = Error{Code: 40010, HTTPstatus: http.StatusBadRequest, Err: fmt.Errorf("invalid URL parameter")}
	ErrNoOrganizationProvided  = Error{Code: 40011, HTTPstatus: http.StatusBadRequest, Err: fmt.Errorf("organization address is required")}
	ErrInvalidOrganizationData = Error{Code: 40013, HTTPstatus: http.StatusBadRequest, Err: fmt.Errorf("invalid organization information provided")}
	ErrUserAlreadyVerified     = Error{Code: 40015, HTTPstatus: http.StatusBadRequest, Err: fmt.Errorf("user account is already verified")}
	ErrVerificationMaxAttempts = Error{Code: 40017, HTTPstatus: http.StatusBadRequest, Err: fmt.Errorf("verification max attempts reached")}
	ErrStorageInvalidObject    = Error{Code: 40024, HTTPstatus: http.StatusBadRequest, Err: fmt.Errorf("invalid storage object or parameters")}
	ErrNotSupported            = Error{Code: 40025, HTTPstatus: http.StatusBadRequest, Err: fmt.Errorf("feature not supported")}
	ErrInvalidData             = Error{Code: 40037, HTTPstatus: http.StatusBadRequest, Err: fmt.Errorf("invalid data provided")}
	ErrInvalidCensusData       = Error{Code: 40030, HTTPstatus: http.StatusBadRequest, Err: fmt.Errorf("invalid census data provided")}

	// Transaction errors (400)
	ErrCouldNotSignTransaction = Error{Code: 40006, HTTPstatus: http.StatusBadRequest, Err: fmt.Errorf("transaction signing failed")}
	ErrInvalidTxFormat         = Error{Code: 40007, HTTPstatus: http.StatusBadRequest, Err: fmt.Errorf("invalid transaction format")}
	ErrTxTypeNotAllowed        = Error{Code: 40008, HTTPstatus: http.StatusBadRequest, Err: fmt.Errorf("transaction type not allowed")}

	// Not found errors (404)
	ErrOrganizationNotFound      = Error{Code: 40009, HTTPstatus: http.StatusNotFound, Err: fmt.Errorf("organization not found")}
	ErrNoOrganizations           = Error{Code: 40012, HTTPstatus: http.StatusNotFound, Err: fmt.Errorf("user has no organizations")}
	ErrUserNotFound              = Error{Code: 40018, HTTPstatus: http.StatusNotFound, Err: fmt.Errorf("user not found")}
	ErrJobNotFound               = Error{Code: 40026, HTTPstatus: http.StatusNotFound, Err: fmt.Errorf("job not found")}
	ErrCensusNotFound            = Error{Code: 40027, HTTPstatus: http.StatusNotFound, Err: fmt.Errorf("census not found")}
	ErrCensusParticipantNotFound = Error{Code: 40029, HTTPstatus: http.StatusNotFound, Err: fmt.Errorf("census participant not found")}
	ErrProcessNotFound           = Error{Code: 40038, HTTPstatus: http.StatusNotFound, Err: fmt.Errorf("process not found")}

	// Conflict errors (409)
	ErrDuplicateConflict           = Error{Code: 40901, HTTPstatus: http.StatusConflict, Err: fmt.Errorf("resource already exists")}
	ErrUpdateWouldCreateDuplicates = Error{Code: 40902, HTTPstatus: http.StatusConflict, Err: fmt.Errorf("update would create duplicates")}
	ErrPublishInProgress           = Error{Code: 40903, HTTPstatus: http.StatusConflict, Err: fmt.Errorf("process publish already in progress")}
	// ErrProcessPartiallyPublished refuses draft edits/deletes of a process some of whose
	// questions already mined on-chain elections: publish it again to finish, instead.
	ErrProcessPartiallyPublished = Error{Code: 40904, HTTPstatus: http.StatusConflict, Err: fmt.Errorf("process is partially published: some questions already have on-chain elections")}
	// ErrQuestionChangePending refuses a change of a question whose previous change is not mined yet:
	// the chain checks a change against the mined state, so it cannot be sent behind it.
	ErrQuestionChangePending = Error{Code: 40905, HTTPstatus: http.StatusConflict, Err: fmt.Errorf("a change of this question is being confirmed, retry in a few seconds"), LogLevel: "info"}
	// ErrVoteMetadataChanged: a relayed vote attests a metadata hash other than the one the election
	// currently commits to, so the voter was shown a different ballot than the one on chain (which
	// would reject the vote). The client must reload the process and cast the vote again.
	ErrVoteMetadataChanged = Error{Code: 40906, HTTPstatus: http.StatusConflict, Err: fmt.Errorf("ballot metadata changed, reload the process and vote again"), LogLevel: "info"}
	// ErrMetadataUpdateInProgress: a metadata edit of the process is still being put on chain; poll
	// its job and edit again once it finishes.
	ErrMetadataUpdateInProgress = Error{Code: 40907, HTTPstatus: http.StatusConflict, Err: fmt.Errorf("process metadata update already in progress"), LogLevel: "info"}
	// ErrMetadataNotEditable: the published process does not commit its metadata hash (the chain
	// requires one on every update), or an election the edit would change is not READY or PAUSED.
	ErrMetadataNotEditable = Error{Code: 40908, HTTPstatus: http.StatusConflict, Err: fmt.Errorf("election metadata cannot change: the process does not commit its metadata hash, or the election is not ready or paused"), LogLevel: "info"}

	// TODO: most of theses errors should be unauthorized
	// Subscription errors (400). Codes 40020-40023 and 40180 (subscription and plan errors) are retired: do not reuse them.
	ErrMaxDraftsReached                 = Error{Code: 40031, HTTPstatus: http.StatusBadRequest, Err: fmt.Errorf("max drafts reached")}
	ErrUserHasNoAdminRole               = Error{Code: 40032, HTTPstatus: http.StatusUnauthorized, Err: fmt.Errorf("user does not have admin role")}
	ErrMaxOrganizationsReached          = Error{Code: 40048, HTTPstatus: http.StatusBadRequest, Err: fmt.Errorf("user has reached maximum number of organizations")}
	ErrExceedsOrganizationMembersLimit  = Error{Code: 40145, HTTPstatus: http.StatusUnauthorized, Err: fmt.Errorf("operation would exceed organization members limit")}
	ErrAutoGroupCannotBeDeleted         = Error{Code: 40150, HTTPstatus: http.StatusForbidden, Err: fmt.Errorf("the \"All members\" group is auto-generated and cannot be deleted")}
	ErrAutoGroupMembersCannotBeModified = Error{Code: 40151, HTTPstatus: http.StatusForbidden, Err: fmt.Errorf("membership of the auto-generated \"All members\" group cannot be manually modified")}
	ErrNotAnIntegrator                  = Error{Code: 40153, HTTPstatus: http.StatusForbidden, Err: fmt.Errorf("organization is not an integrator")}
	ErrOriginNotAllowed                 = Error{Code: 40199, HTTPstatus: http.StatusForbidden, Err: fmt.Errorf("requests must go through the public endpoint")}
	ErrInvalidAPIKey                    = Error{Code: 40156, HTTPstatus: http.StatusUnauthorized, Err: fmt.Errorf("invalid, revoked or expired API key"), LogLevel: "info"}
	ErrAPIKeyNotAllowed                 = Error{Code: 40157, HTTPstatus: http.StatusForbidden, Err: fmt.Errorf("API keys are not permitted for this endpoint"), LogLevel: "info"}
	ErrInsufficientAPIKeyScope          = Error{Code: 40158, HTTPstatus: http.StatusForbidden, Err: fmt.Errorf("API key lacks the required scope"), LogLevel: "info"}
	ErrInvalidAPIKeyScope               = Error{Code: 40159, HTTPstatus: http.StatusBadRequest, Err: fmt.Errorf("invalid API key scope")}
	ErrAPIKeyNotFound                   = Error{Code: 40160, HTTPstatus: http.StatusNotFound, Err: fmt.Errorf("API key not found")}
	ErrManagedOrgHasActiveElections     = Error{Code: 40161, HTTPstatus: http.StatusConflict, Err: fmt.Errorf("managed organization has active elections and cannot be deleted")}
	ErrVoteBatchEmpty                   = Error{Code: 40164, HTTPstatus: http.StatusBadRequest, Err: fmt.Errorf("vote batch is empty")}
	ErrVoteBatchTooLarge                = Error{Code: 40165, HTTPstatus: http.StatusBadRequest, Err: fmt.Errorf("vote batch is too large")}
	ErrVoteBatchMixedOrganizations      = Error{Code: 40166, HTTPstatus: http.StatusBadRequest, Err: fmt.Errorf("vote batch spans several organizations")}
	ErrRequestBodyTooLarge              = Error{Code: 40167, HTTPstatus: http.StatusRequestEntityTooLarge, Err: fmt.Errorf("request body is too large")}
	ErrStaleUpdate                      = Error{Code: 40171, HTTPstatus: http.StatusConflict, Err: fmt.Errorf("resource changed since it was read"), LogLevel: "info"}
	ErrProcessQuestionsMismatch         = Error{Code: 40172, HTTPstatus: http.StatusConflict, Err: fmt.Errorf("stored questions do not match the process"), LogLevel: "warn"}
	// ErrCensusMemberAlreadySignedFor carries the offending ids in data.signedMemberIds. The naming
	// is deliberate: the CSP records consumption when it issues the signature, not when the ballot
	// reaches the chain, so this means "already signed for" and must never be reported as "voted".
	ErrCensusMemberAlreadySignedFor = Error{Code: 40173, HTTPstatus: http.StatusConflict, Err: fmt.Errorf("member has already been signed for in an ongoing process")}
	// ErrIntegratorTopLevelOrgCannotOwnProcess: an integrator's own organization holds no
	// processes; it publishes through managed organizations, one of which may be its own.
	ErrIntegratorTopLevelOrgCannotOwnProcess = Error{Code: 40174, HTTPstatus: http.StatusForbidden, Err: fmt.Errorf("integrator top-level organizations cannot own elections; use a managed organization")}
	// ErrMaxWritersReached: the organization already has as many admins and managers (pending
	// invitations included) as it may hold.
	ErrMaxWritersReached = Error{Code: 40182, HTTPstatus: http.StatusBadRequest, Err: fmt.Errorf("max admin and manager users reached")}
	// ErrPaymentRequired: the organization's wallet does not cover the price; data carries the
	// quote, balanceCents and shortfallCents, which POST /processes/{processId}/checkout tops up.
	ErrPaymentRequired = Error{Code: 40178, HTTPstatus: http.StatusPaymentRequired, Err: fmt.Errorf("process publication requires payment")}
	// ErrInsufficientWalletBalance: the integrator wallet cannot cover a managed organization's
	// debit; data carries requiredCents and availableCents when the balance could be read.
	ErrInsufficientWalletBalance = Error{Code: 40175, HTTPstatus: http.StatusPaymentRequired, Err: fmt.Errorf("insufficient integrator wallet balance")}
	// ErrWalletInvoiceNotFound: the wallet has no such movement, or it is not a top-up, or the
	// top-up's invoice is not available yet (Stripe attaches it shortly after the payment).
	ErrWalletInvoiceNotFound = Error{Code: 40185, HTTPstatus: http.StatusNotFound, Err: fmt.Errorf("wallet movement not found or has no invoice"), LogLevel: "info"}
	// ErrManagedOrgHasNoWallet: a managed organization's processes are paid from its integrator's
	// wallet; it has none of its own and cannot top one up.
	ErrManagedOrgHasNoWallet = Error{Code: 40181, HTTPstatus: http.StatusForbidden, Err: fmt.Errorf("managed organizations have no wallet; their integrator pays")}
	// ErrManagedOrgSpendCapReached: the debit would take the managed organization past the spend
	// cap its integrator set; data carries capCents, spentCents and requiredCents.
	ErrManagedOrgSpendCapReached = Error{Code: 40183, HTTPstatus: http.StatusPaymentRequired, Err: fmt.Errorf("managed organization spend cap reached")}
	// ErrManagedOrgTopUpRequired: an integrator that never kept a top-up in its wallet already
	// manages its one organization; data carries managedOrgs and netTopUpCents.
	ErrManagedOrgTopUpRequired = Error{Code: 40184, HTTPstatus: http.StatusPaymentRequired, Err: fmt.Errorf("top up the integrator wallet to create more managed organizations")}
	// ErrQuoteRequired: the census is above the self-service limit; a custom quote is the only path.
	ErrQuoteRequired = Error{Code: 40176, HTTPstatus: http.StatusUnprocessableEntity, Err: fmt.Errorf("census size requires a custom quote, self-service checkout is unavailable")}
	// ErrPaymentSessionConflict: the process's payment is in a state the request cannot act on
	// (processing, completed, or changed while being read); retry once it settles.
	ErrPaymentSessionConflict = Error{Code: 40177, HTTPstatus: http.StatusConflict, Err: fmt.Errorf("a payment for this process is already processing or completed")}
	// ErrCheckoutSessionNotFound is the only answer for a checkout session the caller may not
	// read, whatever the reason (missing, not theirs), so session existence is never revealed.
	ErrCheckoutSessionNotFound = Error{Code: 40179, HTTPstatus: http.StatusNotFound, Err: fmt.Errorf("checkout session not found"), LogLevel: "info"}
	// ErrMediaUnavailable: an image of the process could not be imported into the object storage when
	// saving it (unreachable, not an image, too large), or is not a stored object when publishing.
	// The message names the field (when saving) and the URL.
	ErrMediaUnavailable = Error{Code: 40186, HTTPstatus: http.StatusUnprocessableEntity, Err: fmt.Errorf("process image could not be imported"), LogLevel: "info"}

	// CSP errors (408)
	ErrZeroWeightVoter = Error{Code: 40801, HTTPstatus: http.StatusUnauthorized, Err: fmt.Errorf("voter weight cannot be zero")}
	// ErrCSPAuthFailed is deliberately returned both when the login data matches no census
	// participant and when a participant was found but the contact data does not match, so a
	// caller cannot probe who belongs to a census or which contact a participant registered.
	ErrCSPAuthFailed = Error{Code: 40802, HTTPstatus: http.StatusUnauthorized, Err: fmt.Errorf("invalid authentication data"), LogLevel: "info"}

	// Server errors (500) - These should be used sparingly and only for true internal errors
	ErrMarshalingServerJSONFailed  = Error{Code: 50001, HTTPstatus: http.StatusInternalServerError, Err: fmt.Errorf("server error: failed to process response"), LogLevel: "error"}
	ErrGenericInternalServerError  = Error{Code: 50002, HTTPstatus: http.StatusInternalServerError, Err: fmt.Errorf("server error: operation failed"), LogLevel: "error"}
	ErrCouldNotCreateFaucetPackage = Error{Code: 50003, HTTPstatus: http.StatusInternalServerError, Err: fmt.Errorf("server error: faucet package creation failed"), LogLevel: "error"}
	ErrVochainRequestFailed        = Error{Code: 50004, HTTPstatus: http.StatusInternalServerError, Err: fmt.Errorf("server error: blockchain request failed"), LogLevel: "error"}
	ErrStripeError                 = Error{Code: 50005, HTTPstatus: http.StatusInternalServerError, Err: fmt.Errorf("server error: payment processing failed"), LogLevel: "error"}
	ErrInternalStorageError        = Error{Code: 50006, HTTPstatus: http.StatusInternalServerError, Err: fmt.Errorf("server error: storage operation failed"), LogLevel: "error"}
	ErrOAuthServerConnectionFailed = Error{Code: 50007, HTTPstatus: http.StatusInternalServerError, Err: fmt.Errorf("server error: OAuth server connection failed"), LogLevel: "error"}
	ErrStripeWebhookError          = Error{Code: 50008, HTTPstatus: http.StatusInternalServerError, Err: fmt.Errorf("server error: stripe webhook failed"), LogLevel: "error"}

	// Service unavailable errors (503)
	ErrTxQueueFull = Error{Code: 50301, HTTPstatus: http.StatusServiceUnavailable, Err: fmt.Errorf("transaction queue is full, retry later"), LogLevel: "warn"}
	ErrServerBusy  = Error{Code: 50302, HTTPstatus: http.StatusServiceUnavailable, Err: fmt.Errorf("server is busy, retry later"), LogLevel: "warn"}
	// ErrOrgTxBusy: the wait for the organization's tx lock ran out, or the organization is
	// recovering a dropped tx (orgtx.ErrDraining); nothing was sent, retry later.
	ErrOrgTxBusy = Error{Code: 50303, HTTPstatus: http.StatusServiceUnavailable, Err: fmt.Errorf("another transaction for this organization is in progress, retry later"), LogLevel: "info"}
	// ErrMaintenance: a write arrived during the scheduled maintenance window; Retry-After says
	// when the window ends.
	ErrMaintenance = Error{Code: 50304, HTTPstatus: http.StatusServiceUnavailable, Err: fmt.Errorf("the service is under scheduled maintenance, please try again later"), LogLevel: "info"}
)
