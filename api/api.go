// Package api provides the HTTP API for the Vocdoni SaaS Backend
//
//	@title		Vocdoni SaaS API
//	@version	1.0
//	@description.markdown
//	@termsOfService				http://swagger.io/terms/
//
//	@contact.name				API Support
//	@contact.url				https://vocdoni.io
//	@contact.email				info@vocdoni.io
//
//	@license.name				Apache 2.0
//	@license.url				http://www.apache.org/licenses/LICENSE-2.0.html
//
//	@host						localhost:8080
//	@BasePath					/
//	@schemes					http https
//
//	@securityDefinitions.apikey	BearerAuth
//	@in							header
//	@name						Authorization
//	@description				Type "Bearer" followed by a space and either a JWT (user session) or a
//	@description				scoped API key (prefixed "vsk_"). API keys are accepted only on endpoints
//	@description				that opt into key auth, and only when the key carries the required scope.
//
//	@tag.name					auth
//	@tag.description			Authentication operations
//
//	@tag.name					users
//	@tag.description			User management operations
//
//	@tag.name					organizations
//	@tag.description			Organization management operations
//
//	@tag.name					payments
//	@tag.description			Stripe wallet top-up checkout sessions and the payment webhook
//
//	@tag.name					processes
//	@tag.description			Multi-question voting process operations (create, publish, results, voter CSP flow)
//
//	@tag.name					vote
//	@tag.description			Vote relay operations
//
//	@tag.name					jobs
//	@tag.description			Async job status (member import, census publish, vote relay)
//
//	@tag.name					integrator
//	@tag.description			Integrator operations: managed organizations & API keys
//
//	@tag.name					storage
//	@tag.description			Object storage operations
//
//	@tag.name					health
//	@tag.description			Service health & info
package api

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/ethereum/go-ethereum/common"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/go-chi/cors"
	"github.com/go-chi/jwtauth/v5"
	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/hashicorp/golang-lru/v2/expirable"
	"github.com/vocdoni/saas-backend/account"
	"github.com/vocdoni/saas-backend/api/apicommon"
	"github.com/vocdoni/saas-backend/csp"
	"github.com/vocdoni/saas-backend/csp/handlers"
	"github.com/vocdoni/saas-backend/db"
	"github.com/vocdoni/saas-backend/internal"
	"github.com/vocdoni/saas-backend/notifications"
	"github.com/vocdoni/saas-backend/objectstorage"
	"github.com/vocdoni/saas-backend/orgtx"
	"github.com/vocdoni/saas-backend/subscriptions"
	dvoteapi "go.vocdoni.io/dvote/api"
	"go.vocdoni.io/dvote/apiclient"
	"go.vocdoni.io/dvote/log"
)

const (
	jwtExpiration = 360 * time.Hour // 15 days
	passwordSalt  = "vocdoni365"    // salt for password hashing
)

type Config struct {
	Host        string
	Port        int
	Secret      string
	Chain       string
	DB          *db.MongoStorage
	Client      *apiclient.HTTPclient
	Account     *account.Account
	MailService notifications.NotificationService
	SMSService  notifications.NotificationService
	WebAppURL   string
	ServerURL   string
	// FullTransparentMode if true allows signing all transactions and does not
	// modify any of them.
	FullTransparentMode bool
	// Subscriptions permissions manager
	Subscriptions *subscriptions.Subscriptions
	// Object storage
	ObjectStorage *objectstorage.Client
	CSP           *csp.CSP
	// OAuth service URL
	OAuthServiceURL string
	// OriginSecret, when set, is the value the edge proxy puts in the X-Origin-Secret header.
	// Requests without it are refused, so the origin can't be reached around the proxy and its
	// rate limits (e.g. through the hosting provider's default domain).
	OriginSecret string
	// Maintenance, when set, is the scheduled downtime announced on every response and enforced
	// on writes, see maintenance.
	Maintenance *MaintenanceWindow
	// OTPExpiry overrides the validity window for all one-time codes (account
	// verification, password reset). Zero uses notifications.DefaultOTPExpiry.
	OTPExpiry time.Duration
	// OTPCooldown overrides the anti-spam rate limit between notification
	// requests for the same account. Zero uses notifications.DefaultOTPCooldown.
	OTPCooldown time.Duration
	// NotificationsSyncDelivery makes sendMail block until the notification has
	// actually been delivered (or given up) instead of returning as soon as it
	// is enqueued. It exists to make tests deterministic — a handler that sends
	// mail then returns guarantees the mail is in the (fake) inbox by the time
	// the HTTP response is observed, restoring the happens-before that the async
	// queue otherwise breaks. Leave false in production.
	NotificationsSyncDelivery bool
	// StatusSyncer enqueues question status reconciliations with the background
	// syncer. Nil only when left unwired (e.g. tests) — enqueues become no-ops.
	StatusSyncer StatusEnqueuer
	// VoteOnChainLookup overrides how /processes/{id}/check and the admin participants list
	// ask the chain whether a vote is on chain. Nil (production) uses Account, bounded by the
	// lookup slots shared with POST /votes/verify. Tests set it to inject lookup failures.
	VoteOnChainLookup handlers.VoteOnChainLookup
	// SMSStatusHandler receives Twilio's delivery status callbacks. Nil leaves the route unregistered.
	SMSStatusHandler http.HandlerFunc
	// MetricsToken, when set, serves Prometheus metrics on /metrics to requests bearing it.
	// Empty leaves the route unregistered.
	MetricsToken string
}

// StatusEnqueuer hands question status reconciliations to the background syncer. It is satisfied by
// *statussync.Syncer; a nil StatusEnqueuer (e.g. an API built without one in tests) makes enqueues
// no-ops (see a.enqueueConfirm / a.enqueueReconcile).
type StatusEnqueuer interface {
	// EnqueueConfirm polls the chain until the question (by on-chain id) reaches expected.
	EnqueueConfirm(upstreamID internal.HexBytes, expected string)
	// EnqueueReconcile does one background chain read and converges the stored status to it; known
	// is the status just served, used to guard the write against a concurrent change.
	EnqueueReconcile(upstreamID internal.HexBytes, known string)
}

// API type represents the API HTTP server with JWT authentication capabilities.
type API struct {
	db              *db.MongoStorage
	auth            *jwtauth.JWTAuth
	host            string
	port            int
	router          *chi.Mux
	client          *apiclient.HTTPclient
	account         *account.Account
	mail            notifications.NotificationService
	sms             notifications.NotificationService
	ctx             context.Context
	notifyQueue     *notifications.Queue
	secret          string
	webAppURL       string
	serverURL       string
	transparentMode bool
	subscriptions   *subscriptions.Subscriptions
	objectStorage   *objectstorage.Client
	csp             *csp.CSP
	oauthServiceURL string
	originSecret    string
	maintenance     *MaintenanceWindow
	smsStatus       http.HandlerFunc
	metricsToken    string
	stripeHandlers  *StripeHandlers
	// paymentGW is the seam to Stripe's one-time checkout used by pay-per-process
	// billing; nil when the Stripe service is unavailable. Tests install a fake.
	paymentGW paymentGateway
	// orgTxQueue runs publish attempts; relayTxQueue runs public vote relays. Separate so
	// neither class starves the other.
	orgTxQueue   *txQueue
	relayTxQueue *txQueue
	orgTxLocks   *orgTxMutex
	heldTxJobs   *heldTxJobs
	// ledgerFollowUps holds the ledger jobs whose follow-up batch (ledgerJob.then) is still to send
	ledgerFollowUps sync.Map
	// ledger hands out organization nonces and confirms org txs (orgtx); nil without an account
	ledger *orgtx.Ledger
	// walletLocks serializes charges against one integrator's prepaid wallet
	walletLocks *orgTxMutex
	// censusGrowthLocks makes the pay-per-process growth check and the census write it
	// allows one step per organization, so parallel growth cannot pass the same check
	censusGrowthLocks *orgTxMutex
	// managedOrgLocks makes the unfunded integrator's managed-organization cap and the creation it
	// allows one step per integrator, so parallel creations cannot pass the same count
	managedOrgLocks *orgTxMutex
	// publishFault, when set, runs at the start of every publish attempt and fails it with what it
	// returns. A test seam for the retry and credit-back paths; nil in production.
	publishFault func() error
	// publishPreJobFault, when set, runs in a publish request between the wallet debit and the
	// job's creation and fails the request with what it returns; publishMinedFault runs in a
	// publish attempt once a submitted batch is mined and recorded. Test seams for a failure after
	// the payment and a failure after mining; nil in production. publishSubmittedHook runs right
	// after a batch is submitted, before the claim is checked again: a seam for a claim that goes
	// stale once something is on its way to the chain.
	publishPreJobFault   func() error
	publishMinedFault    func() error
	publishSubmittedHook func()
	// publishChainOverride, when set, is what resolvePublishTxs asks instead of the account. A test
	// seam; nil in production.
	publishChainOverride publishTxChain
	// publishSubmitFault, when set, runs before every batch the org tx ledger sends, once its txs
	// are recorded, and an error it returns is taken as the send's own (a lost request);
	// publishSubmittedFault runs right after a batch was submitted and its outcome recorded, and
	// fails the attempt with what it returns. Test seams; nil in production. The first is atomic:
	// every org tx send, on any goroutine, reads it.
	publishSubmitFault    atomic.Pointer[func() error]
	publishSubmittedFault func() error
	// ledgerTxMinedFault, when set, runs before the ledger confirmer looks up a tx, and an error it
	// returns is the lookup's own (the record stays live). Test seam; nil in production.
	ledgerTxMinedFault atomic.Pointer[func(hash internal.HexBytes) error]
	// writerLocks makes the write-seat cap check (OrgCanAddWriter) and the invitation or role
	// write it allows one step per organization, so parallel invites cannot pass the same check.
	// ponytail: in-memory, like orgTxLocks — one API instance; a DB-side conditional write if that changes
	writerLocks *orgTxMutex
	// teardowns holds the managed organizations being deleted: draft creation, publish and every
	// wallet debit refuse them, so nothing is created or debited behind the teardown's draft sweep.
	// ponytail: in-memory, like orgTxLocks — one API instance; a DB marker if that changes
	teardowns    sync.Map
	otpExpiry    time.Duration
	otpCooldown  time.Duration
	notifySync   bool
	statusSyncer StatusEnqueuer
	// metadataEditsRunning holds the hex ids of the processes whose metadata edit job is running on
	// a tx worker, which owns the edit's outcome until it records it (see settleMetadataEdit).
	metadataEditsRunning sync.Map
	electionCache        *lru.Cache[string, *dvoteapi.Election]
	// liveElectionCache holds not-yet-final legacy elections for legacyLiveElectionTTL.
	liveElectionCache *expirable.LRU[string, *dvoteapi.Election]
	// legacyProjectionCache holds fully-final legacy records already projected onto /processes.
	legacyProjectionCache *lru.Cache[string, *apicommon.VotingProcessResponse]
	// electionReads coalesces, caches and bounds the public read paths' election fetches.
	electionReads *electionReads
	// voteOnChain tells whether a vote is on chain (see Config.VoteOnChainLookup).
	voteOnChain handlers.VoteOnChainLookup
	// draftLocks makes the draft cap check (OrgCanCreateVotingProcessDraft) and the draft write it
	// allows one step per organization, so parallel creations cannot pass the same count.
	// ponytail: in-memory, like orgTxLocks — one API instance; a DB-side conditional write if that changes
	draftLocks *orgTxMutex
}

// startLedger starts the org tx ledger and its confirmer. It adopts the jobs a previous process
// left before superviseTxJobs first sweeps them.
func (a *API) startLedger() {
	if a.account == nil {
		return // cmd/userdel: no chain, no org txs
	}
	a.ledger = orgtx.New(orgtx.Config{
		DB:    a.db,
		Chain: ledgerChain{Account: a.account, a: a},
		Lock: func(ctx context.Context, org common.Address) (func(), error) {
			l, err := a.orgTxLocks.lockCtx(ctx, org)
			if err != nil {
				return nil, err
			}
			return l.Unlock, nil
		},
		Confirm:      a.enqueueConfirm,
		Reconcile:    a.enqueueReconcile, // unthrottled: a dead tx is rare and must converge now
		ResendCensus: a.resendCensusResize,
		Paused:       func() bool { return a.maintenance.Active(time.Now()) },
		FollowingUp: func(jobID string) bool {
			_, ok := a.ledgerFollowUps.Load(jobID)
			return ok
		},
		Hold:    a.heldTxJobs.hold,
		Release: a.heldTxJobs.release,
	})
	// the previous process's jobs go stale only after db.TxJobStaleAfter: retry a slow start
	for attempt := 1; attempt <= 3; attempt++ {
		err := a.ledger.Start()
		if err == nil {
			break
		}
		log.Warnw("could not take over the org txs of a previous process", "attempt", attempt, "error", err)
		if attempt < 3 {
			time.Sleep(time.Second)
		}
	}
	go a.ledger.Run(a.ctx)
}

// enqueueConfirm asks the status syncer to confirm a status change landed on-chain; a no-op when
// the syncer is disabled.
func (a *API) enqueueConfirm(upstreamID internal.HexBytes, expected string) {
	if a.statusSyncer != nil {
		a.statusSyncer.EnqueueConfirm(upstreamID, expected)
	}
}

// enqueueReconcile asks the status syncer to refresh a question's stored status from the chain in
// the background; a no-op when the syncer is disabled.
func (a *API) enqueueReconcile(upstreamID internal.HexBytes, known string) {
	if a.statusSyncer != nil {
		a.statusSyncer.EnqueueReconcile(upstreamID, known)
	}
}

// statusReconcileMinAge throttles read-triggered reconciles: a question synced more recently than
// this is not re-enqueued, bounding chain reads from the public question endpoint under load.
const statusReconcileMinAge = 30 * time.Second

// enqueueReconcileIfStale enqueues a background reconcile for a published question, unless it is a
// draft (no on-chain id) or was synced within statusReconcileMinAge. Safe to call when the syncer
// is disabled.
func (a *API) enqueueReconcileIfStale(q *db.VotingProcessQuestion) {
	if a.statusSyncer == nil || len(q.UpstreamID) == 0 {
		return
	}
	if !q.SyncedAt.IsZero() && time.Since(q.SyncedAt) < statusReconcileMinAge {
		return
	}
	a.enqueueReconcile(q.UpstreamID, q.Status)
}

// enqueueParentReconcileIfStale is enqueueReconcileIfStale for a process's parent election.
func (a *API) enqueueParentReconcileIfStale(vp *db.VotingProcess) {
	if a.statusSyncer == nil || len(vp.UpstreamID) == 0 {
		return
	}
	if !vp.UpstreamSyncedAt.IsZero() && time.Since(vp.UpstreamSyncedAt) < statusReconcileMinAge {
		return
	}
	a.enqueueReconcile(vp.UpstreamID, vp.UpstreamStatus)
}

// New creates a new API HTTP server. It does not start the server. Use Start() for that.
func New(ctx context.Context, conf *Config) *API {
	if conf == nil {
		return nil
	}
	// normalize once so every storage reference built from it — and the local-reference
	// match on read — is consistent and never yields a "//storage/" prefix.
	conf.ServerURL = strings.TrimRight(conf.ServerURL, "/")
	// Set the ServerURL for the ObjectStorageClient
	if conf.ObjectStorage != nil {
		conf.ObjectStorage.ServerURL = conf.ServerURL
	}

	otpExpiry := conf.OTPExpiry
	if otpExpiry <= 0 {
		otpExpiry = notifications.DefaultOTPExpiry
	}
	otpCooldown := conf.OTPCooldown
	if otpCooldown <= 0 {
		otpCooldown = notifications.DefaultOTPCooldown
	}

	var notifyQueue *notifications.Queue
	if conf.MailService != nil || conf.SMSService != nil {
		notifyQueue = notifications.NewQueue(ctx, notifications.QueueConfig{
			MailService: conf.MailService,
			SMSService:  conf.SMSService,
		})
	}

	// lru.New only fails on a non-positive size, and the size is a positive constant.
	electionCache, _ := lru.New[string, *dvoteapi.Election](legacyElectionCacheSize)
	liveElectionCache := expirable.NewLRU[string, *dvoteapi.Election](legacyElectionCacheSize, nil, legacyLiveElectionTTL)
	legacyProjectionCache, _ := lru.New[string, *apicommon.VotingProcessResponse](legacyElectionCacheSize)

	a := &API{
		ctx:                   ctx,
		db:                    conf.DB,
		auth:                  jwtauth.New("HS256", []byte(conf.Secret), nil),
		host:                  conf.Host,
		port:                  conf.Port,
		client:                conf.Client,
		account:               conf.Account,
		mail:                  conf.MailService,
		sms:                   conf.SMSService,
		notifyQueue:           notifyQueue,
		secret:                conf.Secret,
		webAppURL:             conf.WebAppURL,
		serverURL:             conf.ServerURL,
		transparentMode:       conf.FullTransparentMode,
		subscriptions:         conf.Subscriptions,
		objectStorage:         conf.ObjectStorage,
		csp:                   conf.CSP,
		oauthServiceURL:       conf.OAuthServiceURL,
		originSecret:          conf.OriginSecret,
		maintenance:           conf.Maintenance,
		smsStatus:             conf.SMSStatusHandler,
		metricsToken:          conf.MetricsToken,
		orgTxLocks:            newOrgTxMutex(),
		walletLocks:           newOrgTxMutex(),
		censusGrowthLocks:     newOrgTxMutex(),
		managedOrgLocks:       newOrgTxMutex(),
		writerLocks:           newOrgTxMutex(),
		otpExpiry:             otpExpiry,
		otpCooldown:           otpCooldown,
		notifySync:            conf.NotificationsSyncDelivery,
		statusSyncer:          conf.StatusSyncer,
		electionCache:         electionCache,
		liveElectionCache:     liveElectionCache,
		legacyProjectionCache: legacyProjectionCache,
		draftLocks:            newOrgTxMutex(),
	}
	a.electionReads = newElectionReads(func(id internal.HexBytes) (*dvoteapi.Election, error) {
		return a.account.Election(id)
	})
	a.voteOnChain = conf.VoteOnChainLookup
	if a.voteOnChain == nil {
		a.voteOnChain = a.lookupVoteOnChain
	}
	a.startTxQueues()
	a.startLedger()
	// heartbeat this process's pending tx jobs and close those stranded by a process that died
	// (see superviseTxJobs).
	go a.superviseTxJobs()
	// post the wallet movements whose own write sequence a crash cut short, so the wallet ledger
	// matches every balance; any later touch of a wallet posts its own anyway
	if err := a.db.DrainUnpostedWalletEntries(); err != nil {
		log.Warnw("could not post unposted wallet movements at startup", "error", err)
	}
	// and the add-on releases a crash cut short after their credit-back; a sibling's quote and the
	// owing process's next touch apply them anyway
	if err := a.db.ReleaseOwedOrgAddOns(); err != nil {
		log.Warnw("could not apply owed add-on releases at startup", "error", err)
	}
	// clear any publishing markers stranded by a previous crash/restart so those processes are
	// publishable again (see reconcileStalePublishing).
	a.reconcileStalePublishing()
	// markers a restart found still fresh belonged to workers that died with it too; sweep again
	// once they are stale. Only stale markers are touched, so a live publish (whose worker keeps
	// its marker fresh) is never swept.
	time.AfterFunc(db.PublishStaleAfter, a.reconcileStalePublishing)
	return a
}

// Start starts the API HTTP server and the notification queue (non blocking).
func (a *API) Start() {
	if a.notifyQueue != nil {
		a.notifyQueue.Start()
		// Drain the Done channel so workers never block on a full channel.
		// The API does not need per-item outcome tracking; CSP has its own
		// forwardResults() goroutine that drains the inner queue it owns.
		go func() {
			for {
				select {
				case <-a.ctx.Done():
					return
				case item, ok := <-a.notifyQueue.Done:
					if !ok {
						return
					}
					if item != nil && !item.Success {
						log.Warnw("notification delivery failed", "label", item.Label, "retries", item.Retries)
					}
				}
			}
		}()
	}
	go func() {
		// socket deadlines: the Timeout middleware only cancels the request context, it cannot
		// unblock a handler stuck reading from or writing to a slow client, and without an idle
		// timeout keep-alive connections opened by a request flood are held forever.
		server := &http.Server{
			Addr:              fmt.Sprintf("%s:%d", a.host, a.port),
			Handler:           a.initRouter(),
			ReadHeaderTimeout: serverReadHeaderTimeout,
			ReadTimeout:       serverReadTimeout,
			WriteTimeout:      serverWriteTimeout,
			IdleTimeout:       serverIdleTimeout,
		}
		if err := server.ListenAndServe(); err != nil {
			log.Fatalf("failed to start the API server: %v", err) //revive:disable:deep-exit
		}
	}()
}

// router creates the router with all the routes and middleware.
//
//revive:disable:function-length
func (a *API) initRouter() http.Handler {
	// Create the router with a basic middleware stack
	r := chi.NewRouter()
	r.Use(cors.New(cors.Options{
		AllowedOrigins:   []string{"*"},
		AllowedMethods:   []string{"GET", "POST", "PUT", "DELETE", "OPTIONS"},
		AllowedHeaders:   []string{"Accept", "Authorization", "Content-Type", "X-CSRF-Token"},
		ExposedHeaders:   []string{maintenanceHeader, "Retry-After"}, // readable by browser clients
		AllowCredentials: true,
		MaxAge:           300, // Maximum value not ignored by any of major browsers
	}).Handler)
	r.Use(middleware.Logger)
	r.Use(middleware.Recoverer)
	if a.originSecret != "" {
		r.Use(requireOriginSecret(a.originSecret))
	}
	// maintenance header before throttle so 429 responses also carry X-Maintenance-Window
	r.Use(maintenance(a.maintenance, time.Now))
	r.Use(middleware.Throttle(100))
	r.Use(middleware.ThrottleBacklog(5000, 40000, 60*time.Second))
	r.Use(middleware.Timeout(45 * time.Second))
	// set lang param in context
	r.Use(a.setLang)

	a.csp.PasswordSalt = passwordSalt
	cspHandlers := handlers.New(a.csp, a.db, a.voteOnChain)

	// Initialize Stripe service
	if err := a.InitializeStripeService(); err != nil {
		log.Errorf("failed to initialize Stripe service: %v", err)
		// Don't fail completely, but log the error
	}

	// handle registers a route. All non-read methods (POST, PUT, DELETE) are wrapped with
	// maintenanceWriteBlock so a new write route is blocked by default without any explicit
	// marking. Use handleExempt for the small set of POST routes that must stay reachable
	// through the window (login and token refresh, read-only POSTs, the support ticket, the
	// Twilio status callback).
	handle := func(r chi.Router, method, pattern string, h http.HandlerFunc) {
		log.Infow("new route", "method", method, "path", pattern)
		if method != http.MethodGet && method != http.MethodHead && method != http.MethodOptions {
			h = maintenanceWriteBlock(a.maintenance, time.Now, h)
		}
		switch method {
		case http.MethodGet:
			r.Get(pattern, h)
		case http.MethodPut:
			r.Put(pattern, h)
		case http.MethodPost:
			r.Post(pattern, h)
		case http.MethodDelete:
			r.Delete(pattern, h)
		default:
			log.Errorf("unsupported method %s in api initRouter", method)
		}
	}
	// handleExempt registers a POST route that is exempt from maintenance blocking: login and
	// token refresh (the OAuth login refuses sign-ups itself), read-only POSTs (check, weight,
	// sign-info, census validation, votes/verify), the support ticket and the Twilio status
	// callback, which only updates metrics. TestMaintenanceRouter keeps its own list of them.
	handleExempt := func(r chi.Router, pattern string, h http.HandlerFunc) {
		log.Infow("new route", "method", "POST", "path", pattern)
		r.Post(pattern, h)
	}

	// protected routes
	r.Group(func(r chi.Router) {
		// seek, verify and validate JWT tokens
		r.Use(jwtauth.Verifier(a.auth))
		// handle valid JWT tokens
		r.Use(a.authenticator)
		r.Use(limitBody(maxProtectedBodyBytes))

		handleExempt(r, authRefresTokenEndpoint, a.refreshTokenHandler)
		handle(r, http.MethodGet, authAddressesEndpoint, a.organizationAddressesHandler)
		handle(r, http.MethodPost, oauthLinkEndpoint, a.oauthLinkHandler)
		handle(r, http.MethodDelete, oauthUnlinkEndpoint, a.oauthUnlinkHandler)
		handle(r, http.MethodGet, usersMeEndpoint, a.userInfoHandler)
		handle(r, http.MethodPut, usersMeEndpoint, a.updateUserInfoHandler)
		handle(r, http.MethodPost, usersMeEmailVerifyEndpoint, a.updateUserEmailVerifyHandler)
		handle(r, http.MethodPut, usersPasswordEndpoint, a.updateUserPasswordHandler)
		handle(r, http.MethodPost, usersMePasswordSetupEndpoint, a.requestPasswordSetupHandler)
		handle(r, http.MethodPost, usersMePasswordSetupVerifyEndpoint, a.verifyPasswordSetupHandler)
		handle(r, http.MethodPost, organizationsEndpoint, a.createOrganizationHandler)
		handle(r, http.MethodPut, organizationEndpoint, a.updateOrganizationHandler)
		handle(r, http.MethodGet, organizationUsersEndpoint, a.organizationUsersHandler)
		handle(r, http.MethodPost, organizationAddUserEndpoint, a.inviteOrganizationUserHandler)
		handle(r, http.MethodPut, organizationUpdateUserEndpoint, a.updateOrganizationUserHandler)
		handle(r, http.MethodDelete, organizationDeleteUserEndpoint, a.removeOrganizationUserHandler)
		handle(r, http.MethodGet, organizationCensusesEndpoint, a.organizationCensusesHandler)
		handle(r, http.MethodGet, organizationPendingUsersEndpoint, a.pendingOrganizationUsersHandler)
		handle(r, http.MethodPut, organizationHandlePendingInvitationEndpoint, a.updatePendingUserInvitationHandler)
		handle(r, http.MethodDelete, organizationHandlePendingInvitationEndpoint, a.deletePendingUserInvitationHandler)
		handle(r, http.MethodGet, organizationMembersEndpoint, a.organizationMembersHandler)
		handle(r, http.MethodPost, organizationAddMembersEndpoint, a.addOrganizationMembersHandler)
		handle(r, http.MethodPut, organizationUpsertMemberEndpoint, a.upsertOrganizationMemberHandler)
		handle(r, http.MethodDelete, organizationDeleteMembersEndpoint, a.deleteOrganizationMembersHandler)
		handle(r, http.MethodPost, organizationMetaEndpoint, a.addOrganizationMetaHandler)
		handle(r, http.MethodPut, organizationMetaEndpoint, a.updateOrganizationMetaHandler)
		handle(r, http.MethodGet, organizationMetaEndpoint, a.organizationMetaHandler)
		handle(r, http.MethodDelete, organizationMetaEndpoint, a.deleteOrganizationMetaHandler)
		// support stays reachable: the ticket sends a support email and writes nothing
		handleExempt(r, organizationCreateTicketEndpoint, a.organizationCreateTicket)
		handle(r, http.MethodPost, organizationGroupsEndpoint, a.createOrganizationMemberGroupHandler)
		handle(r, http.MethodGet, organizationGroupsEndpoint, a.organizationMemberGroupsHandler)
		handle(r, http.MethodGet, organizationGroupEndpoint, a.organizationMemberGroupHandler)
		handle(r, http.MethodGet, organizationGroupMembersEndpoint, a.listOrganizationMemberGroupsHandler)
		handle(r, http.MethodPut, organizationGroupEndpoint, a.updateOrganizationMemberGroupHandler)
		handle(r, http.MethodDelete, organizationGroupEndpoint, a.deleteOrganizationMemberGroupHandler)
		handle(r, http.MethodGet, jobsEndpoint, a.jobsHandler)
		handle(r, http.MethodPost, managedOrganizationsEndpoint, a.createManagedOrganizationHandler)
		handle(r, http.MethodGet, managedOrganizationsEndpoint, a.managedOrganizationsHandler)
		handle(r, http.MethodDelete, managedOrganizationEndpoint, a.deleteManagedOrganizationHandler)
		handle(r, http.MethodPut, managedOrganizationEndpoint, a.updateManagedOrganizationHandler)
		handle(r, http.MethodGet, integratorEndpoint, a.integratorInfoHandler)
		handle(r, http.MethodGet, walletEndpoint, a.walletHandler)
		handle(r, http.MethodPost, walletTopUpEndpoint, a.createWalletTopUpHandler)
		handle(r, http.MethodGet, walletInvoiceEndpoint, a.walletInvoiceHandler)
		handle(r, http.MethodPost, integratorOrgAPIKeysEndpoint, a.createAPIKeyHandler)
		handle(r, http.MethodGet, integratorOrgAPIKeysEndpoint, a.apiKeysHandler)
		handle(r, http.MethodDelete, integratorOrgAPIKeyEndpoint, a.revokeAPIKeyHandler)
		// late-bound: a method value would capture a.stripeHandlers as it is at router-build time
		handle(r, http.MethodGet, walletCheckoutSession, func(w http.ResponseWriter, r *http.Request) {
			a.stripeHandlers.GetCheckoutSession(w, r)
		})
		handle(r, http.MethodPost, objectStorageUploadTypedEndpoint, a.objectStorage.UploadImageWithFormHandler)
		// multi-question voting processes: authoring (the GET reads are public — see below)
		handle(r, http.MethodPost, processesCreateEndpoint, a.createVotingProcessHandler)
		handleExempt(r, processesCensusValidateEndpoint, a.validateProcessCensusHandler)
		handle(r, http.MethodPut, processesEndpoint, a.updateVotingProcessHandler)
		handle(r, http.MethodPut, processesMetadataEndpoint, a.updateVotingProcessMetadataHandler)
		handle(r, http.MethodGet, processesValidateEndpoint, a.validateVotingProcessHandler)
		handle(r, http.MethodPost, processesPublishEndpoint, a.publishVotingProcessHandler)
		handle(r, http.MethodGet, processesPriceEndpoint, a.processPriceHandler)
		handle(r, http.MethodPost, processesCheckoutEndpoint, a.createProcessCheckoutHandler)
		handle(r, http.MethodGet, processesCheckoutEndpoint, a.processCheckoutStatusHandler)
		handle(r, http.MethodDelete, processesCheckoutEndpoint, a.cancelProcessCheckoutHandler)
		handle(r, http.MethodPost, processesCensusCheckoutEndpoint, a.createProcessCensusCheckoutHandler)
		handle(r, http.MethodPut, processesQuestionsStatusEndpoint, a.setVotingProcessQuestionsStatusHandler)
		handle(r, http.MethodPut, processesQuestionStatusEndpoint, a.setVotingProcessQuestionStatusHandler)
		handle(r, http.MethodPut, processesEndDateEndpoint, a.setVotingProcessEndDateHandler)
		handle(r, http.MethodDelete, processesEndpoint, a.deleteVotingProcessHandler)
		handle(r, http.MethodGet, processesParticipantsEndpoint, a.votingProcessParticipantsHandler)
		handle(r, http.MethodPut, processesCensusEndpoint, a.updateVotingProcessCensusHandler)
		handle(r, http.MethodDelete, processesCensusEndpoint, a.removeVotingProcessCensusHandler)
		handle(r, http.MethodPut, processesQuestionCensusEndpoint, a.updateVotingProcessQuestionCensusHandler)
	})

	// Public routes
	r.Group(func(r chi.Router) {
		r.Use(limitBody(maxPublicBodyBytes))
		handle(r, http.MethodGet, "/ping", func(w http.ResponseWriter, _ *http.Request) {
			if _, err := w.Write([]byte(".")); err != nil {
				log.Warnw("failed to write ping response", "error", err)
			}
		})
		handle(r, http.MethodGet, infoEndpoint, a.InfoHandler)
		if a.smsStatus != nil {
			// exempt: it writes nothing (signature check and metrics only) and Twilio does not
			// retry it, so refusing it would just drop the canary's delivery statuses.
			handleExempt(r, SMSStatusCallbackRoute, a.smsStatus)
		}
		if a.metricsToken != "" {
			handle(r, http.MethodGet, metricsEndpoint, requireBearer(a.metricsToken, promhttp.Handler()).ServeHTTP)
		}

		handleExempt(r, authLoginEndpoint, a.authLoginHandler)
		handleExempt(r, oauthLoginEndpoint, a.oauthLoginHandler)
		handle(r, http.MethodPost, usersEndpoint, a.registerHandler)
		handle(r, http.MethodPost, verifyUserEndpoint, a.verifyUserAccountHandler)
		handle(r, http.MethodGet, verifyUserCodeEndpoint, a.userVerificationCodeInfoHandler)
		handle(r, http.MethodPost, verifyUserCodeEndpoint, a.resendUserVerificationCodeHandler)
		handle(r, http.MethodPost, usersRecoveryPasswordEndpoint, a.recoverUserPasswordHandler)
		handle(r, http.MethodPost, usersResetPasswordEndpoint, a.resetUserPasswordHandler)
		handle(r, http.MethodGet, organizationEndpoint, a.organizationInfoHandler)
		handle(r, http.MethodPost, organizationAcceptUserEndpoint, a.acceptOrganizationUserInvitationHandler)
		handle(r, http.MethodGet, organizationRolesEndpoint, a.organizationRolesHandler)
		handle(r, http.MethodGet, organizationTypesEndpoint, a.organizationsTypesHandler)
		handle(r, http.MethodGet, organizationLanguagesEndpoint, a.organizationsLanguagesHandler)
		handle(r, http.MethodGet, pricingEndpoint, a.pricingHandler)
		// late-bound: a.stripeHandlers may still be nil at router-build time. Live Stripe redelivers
		// a refused webhook for up to 3 days; sandbox (stage) retries only 3 times over a few hours,
		// so resend those from the dashboard after a long stage window.
		handle(r, http.MethodPost, paymentsWebhook, func(w http.ResponseWriter, r *http.Request) {
			a.stripeHandlers.HandleWebhook(w, r)
		})
		handle(r, http.MethodGet, objectStorageDownloadTypedEndpoint, a.objectStorage.DownloadImageInlineHandler)
		handle(r, http.MethodGet, jobStatusEndpoint, a.jobStatusHandler)
		handle(r, http.MethodPost, voteEndpoint, a.relayVoteHandler)
		handle(r, http.MethodPost, votesEndpoint, a.relayVotesHandler)
		handleExempt(r, votesVerifyEndpoint, a.verifyVotesHandler)
		// multi-question voting processes: public voter reads + CSP. The process list and single-read
		// are public for published processes; drafts + per-question eligibility are gated in-handler to
		// a manager/admin (or a voting:write API key) via optionalManager.
		handle(r, http.MethodGet, processesCreateEndpoint, a.listVotingProcessesHandler)
		handle(r, http.MethodGet, processesEndpoint, a.votingProcessInfoHandler)
		handle(r, http.MethodGet, processesMetadataEndpoint, a.votingProcessMetadataHandler)
		handle(r, http.MethodGet, processesQuestionEndpoint, a.votingProcessQuestionHandler)
		handle(r, http.MethodGet, processesParticipantEndpoint, a.votingProcessParticipantHandler)
		handle(r, http.MethodGet, processesResultsEndpoint, a.votingProcessResultsHandler)
		handleExempt(r, processesCheckEndpoint, cspHandlers.ProcessCheckHandler)
		handle(r, http.MethodPost, processesAuthEndpoint, cspHandlers.ProcessAuthHandler)
		handle(r, http.MethodPost, processesAuthResendEndpoint, cspHandlers.ProcessAuthResendHandler)
		handle(r, http.MethodPost, processesSignEndpoint, cspHandlers.ProcessSignHandler)
		handle(r, http.MethodPost, processesSignBatchEndpoint, cspHandlers.ProcessSignBatchHandler)
		handle(r, http.MethodPost, processesBlindPointEndpoint, cspHandlers.ProcessBlindPointHandler)
		handle(r, http.MethodPost, processesBlindSignEndpoint, cspHandlers.ProcessBlindSignHandler)
		handleExempt(r, processesWeightEndpoint, cspHandlers.ProcessWeightHandler)
		handleExempt(r, processesSignInfoEndpoint, cspHandlers.ProcessSignInfoHandler)
		handle(r, http.MethodPost, certAuthAssertionsEndpoint, cspHandlers.CertAssertionHandler)
	})
	a.router = r
	return r
}
