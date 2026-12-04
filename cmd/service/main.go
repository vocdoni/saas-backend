// Package main is the entry point for the Vocdoni SaaS backend service.
// It initializes and configures all components including database connections,
// API endpoints, authentication services, and notification systems.
package main

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	flag "github.com/spf13/pflag"
	"github.com/spf13/viper"
	"github.com/vocdoni/saas-backend/account"
	"github.com/vocdoni/saas-backend/api"
	"github.com/vocdoni/saas-backend/csp"
	"github.com/vocdoni/saas-backend/db"
	"github.com/vocdoni/saas-backend/internal"
	"github.com/vocdoni/saas-backend/notifications"
	"github.com/vocdoni/saas-backend/notifications/mailtemplates"
	"github.com/vocdoni/saas-backend/notifications/smtp"
	"github.com/vocdoni/saas-backend/notifications/twilio"
	"github.com/vocdoni/saas-backend/objectstorage"
	"github.com/vocdoni/saas-backend/statussync"
	"github.com/vocdoni/saas-backend/subscriptions"
	"go.vocdoni.io/dvote/log"
)

// disableBlindCSPKey is the flag of the anonymous voting switch. Its underscore is what makes
// AutomaticEnv read it as VOCDONI_DISABLE_BLINDCSP (viper upper-cases keys, with no replacer).
const disableBlindCSPKey = "disable_blindcsp"

// certGatewayPublicKeysKey is the flag of the certificate gateway public keys, read from
// VOCDONI_CERT_GATEWAY_PUBLIC_KEYS like disableBlindCSPKey.
const certGatewayPublicKeysKey = "cert_gateway_public_keys"

// maintenanceWindowKey is the flag of the scheduled maintenance window, read from
// VOCDONI_MAINTENANCE_WINDOW like disableBlindCSPKey.
const maintenanceWindowKey = "maintenance_window"

// environmentLabels are the deployment environments (VOCDONI_ENVIRONMENT, named as
// OpenTelemetry's deployment.environment.name) and the name each one shows users;
// production shows none. Besides labelling, it gates one setting: VOCDONI_SMSTESTPREFIXES is
// ignored in production, where a phone-derived OTP would be a public credential.
var environmentLabels = map[string]string{"development": "DEV", "staging": "STG", "production": ""}

// initViper binds the flags and the VOCDONI_<FLAG> environment variables to v.
func initViper(v *viper.Viper, flags *flag.FlagSet) error {
	v.SetEnvPrefix("VOCDONI")
	if err := v.BindPFlags(flags); err != nil {
		return fmt.Errorf("binding flags: %w", err)
	}
	v.AutomaticEnv()
	return nil
}

func main() {
	// define flags
	flag.String("logLevel", log.LogLevelInfo, "log level (debug, info, warn, error); debug logs voter credentials and PII")
	flag.String("serverURL", "http://localhost:8080", "The full URL of the server (http or https)")
	flag.StringP("host", "h", "0.0.0.0", "listen address")
	flag.IntP("port", "p", 8080, "listen port")
	flag.StringP("secret", "s", "", "API secret")
	flag.StringP("vocdoniApi", "v", "https://api-dev.vocdoni.net/v2", "vocdoni node remote API URL")
	flag.String("vocdoniApiToken", "",
		"UUID Bearer token presented to vocdoniApi; list it in the node's trusted client tokens "+
			"(voconed --trustedClientTokens) so the relay skips its per-client limits. It is also the owner "+
			"token of the censuses created on the node, so keep it secret. Empty uses a random token per client")
	flag.StringP("webURL", "w", "https://saas-dev.vocdoni.app", "The URL of the web application")
	flag.StringP("mongoURL", "m", "", "The URL of the MongoDB server")
	flag.StringP("mongoDB", "d", "", "The name of the MongoDB database")
	flag.StringP("privateKey", "k", "", "private key for the Vocdoni account")
	flag.BoolP("fullTransparentMode", "a", false, "allow all transactions and do not modify any of them")
	flag.String("smtpServer", "", "SMTP server")
	flag.Int("smtpPort", 587, "SMTP port")
	flag.String("smtpUsername", "", "SMTP username")
	flag.String("smtpPassword", "", "SMTP password")
	flag.String("emailFromAddress", "", "Email service from address")
	flag.String("emailFromName", "Vocdoni", "Email service from name")
	// Optional backup SMTP relay used for email failover. It shares the same
	// sender identity (emailFromAddress/emailFromName); only the relay differs.
	flag.String("backupSmtpServer", "", "Backup SMTP server (optional; enables email failover)")
	flag.Int("backupSmtpPort", 587, "Backup SMTP port")
	flag.String("backupSmtpUsername", "", "Backup SMTP username")
	flag.String("backupSmtpPassword", "", "Backup SMTP password")
	flag.String("twilioAccountSid", "", "Twilio account SID")
	flag.String("twilioAuthToken", "", "Twilio auth token")
	flag.String("twilioFromNumber", "", "Twilio from number")
	flag.String("twilioFallbackFromNumber", "",
		"numeric Twilio sender used when twilioFromNumber is refused for a recipient (Twilio error 21612)")
	flag.String("twilioVerifyServiceSid", "",
		"Twilio Verify service (custom codes enabled) that delivers one-time codes; direct SMS if it fails")
	flag.String("twilioDirectPrefixes", "",
		"comma-separated number prefixes (+34,+55) whose codes go out as direct SMS, with Verify only on 21612")
	flag.String("environment", "production",
		"deployment environment: development, staging or production; the first two are named in the SMS users get")
	flag.String("smsCanaryNumber", "",
		"if set, send a delivery-check SMS to this number every smsCanaryInterval (enable on one instance only)")
	flag.Duration("smsCanaryInterval", 24*time.Hour, "how often the SMS canary is sent (at least 1h)")
	flag.String("metricsToken", "", "if set, serve Prometheus metrics on /metrics to requests bearing this token")
	flag.String("stripeApiSecret", "", "Stripe API secret")
	flag.String("stripeWebhookSecret", "", "Stripe Webhook secret")
	flag.String("oauthServiceURL", "https://oauth.vocdoni.net", "OAuth service URL")
	flag.String("originSecret", "", "if set, refuse requests without this value in the X-Origin-Secret header")
	// OTP / verification code tuning (0 = use built-in defaults, applies to both API and CSP)
	flag.Duration("otpExpiry", 0, "validity window for one-time codes (0 = default 15m)")
	flag.Duration("otpCooldown", 0, "min wait between notification requests for the same account (0 = default 60s)")
	// CSP abuse caps (0 = use built-in defaults, negative = disabled)
	flag.Int("cspMaxDailySends", 0,
		"max CSP challenges (new tokens + resends) sent per member and process per rolling 24h (0 = default 15, negative = unlimited)")
	flag.Duration("cspMaxSendBackoff", 0,
		"max voter-level wait between CSP challenge sends per member and process (0 = default 1h, negative = no voter-level wait)")
	flag.Duration("cspSendQuietPeriod", 0,
		"time without CSP challenge sends after which a member's send backoff resets, so it also caps "+
			"the wait (<= 0 = cspMaxSendBackoff)")
	flag.Int("cspMaxHourlyAuthFailures", 0,
		"max failed CSP step-0 logins per submitted login fields and process per hour (0 = default 10, negative = unlimited)")
	// CSP notification queue tuning (0 = use built-in defaults)
	flag.Int("notificationWorkers", 0, "number of concurrent CSP notification senders (0 = default)")
	flag.Duration("notificationQueueTTL", 0, "max age of a queued CSP notification before it is dropped (0 = default)")
	flag.Int("notificationBreakerMaxFailures", 0, "provider failures that trip the CSP notification breaker (0 = default)")
	flag.Duration("notificationBreakerCooldown", 0, "how long the CSP notification breaker stays open once tripped (0 = default)")
	// on-demand question status sync worker (reconciles stored question statuses with the chain
	// when a status changes through the API or a process/question is read)
	flag.Duration("statusSyncInterval", 60*time.Second, "poll cadence for confirm retries + read freshness window (0=60s)")
	flag.Duration("statusSyncConfirmTimeout", 5*time.Minute, "max wait for on-chain confirmation before reconciling (0=5m)")
	flag.Bool(disableBlindCSPKey, false, "temporarily stop offering anonymous voting (no new anonymous processes, no blind signing)")
	flag.String(certGatewayPublicKeysKey, "",
		"certificate gateway public keys, keyId:base64(ed25519 public key) comma-separated; empty turns certificate voter auth off")
	flag.String(maintenanceWindowKey, "",
		"scheduled maintenance window <from>/<until> in RFC 3339: announced on every response, writes refused with 503 inside it")
	flag.String("smsTestPrefixes", "",
		"comma-separated E.164 prefixes for SMS 2FA e2e tests (dev/staging only; ignored in production); OTP = last 6 digits of number")
	// parse flags
	flag.Parse()
	// initialize Viper
	if err := initViper(viper.GetViper(), flag.CommandLine); err != nil {
		panic(err)
	}
	// read the configuration
	server := viper.GetString("serverURL")
	host := viper.GetString("host")
	port := viper.GetInt("port")
	apiEndpoint := viper.GetString("vocdoniApi")
	webURL := viper.GetString("webURL")
	secret := viper.GetString("secret")
	if secret == "" {
		log.Fatal("secret is required")
	}
	// MongoDB vars
	mongoURL := viper.GetString("mongoURL")
	mongoDB := viper.GetString("mongoDB")
	// email vars
	smtpServer := viper.GetString("smtpServer")
	smtpPort := viper.GetInt("smtpPort")
	smtpUsername := viper.GetString("smtpUsername")
	smtpPassword := viper.GetString("smtpPassword")
	emailFromAddress := viper.GetString("emailFromAddress")
	emailFromName := viper.GetString("emailFromName")
	// optional backup SMTP relay (same sender, different relay)
	backupSMTPServer := viper.GetString("backupSmtpServer")
	backupSMTPPort := viper.GetInt("backupSmtpPort")
	backupSMTPUsername := viper.GetString("backupSmtpUsername")
	backupSMTPPassword := viper.GetString("backupSmtpPassword")
	// sms vars
	twilioAccountSid := viper.GetString("twilioAccountSid")
	twilioAuthToken := viper.GetString("twilioAuthToken")
	twilioFromNumber := viper.GetString("twilioFromNumber")
	twilioFallbackFromNumber := viper.GetString("twilioFallbackFromNumber")
	twilioVerifyServiceSID := viper.GetString("twilioVerifyServiceSid")
	// split by hand: viper splits an env value on spaces, not commas
	twilioDirectPrefixes := strings.FieldsFunc(viper.GetString("twilioDirectPrefixes"),
		func(r rune) bool { return r == ',' || r == ' ' })
	environment := viper.GetString("environment")
	smsCanaryNumber := viper.GetString("smsCanaryNumber")
	smsCanaryInterval := viper.GetDuration("smsCanaryInterval")
	// stripe vars
	stripeAPISecret := viper.GetString("stripeApiSecret")
	stripeWebhookSecret := viper.GetString("stripeWebhookSecret")
	// oauth vars
	oauthServiceURL := viper.GetString("oauthServiceURL")

	logLevel := viper.GetString("logLevel")
	switch logLevel {
	case log.LogLevelDebug, log.LogLevelInfo, log.LogLevelWarn, log.LogLevelError:
	default:
		log.Fatalf("invalid logLevel %q (allowed: debug, info, warn, error)", logLevel)
	}
	log.Init(logLevel, "stdout", os.Stderr)

	environmentLabel, ok := environmentLabels[environment]
	if !ok {
		// a label is not worth refusing to start over: run unlabelled, as production
		log.Warnw("unknown environment, using production: use development, staging or production",
			"environment", environment)
		environment = "production"
	}

	// in production the prefixes are ignored rather than fatal: a leftover variable must not take
	// production down, and without prefixes no phone-derived OTP exists
	var smsTestPrefixes notifications.SMSTestPrefixes
	var err error
	if raw := viper.GetString("smsTestPrefixes"); raw != "" && environment == "production" {
		log.Errorf("VOCDONI_SMSTESTPREFIXES ignored in production: phone-derived OTP codes are public")
	} else if smsTestPrefixes, err = notifications.ParseSMSTestPrefixes(raw); err != nil {
		log.Fatalf("invalid smsTestPrefixes: %v", err)
	} else if len(smsTestPrefixes) > 0 {
		log.Warnw("SMS test prefixes configured", "count", len(smsTestPrefixes), "prefixes", smsTestPrefixes)
	}

	// Validate Stripe configuration
	if stripeAPISecret == "" || stripeWebhookSecret == "" {
		log.Fatalf("stripeApiSecret and stripeWebhookSecret are required")
	}

	// initialize the MongoDB database
	database, err := db.New(mongoURL, mongoDB)
	if err != nil {
		log.Fatalf("could not create the MongoDB database: %v", err)
	}
	defer database.Close()
	// create the remote API client
	if err := account.SetNodeToken(viper.GetString("vocdoniApiToken")); err != nil {
		log.Fatal(err)
	}
	apiClient, err := account.NewAPIClient(apiEndpoint)
	if err != nil {
		log.Fatalf("could not create the remote API client: %v", err)
	}
	privKey := viper.GetString("privateKey")
	fullTransparentMode := viper.GetBool("fullTransparentMode")
	// check the required parameters
	if secret == "" || privKey == "" {
		log.Fatal("secret and privateKey are required")
	}
	bPrivKey := internal.HexBytes{}
	if err := bPrivKey.ParseString(privKey); err != nil {
		log.Fatalf("could not parse the private key: %v", err)
	}
	// create the Vocdoni client account with the private key
	acc, err := account.New(privKey, apiEndpoint)
	if err != nil {
		log.Fatal(err)
	}
	log.Infow("API client created", "endpoint", apiEndpoint, "chainID", apiClient.ChainID())
	// init the API configuration
	apiConf := &api.Config{
		Host:                host,
		Port:                port,
		Secret:              secret,
		DB:                  database,
		Client:              apiClient,
		Account:             acc,
		WebAppURL:           webURL,
		ServerURL:           server,
		FullTransparentMode: fullTransparentMode,
		OAuthServiceURL:     oauthServiceURL,
		OriginSecret:        viper.GetString("originSecret"),
		OTPExpiry:           viper.GetDuration("otpExpiry"),
		OTPCooldown:         viper.GetDuration("otpCooldown"),
		MetricsToken:        viper.GetString("metricsToken"),
	}

	if apiConf.Maintenance, err = api.ParseMaintenanceWindow(viper.GetString(maintenanceWindowKey)); err != nil {
		log.Fatalf("invalid %s: %v", maintenanceWindowKey, err)
	}
	if apiConf.Maintenance != nil {
		if !apiConf.Maintenance.Until.After(time.Now()) {
			log.Warnw("maintenance window is already in the past and will have no effect", "window", apiConf.Maintenance.String())
		} else {
			log.Infow("maintenance window scheduled", "window", apiConf.Maintenance.String())
		}
	}

	certGatewayKeys, err := csp.ParseCertGatewayKeys(viper.GetString(certGatewayPublicKeysKey))
	if err != nil {
		log.Fatalf("invalid %s: %v", certGatewayPublicKeysKey, err)
	}
	cspConf := &csp.Config{
		RootKey:                        bPrivKey,
		DB:                             database,
		NotificationTTL:                viper.GetDuration("otpExpiry"),
		NotificationCoolDownTime:       viper.GetDuration("otpCooldown"),
		MaxDailyChallengeSends:         viper.GetInt("cspMaxDailySends"),
		MaxSendBackoff:                 viper.GetDuration("cspMaxSendBackoff"),
		SendQuietPeriod:                viper.GetDuration("cspSendQuietPeriod"),
		MaxHourlyAuthFailures:          viper.GetInt("cspMaxHourlyAuthFailures"),
		NotificationQueueWorkers:       viper.GetInt("notificationWorkers"),
		NotificationQueueTTL:           viper.GetDuration("notificationQueueTTL"),
		NotificationBreakerMaxFailures: viper.GetInt("notificationBreakerMaxFailures"),
		NotificationBreakerCooldown:    viper.GetDuration("notificationBreakerCooldown"),
		DisableBlindCSP:                viper.GetBool(disableBlindCSPKey),
		CertGatewayKeys:                certGatewayKeys,
		VoterRefSecret:                 secret,
		SMSTestPrefixes:                smsTestPrefixes,
	}

	// overwrite the email notifications service with the SMTP service if the
	// required parameters are set and include it in the API configuration
	if smtpServer != "" {
		primaryMail := new(smtp.Email)
		if err := primaryMail.New(&smtp.Config{
			FromName:     emailFromName,
			FromAddress:  emailFromAddress,
			SMTPServer:   smtpServer,
			SMTPPort:     smtpPort,
			SMTPUsername: smtpUsername,
			SMTPPassword: smtpPassword,
		}); err != nil {
			log.Fatalf("could not create the email service: %v", err)
		}
		apiConf.MailService = primaryMail
		log.Infow("email service configured",
			"server", smtpServer,
			"port", smtpPort)
		// if a backup SMTP relay is configured, wrap the primary and backup in a
		// failover service. The backup shares the same sender identity (from
		// address/name); only the relay configuration differs.
		if backupSMTPServer != "" {
			backupMail := new(smtp.Email)
			if err := backupMail.New(&smtp.Config{
				FromName:     emailFromName,
				FromAddress:  emailFromAddress,
				SMTPServer:   backupSMTPServer,
				SMTPPort:     backupSMTPPort,
				SMTPUsername: backupSMTPUsername,
				SMTPPassword: backupSMTPPassword,
			}); err != nil {
				log.Fatalf("could not create the backup email service: %v", err)
			}
			apiConf.MailService = notifications.NewFailoverService(primaryMail, backupMail)
			log.Infow("backup email service configured",
				"backup server", backupSMTPServer,
				"backup port", backupSMTPPort)
		}
		cspConf.MailService = apiConf.MailService
		// load email templates
		if err := mailtemplates.Load(); err != nil {
			log.Fatalf("could not load email templates: %v", err)
		}
		log.Infow("email templates loaded",
			"templates", len(mailtemplates.Available()))
	} else if backupSMTPServer != "" {
		// guard against a confusing misconfiguration: a backup relay is useless
		// without a primary, and the primary block above was skipped.
		log.Warnw("backup SMTP relay configured but primary SMTP relay is not; backup will be ignored")
	}
	// smsCanary, when set, runs the SMS canary once the server is up
	var smsCanary func(context.Context)
	// create SMS notifications service if the required parameters are set and
	// include it in the API configuration
	if twilioAccountSid != "" && twilioAuthToken != "" && twilioFromNumber != "" {
		sms := new(twilio.SMS)
		smsConf := &twilio.Config{
			AccountSid:         twilioAccountSid,
			AuthToken:          twilioAuthToken,
			FromNumber:         twilioFromNumber,
			FallbackFromNumber: twilioFallbackFromNumber,
			VerifyServiceSID:   twilioVerifyServiceSID,
			DirectPrefixes:     twilioDirectPrefixes,
			Label:              environmentLabel,
		}
		// delivery status callbacks need the exact public https URL Twilio posts to
		// (and signs); the localhost default would only hand Twilio a dead link
		if u, err := url.Parse(server); err == nil && u.Scheme == "https" && u.Host != "" {
			smsConf.StatusCallbackURL = strings.TrimSuffix(server, "/") + api.SMSStatusCallbackRoute
			apiConf.SMSStatusHandler = sms.HandleStatusCallback
		}
		if err := sms.New(smsConf); err != nil {
			log.Fatalf("could not create the SMS service: %v", err)
		}
		apiConf.SMSService = sms
		cspConf.SMSService = sms
		log.Infow("SMS service created", "from", twilioFromNumber, "fallbackFrom", twilioFallbackFromNumber,
			"verifyService", twilioVerifyServiceSID, "directPrefixes", smsConf.DirectPrefixes, "statusCallback", smsConf.StatusCallbackURL)
		if smsCanaryNumber != "" {
			smsCanary = func(ctx context.Context) { sms.RunCanary(ctx, smsCanaryNumber, smsCanaryInterval) }
		}
	}
	// wrap the CSP SMS service with the test-prefix interceptor; leave apiConf.SMSService and the
	// canary on the real provider so delivery checks still reach a real phone
	if len(smsTestPrefixes) > 0 {
		cspConf.SMSService = &notifications.SMSTestPrefixService{
			Prefixes: smsTestPrefixes,
			Next:     cspConf.SMSService,
		}
	}

	// create the CSP service and include it in the API configuration
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if apiConf.CSP, err = csp.New(ctx, cspConf); err != nil {
		log.Fatalf("could not create the CSP service: %v", err)
		return
	}
	// background worker: reconcile a published question's status with the chain on demand (a status
	// change through the API, or a read of the process/question). Enqueues from the API handlers flow
	// through apiConf.StatusSyncer.
	syncer := statussync.New(ctx, &statussync.Config{
		DB:             database,
		Account:        acc,
		Interval:       viper.GetDuration("statusSyncInterval"),
		ConfirmTimeout: viper.GetDuration("statusSyncConfirmTimeout"),
		Paused:         apiConf.Maintenance.Active,
	})
	apiConf.StatusSyncer = syncer
	syncer.Start()
	apiConf.Subscriptions = subscriptions.New(&subscriptions.Config{
		DB: database,
	})
	// initialize the s3 like  object storage
	apiConf.ObjectStorage, err = objectstorage.New(&objectstorage.Config{
		DB: database,
	})
	if err != nil {
		log.Fatal(err)
	}
	// create the local API server
	api.New(ctx, apiConf).Start()
	if smsCanary != nil {
		go smsCanary(ctx)
	}
	log.Infow("server started", "host", host, "port", port, "environment", environment)
	// wait forever, as the server is running in a goroutine
	c := make(chan os.Signal, 1)
	signal.Notify(c, os.Interrupt, syscall.SIGTERM)
	<-c
}
