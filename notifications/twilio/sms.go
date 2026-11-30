// Package twilio provides a Twilio-based implementation of the NotificationService interface
// for sending SMS notifications.
package twilio

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"

	t "github.com/twilio/twilio-go"
	"github.com/twilio/twilio-go/client"
	api "github.com/twilio/twilio-go/rest/api/v2010"
	verify "github.com/twilio/twilio-go/rest/verify/v2"
	"github.com/vocdoni/saas-backend/notifications"
	"github.com/vocdoni/vocdoni-sequencer/log"
)

const (
	// AccountSidEnv is the environment variable name for the Twilio account SID.
	AccountSidEnv = "TWILIO_ACCOUNT_SID"
	// AuthTokenEnv is the environment variable name for the Twilio auth token.
	AuthTokenEnv = "TWILIO_AUTH_TOKEN"
)

// Config represents the configuration for the Twilio SMS service. It
// contains the account SID, the auth token and the number from which the SMS
// will be sent.
type Config struct {
	AccountSid string
	AuthToken  string
	FromNumber string
	// StatusCallbackURL, when set, is where Twilio posts each message's delivery
	// status (see SMS.HandleStatusCallback). It must be the public URL as Twilio
	// reaches it: the callback signature is checked against it.
	StatusCallbackURL string
	// FallbackFromNumber, when set, is a numeric sender used to resend a message
	// Twilio refused with 21612 for FromNumber: an alphanumeric sender ID is not
	// accepted in every country (some require it to be registered first).
	FallbackFromNumber string
	// VerifyServiceSID, when set, names a Twilio Verify service (with custom codes
	// enabled) that delivers one-time codes: Verify picks a sender each country
	// accepts. A code it fails to deliver is sent as a direct message instead.
	VerifyServiceSID string
	// DirectPrefixes are the number prefixes ("+34") known to take direct messages,
	// which cost less than Verify's per-code fee: their codes go out as direct
	// messages, and through Verify only when every sender is refused (21612).
	DirectPrefixes []string
	// Label, when set, names a non-production environment ("DEV", "STG"): voter
	// messages start with "[Label] " and the canary names it. Verify writes its own
	// text from the service name, so give each environment its own Verify service.
	Label string
}

// messageCreator is the part of the Twilio REST API the service uses.
type messageCreator interface {
	CreateMessage(params *api.CreateMessageParams) (*api.ApiV2010Message, error)
}

// verificationCreator is the part of the Twilio Verify API the service uses.
type verificationCreator interface {
	CreateVerification(serviceSid string, params *verify.CreateVerificationParams) (*verify.VerifyV2Verification, error)
}

// SMS is the implementation of the NotificationService interface for the
// Twilio SMS service. It contains the configuration and the Twilio REST client.
type SMS struct {
	config        *Config
	messages      messageCreator
	verifications verificationCreator
}

var _ notifications.NotificationService = &SMS{}

// New initializes the Twilio SMS service with the configuration. It sets the
// account SID and the auth token as environment variables and initializes the
// Twilio REST client. It returns an error if the configuration is invalid or if
// the environment variables could not be set.
// Read more here: https://www.twilio.com/docs/messaging/quickstart/go
func (tsms *SMS) New(rawConfig any) error {
	// parse configuration
	config, ok := rawConfig.(*Config)
	if !ok {
		return fmt.Errorf("invalid Twilio configuration")
	}
	// set configuration in struct
	tsms.config = config
	// set account SID and auth token as environment variables
	if err := os.Setenv(AccountSidEnv, tsms.config.AccountSid); err != nil {
		return err
	}
	if err := os.Setenv(AuthTokenEnv, tsms.config.AuthToken); err != nil {
		return err
	}
	config.DirectPrefixes = validPrefixes(config.DirectPrefixes)
	// init Twilio REST client
	rest := t.NewRestClient()
	tsms.messages = rest.Api
	tsms.verifications = rest.VerifyV2
	// a fresh start counts as a delivery, or the no-delivery alert would fire on
	// every restart until the first one
	smsLastDelivered.SetToCurrentTime()
	return nil
}

// SendNotification sends an SMS notification to the recipient. It creates a
// message with the configured sender number and the notification data. It
// returns an error if the notification could not be sent or if the context is
// done.
func (tsms *SMS) SendNotification(ctx context.Context, notification *notifications.Notification) error {
	switch {
	case tsms.config.VerifyServiceSID == "" || notification.OTPCode == "":
		return tsms.deliver(ctx, notification, sourceVoter)
	case tsms.verifiesAfterDirect(notification):
		// a 21612 is Twilio's synchronous refusal, so Verify cannot duplicate a sent code
		err := tsms.deliver(ctx, notification, sourceVoter)
		if twilioErrorCode(err) != codeSenderRecipientMismatch || ctx.Err() != nil {
			return err
		}
		log.Warnw("every sms sender refused for a direct-prefix recipient, sending the code through twilio verify")
		return classifySendError(tsms.verify(ctx, notification))
	}
	err := tsms.verify(ctx, notification)
	if err == nil || ctx.Err() != nil {
		// once ctx is done Verify may still deliver the code, so no direct resend; the Twilio
		// client's own 10s timeout leaves ctx alive and resends the same code (one extra SMS)
		return err
	}
	log.Warnw("twilio verify failed, sending the code as a direct message", "error", err)
	return tsms.deliver(ctx, notification, sourceVoter)
}

// verifiesAfterDirect reports whether the notification is a one-time code for a
// DirectPrefixes number, sent as a direct message with Verify as the last resort.
func (tsms *SMS) verifiesAfterDirect(notification *notifications.Notification) bool {
	if tsms.config.VerifyServiceSID == "" || notification.OTPCode == "" {
		return false
	}
	for _, prefix := range tsms.config.DirectPrefixes {
		if strings.HasPrefix(notification.ToNumber, prefix) {
			return true
		}
	}
	return false
}

// validPrefixes returns the well-formed prefixes ("+34", "34"), with their "+".
// A malformed one is dropped with a warning: its numbers then go through Verify,
// which costs more but still delivers.
func validPrefixes(prefixes []string) []string {
	valid := make([]string, 0, len(prefixes))
	for _, prefix := range prefixes {
		digits := strings.TrimPrefix(prefix, "+")
		if digits == "" || len(digits) > 6 || strings.Trim(digits, "0123456789") != "" {
			log.Warnw("ignoring malformed sms direct prefix", "prefix", prefix)
			continue
		}
		valid = append(valid, "+"+digits)
	}
	return valid
}

// deliver sends the notification from FromNumber, resending it from the fallback
// number when Twilio refuses that sender for the recipient.
func (tsms *SMS) deliver(ctx context.Context, notification *notifications.Notification, source string) error {
	err := tsms.send(ctx, tsms.config.FromNumber, notification, source)
	if fallback, ok := tsms.fallbackFor(tsms.config.FromNumber, err); ok {
		log.Infow("sms sender refused for recipient, resending from fallback number",
			"from", tsms.config.FromNumber, "fallback", fallback)
		err = tsms.send(ctx, fallback, notification, source)
	}
	return classifySendError(err)
}

// fallbackFor returns the sender to resend from when Twilio refused from for the
// recipient (21612), and whether there is one.
func (tsms *SMS) fallbackFor(from string, err error) (string, bool) {
	fallback := tsms.config.FallbackFromNumber
	ok := fallback != "" && from == tsms.config.FromNumber && fallback != from &&
		twilioErrorCode(err) == codeSenderRecipientMismatch
	return fallback, ok
}

// statusCallbackURL is the callback URL for one source's messages. The source
// travels in the query string, which Twilio includes in the signed URL.
func (tsms *SMS) statusCallbackURL(source string) string {
	if tsms.config.StatusCallbackURL == "" {
		return ""
	}
	return tsms.config.StatusCallbackURL + "?" + url.Values{"source": {source}}.Encode()
}

// body is the message text: voter messages carry the environment label, the
// canary names it in its own text.
func (tsms *SMS) body(notification *notifications.Notification, source string) string {
	if tsms.config.Label == "" || source == sourceCanary {
		return notification.PlainBody
	}
	return "[" + tsms.config.Label + "] " + notification.PlainBody
}

// send creates one message from the given sender and waits for Twilio's answer
// or for ctx to be done. The outcome is counted when Twilio answers, even if ctx
// is done by then.
func (tsms *SMS) send(ctx context.Context, from string, notification *notifications.Notification, source string) error {
	params := &api.CreateMessageParams{}
	params.SetTo(notification.ToNumber)
	params.SetFrom(from)
	params.SetBody(tsms.body(notification, source))
	if callback := tsms.statusCallbackURL(source); callback != "" {
		params.SetStatusCallback(callback)
	}
	return await(ctx, func() error {
		_, err := tsms.messages.CreateMessage(params)
		// a refusal is rerouted when another sender or Verify takes the message over
		refusal := sendRejected
		_, fallback := tsms.fallbackFor(from, err)
		verifyNext := source == sourceVoter && twilioErrorCode(err) == codeSenderRecipientMismatch &&
			tsms.verifiesAfterDirect(notification)
		if fallback || verifyNext {
			refusal = sendRerouted
		}
		recordSend(source, err, refusal)
		return err
	})
}

// verify delivers the notification's one-time code through the Verify service.
// Verify sends no per-message status callback, so these codes only show up in
// the sends counter.
func (tsms *SMS) verify(ctx context.Context, notification *notifications.Notification) error {
	params := &verify.CreateVerificationParams{}
	params.SetTo(notification.ToNumber)
	params.SetChannel("sms")
	params.SetCustomCode(notification.OTPCode)
	if locale := verifyLocale(notification.Lang); locale != "" {
		params.SetLocale(locale)
	}
	if ttl := verifyTTL(notification.OTPTTL); ttl != "" {
		params.SetTemplateCustomSubstitutions(ttl)
	}
	return await(ctx, func() error {
		_, err := tsms.verifications.CreateVerification(tsms.config.VerifyServiceSID, params)
		// a refusal is resent as a direct message, unless that was tried first or the
		// caller gave up by then
		refusal := sendRerouted
		if tsms.verifiesAfterDirect(notification) || ctx.Err() != nil {
			refusal = sendRejected
		}
		recordSend(sourceVoter, err, refusal)
		return err
	})
}

// await runs call in a goroutine and returns its error, or ctx's once ctx is
// done. call runs to completion either way, so it can count its own outcome.
func await(ctx context.Context, call func() error) error {
	errCh := make(chan error, 1)
	go func() { errCh <- call() }()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-errCh:
		return err
	}
}

// verifyLocales are the Twilio Verify message languages, by base language code.
var verifyLocales = map[string]struct{}{
	"ar": {}, "ca": {}, "cs": {}, "da": {}, "de": {}, "el": {}, "en": {}, "es": {}, "fi": {}, "fr": {},
	"he": {}, "hi": {}, "hr": {}, "hu": {}, "id": {}, "it": {}, "ja": {}, "ko": {}, "ms": {}, "nb": {},
	"nl": {}, "pl": {}, "pt": {}, "ro": {}, "ru": {}, "sv": {}, "th": {}, "tr": {}, "vi": {}, "zh": {},
}

// verifyLocale maps a language tag ("es", "pt-BR") to a Verify locale, or "" to let
// Verify pick the language from the recipient's country.
func verifyLocale(lang string) string {
	base, _, _ := strings.Cut(strings.ToLower(lang), "-")
	base, _, _ = strings.Cut(base, "_")
	if _, ok := verifyLocales[base]; ok {
		return base
	}
	return ""
}

// verifyTTL is the template substitution that makes Verify's "expires in N minutes"
// state the code's real lifetime instead of Verify's own 10 minutes, or "" when the
// lifetime is unknown. Minutes round down, so the text never promises more time.
func verifyTTL(ttl time.Duration) string {
	if ttl <= 0 {
		return ""
	}
	minutes := max(int(ttl/time.Minute), 1)
	return fmt.Sprintf(`{"ttl":"%d"}`, minutes)
}

// codeSenderRecipientMismatch is Twilio's 21612: the message cannot be sent with
// this combination of 'To' and 'From', e.g. an alphanumeric sender ID the
// recipient's country does not accept.
const codeSenderRecipientMismatch = 21612

// twilioErrorCode returns the Twilio error code in err, or 0 when err is not a
// Twilio REST error.
func twilioErrorCode(err error) int {
	var restErr *client.TwilioRestError
	if errors.As(err, &restErr) {
		return restErr.Code
	}
	return 0
}

// permanentTwilioCodes are the Twilio error codes that name a recipient which can
// never be reached, so retrying the same message cannot succeed.
var permanentTwilioCodes = map[int]struct{}{
	21211: {}, // invalid 'To' phone number
	21217: {}, // phone number does not appear to be valid
	21408: {}, // no permission to send to that region
	21610: {}, // recipient has unsubscribed (replied STOP)
	21612: {}, // 'To' phone number is not reachable via SMS
	21614: {}, // 'To' number is not a mobile number
}

// classifySendError marks a Twilio REST error whose code names an unreachable
// recipient as permanent. Any other error, including auth failures and rate
// limits, stays transient so retries can trip the circuit breaker.
func classifySendError(err error) error {
	var restErr *client.TwilioRestError
	if !errors.As(err, &restErr) {
		return err
	}
	if _, ok := permanentTwilioCodes[restErr.Code]; !ok {
		return err
	}
	return &notifications.PermanentError{Err: err}
}
