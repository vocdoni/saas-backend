package csp

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	ethcrypto "github.com/ethereum/go-ethereum/crypto"
	"github.com/vocdoni/saas-backend/csp/notifications"
	"github.com/vocdoni/saas-backend/csp/signers/saltedkey"
	"github.com/vocdoni/saas-backend/db"
	"github.com/vocdoni/saas-backend/internal"
	saasNotifications "github.com/vocdoni/saas-backend/notifications" //revive:disable:import-alias-naming

	"go.vocdoni.io/dvote/log"
)

// MaxChallengeAttempts is the maximum number of verification attempts one challenge code takes,
// across every authentication token answering it, before it is locked. Attempts, like resends
// (which repeated auth requests also spend), are per code rather than per token, since per-token
// budgets would give 5 fresh guesses with every auth request. So whoever holds a voter's login
// data can lock the voter's pending code or spend its resends, which no per-voter limit prevents.
// Failed attempts also accumulate per member and process across codes and lengthen the send
// backoff (see Config.MaxSendBackoff), so a new code hands out no fresh free guesses.
const MaxChallengeAttempts = 5

// MaxChallengeResends is the number of times one challenge code can be sent again after its first
// send, through a repeated auth request or a resend request, across every authentication token
// answering it. Sends to one destination are also spaced by the notification cooldown, so this
// bounds the emails/SMS a member can be sent for one code.
const MaxChallengeResends = 3

// MaxChallengeTokens is the number of authentication tokens one challenge code can be issued, its
// first included. Past it, a request gets a new code instead, subject to the notification cooldown
// and the send backoff, so the tokens sharing a code stay bounded.
const MaxChallengeTokens = 10

// DefaultMaxDailyChallengeSends is the default ceiling on the OTP challenges (new tokens and
// resends together) one member can be sent for one voting process per rolling 24 h. The send
// backoff only spaces sends out; this bounds their total, so a voter's contact cannot be flooded at
// the platform's expense. Reaching it takes hours of sends under the backoff. Stored in Mongo, so it
// survives restarts.
const DefaultMaxDailyChallengeSends = 15

// DefaultMaxSendBackoff is the default cap on the voter-level wait between challenge sends. A
// member's first three sends since the last reset wait only for the per-destination cooldown; each
// further send, and each MaxChallengeAttempts failed attempts, doubles the wait from twice the
// cooldown up to this cap. So whoever knows a voter's login data can leave the voter at most this
// long without a code, rather than until the ceiling frees a send.
const DefaultMaxSendBackoff = time.Hour

// DefaultMaxHourlyAuthFailures is the default cap on failed step-0 authentications for one
// submission (the submitted login and contact fields) on one voting process per UTC hour. Once
// reached, that submission is refused on that process until the next hour. The claimed voter (the
// login fields alone) gets VoterAuthFailuresFactor times this budget across every contact tried,
// which bounds guessing one voter's contact (to 2400 guesses a day at the default) without letting
// whoever knows a voter's login fields lock them out cheaply: it takes that many failures in the
// hour, and the voter's own submission with the right contact keeps its separate budget until then.
// There is deliberately no process-wide cap: anyone could spend it with junk requests and lock
// every voter out of the election.
const DefaultMaxHourlyAuthFailures = 10

// VoterAuthFailuresFactor multiplies MaxHourlyAuthFailures into the hourly failure budget of one
// claimed voter across all the contacts submitted with their login fields.
const VoterAuthFailuresFactor = 10

// AnonymousVotingUnavailable is the error message for any anonymous voting request while
// Config.DisableBlindCSP is on.
const AnonymousVotingUnavailable = "anonymous voting is temporarily unavailable"

// Config struct contains the configuration for the CSP service. It includes
// the database name, the MongoDB client, the notification cooldown time, the
// notification queue settings, the SMS service and the mail service.
type Config struct {
	// db stuff
	DB *db.MongoStorage
	// signer stuff
	PasswordSalt string
	RootKey      internal.HexBytes
	// notification stuff
	NotificationCoolDownTime time.Duration
	// MaxDailyChallengeSends caps the challenges (new tokens + resends) one member can be sent for
	// one voting process per rolling 24 h. Zero uses DefaultMaxDailyChallengeSends; a negative value
	// disables the cap.
	MaxDailyChallengeSends int
	// MaxSendBackoff caps the voter-level wait between one member's challenge sends on one voting
	// process (see DefaultMaxSendBackoff). Zero uses DefaultMaxSendBackoff; a negative value
	// disables the voter-level wait, leaving the per-destination cooldown.
	MaxSendBackoff time.Duration
	// SendQuietPeriod is how long a member must go without sends on a voting process for the next
	// send to reset the backoff. Zero or negative uses the effective MaxSendBackoff.
	SendQuietPeriod time.Duration
	// MaxHourlyAuthFailures caps the failed step-0 authentications of one submission (login plus
	// contact fields) on one voting process per UTC hour; one claimed voter gets
	// VoterAuthFailuresFactor times it. Zero uses DefaultMaxHourlyAuthFailures; a negative value
	// disables the cap.
	MaxHourlyAuthFailures int
	// NotificationTTL is how long a CSP OTP challenge remains valid. After
	// this window ClaimChallengeResend returns ErrTokenExpired and queued but
	// undelivered notifications are dropped. Distinct from
	// NotificationCoolDownTime (the anti-spam minimum interval between sends
	// of a challenge code). Zero uses notifications.DefaultOTPExpiry.
	NotificationTTL time.Duration
	// NotificationQueueWorkers is the number of concurrent notification senders.
	// It bounds the maximum number of in-flight provider sends. Zero uses the
	// default (notifications.DefaultQueueWorkers).
	NotificationQueueWorkers int
	// NotificationQueueTTL is the maximum age of a queued challenge before it is
	// dropped. Zero uses the default (notifications.DefaultQueueTTL).
	NotificationQueueTTL time.Duration
	// NotificationBreakerMaxFailures and NotificationBreakerCooldown configure
	// the per-provider circuit breakers. Zero uses the defaults.
	NotificationBreakerMaxFailures int
	NotificationBreakerCooldown    time.Duration
	SMSService                     saasNotifications.NotificationService
	MailService                    saasNotifications.NotificationService
	// SMSTestPrefixes is a list of E.164 number prefixes whose OTP code is derived from the number
	// itself (last 6 digits) without calling the real SMS provider. Never set in production.
	SMSTestPrefixes saasNotifications.SMSTestPrefixes
	// SyncDelivery makes AuthToken and ResendChallenge block until the
	// challenge notification has actually been delivered, instead of returning as
	// soon as it is enqueued. It exists to make tests deterministic; leave false
	// in production (fire-and-forget).
	SyncDelivery bool
	// DisableBlindCSP temporarily stops offering anonymous voting: no blind signing, and no new
	// anonymous processes (the API reads it through BlindCSPDisabled).
	DisableBlindCSP bool
	// CertGatewayKeys are the certificate gateway public keys (CERT_GATEWAY_PUBLIC_KEYS). Empty turns
	// certificate voter authentication off: the assertion route answers 404 and certificate
	// censuses are refused (see CertAuthEnabled).
	CertGatewayKeys CertGatewayKeys
	// VoterRefSecret is the service secret (the API secret) the key of every voterRef is derived
	// from (see CSP.VoterRef). Never logged.
	VoterRefSecret string
}

// CSP struct contains the CSP service. It includes the storage, the
// notification queue and the per-user notification cooldown time.
type CSP struct {
	PasswordSalt string
	Signer       *saltedkey.SaltedKey
	Storage      *db.MongoStorage
	signerLock   sync.Map
	notifyQueue  *notifications.Queue
	ctx          context.Context

	notificationCoolDownTime time.Duration
	notificationTTL          time.Duration
	sendCeiling              int
	maxSendBackoff           time.Duration
	sendQuietPeriod          time.Duration
	maxHourlyAuthFailures    int
	notifySync               bool
	blindCSPDisabled         atomic.Bool
	certGatewayKeys          atomic.Pointer[CertGatewayKeys]
	voterRefKey              []byte
	// smsService and mailService are retained to detect unconfigured channels at request time.
	smsService      saasNotifications.NotificationService
	mailService     saasNotifications.NotificationService
	smsTestPrefixes saasNotifications.SMSTestPrefixes
}

// CertGatewayKeys returns the configured certificate gateway public keys; empty when certificate
// voter authentication is off.
func (c *CSP) CertGatewayKeys() CertGatewayKeys {
	if keys := c.certGatewayKeys.Load(); keys != nil {
		return *keys
	}
	return nil
}

// SetCertGatewayKeys replaces the certificate gateway public keys at runtime.
func (c *CSP) SetCertGatewayKeys(keys CertGatewayKeys) {
	c.certGatewayKeys.Store(&keys)
}

// CertAuthEnabled reports whether certificate voter authentication is on: at least one
// certificate gateway key is configured.
func (c *CSP) CertAuthEnabled() bool {
	return len(c.CertGatewayKeys()) > 0
}

// BlindCSPDisabled reports whether anonymous voting is temporarily off (Config.DisableBlindCSP).
func (c *CSP) BlindCSPDisabled() bool {
	return c.blindCSPDisabled.Load()
}

// SetBlindCSPDisabled turns anonymous voting off or back on at runtime.
func (c *CSP) SetBlindCSPDisabled(disabled bool) {
	c.blindCSPDisabled.Store(disabled)
}

// countSentNotification bumps the organization's sent counters for a challenge
// the queue reports. Only delivered challenges count, so given-up ones
// (expired, permanently failed, no service configured) do not inflate the
// usage that the integrator usage and the managed organization listing report.
func countSentNotification(storage *db.MongoStorage, ch *notifications.NotificationChallenge) {
	if !ch.Success {
		return
	}
	switch ch.Type {
	case notifications.EmailChallenge:
		if err := storage.IncrementOrganizationSentEmailsCounter(ch.OrgAddress); err != nil {
			log.Errorf("failed to increment org %s email counter: %v", ch.OrgAddress, err)
		}
	case notifications.SMSChallenge:
		if err := storage.IncrementOrganizationSentSMSCounter(ch.OrgAddress); err != nil {
			log.Errorf("failed to increment org %s sms counter: %v", ch.OrgAddress, err)
		}
	default:
		log.Warnf("can't count notification of unknown type %s", ch.Type)
	}
}

// settleNotifications consumes the queue's delivery results until the service context ends.
func (c *CSP) settleNotifications() {
	for {
		select {
		case <-c.ctx.Done():
			return
		case ch := <-c.notifyQueue.NotificationsSent:
			log.Debugw("notification pop from queue",
				"success", ch.Success,
				"type", ch.Type,
				"userID", ch.UserID,
				"anchorID", ch.AnchorID)
			c.settleNotification(ch)
		}
	}
}

// settleNotification accounts for a challenge the queue reports. A delivered one counts against
// the organization's sent counters. A failed send no provider was called for gives back its claims;
// one a provider failed keeps them, as the provider may have delivered it before failing.
func (c *CSP) settleNotification(ch *notifications.NotificationChallenge) {
	countSentNotification(c.Storage, ch)
	if ch.Success || ch.Attempted {
		return
	}
	if send, ok := ch.SendInfo.(*challengeSend); ok {
		c.rollbackSend(send)
	}
}

// New method creates a new CSP service. It requires a CSPConfig struct with
// the configuration for the service. It returns the CSP service or an error
// if the storage fails to initialize. It initializes the storage with the
// MongoDB client and the database name provided in the configuration, and
// creates a new notification queue (a concurrent worker pool guarded by
// per-provider circuit breakers) with the SMS and mail services.
func New(ctx context.Context, config *Config) (*CSP, error) {
	s, err := saltedkey.NewSaltedKey(config.RootKey.String())
	if err != nil {
		return nil, err
	}
	queue := notifications.NewQueue(ctx, notifications.QueueConfig{
		TTL:                config.NotificationQueueTTL,
		Workers:            config.NotificationQueueWorkers,
		MailService:        config.MailService,
		SMSService:         config.SMSService,
		BreakerMaxFailures: config.NotificationBreakerMaxFailures,
		BreakerCooldown:    config.NotificationBreakerCooldown,
	})
	notificationCoolDownTime := config.NotificationCoolDownTime
	if notificationCoolDownTime <= 0 {
		notificationCoolDownTime = saasNotifications.DefaultOTPCooldown
	}
	notificationTTL := config.NotificationTTL
	if notificationTTL <= 0 {
		notificationTTL = saasNotifications.DefaultOTPExpiry
	}
	sendCeiling := config.MaxDailyChallengeSends
	if sendCeiling == 0 {
		sendCeiling = DefaultMaxDailyChallengeSends
	}
	maxSendBackoff := config.MaxSendBackoff
	if maxSendBackoff == 0 {
		maxSendBackoff = DefaultMaxSendBackoff
	}
	sendQuietPeriod := config.SendQuietPeriod
	if sendQuietPeriod <= 0 {
		sendQuietPeriod = max(maxSendBackoff, 0)
	}
	maxHourlyAuthFailures := config.MaxHourlyAuthFailures
	if maxHourlyAuthFailures == 0 {
		maxHourlyAuthFailures = DefaultMaxHourlyAuthFailures
	}
	c := &CSP{
		Storage:                  config.DB,
		Signer:                   s,
		notifyQueue:              queue,
		ctx:                      ctx,
		notificationCoolDownTime: notificationCoolDownTime,
		notificationTTL:          notificationTTL,
		sendCeiling:              sendCeiling,
		maxSendBackoff:           maxSendBackoff,
		sendQuietPeriod:          sendQuietPeriod,
		maxHourlyAuthFailures:    maxHourlyAuthFailures,
		notifySync:               config.SyncDelivery,
		voterRefKey:              voterRefKey(config.VoterRefSecret),
		smsService:               config.SMSService,
		mailService:              config.MailService,
		smsTestPrefixes:          config.SMSTestPrefixes,
	}
	c.blindCSPDisabled.Store(config.DisableBlindCSP)
	c.SetCertGatewayKeys(config.CertGatewayKeys)
	go c.settleNotifications()
	go queue.Start()
	return c, nil
}

// pushChallenge enqueues a notification challenge. In synchronous-delivery mode
// (notifySync, used by tests) it blocks until the challenge has been delivered
// or given up, so callers observe a deterministic happens-before instead of
// racing the queue worker; otherwise it is fire-and-forget. The wait is bounded
// by the service context and a hard timeout so a stuck provider cannot hang a
// request indefinitely.
func (c *CSP) pushChallenge(ch *notifications.NotificationChallenge) error {
	if !c.notifySync {
		return c.notifyQueue.Push(ch)
	}
	done, err := c.notifyQueue.PushWait(ch)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(c.ctx, 30*time.Second)
	defer cancel()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("%w: %w", errChallengeStillQueued, ctx.Err())
	}
}

// errChallengeStillQueued reports a synchronous delivery that timed out with the challenge already
// in the queue: it may still be sent, so its send unit must stay spent.
var errChallengeStillQueued = fmt.Errorf("challenge queued but not confirmed delivered")

// PubKey method returns the root public key of the CSP.
func (c *CSP) PubKey() (internal.HexBytes, error) {
	pub, err := c.Signer.ECDSAPubKey()
	if err != nil {
		return nil, err
	}
	return ethcrypto.CompressPubkey(pub), nil
}

// BlindPubKey returns the CSP blind-signature root public key, serialized as a compressed
// secp256k1 point. It is the census root of a blind (OFF_CHAIN_CA_V2) census: the Vochain
// decompresses it and reads it back as a blind public key when verifying ECDSA_BLIND proofs.
func (c *CSP) BlindPubKey() (internal.HexBytes, error) {
	bp := c.Signer.BlindPubKey()
	if bp == nil || bp.X == nil || bp.Y == nil {
		return nil, fmt.Errorf("blind public key is not available")
	}
	var x, y secp256k1.FieldVal
	x.SetByteSlice(bp.X.Bytes())
	y.SetByteSlice(bp.Y.Bytes())
	return secp256k1.NewPublicKey(&x, &y).SerializeCompressed(), nil
}
