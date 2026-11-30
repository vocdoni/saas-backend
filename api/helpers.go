package api

import (
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/go-chi/chi/v5"
	"github.com/lestrrat-go/jwx/v3/jwt"
	"github.com/vocdoni/saas-backend/api/apicommon"
	"github.com/vocdoni/saas-backend/db"
	"github.com/vocdoni/saas-backend/errors"
	"github.com/vocdoni/saas-backend/internal"
	"github.com/vocdoni/saas-backend/notifications/mailtemplates"
	"github.com/vocdoni/vocdoni-sequencer/util"
)

// These consts define the keywords for query (?param=), url (/url/param/) and POST params.
const (
	// maxCredentialsBodyBytes caps the body of the login, registration and password endpoints,
	// whose payloads are a handful of short strings.
	maxCredentialsBodyBytes = 16 * internal.KiB
	// maxPublicBodyBytes caps every request body on the public route group; the largest public
	// body is a full batch vote relay (maxVotesBodyBytes).
	maxPublicBodyBytes = maxVotesBodyBytes + 64*internal.KiB
	// maxProtectedBodyBytes caps every request body on the authenticated route group. It is sized
	// for bulk member imports (a few hundred thousand members per request); handlers with smaller
	// natural sizes cap their body further.
	maxProtectedBodyBytes = 128 * internal.MiB

	// HTTP server socket deadlines. The read timeout leaves room for large authenticated uploads
	// (census imports) on slow links; the write timeout runs from the end of the headers, so it
	// covers reading the body as well and must exceed the read timeout.
	serverReadHeaderTimeout = 10 * time.Second
	serverReadTimeout       = 120 * time.Second
	serverWriteTimeout      = 180 * time.Second
	serverIdleTimeout       = 120 * time.Second
)

// Note: In JS/TS acronyms like "ID" are camelCased as in "Id".
const (
	ParamPage      = "page"
	ParamLimit     = "limit"
	ParamSortBy    = "sortBy"
	ParamSortOrder = "sortOrder"
)

var (
	ErrPageNotFound    = fmt.Errorf("page not found")
	ErrCantParseNumber = fmt.Errorf("cannot parse number")
)

// organizationFromRequest helper function allows to get the organization info
// related to the request provided. It gets the organization address from the
// URL parameters and retrieves the organization from the database. If the
// organization is a suborganization, it also retrieves the parent organization.
func (a *API) organizationFromRequest(r *http.Request) (org *db.Organization, parent *db.Organization, found bool) {
	orgAddress := chi.URLParam(r, "orgAddress")
	// if the organization address is not empty, get the organization from
	// the database and add it to the context
	if orgAddress != "" {
		// get the organization from the database with its parent
		if org, parent, err := a.db.OrganizationWithParent(common.HexToAddress(orgAddress)); err == nil {
			return org, parent, true
		}
	}
	return nil, nil, false
}

// buildLoginResponse creates a JWT token for the given user. The token is signed
// with the API secret, following the JWT specification, and is valid for the
// period specified on the jwtExpiration constant. The userId claim carries the
// user's immutable numeric ID (never the email, which can be freed and re-registered
// by someone else), and the sessionVersion claim binds the token to the user's
// current session version so a credential change revokes it.
func (a *API) buildLoginResponse(user *db.User) (*apicommon.LoginResponse, error) {
	// pass a time.Time so jwx encodes a proper NumericDate (seconds). An int64 here would be
	// read as Unix *seconds*, so a nanosecond value would push expiry ~55 billion years out
	// and jwt.Validate would never reject the token on expiry.
	expiry := time.Now().Add(jwtExpiration)
	lr := apicommon.LoginResponse{}
	lr.Expirity = expiry
	var err error
	if _, lr.Token, err = a.auth.Encode(map[string]any{
		"userId":          strconv.FormatUint(user.ID, 10),
		"sessionVersion":  strconv.FormatUint(user.SessionVersion, 10),
		jwt.ExpirationKey: expiry,
	}); err != nil {
		return nil, err
	}
	return &lr, nil
}

// buildWebAppURL method allows to build a URL for the web application using
// the path and the parameters provided. It returns the URL as a string and an
// error if the URL could not be built. It encodes the parameters in the query
// string of the URL to prevent any issues with special characters. It returns
// the URL as a string and an error if the URL could not be built.
//
//revive:disable:import-shadowing
func (a *API) buildWebAppURL(path string, params map[string]any) (string, error) {
	// parse the web app URL with the path provided
	url, err := url.Parse(a.webAppURL + path)
	if err != nil {
		return "", err
	}
	// encode the parameters in the query string of the URL
	q := url.Query()
	for k, v := range params {
		q.Set(k, fmt.Sprint(v))
	}
	// include the encoded query string in the URL
	url.RawQuery = q.Encode()
	return url.String(), nil
}

// generateVerificationCodeAndLink method generates and stores in the database
// a new verification code for the target provided according to the database
// code type selected. Then it generates a verification link to the web app
// with correct web app uri and link parameters for the code type selected.
// It returns the generated verification code, the link to the web app and
// an error if the verification code could not be generated or stored in the
// database.
func (a *API) generateVerificationCodeAndLink(target any, codeType db.CodeType) (
	verificationCode string, verificationLink string, err error,
) {
	// generate verification code if the mail service is available, if not
	// the verification code will not be sent but stored in the database
	// generated with just the user email to mock the verification process
	if a.mail != nil {
		codeLength := apicommon.VerificationCodeLength
		if codeType == db.CodeTypeOrgInvite || codeType == db.CodeTypeOrgInviteUpdate {
			codeLength = apicommon.InvitationCodeLength
		}
		verificationCode = util.RandomHex(codeLength)
	}
	var webAppURI string
	var linkParams map[string]any
	switch codeType {
	case db.CodeTypeVerifyAccount, db.CodeTypePasswordReset, db.CodeTypePasswordSetup:
		// the target should be a database user
		user, ok := target.(*db.User)
		if !ok {
			return "", "", fmt.Errorf("invalid target type")
		}
		// generate the verification code for the user and the expiration time
		sealedCode, err := internal.SealToken(verificationCode, user.Email, a.secret)
		if err != nil {
			return "", "", err
		}
		exp := time.Now().Add(a.otpExpiry)
		// store the verification code in the database
		if err := a.db.SetVerificationCode(&db.UserVerification{
			UserID:     user.ID,
			SealedCode: sealedCode,
			Type:       codeType,
			Expiration: exp,
		}); err != nil {
			return "", "", err
		}
		// set the web app URI and the link parameters
		webAppURI = userCodeWebAppURI(codeType)
		linkParams = map[string]any{
			"email": user.Email,
			"code":  verificationCode,
		}
	case db.CodeTypeOrgInvite:
		// the target should be a database organization invite
		invite, ok := target.(*db.OrganizationInvite)
		if !ok {
			return "", "", fmt.Errorf("invalid target type")
		}
		// set the verification code for the organization invite and the
		// expiration time
		invite.InvitationCode = verificationCode
		invite.Expiration = time.Now().Add(apicommon.InvitationExpiration)
		// store the organization invite in the database
		if err := a.db.CreateInvitation(invite); err != nil {
			return "", "", err
		}
		// set the web app URI and the link parameters
		webAppURI = mailtemplates.InviteNotification.WebAppURI
		linkParams = map[string]any{
			"email":   invite.NewUserEmail,
			"code":    invite.InvitationCode,
			"address": invite.OrganizationAddress,
		}
	case db.CodeTypeOrgInviteUpdate:
		// when the invitation is update there is no need to store it here
		// but just return the verification code and link
		invite, ok := target.(*db.OrganizationInvite)
		if !ok {
			return "", "", fmt.Errorf("invalid target type")
		}
		// set the verification code for the organization invite and the
		// expiration time
		invite.InvitationCode = verificationCode

		// set the web app URI and the link parameters
		webAppURI = mailtemplates.InviteNotification.WebAppURI
		linkParams = map[string]any{
			"email":   invite.NewUserEmail,
			"code":    invite.InvitationCode,
			"address": invite.OrganizationAddress,
		}

	default:
		return "", "", fmt.Errorf("invalid code type")
	}
	// generate the verification link to the web app with the selected uri
	// and the link parameters
	verificationLink, err = a.buildWebAppURL(webAppURI, linkParams)
	return verificationCode, verificationLink, err
}

// generateVerificationLink method generates a verification link for the user
// provided using the code provided, the code type and the API web app
// configuration. It returns the generated verification link and an error if
// the link could not be generated.
func (a *API) generateVerificationLink(user *db.User, codeType db.CodeType, code string) (string, error) {
	linkParams := map[string]any{
		"email": user.Email,
		"code":  code,
	}

	return a.buildWebAppURL(userCodeWebAppURI(codeType), linkParams)
}

// userCodeWebAppURI returns the web app page that redeems a user-targeted code of the given type.
func userCodeWebAppURI(codeType db.CodeType) string {
	switch codeType {
	case db.CodeTypePasswordReset:
		return mailtemplates.PasswordResetNotification.WebAppURI
	case db.CodeTypePasswordSetup:
		return mailtemplates.PasswordSetupNotification.WebAppURI
	default:
		return mailtemplates.VerifyAccountNotification.WebAppURI
	}
}

// calculatePagination calculates PreviousPage, NextPage and LastPage.
//
// If page is negative or higher than LastPage, returns ErrPageNotFound
func calculatePagination(page, limit, totalItems int64) (*apicommon.Pagination, error) {
	lastp := int64(math.Ceil(float64(totalItems) / float64(limit)))
	if totalItems == 0 {
		lastp = 1
	}

	if page > lastp || page < 1 {
		return nil, ErrPageNotFound
	}

	var prevp, nextp *int64
	if page > 1 {
		prevPage := page - 1
		prevp = &prevPage
	}
	if page < lastp {
		nextPage := page + 1
		nextp = &nextPage
	}

	return &apicommon.Pagination{
		TotalItems:   totalItems,
		PreviousPage: prevp,
		CurrentPage:  page,
		NextPage:     nextp,
		LastPage:     lastp,
	}, nil
}

// parsePaginationParams returns a PaginationParams filled with the passed params
func parsePaginationParams(paramPage, paramLimit string) (apicommon.PaginationParams, error) {
	page, err := parsePage(paramPage)
	if err != nil {
		return apicommon.PaginationParams{}, err
	}

	limit, err := parseLimit(paramLimit)
	if err != nil {
		return apicommon.PaginationParams{}, err
	}

	return apicommon.PaginationParams{
		Page:  page,
		Limit: limit,
	}, nil
}

// parseNumber parses a string into an int64.
//
// If the string is not parseable, returns an APIerror.
//
// The empty string "" is treated specially, returns 0 with no error.
func parseNumber(s string) (int64, error) {
	if s == "" {
		return 0, nil
	}
	i, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, ErrCantParseNumber
	}
	return i, nil
}

// parsePage parses a string into an int.
//
// If the resulting int is negative or 0, returns ErrNoSuchPage.
// If the string is not parseable, returns an APIerror.
//
// The empty string "" is treated specially, returns 1 with no error.
func parsePage(s string) (int64, error) {
	if s == "" {
		return 1, nil
	}
	page, err := parseNumber(s)
	if err != nil {
		return 0, err
	}
	if page < 1 {
		return 0, ErrPageNotFound
	}
	return page, nil
}

// parseLimit parses a string into an int.
//
// The empty string "" is treated specially, returns DefaultItemsPerPage with no error.
// If the resulting int is higher than MaxItemsPerPage, returns MaxItemsPerPage.
// If the resulting int is 0 or negative, returns DefaultItemsPerPage.
//
// If the string is not parseable, returns an APIerror.
func parseLimit(s string) (int64, error) {
	limit, err := parseNumber(s)
	if err != nil {
		return 0, err
	}
	if limit > apicommon.MaxItemsPerPage {
		limit = apicommon.MaxItemsPerPage
	}
	if limit <= 0 {
		limit = apicommon.DefaultItemsPerPage
	}
	return limit, nil
}

// hashPassword hashes a password (or OAuth signature) on behalf of a request handler. Hashing is
// deliberately expensive and runs on unauthenticated endpoints, so the number of hashes in flight
// is bounded; when no slot frees up in time it writes a 503 and returns false instead of letting
// requests queue up behind it.
func hashPassword(w http.ResponseWriter, r *http.Request, password string) (string, bool) {
	hash, err := internal.HexHashPasswordContext(r.Context(), passwordSalt, password)
	if err != nil {
		writeHashingBusy(w, err)
		return "", false
	}
	return hash, true
}

// writeHashingBusy writes the 503 for a request whose argon2 hash found no free slot in time
// (internal.ErrHashingBusy), telling the client when to retry.
func writeHashingBusy(w http.ResponseWriter, err error) {
	w.Header().Set("Retry-After", strconv.Itoa(int(internal.HashSlotWait.Seconds())))
	errors.ErrServerBusy.WithErr(err).Write(w)
}
