package api

import (
	"context"
	"crypto/subtle"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/jwtauth/v5"
	"github.com/lestrrat-go/jwx/v3/jwt"
	"github.com/vocdoni/saas-backend/api/apicommon"
	"github.com/vocdoni/saas-backend/db"
	"github.com/vocdoni/saas-backend/errors"
	"go.vocdoni.io/dvote/log"
)

// bearerToken extracts the bearer credential from the Authorization header, or "" if absent.
func bearerToken(r *http.Request) string {
	const prefix = "Bearer "
	h := r.Header.Get("Authorization")
	if len(h) > len(prefix) && strings.EqualFold(h[:len(prefix)], prefix) {
		return h[len(prefix):]
	}
	return ""
}

// Sentinel errors returned by userFromToken so callers can map them to the right response (or, for
// the optional path, treat any of them as "anonymous").
var (
	errInvalidUserClaim = fmt.Errorf("invalid or missing userId claim")
	errUserNotVerified  = fmt.Errorf("user account not verified")
	errSessionRevoked   = fmt.Errorf("session is no longer valid")
)

// userFromToken resolves and validates the user referenced by an already signature/temporal-verified
// JWT (the userId claim carries the user's immutable numeric ID). It is shared by authenticator
// (required auth) and optionalUser (optional auth): the callers verify the token first (via the
// Verifier middleware or jwtauth.VerifyToken), and this does the claim → user → verified → session
// version checks in one place so the two paths cannot drift. Returns a nil user with a typed error
// the caller maps to a response.
//
// Tokens minted before the ID-subject change carried the user's email in userId; they are rejected
// (the claim does not parse as an ID), because an email can be freed by its owner and re-registered
// by someone else, which would hand the old session to the new account — and they carry no session
// version to check revocation against.
func (a *API) userFromToken(token jwt.Token) (*db.User, error) {
	if token == nil || jwt.Validate(token, jwt.WithRequiredClaim("userId")) != nil {
		return nil, errInvalidUserClaim
	}
	var subject string
	if err := token.Get("userId", &subject); err != nil {
		return nil, errInvalidUserClaim
	}
	userID, err := strconv.ParseUint(subject, 10, 64)
	if err != nil {
		return nil, errInvalidUserClaim
	}
	user, err := a.db.User(userID)
	if err != nil {
		return nil, err // db.ErrNotFound or an unexpected DB error
	}
	if !user.Verified {
		return nil, errUserNotVerified
	}
	// reject tokens minted before the last credential change (password/email update or reset):
	// the session version is bumped on those events to revoke every outstanding session
	var version string
	if err := token.Get("sessionVersion", &version); err != nil {
		return nil, errSessionRevoked
	}
	if version != strconv.FormatUint(user.SessionVersion, 10) {
		return nil, errSessionRevoked
	}
	return user, nil
}

// optionalUser resolves the authenticated user from an optional JWT bearer token, or nil when the
// request is anonymous or the token is absent/invalid/unverified. Unlike authenticator it never
// writes a response — it lets an otherwise-public handler reveal extra data to an authenticated
// user without requiring auth. JWT sessions only (API keys, which require a per-route scope, are
// not resolved here).
func (a *API) optionalUser(r *http.Request) *db.User {
	raw := bearerToken(r)
	if raw == "" || looksLikeAPIKey(raw) {
		return nil
	}
	token, err := jwtauth.VerifyToken(a.auth, raw) // verifies signature + temporal claims (exp/nbf/iat)
	if err != nil {
		return nil
	}
	user, err := a.userFromToken(token) // any error → treat as anonymous
	if err != nil {
		return nil
	}
	return user
}

// apiKeyActingUser loads the verified db.User an API key acts as (its CreatedBy owner), or nil if that
// user is missing or unverified. Single source of truth for "which user does a key act as", shared by
// authenticateAPIKey (required auth) and userFromAPIKey (optional public-read auth) so the two cannot
// drift — a future hardening check on the acting user (e.g. a suspended-user flag) lives here once.
//
// The returned user is a copy whose role list is confined to the key's organization and the
// organizations it manages: a key belongs to one organization, so it must not inherit its creator's
// roles in unrelated organizations. Downstream HasRoleFor checks then deny those automatically.
func (a *API) apiKeyActingUser(key *db.APIKey) *db.User {
	user, err := a.db.UserByEmail(key.CreatedBy)
	if err != nil || !user.Verified {
		return nil
	}
	var managed []common.Address
	if candidates := keyOrgCandidates(key, user); len(candidates) > 0 {
		managed, err = a.db.OrgAddressesManagedBy(key.OrgAddress, candidates)
		if err != nil {
			// fail closed: an authorization boundary that cannot be checked is not crossed
			log.Warnw("could not resolve organizations managed by the api key org",
				"org", key.OrgAddress, "error", err)
			managed = nil
		}
	}
	return confineUserToKey(key, user, managed)
}

// keyOrgCandidates lists the user's organizations other than the key's own, the ones that are
// only kept when the key's org manages them.
func keyOrgCandidates(key *db.APIKey, user *db.User) []common.Address {
	var candidates []common.Address
	for _, orgUser := range user.Organizations {
		if orgUser.Address != key.OrgAddress {
			candidates = append(candidates, orgUser.Address)
		}
	}
	return candidates
}

// confineUserToKey copies user with the memberships of the key's own org and of managed only.
func confineUserToKey(key *db.APIKey, user *db.User, managed []common.Address) *db.User {
	var kept []db.OrganizationUser
	for _, orgUser := range user.Organizations {
		if orgUser.Address == key.OrgAddress || slices.Contains(managed, orgUser.Address) {
			kept = append(kept, orgUser)
		}
	}
	scoped := *user
	scoped.Organizations = kept
	return &scoped
}

// userFromAPIKey resolves the db.User an API key acts as, but only when the key is valid (not
// revoked/expired) and holds requiredScope. Returns nil otherwise. Like authenticateAPIKey, the key
// acts as its creating user, so org authorization still flows through that user's roles. Used by the
// optional-auth path of public handlers, so it never writes a response and skips last-used tracking.
func (a *API) userFromAPIKey(raw, requiredScope string) *db.User {
	key, err := a.db.APIKeyByHash(hashAPIKey(raw))
	if err != nil || !slices.Contains(key.Scopes, requiredScope) {
		return nil
	}
	return a.apiKeyActingUser(key)
}

// optionalCallerUser resolves the acting db.User from either a JWT bearer session or a voting:write
// scoped API key (which acts as its creating user), or nil when the request is anonymous or the
// credential is invalid/insufficient. Never writes a response — for public handlers that reveal extra
// data to an authorized caller.
func (a *API) optionalCallerUser(r *http.Request) *db.User {
	if raw := bearerToken(r); looksLikeAPIKey(raw) {
		return a.userFromAPIKey(raw, ScopeVotingWrite)
	}
	return a.optionalUser(r)
}

// optionalManager reports whether the request's optional credential (JWT or scoped API key) resolves
// to a user with Manager or Admin role for orgAddress. Anonymous or insufficient callers get false —
// the public view. Never writes a response.
func (a *API) optionalManager(r *http.Request, orgAddress common.Address) bool {
	user := a.optionalCallerUser(r)
	return user != nil &&
		(user.HasRoleFor(orgAddress, db.ManagerRole) || user.HasRoleFor(orgAddress, db.AdminRole))
}

// authenticator is a middleware that authenticates the user and returns a JWT
// token. If successful, the decodes the user identifier (its email) from the
// JWT token and gets the user information from the database, then adds the user
// data to the request context and passes it to the next handler.
//
// It also accepts API keys: a Bearer credential with the API-key prefix is resolved against the
// apiKeys collection (instead of being parsed as a JWT), enforcing the per-route allowlist and
// the key's scopes. On success the owning user is placed in the context exactly as for a JWT, so
// downstream role checks are unchanged.
func (a *API) authenticator(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if raw := bearerToken(r); looksLikeAPIKey(raw) {
			a.authenticateAPIKey(w, r, next, raw)
			return
		}
		token, _, err := jwtauth.FromContext(r.Context())
		if err != nil {
			errors.ErrUnauthorized.Write(w)
			return
		}
		// resolve+validate the user from the verified token (shared with optionalUser); map the
		// typed failures back to the same responses this middleware has always returned.
		user, err := a.userFromToken(token)
		if err != nil {
			switch err {
			case errUserNotVerified:
				errors.ErrUserNoVerified.With("user account not verified").Write(w)
			case db.ErrNotFound:
				errors.ErrUnauthorized.Withf("user not found").Write(w)
			case errInvalidUserClaim:
				errors.ErrUnauthorized.Withf("invalid or missing userId claim").Write(w)
			case errSessionRevoked:
				errors.ErrUnauthorized.Withf("session is no longer valid").Write(w)
			default:
				errors.ErrGenericInternalServerError.Withf("could not retrieve user from database: %v", err).Write(w)
			}
			return
		}
		// add the user to the context and pass the authenticated request through
		ctx := context.WithValue(r.Context(), apicommon.UserMetadataKey, *user)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// authenticateAPIKey resolves a request authenticated with an API key. It validates the key,
// enforces the per-route allowlist and the key's scopes, then loads the key's owning user into
// the context (so existing role checks work) before delegating to the next handler.
func (a *API) authenticateAPIKey(w http.ResponseWriter, r *http.Request, next http.Handler, raw string) {
	key, err := a.db.APIKeyByHash(hashAPIKey(raw))
	if err != nil {
		errors.ErrInvalidAPIKey.Write(w)
		return
	}
	// deny-by-default: the endpoint must opt into API-key access, and the key must hold its scope
	pattern := chi.RouteContext(r.Context()).RoutePattern()
	scope, allowed := requiredScopeForRoute(r.Method, pattern)
	if !allowed {
		errors.ErrAPIKeyNotAllowed.Write(w)
		return
	}
	if !slices.Contains(key.Scopes, scope) {
		errors.ErrInsufficientAPIKeyScope.Withf("endpoint requires the %q scope", scope).Write(w)
		return
	}
	// the key acts as its creating user (shared resolver, so this and the public-read path can't drift),
	// reusing the existing per-organization role checks
	user := a.apiKeyActingUser(key)
	if user == nil {
		errors.ErrInvalidAPIKey.Withf("key owner missing or unverified").Write(w)
		return
	}
	// best-effort last-used tracking; never block the request on it
	if err := a.db.TouchAPIKey(key.ID, time.Now()); err != nil {
		log.Warnw("could not update API key last-used time", "keyID", key.ID, "error", err)
	}
	ctx := context.WithValue(r.Context(), apicommon.UserMetadataKey, *user)
	ctx = context.WithValue(ctx, apicommon.APIKeyMetadataKey, *key)
	next.ServeHTTP(w, r.WithContext(ctx))
}

// setLang is a middleware that sets the lang query parameter in the request
// context and passes it to the next handler. It runs on every request;
// apicommon.NotificationLang decides later whether to honour the value.
func (*API) setLang(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		// unsupported values are dropped rather than rejected, so a stale client
		// falls back to the default language instead of failing
		if lang := r.URL.Query().Get(string(apicommon.LangMetadataKey)); apicommon.IsValidLang(lang) {
			ctx = context.WithValue(ctx, apicommon.LangMetadataKey, lang)
		}
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// limitBody caps the body of every request it wraps at limit bytes, so no handler behind it can
// buffer an unbounded body even if it decodes with a bare json.Decoder. Handlers with a smaller
// natural size still cap their own body further.
func limitBody(limit int64) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.ContentLength > limit {
				errors.ErrRequestBodyTooLarge.Withf("the limit is %d bytes", limit).Write(w)
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, limit)
			next.ServeHTTP(w, r)
		})
	}
}

// originSecretHeader carries the secret the edge proxy adds to every request it forwards.
const originSecretHeader = "X-Origin-Secret"

// requireOriginSecret refuses requests that don't carry the origin secret, i.e. that reached the
// server without going through the edge proxy. /ping stays open for the platform health checks.
func requireOriginSecret(secret string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got := r.Header.Get(originSecretHeader)
			if r.URL.Path != "/ping" && subtle.ConstantTimeCompare([]byte(got), []byte(secret)) != 1 {
				errors.ErrOriginNotAllowed.Write(w)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// requireBearer serves next only to requests whose Authorization header is
// "Bearer <token>"; any other request gets a bare 401.
func requireBearer(token string, next http.Handler) http.Handler {
	want := []byte("Bearer " + token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), want) != 1 {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}
