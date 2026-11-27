package csp

import (
	"context"
	"io"
	"regexp"
	"sync"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/vocdoni/saas-backend/api/apicommon"
	"github.com/vocdoni/saas-backend/csp/notifications"
	"github.com/vocdoni/saas-backend/csp/testutil"
	"github.com/vocdoni/saas-backend/db"
	"github.com/vocdoni/saas-backend/errors"
	"github.com/vocdoni/saas-backend/internal"
	saasNotifications "github.com/vocdoni/saas-backend/notifications" //revive:disable:import-alias-naming
	"github.com/vocdoni/saas-backend/notifications/mailtemplates"
	"github.com/vocdoni/saas-backend/test"
	"github.com/xlzd/gotp"
)

// resendTo runs the resend handler's sequence for a contact that matches the member: claim the
// resend for the destination, then send it.
func resendTo(c *CSP, token internal.HexBytes, to string, ctype notifications.ChallengeType) error {
	claim, err := c.ClaimChallengeResend(token, to, ctype)
	if err != nil {
		return err
	}
	return c.ResendChallenge(claim, apicommon.DefaultLang,
		notifications.OrganizationInfo{Address: testAddress.Address(), Name: testOrgName, Logo: testOrgLogo})
}

// wrongAttemptErr is what a sequential wrong attempt i (from 0) on a fresh code answers: the one
// that spends the last attempt locks the code.
func wrongAttemptErr(i int) error {
	if i == MaxChallengeAttempts-1 {
		return ErrTooManyAttempts
	}
	return ErrChallengeCodeFailure
}

func TestAuthToken(t *testing.T) {
	c := qt.New(t)
	testDB, err := db.New(testMongoURI, test.RandomDatabaseName())
	c.Assert(err, qt.IsNil)

	ctx := context.Background()
	csp, err := New(ctx, &Config{
		DB:                       testDB,
		MailService:              testMailService,
		SMSService:               testSMSService,
		NotificationCoolDownTime: time.Second * 5,
		RootKey:                  *testRootKey,
	})
	c.Assert(err, qt.IsNil)

	c.Run("empty anchorID", func(c *qt.C) {
		_, err := csp.AuthToken(
			nil,
			testUserID,
			testUserEmail,
			notifications.EmailChallenge,
			apicommon.DefaultLang,
			"",
			"",
			testAddress.Address(),
		)
		c.Assert(err, qt.ErrorIs, ErrNoAnchorID)
	})

	c.Run("empty userID", func(c *qt.C) {
		_, err := csp.AuthToken(
			testAnchorID,
			nil,
			testUserEmail,
			notifications.EmailChallenge,
			apicommon.DefaultLang,
			"",
			"",
			testAddress.Address(),
		)
		c.Assert(err, qt.ErrorIs, ErrNoUserID)
	})

	c.Run("notification cooldown reached", func(c *qt.C) {
		c.Cleanup(func() { c.Assert(testDB.DeleteAllDocuments(), qt.IsNil) })
		// a dedicated inbox: delivery is asynchronous here, so the shared one would pollute other tests
		const email = "cooldown-reached@test.com"
		// generate a token whose code cannot be reused, locked by failed attempts
		token, err := csp.AuthToken(testAnchorID, testUserID, email,
			notifications.EmailChallenge, apicommon.DefaultLang, "", "", testAddress.Address())
		c.Assert(err, qt.IsNil)
		for i := range MaxChallengeAttempts {
			c.Assert(csp.VerifyAuthToken(token, "000000x"), qt.ErrorIs, wrongAttemptErr(i))
		}
		// try to generate a new token before the cooldown time
		_, err = csp.AuthToken(testAnchorID, testUserID, email,
			notifications.EmailChallenge, apicommon.DefaultLang, "", "", testAddress.Address())
		c.Assert(err, qt.ErrorIs, errors.ErrAttemptCoolDownTime)

		var apiErr errors.Error
		c.Assert(errors.As(err, &apiErr), qt.IsTrue)

		data, ok := apiErr.Data.(map[string]any)
		c.Assert(ok, qt.IsTrue)

		coolDownTime, ok := data["coolDownTime"]
		c.Assert(ok, qt.IsTrue)

		switch v := coolDownTime.(type) {
		case int:
			c.Assert(v > 0, qt.IsTrue)
		case int64:
			c.Assert(v > 0, qt.IsTrue)
		case float64:
			c.Assert(v > 0, qt.IsTrue)
		default:
			c.Fatalf("coolDownTime should be a positive numeric value in a client-friendly unit, got %T", coolDownTime)
		}
	})

	c.Run("auth-only ignores cooldown", func(c *qt.C) {
		c.Cleanup(func() { c.Assert(testDB.DeleteAllDocuments(), qt.IsNil) })
		token, err := csp.AuthToken(
			testAnchorID,
			testUserID,
			"",
			"",
			apicommon.DefaultLang,
			"",
			"",
			testAddress.Address(),
		)
		c.Assert(err, qt.IsNil)
		c.Assert(token, qt.Not(qt.IsNil))

		token, err = csp.AuthToken(
			testAnchorID,
			testUserID,
			"",
			"",
			apicommon.DefaultLang,
			"",
			"",
			testAddress.Address(),
		)
		c.Assert(err, qt.IsNil)
		c.Assert(token, qt.Not(qt.IsNil))
	})

	c.Run("success test", func(c *qt.C) {
		c.Cleanup(func() { c.Assert(testDB.DeleteAllDocuments(), qt.IsNil) })
		anchorID := internal.HexBytes(testAnchorID)
		token, err := csp.AuthToken(
			testAnchorID,
			testUserID,
			testUserEmail,
			notifications.EmailChallenge,
			apicommon.DefaultLang,
			testOrgName,
			testOrgLogo,
			testAddress.Address(),
		)
		c.Assert(err, qt.IsNil)
		c.Assert(token, qt.Not(qt.IsNil))
		authTokenResult, err := csp.Storage.CSPAuth(token)
		c.Assert(err, qt.IsNil)
		expectedCode := gotp.NewDefaultHOTP(authTokenResult.Secret).At(0)
		c.Assert(authTokenResult.AnchorID.Bytes(), qt.DeepEquals, anchorID.Bytes())
		c.Assert(authTokenResult.UserID.Bytes(), qt.DeepEquals, testUserID.Bytes())
		// wait to dequeue the notification
		time.Sleep(time.Second * 3)
		// get the verification code from the email
		mailBody, err := testMailService.FindEmail(context.Background(), testUserEmail)
		c.Assert(err, qt.IsNil)
		// parse the email body to get the verification code
		seedNotification, err := mailtemplates.VerifyOTPCodeNotification.Localized(apicommon.DefaultLang).
			ExecPlain(struct {
				Code             string
				Organization     string
				OrganizationLogo string
			}{`(.{6})`, testOrgName, testOrgLogo})
		c.Assert(err, qt.IsNil)
		rgxNotification := regexp.MustCompile(seedNotification.PlainBody)
		// verify the user
		mailCode := rgxNotification.FindStringSubmatch(mailBody)
		c.Assert(mailCode, qt.HasLen, 2)
		c.Assert(mailCode[1], qt.Equals, expectedCode)
		// get the user weight
	})
}

func TestVerifyAuthToken(t *testing.T) {
	c := qt.New(t)

	testDB, err := db.New(testMongoURI, test.RandomDatabaseName())
	c.Assert(err, qt.IsNil)

	ctx := context.Background()
	csp, err := New(ctx, &Config{
		DB:                       testDB,
		MailService:              testMailService,
		SMSService:               testSMSService,
		NotificationCoolDownTime: time.Second * 5,
		NotificationTTL:          time.Second * 5,
		RootKey:                  *testRootKey,
	})
	c.Assert(err, qt.IsNil)

	c.Run("empty token", func(c *qt.C) {
		err := csp.VerifyAuthToken(nil, "")
		c.Assert(err, qt.ErrorIs, ErrInvalidAuthToken)
	})

	c.Run("empty solution", func(c *qt.C) {
		err := csp.VerifyAuthToken([]byte("invalid"), "")
		c.Assert(err, qt.ErrorIs, ErrInvalidSolution)
	})

	c.Run("token not found", func(c *qt.C) {
		err := csp.VerifyAuthToken([]byte("invalid"), "invalid")
		c.Assert(err, qt.ErrorIs, ErrTokenExpired)
	})

	c.Run("expired OTP", func(c *qt.C) {
		c.Cleanup(func() { c.Assert(testDB.DeleteAllDocuments(), qt.IsNil) })
		// shrink the OTP window for this subtest so we can trigger expiry with a
		// millisecond-scale sleep instead of waiting out the full window
		origExpiry := csp.notificationTTL
		csp.notificationTTL = 10 * time.Millisecond
		c.Cleanup(func() { csp.notificationTTL = origExpiry })
		secret := gotp.RandomSecret(16)
		c.Assert(csp.Storage.SetCSPAuth(testToken, testUserID, testAnchorID, secret), qt.IsNil)
		code := gotp.NewDefaultHOTP(secret).At(0)
		time.Sleep(50 * time.Millisecond)
		err := csp.VerifyAuthToken(testToken, code)
		c.Assert(err, qt.ErrorIs, ErrTokenExpired)
	})

	c.Run("solution not match", func(c *qt.C) {
		c.Cleanup(func() { c.Assert(testDB.DeleteAllDocuments(), qt.IsNil) })
		secret := gotp.RandomSecret(16)
		c.Assert(csp.Storage.SetCSPAuth(testToken, testUserID, testAnchorID, secret), qt.IsNil)
		err := csp.VerifyAuthToken(testToken, "invalid")
		c.Assert(err, qt.ErrorIs, ErrChallengeCodeFailure)
	})

	c.Run("empty secret rejected", func(c *qt.C) {
		c.Cleanup(func() { c.Assert(testDB.DeleteAllDocuments(), qt.IsNil) })
		// a token without a stored challenge secret (legacy row, auth-only, or
		// already-verified) must never OTP-verify, regardless of the solution.
		c.Assert(csp.Storage.SetCSPAuth(testToken, testUserID, testAnchorID, ""), qt.IsNil)
		// the code an attacker would compute from an empty secret must not pass;
		// the token is reported expired so the client restarts the OTP flow
		emptySecretCode := gotp.NewDefaultHOTP("").At(0)
		err := csp.VerifyAuthToken(testToken, emptySecretCode)
		c.Assert(err, qt.ErrorIs, ErrTokenExpired)
	})

	c.Run("success", func(c *qt.C) {
		c.Cleanup(func() { c.Assert(testDB.DeleteAllDocuments(), qt.IsNil) })
		secret := gotp.RandomSecret(16)
		c.Assert(csp.Storage.SetCSPAuth(testToken, testUserID, testAnchorID, secret), qt.IsNil)
		code := gotp.NewDefaultHOTP(secret).At(0)
		err = csp.VerifyAuthToken(testToken, code)
		c.Assert(err, qt.IsNil)
		// check that the token is verified and secret is cleared
		authTokenResult, err := csp.Storage.CSPAuth(testToken)
		c.Assert(err, qt.IsNil)
		c.Assert(authTokenResult.Verified, qt.IsTrue)
		c.Assert(authTokenResult.Secret, qt.Equals, "")
		// re-verifying an already-verified token (secret now wiped) must fail
		err = csp.VerifyAuthToken(testToken, code)
		c.Assert(err, qt.ErrorIs, ErrTokenExpired)
	})

	c.Run("too many attempts", func(c *qt.C) {
		c.Cleanup(func() { c.Assert(testDB.DeleteAllDocuments(), qt.IsNil) })
		secret := gotp.RandomSecret(16)
		c.Assert(csp.Storage.SetCSPAuth(testToken, testUserID, testAnchorID, secret), qt.IsNil)
		validCode := gotp.NewDefaultHOTP(secret).At(0)
		// exhaust the allowed attempts with wrong codes
		for i := range MaxChallengeAttempts {
			err = csp.VerifyAuthToken(testToken, "000000")
			c.Assert(err, qt.ErrorIs, wrongAttemptErr(i))
		}
		// even the valid code is now rejected because attempts are exhausted
		err = csp.VerifyAuthToken(testToken, validCode)
		c.Assert(err, qt.ErrorIs, ErrTooManyAttempts)
	})
}

func TestVerifyAuthTokenConcurrentAttempts(t *testing.T) {
	c := qt.New(t)

	testDB, err := db.New(testMongoURI, test.RandomDatabaseName())
	c.Assert(err, qt.IsNil)

	ctx := context.Background()
	csp, err := New(ctx, &Config{
		DB:                       testDB,
		MailService:              testMailService,
		SMSService:               testSMSService,
		NotificationCoolDownTime: time.Second * 5,
		NotificationTTL:          time.Second * 5,
		RootKey:                  *testRootKey,
	})
	c.Assert(err, qt.IsNil)

	// concurrentVerify runs one VerifyAuthToken per solution in parallel and returns their errors
	concurrentVerify := func(solutions []string) []error {
		errs := make([]error, len(solutions))
		var wg sync.WaitGroup
		for i, solution := range solutions {
			wg.Go(func() {
				errs[i] = csp.VerifyAuthToken(testToken, solution)
			})
		}
		wg.Wait()
		return errs
	}
	// filterErr returns the results equal to target; the sentinels are returned unwrapped
	filterErr := func(errs []error, target error) []error {
		var matched []error
		for _, err := range errs {
			if err == target {
				matched = append(matched, err)
			}
		}
		return matched
	}

	c.Run("parallel wrong guesses are capped", func(c *qt.C) {
		c.Cleanup(func() { c.Assert(testDB.DeleteAllDocuments(), qt.IsNil) })
		secret := gotp.RandomSecret(16)
		c.Assert(csp.Storage.SetCSPAuth(testToken, testUserID, testAnchorID, secret), qt.IsNil)
		validCode := gotp.NewDefaultHOTP(secret).At(0)
		wrongCode := "000000"
		if wrongCode == validCode {
			wrongCode = "000001"
		}
		// far more parallel guesses than the cap: exactly MaxChallengeAttempts may be evaluated
		solutions := make([]string, 4*MaxChallengeAttempts)
		for i := range solutions {
			solutions[i] = wrongCode
		}
		errs := concurrentVerify(solutions)
		// the attempt that locks the code answers locked unless it read a stale count, so only the
		// total is exact
		mismatches := filterErr(errs, ErrChallengeCodeFailure)
		c.Assert(len(mismatches) <= MaxChallengeAttempts, qt.IsTrue)
		c.Assert(filterErr(errs, ErrTooManyAttempts), qt.HasLen, len(solutions)-len(mismatches))
		// the cap is reached, so even the valid code is refused
		c.Assert(csp.VerifyAuthToken(testToken, validCode), qt.ErrorIs, ErrTooManyAttempts)
	})

	c.Run("parallel guesses including the valid code are capped", func(c *qt.C) {
		c.Cleanup(func() { c.Assert(testDB.DeleteAllDocuments(), qt.IsNil) })
		secret := gotp.RandomSecret(16)
		c.Assert(csp.Storage.SetCSPAuth(testToken, testUserID, testAnchorID, secret), qt.IsNil)
		validCode := gotp.NewDefaultHOTP(secret).At(0)
		solutions := make([]string, 4*MaxChallengeAttempts)
		for i := range solutions {
			solutions[i] = "000000"
		}
		if validCode == "000000" {
			solutions[0] = "000001"
		}
		solutions[len(solutions)-1] = validCode
		errs := concurrentVerify(solutions)
		// a request that reads the token after the valid code verified sees an empty secret and gets
		// ErrTokenExpired without claiming, so only the evaluated codes (failed or valid) are bounded
		evaluated := append(filterErr(errs, ErrChallengeCodeFailure), filterErr(errs, nil)...)
		c.Assert(len(evaluated) <= MaxChallengeAttempts, qt.IsTrue)
	})

	c.Run("valid code on the last allowed attempt succeeds", func(c *qt.C) {
		c.Cleanup(func() { c.Assert(testDB.DeleteAllDocuments(), qt.IsNil) })
		secret := gotp.RandomSecret(16)
		c.Assert(csp.Storage.SetCSPAuth(testToken, testUserID, testAnchorID, secret), qt.IsNil)
		validCode := gotp.NewDefaultHOTP(secret).At(0)
		for range MaxChallengeAttempts - 1 {
			c.Assert(csp.VerifyAuthToken(testToken, "invalid"), qt.ErrorIs, ErrChallengeCodeFailure)
		}
		c.Assert(csp.VerifyAuthToken(testToken, validCode), qt.IsNil)
	})
}

func TestResendChallenge(t *testing.T) {
	c := qt.New(t)

	testDB, err := db.New(testMongoURI, test.RandomDatabaseName())
	c.Assert(err, qt.IsNil)

	ctx := context.Background()
	csp, err := New(ctx, &Config{
		DB:                       testDB,
		MailService:              testMailService,
		SMSService:               testSMSService,
		NotificationCoolDownTime: time.Second * 5,
		NotificationTTL:          time.Second * 30,
		RootKey:                  *testRootKey,
	})
	c.Assert(err, qt.IsNil)

	c.Run("empty token", func(c *qt.C) {
		err := resendTo(csp, nil, testUserEmail, notifications.EmailChallenge)
		c.Assert(err, qt.ErrorIs, ErrInvalidAuthToken)
	})

	c.Run("empty destination and type", func(c *qt.C) {
		err := resendTo(csp, testToken, "", "")
		c.Assert(err, qt.ErrorIs, errors.ErrInvalidData)
	})

	c.Run("empty destination", func(c *qt.C) {
		err := resendTo(csp, testToken, "", notifications.EmailChallenge)
		c.Assert(err, qt.ErrorIs, errors.ErrInvalidData)
	})

	c.Run("empty challenge type", func(c *qt.C) {
		err := resendTo(csp, testToken, testUserEmail, "")
		c.Assert(err, qt.ErrorIs, errors.ErrInvalidData)
	})

	c.Run("token not found", func(c *qt.C) {
		err := resendTo(csp, testToken, testUserEmail, notifications.EmailChallenge)
		c.Assert(err, qt.ErrorIs, ErrTokenExpired)
	})

	c.Run("token already verified", func(c *qt.C) {
		c.Cleanup(func() { c.Assert(testDB.DeleteAllDocuments(), qt.IsNil) })
		c.Assert(csp.Storage.SetCSPAuth(testToken, testUserID, testAnchorID, gotp.RandomSecret(16)), qt.IsNil)
		c.Assert(csp.Storage.VerifyCSPAuth(testToken), qt.IsNil)

		err := resendTo(csp, testToken, testUserEmail, notifications.EmailChallenge)
		c.Assert(err, qt.ErrorIs, errors.ErrUserAlreadyVerified)
	})

	c.Run("empty secret rejected", func(c *qt.C) {
		c.Cleanup(func() { c.Assert(testDB.DeleteAllDocuments(), qt.IsNil) })
		// an unverified token with no stored secret (legacy/auth-only) must not
		// have a code resent; it is reported expired so the client restarts.
		c.Assert(csp.Storage.SetCSPAuth(testToken, testUserID, testAnchorID, ""), qt.IsNil)
		err := resendTo(csp, testToken, testUserEmail, notifications.EmailChallenge)
		c.Assert(err, qt.ErrorIs, ErrTokenExpired)
	})

	c.Run("success", func(c *qt.C) {
		c.Cleanup(func() { c.Assert(testDB.DeleteAllDocuments(), qt.IsNil) })
		secret := gotp.RandomSecret(16)
		c.Assert(csp.Storage.SetCSPAuth(testToken, testUserID, testAnchorID, secret), qt.IsNil)

		expectedCode := gotp.NewDefaultHOTP(secret).At(0)
		// the token was just created, which counts as the first send
		origCoolDown := csp.notificationCoolDownTime
		csp.notificationCoolDownTime = 0
		c.Cleanup(func() { csp.notificationCoolDownTime = origCoolDown })

		err = resendTo(csp, testToken, testUserEmail, notifications.EmailChallenge)
		c.Assert(err, qt.IsNil)

		time.Sleep(time.Second * 3)
		mailCode := fetchOTPCodeFromEmail(c, testUserEmail)
		c.Assert(mailCode, qt.Equals, expectedCode)
	})

	c.Run("resend limit", func(c *qt.C) {
		c.Cleanup(func() { c.Assert(testDB.DeleteAllDocuments(), qt.IsNil) })
		// no cooldown, so every resend sends and spends one of the code's resends
		origCoolDown := csp.notificationCoolDownTime
		csp.notificationCoolDownTime = 0
		c.Cleanup(func() { csp.notificationCoolDownTime = origCoolDown })
		c.Assert(csp.Storage.SetCSPAuth(testToken, testUserID, testAnchorID, gotp.RandomSecret(16)), qt.IsNil)
		// as the resend handler does: claim one of the token's resends, then resend. A dedicated
		// inbox: these challenges are delivered asynchronously, so sending them to the shared
		// address would leave stale codes for the next test's OTP fetch
		resend := func() error {
			return resendTo(csp, testToken, "resend-limit@test.com", notifications.EmailChallenge)
		}
		for range MaxChallengeResends {
			c.Assert(resend(), qt.IsNil)
		}
		// every resend sends an email or SMS, so a token cannot be resent forever
		c.Assert(resend(), qt.ErrorIs, errors.ErrVerificationMaxAttempts)
	})
}

func TestAuthTokenResendAndVerifyFlow(t *testing.T) {
	c := qt.New(t)

	testDB, err := db.New(testMongoURI, test.RandomDatabaseName())
	c.Assert(err, qt.IsNil)

	ctx := context.Background()
	csp, err := New(ctx, &Config{
		DB:                       testDB,
		MailService:              testMailService,
		SMSService:               testSMSService,
		NotificationCoolDownTime: time.Millisecond,
		NotificationTTL:          time.Second * 30,
		RootKey:                  *testRootKey,
	})
	c.Assert(err, qt.IsNil)
	c.Cleanup(func() { c.Assert(testDB.DeleteAllDocuments(), qt.IsNil) })

	token, err := csp.AuthToken(
		testAnchorID,
		testUserID,
		testUserEmail,
		notifications.EmailChallenge,
		apicommon.DefaultLang,
		testOrgName,
		testOrgLogo,
		testAddress.Address(),
	)
	c.Assert(err, qt.IsNil)
	c.Assert(token, qt.Not(qt.IsNil))

	firstAuthData, err := csp.Storage.CSPAuth(token)
	c.Assert(err, qt.IsNil)
	expectedFirstCode, err := csp.regenerateTokenCode(firstAuthData.Secret)
	c.Assert(err, qt.IsNil)
	firstCode := fetchOTPCodeFromEmail(c, testUserEmail)
	c.Assert(firstCode, qt.Equals, expectedFirstCode)

	err = resendTo(csp, token, testUserEmail, notifications.EmailChallenge)
	c.Assert(err, qt.IsNil)
	resendCode := fetchOTPCodeFromEmail(c, testUserEmail)
	c.Assert(resendCode, qt.Equals, expectedFirstCode)

	secondAnchorID := internal.HexBytes("anchorID-2")
	secondToken, err := csp.AuthToken(
		secondAnchorID,
		testUserID,
		testUserEmail,
		notifications.EmailChallenge,
		apicommon.DefaultLang,
		testOrgName,
		testOrgLogo,
		testAddress.Address(),
	)
	c.Assert(err, qt.IsNil)
	c.Assert(secondToken, qt.Not(qt.IsNil))

	secondAuthData, err := csp.Storage.CSPAuth(secondToken)
	c.Assert(err, qt.IsNil)
	expectedSecondCode, err := csp.regenerateTokenCode(secondAuthData.Secret)
	c.Assert(err, qt.IsNil)
	secondCode := fetchOTPCodeFromEmail(c, testUserEmail)
	c.Assert(secondCode, qt.Equals, expectedSecondCode)
	c.Assert(secondCode, qt.Not(qt.Equals), resendCode)

	err = csp.VerifyAuthToken(token, resendCode)
	c.Assert(err, qt.IsNil)
	err = csp.VerifyAuthToken(secondToken, secondCode)
	c.Assert(err, qt.IsNil)

	authTokenResult, err := csp.Storage.CSPAuth(token)
	c.Assert(err, qt.IsNil)
	c.Assert(authTokenResult.Verified, qt.IsTrue)
	authTokenSecondResult, err := csp.Storage.CSPAuth(secondToken)
	c.Assert(err, qt.IsNil)
	c.Assert(authTokenSecondResult.Verified, qt.IsTrue)
}

func TestGenerateToken(t *testing.T) {
	c := qt.New(t)
	token, secret, code := new(CSP).generateToken()
	c.Assert(token, qt.Not(qt.IsNil))
	c.Assert(secret, qt.Not(qt.Equals), "")
	c.Assert(code, qt.Equals, gotp.NewDefaultHOTP(secret).At(0))
}

func TestVerifySolution(t *testing.T) {
	c := qt.New(t)

	secret := gotp.RandomSecret(16)
	code := gotp.NewDefaultHOTP(secret).At(0)

	ok := new(CSP).verifySolution(secret, code)
	c.Assert(ok, qt.IsTrue)

	ok = new(CSP).verifySolution(secret, "invalid")
	c.Assert(ok, qt.IsFalse)
}

func TestVerifySolutionFixedSecret(t *testing.T) {
	c := qt.New(t)
	c.Run("correct code matches", func(c *qt.C) {
		ok := new(CSP).verifySolution(fixedSecretPrefix+"123456", "123456")
		c.Assert(ok, qt.IsTrue)
	})
	c.Run("wrong code does not match", func(c *qt.C) {
		ok := new(CSP).verifySolution(fixedSecretPrefix+"123456", "000000")
		c.Assert(ok, qt.IsFalse)
	})
}

func TestRegenerateTokenCodeFixedSecret(t *testing.T) {
	c := qt.New(t)
	code, err := new(CSP).regenerateTokenCode(fixedSecretPrefix + "654321")
	c.Assert(err, qt.IsNil)
	c.Assert(code, qt.Equals, "654321")
}

// testPhone is a number in Ofcom's fictional fixed-line range +44 20 7946 0xxx,
// never assigned to real subscribers. +442079460123 → last-6 "460123".
const testPhone = "+442079460123"

// testFixedCode is the OTP derived from testPhone (last 6 digits of the number after "+").
const testFixedCode = "460123"

// testPrefix matches testPhone and the whole +442079460xxx range.
const testPrefix = "+442079460"

// testSMSCoolDown is TestSMSTestPrefixes' cooldown, short so a resend can follow its first send.
const testSMSCoolDown = 200 * time.Millisecond

func TestSMSTestPrefixes(t *testing.T) {
	c := qt.New(t)

	testDB, err := db.New(testMongoURI, test.RandomDatabaseName())
	c.Assert(err, qt.IsNil)

	next := new(testutil.MockSMS)
	ctx := context.Background()

	saasNotificationsTestPrefixes, err := saasNotifications.ParseSMSTestPrefixes(testPrefix)
	c.Assert(err, qt.IsNil)

	// wrap next with the test-prefix interceptor, the same way main.go does it
	wrappedSMS := &saasNotifications.SMSTestPrefixService{
		Prefixes: saasNotificationsTestPrefixes,
		Next:     next,
	}
	csp, err := New(ctx, &Config{
		DB:                       testDB,
		SMSService:               wrappedSMS,
		MailService:              testMailService,
		NotificationCoolDownTime: testSMSCoolDown,
		NotificationTTL:          time.Second * 30,
		RootKey:                  *testRootKey,
		SMSTestPrefixes:          saasNotificationsTestPrefixes,
		SyncDelivery:             true,
	})
	c.Assert(err, qt.IsNil)

	c.Run("test number uses fixed code and next receives nothing", func(c *qt.C) {
		c.Cleanup(func() { c.Assert(testDB.DeleteAllDocuments(), qt.IsNil) })
		token, err := csp.AuthToken(
			testAnchorID, testUserID, testPhone,
			notifications.SMSChallenge, "en", testOrgName, testOrgLogo, testAddress.Address(),
		)
		c.Assert(err, qt.IsNil)
		c.Assert(token, qt.Not(qt.IsNil))
		// next (MockSMS) must have received nothing
		c.Assert(next.ConsumeSMS(testPhone), qt.IsNil)
		// fixed code (last 6 digits of number) verifies
		c.Assert(csp.VerifyAuthToken(token, testFixedCode), qt.IsNil)
	})

	c.Run("wrong code returns ErrChallengeCodeFailure", func(c *qt.C) {
		c.Cleanup(func() { c.Assert(testDB.DeleteAllDocuments(), qt.IsNil) })
		token, err := csp.AuthToken(
			testAnchorID, testUserID, testPhone,
			notifications.SMSChallenge, "en", testOrgName, testOrgLogo, testAddress.Address(),
		)
		c.Assert(err, qt.IsNil)
		c.Assert(csp.VerifyAuthToken(token, "000000"), qt.ErrorIs, ErrChallengeCodeFailure)
	})

	c.Run("resend still works with fixed code", func(c *qt.C) {
		c.Cleanup(func() { c.Assert(testDB.DeleteAllDocuments(), qt.IsNil) })
		token, err := csp.AuthToken(
			testAnchorID, testUserID, testPhone,
			notifications.SMSChallenge, "en", testOrgName, testOrgLogo, testAddress.Address(),
		)
		c.Assert(err, qt.IsNil)
		// a resend to the same number waits out its cooldown
		time.Sleep(testSMSCoolDown + 50*time.Millisecond)
		c.Assert(resendTo(csp, token, testPhone, notifications.SMSChallenge), qt.IsNil)
		c.Assert(next.ConsumeSMS(testPhone), qt.IsNil) // still nothing to next
		c.Assert(csp.VerifyAuthToken(token, testFixedCode), qt.IsNil)
	})

	c.Run("a pending HOTP code is not reused for a test number", func(c *qt.C) {
		c.Cleanup(func() { c.Assert(testDB.DeleteAllDocuments(), qt.IsNil) })
		_, err := csp.AuthToken(
			testAnchorID, testUserID, "prefix-reuse@example.com",
			notifications.EmailChallenge, "en", testOrgName, testOrgLogo, testAddress.Address(),
		)
		c.Assert(err, qt.IsNil)
		time.Sleep(testSMSCoolDown + 50*time.Millisecond)
		token, err := csp.AuthToken(
			testAnchorID, testUserID, testPhone,
			notifications.SMSChallenge, "en", testOrgName, testOrgLogo, testAddress.Address(),
		)
		c.Assert(err, qt.IsNil)
		c.Assert(csp.VerifyAuthToken(token, testFixedCode), qt.IsNil)
	})

	c.Run("non-test number still reaches next", func(c *qt.C) {
		c.Cleanup(func() { c.Assert(testDB.DeleteAllDocuments(), qt.IsNil) })
		otherPhone := "+34612345678"
		_, err := csp.AuthToken(
			testAnchorID, testUserID, otherPhone,
			notifications.SMSChallenge, "en", testOrgName, testOrgLogo, testAddress.Address(),
		)
		c.Assert(err, qt.IsNil)
		smsMsg := next.ConsumeSMS(otherPhone)
		c.Assert(smsMsg, qt.Not(qt.IsNil))
	})
}

func TestSMSNoServiceSyncError(t *testing.T) {
	c := qt.New(t)

	testDB, err := db.New(testMongoURI, test.RandomDatabaseName())
	c.Assert(err, qt.IsNil)

	ctx := context.Background()
	// no SMSService configured; MailService is set so email still works
	csp, err := New(ctx, &Config{
		DB:                       testDB,
		MailService:              testMailService,
		NotificationCoolDownTime: time.Second * 5,
		RootKey:                  *testRootKey,
	})
	c.Assert(err, qt.IsNil)

	c.Run("AuthToken returns sync error without spending cooldown", func(c *qt.C) {
		c.Cleanup(func() { c.Assert(testDB.DeleteAllDocuments(), qt.IsNil) })
		_, err := csp.AuthToken(
			testAnchorID, testUserID, testPhone,
			notifications.SMSChallenge, "en", testOrgName, testOrgLogo, testAddress.Address(),
		)
		c.Assert(errors.Is(err, errors.ErrNotSupported), qt.IsTrue)
		// cooldown is not spent: a second call returns the same error, not ErrAttemptCoolDownTime
		_, err = csp.AuthToken(
			testAnchorID, testUserID, testPhone,
			notifications.SMSChallenge, "en", testOrgName, testOrgLogo, testAddress.Address(),
		)
		c.Assert(errors.Is(err, errors.ErrNotSupported), qt.IsTrue)
	})

	c.Run("ClaimChallengeResend refuses before reading the token", func(c *qt.C) {
		_, err := csp.ClaimChallengeResend(internal.HexBytes("unknown"), testPhone, notifications.SMSChallenge)
		c.Assert(errors.Is(err, errors.ErrNotSupported), qt.IsTrue)
	})
}

func fetchOTPCodeFromEmail(c *qt.C, email string) string {
	var mailBody string
	var err error

	for range 25 {
		mailBody, err = testMailService.FindEmail(context.Background(), email)
		if err == nil {
			break
		}
		if err == io.EOF {
			time.Sleep(200 * time.Millisecond)
			continue
		}
		c.Assert(err, qt.IsNil)
	}
	c.Assert(err, qt.IsNil)

	seedNotification, err := mailtemplates.VerifyOTPCodeNotification.Localized(apicommon.DefaultLang).
		ExecPlain(struct {
			Code             string
			Organization     string
			OrganizationLogo string
		}{`(.{6})`, testOrgName, testOrgLogo})
	c.Assert(err, qt.IsNil)

	rgxNotification := regexp.MustCompile(seedNotification.PlainBody)
	mailCode := rgxNotification.FindStringSubmatch(mailBody)
	c.Assert(mailCode, qt.HasLen, 2)
	return mailCode[1]
}

func TestAuthTokenReusesPendingChallenge(t *testing.T) {
	c := qt.New(t)

	testDB, err := db.New(testMongoURI, test.RandomDatabaseName())
	c.Assert(err, qt.IsNil)

	csp, err := New(context.Background(), &Config{
		DB:                       testDB,
		MailService:              testMailService,
		SMSService:               testSMSService,
		NotificationCoolDownTime: time.Hour,
		// a code is reused only while it lives at least one more cooldown
		NotificationTTL: 2 * time.Hour,
		RootKey:         *testRootKey,
		SyncDelivery:    true,
	})
	c.Assert(err, qt.IsNil)

	// requestCode runs the first auth step for the test user, delivering to email
	requestCode := func(email string) (internal.HexBytes, error) {
		return csp.AuthToken(testAnchorID, testUserID, email, notifications.EmailChallenge,
			apicommon.DefaultLang, testOrgName, testOrgLogo, testAddress.Address())
	}
	// setCoolDown overrides the notification cooldown for one subtest
	setCoolDown := func(c *qt.C, d time.Duration) {
		orig := csp.notificationCoolDownTime
		csp.notificationCoolDownTime = d
		c.Cleanup(func() { csp.notificationCoolDownTime = orig })
	}
	// assertNoEmail checks nothing was delivered to email; delivery is synchronous
	assertNoEmail := func(c *qt.C, email string) {
		_, err := testMailService.FindEmail(context.Background(), email)
		c.Assert(err, qt.ErrorIs, io.EOF)
	}

	c.Run("inside cooldown returns a new token for the same code without sending", func(c *qt.C) {
		c.Cleanup(func() { c.Assert(testDB.DeleteAllDocuments(), qt.IsNil) })
		const email = "reuse-cooldown@example.com"
		first, err := requestCode(email)
		c.Assert(err, qt.IsNil)
		code := fetchOTPCodeFromEmail(c, email)

		second, err := requestCode(email)
		c.Assert(err, qt.IsNil)
		c.Assert(second, qt.Not(qt.DeepEquals), first)
		assertNoEmail(c, email)

		secondData, err := csp.Storage.CSPAuth(second)
		c.Assert(err, qt.IsNil)
		firstData, err := csp.Storage.CSPAuth(first)
		c.Assert(err, qt.IsNil)
		c.Assert(secondData.ID, qt.DeepEquals, firstData.ID)
		c.Assert(secondData.Tokens, qt.HasLen, 2)
		c.Assert(csp.VerifyAuthToken(second, code), qt.IsNil)
	})

	c.Run("after cooldown re-sends the same code", func(c *qt.C) {
		c.Cleanup(func() { c.Assert(testDB.DeleteAllDocuments(), qt.IsNil) })
		const email = "reuse-resend@example.com"
		first, err := requestCode(email)
		c.Assert(err, qt.IsNil)
		code := fetchOTPCodeFromEmail(c, email)

		setCoolDown(c, time.Millisecond)
		time.Sleep(10 * time.Millisecond)
		second, err := requestCode(email)
		c.Assert(err, qt.IsNil)
		c.Assert(fetchOTPCodeFromEmail(c, email), qt.Equals, code)

		challenge, err := csp.Storage.CSPAuth(first)
		c.Assert(err, qt.IsNil)
		c.Assert(challenge.Resends, qt.Equals, 1)
		c.Assert(csp.VerifyAuthToken(second, code), qt.IsNil)
	})

	c.Run("ResendCoolDown reports the wait until the pending code can be re-sent", func(c *qt.C) {
		c.Cleanup(func() { c.Assert(testDB.DeleteAllDocuments(), qt.IsNil) })
		const email = "reuse-hint@example.com"
		first, err := requestCode(email)
		c.Assert(err, qt.IsNil)
		code := fetchOTPCodeFromEmail(c, email)
		second, err := requestCode(email)
		c.Assert(err, qt.IsNil)
		dest := DestinationKey(notifications.EmailChallenge, email)

		// every token of the code shares its wait, counted from the last send
		for _, token := range []internal.HexBytes{first, second} {
			remaining, ok := csp.ResendCoolDown(token, dest)
			c.Assert(ok, qt.IsTrue)
			c.Assert(remaining > 59*time.Minute, qt.IsTrue)
			c.Assert(remaining <= time.Hour, qt.IsTrue)
		}
		// once the cooldown has passed it can be re-sent now
		setCoolDown(c, time.Millisecond)
		time.Sleep(10 * time.Millisecond)
		remaining, ok := csp.ResendCoolDown(first, dest)
		c.Assert(ok, qt.IsTrue)
		c.Assert(remaining, qt.Equals, time.Duration(0))
		// a destination never sent to is due at once
		setCoolDown(c, time.Hour)
		remaining, ok = csp.ResendCoolDown(first, DestinationKey(notifications.SMSChallenge, "+34600000000"))
		c.Assert(ok, qt.IsTrue)
		c.Assert(remaining, qt.Equals, time.Duration(0))

		// a resend the send ceiling would refuse is not advertised
		origCeiling := csp.sendCeiling
		csp.sendCeiling = 1
		_, ok = csp.ResendCoolDown(first, dest)
		c.Assert(ok, qt.IsFalse)
		csp.sendCeiling = origCeiling
		// nor one the code's spent resends would
		setCoolDown(c, time.Millisecond)
		for range MaxChallengeResends {
			time.Sleep(10 * time.Millisecond)
			c.Assert(resendTo(csp, first, email, notifications.EmailChallenge), qt.IsNil)
			c.Assert(fetchOTPCodeFromEmail(c, email), qt.Equals, code)
		}
		time.Sleep(10 * time.Millisecond)
		for _, token := range []internal.HexBytes{first, second} {
			_, ok := csp.ResendCoolDown(token, dest)
			c.Assert(ok, qt.IsFalse)
		}

		// a solved code has nothing left to resend, through any of its tokens
		c.Assert(csp.VerifyAuthToken(second, code), qt.IsNil)
		for _, token := range []internal.HexBytes{first, second} {
			_, ok := csp.ResendCoolDown(token, dest)
			c.Assert(ok, qt.IsFalse)
		}
		_, ok = csp.ResendCoolDown(internal.HexBytes("unknown-token"), dest)
		c.Assert(ok, qt.IsFalse)
	})

	c.Run("verifying one token kills the code for the others", func(c *qt.C) {
		c.Cleanup(func() { c.Assert(testDB.DeleteAllDocuments(), qt.IsNil) })
		const email = "reuse-sibling@example.com"
		// whoever requested first never holds the token the voter verifies
		other, err := requestCode(email)
		c.Assert(err, qt.IsNil)
		code := fetchOTPCodeFromEmail(c, email)
		voter, err := requestCode(email)
		c.Assert(err, qt.IsNil)

		c.Assert(csp.VerifyAuthToken(voter, code), qt.IsNil)
		otherData, err := csp.Storage.CSPAuth(other)
		c.Assert(err, qt.IsNil)
		c.Assert(otherData.Verified, qt.IsFalse)
		c.Assert(csp.VerifyAuthToken(other, code), qt.ErrorIs, ErrChallengeConsumed)
	})

	c.Run("attempts are shared by the tokens of a challenge", func(c *qt.C) {
		c.Cleanup(func() { c.Assert(testDB.DeleteAllDocuments(), qt.IsNil) })
		const email = "reuse-attempts@example.com"
		first, err := requestCode(email)
		c.Assert(err, qt.IsNil)
		code := fetchOTPCodeFromEmail(c, email)
		second, err := requestCode(email)
		c.Assert(err, qt.IsNil)

		for i := range MaxChallengeAttempts {
			token := first
			if i%2 == 1 {
				token = second
			}
			c.Assert(csp.VerifyAuthToken(token, "000000"), qt.ErrorIs, wrongAttemptErr(i))
		}
		c.Assert(csp.VerifyAuthToken(first, code), qt.ErrorIs, ErrTooManyAttempts)
		c.Assert(csp.VerifyAuthToken(second, code), qt.ErrorIs, ErrTooManyAttempts)
		// the locked code cannot be re-sent either
		err = resendTo(csp, second, email, notifications.EmailChallenge)
		c.Assert(err, qt.ErrorIs, ErrTokenExpired)
	})

	c.Run("a locked code is replaced, after the cooldown", func(c *qt.C) {
		c.Cleanup(func() { c.Assert(testDB.DeleteAllDocuments(), qt.IsNil) })
		const email = "reuse-locked@example.com"
		first, err := requestCode(email)
		c.Assert(err, qt.IsNil)
		code := fetchOTPCodeFromEmail(c, email)
		for i := range MaxChallengeAttempts {
			c.Assert(csp.VerifyAuthToken(first, "000000"), qt.ErrorIs, wrongAttemptErr(i))
		}

		_, err = requestCode(email)
		c.Assert(err, qt.ErrorIs, errors.ErrAttemptCoolDownTime)

		setCoolDown(c, time.Millisecond)
		time.Sleep(10 * time.Millisecond)
		second, err := requestCode(email)
		c.Assert(err, qt.IsNil)
		newCode := fetchOTPCodeFromEmail(c, email)
		c.Assert(newCode, qt.Not(qt.Equals), code)
		secondData, err := csp.Storage.CSPAuth(second)
		c.Assert(err, qt.IsNil)
		c.Assert(secondData.Tokens, qt.HasLen, 1)
		c.Assert(csp.VerifyAuthToken(second, newCode), qt.IsNil)
	})

	c.Run("a verified code is replaced", func(c *qt.C) {
		c.Cleanup(func() { c.Assert(testDB.DeleteAllDocuments(), qt.IsNil) })
		const email = "reuse-verified@example.com"
		setCoolDown(c, time.Millisecond)
		first, err := requestCode(email)
		c.Assert(err, qt.IsNil)
		code := fetchOTPCodeFromEmail(c, email)
		c.Assert(csp.VerifyAuthToken(first, code), qt.IsNil)

		time.Sleep(10 * time.Millisecond)
		second, err := requestCode(email)
		c.Assert(err, qt.IsNil)
		secondData, err := csp.Storage.CSPAuth(second)
		c.Assert(err, qt.IsNil)
		c.Assert(secondData.Tokens, qt.HasLen, 1)
		c.Assert(fetchOTPCodeFromEmail(c, email), qt.Not(qt.Equals), code)
	})

	c.Run("an expired code is replaced, after the cooldown", func(c *qt.C) {
		c.Cleanup(func() { c.Assert(testDB.DeleteAllDocuments(), qt.IsNil) })
		const email = "reuse-expired@example.com"
		origTTL := csp.notificationTTL
		csp.notificationTTL = 20 * time.Millisecond
		c.Cleanup(func() { csp.notificationTTL = origTTL })
		_, err := requestCode(email)
		c.Assert(err, qt.IsNil)
		_ = fetchOTPCodeFromEmail(c, email)
		time.Sleep(50 * time.Millisecond)

		_, err = requestCode(email)
		c.Assert(err, qt.ErrorIs, errors.ErrAttemptCoolDownTime)

		setCoolDown(c, time.Millisecond)
		second, err := requestCode(email)
		c.Assert(err, qt.IsNil)
		secondData, err := csp.Storage.CSPAuth(second)
		c.Assert(err, qt.IsNil)
		c.Assert(secondData.Tokens, qt.HasLen, 1)
	})

	c.Run("resend inside cooldown reports the time left", func(c *qt.C) {
		c.Cleanup(func() { c.Assert(testDB.DeleteAllDocuments(), qt.IsNil) })
		const email = "reuse-resend-cooldown@example.com"
		first, err := requestCode(email)
		c.Assert(err, qt.IsNil)
		_ = fetchOTPCodeFromEmail(c, email)
		second, err := requestCode(email)
		c.Assert(err, qt.IsNil)

		for _, token := range []internal.HexBytes{first, second} {
			err = resendTo(csp, token, email, notifications.EmailChallenge)
			c.Assert(err, qt.ErrorIs, errors.ErrAttemptCoolDownTime)
			var apiErr errors.Error
			c.Assert(errors.As(err, &apiErr), qt.IsTrue)
			data, ok := apiErr.Data.(map[string]any)
			c.Assert(ok, qt.IsTrue)
			coolDown, ok := data["coolDownTime"].(int64)
			c.Assert(ok, qt.IsTrue)
			c.Assert(coolDown > 0 && coolDown <= time.Hour.Milliseconds(), qt.IsTrue)
		}
		assertNoEmail(c, email)
	})
	// assertResends checks how many resends the challenge held by token has spent
	assertResends := func(c *qt.C, token internal.HexBytes, want int) {
		challenge, err := csp.Storage.CSPAuth(token)
		c.Assert(err, qt.IsNil)
		c.Assert(challenge.Resends, qt.Equals, want)
	}
	// resend runs the resend handler's sequence: claim one of the code's resends, then resend
	resend := func(token internal.HexBytes, email string) error {
		return resendTo(csp, token, email, notifications.EmailChallenge)
	}

	c.Run("parallel guesses through tokens sharing a code are capped", func(c *qt.C) {
		c.Cleanup(func() { c.Assert(testDB.DeleteAllDocuments(), qt.IsNil) })
		const email = "reuse-parallel@example.com"
		first, err := requestCode(email)
		c.Assert(err, qt.IsNil)
		code := fetchOTPCodeFromEmail(c, email)
		second, err := requestCode(email)
		c.Assert(err, qt.IsNil)

		const guesses = 4 * MaxChallengeAttempts
		var wg sync.WaitGroup
		for i := range guesses {
			token := first
			if i%2 == 1 {
				token = second
			}
			wg.Go(func() { _ = csp.VerifyAuthToken(token, "000000") })
		}
		wg.Wait()
		// every attempt is claimed on the shared challenge before it is checked
		challenge, err := csp.Storage.CSPAuth(first)
		c.Assert(err, qt.IsNil)
		c.Assert(challenge.Attempts, qt.Equals, MaxChallengeAttempts)
		c.Assert(csp.VerifyAuthToken(second, code), qt.ErrorIs, ErrTooManyAttempts)
	})

	c.Run("resends are counted per code across its tokens", func(c *qt.C) {
		c.Cleanup(func() { c.Assert(testDB.DeleteAllDocuments(), qt.IsNil) })
		const email = "reuse-resend-shared@example.com"
		first, err := requestCode(email)
		c.Assert(err, qt.IsNil)
		_ = fetchOTPCodeFromEmail(c, email)
		second, err := requestCode(email)
		c.Assert(err, qt.IsNil)

		setCoolDown(c, time.Millisecond)
		for i := range MaxChallengeResends {
			token := first
			if i%2 == 1 {
				token = second
			}
			time.Sleep(10 * time.Millisecond)
			c.Assert(resend(token, email), qt.IsNil)
			_ = fetchOTPCodeFromEmail(c, email)
		}
		assertResends(c, first, MaxChallengeResends)
		// a fresh token for the same code does not bring new resends
		time.Sleep(10 * time.Millisecond)
		third, err := requestCode(email)
		c.Assert(err, qt.IsNil)
		// a repeated auth request re-sends through the same resends, now spent
		assertNoEmail(c, email)
		time.Sleep(10 * time.Millisecond)
		c.Assert(resend(third, email), qt.ErrorIs, errors.ErrVerificationMaxAttempts)
		c.Assert(resend(first, email), qt.ErrorIs, errors.ErrVerificationMaxAttempts)
	})

	c.Run("resend inside cooldown spends no resend and no send of the ceiling", func(c *qt.C) {
		c.Cleanup(func() { c.Assert(testDB.DeleteAllDocuments(), qt.IsNil) })
		const email = "reuse-resend-free@example.com"
		origCeiling := csp.sendCeiling
		csp.sendCeiling = 2
		c.Cleanup(func() { csp.sendCeiling = origCeiling })

		token, err := requestCode(email)
		c.Assert(err, qt.IsNil)
		code := fetchOTPCodeFromEmail(c, email)
		for range 2 * MaxChallengeResends {
			c.Assert(resend(token, email), qt.ErrorIs, errors.ErrAttemptCoolDownTime)
		}
		assertResends(c, token, 0)
		assertNoEmail(c, email)

		// once the cooldown passes, the second send under the ceiling still goes out
		setCoolDown(c, time.Millisecond)
		time.Sleep(10 * time.Millisecond)
		c.Assert(resend(token, email), qt.IsNil)
		c.Assert(fetchOTPCodeFromEmail(c, email), qt.Equals, code)
		assertResends(c, token, 1)
	})

	c.Run("a reached send ceiling still returns a token for the pending code", func(c *qt.C) {
		c.Cleanup(func() { c.Assert(testDB.DeleteAllDocuments(), qt.IsNil) })
		capped, err := New(context.Background(), &Config{
			DB:                       testDB,
			MailService:              testMailService,
			SMSService:               testSMSService,
			NotificationCoolDownTime: time.Millisecond,
			NotificationTTL:          time.Hour,
			MaxDailyChallengeSends:   1,
			RootKey:                  *testRootKey,
			SyncDelivery:             true,
		})
		c.Assert(err, qt.IsNil)
		const email = "reuse-ceiling@example.com"
		request := func() (internal.HexBytes, error) {
			return capped.AuthToken(testAnchorID, testUserID, email, notifications.EmailChallenge,
				apicommon.DefaultLang, testOrgName, testOrgLogo, testAddress.Address())
		}
		first, err := request()
		c.Assert(err, qt.IsNil)
		code := fetchOTPCodeFromEmail(c, email)
		time.Sleep(10 * time.Millisecond)
		// the cooldown passed but the budget is spent: the voter keeps the code they hold
		c.Assert(peekSend(capped, email, notifications.EmailChallenge), qt.IsNil)
		second, err := request()
		c.Assert(err, qt.IsNil)
		c.Assert(second, qt.Not(qt.DeepEquals), first)
		assertNoEmail(c, email)
		c.Assert(capped.VerifyAuthToken(second, code), qt.IsNil)
	})

	c.Run("a code takes a bounded number of extra tokens", func(c *qt.C) {
		c.Cleanup(func() { c.Assert(testDB.DeleteAllDocuments(), qt.IsNil) })
		const email = "reuse-token-cap@example.com"
		first, err := requestCode(email)
		c.Assert(err, qt.IsNil)
		code := fetchOTPCodeFromEmail(c, email)
		for range MaxChallengeTokens - 1 {
			_, err := requestCode(email)
			c.Assert(err, qt.IsNil)
		}
		// past the cap a new code is needed, which the cooldown still spaces; the peek must say so
		// too, or a caller would spend a certificate code on a request AuthToken then refuses
		c.Assert(peekSend(csp, email, notifications.EmailChallenge), qt.ErrorIs, errors.ErrAttemptCoolDownTime)
		_, err = requestCode(email)
		c.Assert(err, qt.ErrorIs, errors.ErrAttemptCoolDownTime)

		setCoolDown(c, time.Millisecond)
		time.Sleep(10 * time.Millisecond)
		token, err := requestCode(email)
		c.Assert(err, qt.IsNil)
		tokenData, err := csp.Storage.CSPAuth(token)
		c.Assert(err, qt.IsNil)
		c.Assert(tokenData.Tokens, qt.HasLen, 1)
		c.Assert(fetchOTPCodeFromEmail(c, email), qt.Not(qt.Equals), code)
		// the old code still verifies through its own tokens
		c.Assert(csp.VerifyAuthToken(first, code), qt.IsNil)
	})
}
