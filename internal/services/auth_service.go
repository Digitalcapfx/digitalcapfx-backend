package services

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	mrand "math/rand"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"

	"github.com/pquerna/otp/totp"

	"github.com/rachfinance/digitalfx/internal/clients/google"
	"github.com/rachfinance/digitalfx/internal/config"
	db "github.com/rachfinance/digitalfx/internal/db/sqlc"
	"github.com/rachfinance/digitalfx/internal/pkg/email"
	"github.com/rachfinance/digitalfx/internal/pkg/hash"
	"github.com/rachfinance/digitalfx/internal/pkg/redact"
	"github.com/rachfinance/digitalfx/internal/pkg/sms"
	"github.com/rachfinance/digitalfx/internal/pkg/token"
)

var (
	ErrUserNotFound    = errors.New("user not found")
	ErrUserExists      = errors.New("user already exists")
	ErrInvalidPIN      = errors.New("invalid pin")
	ErrInvalidOTP      = errors.New("invalid or expired otp")
	ErrAccountInactive = errors.New("account is inactive")
	ErrSessionNotFound = errors.New("session not found")
	ErrInvalidToken    = errors.New("invalid or expired token")
	ErrSocialAuthUser  = errors.New("account uses social login — PIN not set")
	ErrSMSDelivery     = errors.New("SMS delivery unavailable")
	// ErrPhoneNotVerified: registration without a valid proof that the phone
	// number was verified by SMS code (POST /auth/otp/verify).
	ErrPhoneNotVerified = errors.New("phone number not verified: verify it with the SMS code before creating the account (the verification is valid for 60 minutes)")
)

// PhoneVerificationTTL is how long a verified phone can be used to register.
const PhoneVerificationTTL = 60 * time.Minute

// isNigerianCustomer reports whether a customer should be treated as Nigerian
// (and therefore must provide a BVN to open a Nigerian bank account). Detected
// from the ISO country field or a Nigerian (+234) phone number — the phone is
// already canonicalised to E.164, so local "0…" Nigerian numbers count too.
func isNigerianCustomer(country, normalizedPhone string) bool {
	switch strings.ToUpper(strings.TrimSpace(country)) {
	case "NG", "NGA", "NIGERIA":
		return true
	}
	return strings.HasPrefix(normalizedPhone, "+234")
}

// LoginResult is returned by Login. When Requires2FA is true the client must
// call CompleteTOTPLogin with TOTPRef + a valid TOTP code to get a token pair.
type LoginResult struct {
	Pair        *token.Pair
	Requires2FA bool
	TOTPRef     string
}

type AuthService struct {
	pool        *pgxpool.Pool
	rdb         *redis.Client
	cfg         *config.Config
	logger      *zap.Logger
	emailClient *email.Client
	smsClient   *sms.Client
	// sendMail replaces emailClient.Send when set (tests only).
	sendMail func(to, subject, html string) error
}

func NewAuthService(pool *pgxpool.Pool, rdb *redis.Client, cfg *config.Config, logger *zap.Logger, emailClient *email.Client, smsClient *sms.Client) *AuthService {
	return &AuthService{pool: pool, rdb: rdb, cfg: cfg, logger: logger, emailClient: emailClient, smsClient: smsClient}
}

// ─── Phone OTP ────────────────────────────────────────────────────────────────

func (s *AuthService) SendOTP(ctx context.Context, phone string) error {
	q := db.New(s.pool)
	phone = canonicalPhone(phone)

	// Refuse up front (explicit error, no code created) when SMS is known not
	// to reach this country.
	if err := s.checkSMSDestination(phone); err != nil {
		return err
	}
	if err := s.allowSend(ctx, scopePhoneOTP, phone); err != nil {
		return err
	}

	code, err := secureOTP()
	if err != nil {
		return err
	}
	expires := time.Now().Add(10 * time.Minute)

	if _, err := q.CreateOTP(ctx, db.CreateOTPParams{
		PhoneNumber: phone,
		Code:        s.otpDigest("phone", phone, code),
		ExpiresAt:   expires,
	}); err != nil {
		return fmt.Errorf("create otp: %w", err)
	}

	// SECURITY: never log a live code in production, even with DEBUG=true.
	if s.cfg.Server.Debug && s.cfg.Server.Env != "production" {
		s.logger.Info("GENERATED OTP (DEV/TESTING)",
			zap.String("phone", phone),
			zap.String("code", code),
		)
	}

	if err := s.sendOTPSMS(ctx, phone, code); err != nil {
		return err
	}

	s.logger.Info("OTP SMS sent", zap.String("phone", redact.Phone(phone)))
	return nil
}

// VerifyOTP checks the SMS code and returns a signed, 60-minute proof that this
// phone number was verified. POST /auth/register requires that proof, so an
// account can only be created for a number whose owner received the code.
func (s *AuthService) VerifyOTP(ctx context.Context, phone, code string) (string, error) {
	q := db.New(s.pool)
	phone = canonicalPhone(phone)

	if err := s.checkLocked(ctx, scopePhoneOTP, phone); err != nil {
		return "", err
	}

	otp, err := q.GetValidOTP(ctx, db.GetValidOTPParams{
		PhoneNumber: phone,
		Code:        s.otpDigest("phone", phone, code),
	})
	if err != nil {
		if lockErr := s.recordFailure(ctx, scopePhoneOTP, phone); lockErr != nil {
			return "", lockErr
		}
		return "", ErrInvalidOTP
	}
	s.clearFailures(ctx, scopePhoneOTP, phone)

	if err := q.MarkOTPUsed(ctx, otp.ID); err != nil {
		return "", fmt.Errorf("mark otp used: %w", err)
	}
	return token.SignPhoneVerified(phone, s.cfg.JWT.Secret, PhoneVerificationTTL)
}

// ─── Register ─────────────────────────────────────────────────────────────────

type RegisterInput struct {
	AccountType string // "individual" (default) | "business"
	Phone       string
	Email       string
	FirstName   string
	LastName    string
	PIN         string
	Country     string // ISO 3166-1 alpha-2
	// PhoneVerificationToken is the proof returned by POST /auth/otp/verify.
	PhoneVerificationToken string
	DeviceIP               string
	DeviceUA               string
	// Business accounts only — company-level KYB fields collected at signup.
	CompanyLegalName       string
	CompanyRegistrationNo  string
	Industry               string
	CountryOfIncorporation string
	AnnualRevenue          string
	BusinessWebsite        string
}

func (s *AuthService) Register(ctx context.Context, in RegisterInput) (*token.Pair, error) {
	q := db.New(s.pool)

	// Normalize the phone so signup and login always match regardless of how
	// the client formats it (spaces, dashes, missing "+").
	in.Phone = normalizePhone(in.Phone)

	// SECURITY: only the owner of the number (who received the SMS code) may
	// create an account for it. With the e-mail fallback, the code went to an
	// e-mail address: the account must use that address, which is then verified.
	verifiedPhone, verifiedEmail, err := s.verifiedSignup(in.PhoneVerificationToken)
	if err != nil || normalizePhone(verifiedPhone) != in.Phone {
		return nil, ErrPhoneNotVerified
	}
	if verifiedEmail != "" {
		if !strings.EqualFold(strings.TrimSpace(in.Email), verifiedEmail) {
			return nil, ErrPhoneNotVerified
		}
		in.Email = verifiedEmail
	}

	if _, err := q.GetUserByPhoneAny(ctx, phoneCandidates(in.Phone)); err == nil {
		return nil, ErrUserExists
	}

	pinHash, err := hash.PIN(in.PIN)
	if err != nil {
		return nil, fmt.Errorf("hash pin: %w", err)
	}

	var emailPtr *string
	if in.Email != "" {
		emailPtr = &in.Email
	}
	var countryPtr *string
	if in.Country != "" {
		countryPtr = &in.Country
	}

	var user db.User
	if in.AccountType == "business" {
		user, err = q.CreateBusinessUser(ctx, db.CreateBusinessUserParams{
			PhoneNumber:  in.Phone,
			Email:        emailPtr,
			FirstName:    in.FirstName,
			LastName:     in.LastName,
			PinHash:      &pinHash,
			Country:      countryPtr,
			Role:         "user",
			AuthProvider: "phone",
		})
	} else {
		user, err = q.CreateIndividualUser(ctx, db.CreateIndividualUserParams{
			PhoneNumber:  in.Phone,
			Email:        emailPtr,
			FirstName:    in.FirstName,
			LastName:     in.LastName,
			PinHash:      &pinHash,
			Country:      countryPtr,
			Role:         "user",
			AuthProvider: "phone",
		})
	}
	if err != nil {
		return nil, fmt.Errorf("create user: %w", err)
	}

	if in.AccountType == "business" {
		var websitePtr *string
		if in.BusinessWebsite != "" {
			websitePtr = &in.BusinessWebsite
		}
		if _, err := q.CreateBusinessProfile(ctx, db.CreateBusinessProfileParams{
			UserID:                 user.ID,
			CompanyLegalName:       in.CompanyLegalName,
			CompanyRegistrationNo:  in.CompanyRegistrationNo,
			Industry:               in.Industry,
			CountryOfIncorporation: in.CountryOfIncorporation,
			AnnualRevenue:          in.AnnualRevenue,
			BusinessWebsite:        websitePtr,
		}); err != nil {
			return nil, fmt.Errorf("create business profile: %w", err)
		}
	}

	// Provision default fiat accounts.
	// Every customer gets an account in all supported fiat currencies, including
	// NGN (Nigerian Naira), regardless of their country of residence.
	for _, currency := range []string{"XAF", "XOF", "USD", "GBP", "EUR", "NGN"} {
		if _, err := q.CreateAccount(ctx, db.CreateAccountParams{
			UserID:        user.ID,
			Currency:      currency,
			AccountNumber: generateAccountNumber(),
		}); err != nil {
			s.logger.Error("create account", zap.String("currency", currency), zap.Error(err))
		}
	}

	// Generate and set referral code.
	refCode := generateReferralCode(in.FirstName, in.LastName)
	if err := q.SetReferralCode(ctx, db.SetReferralCodeParams{
		ID:           user.ID,
		ReferralCode: &refCode,
	}); err != nil {
		s.logger.Error("set referral code", zap.Error(err))
	}

	pair, _, err := s.createSession(ctx, q, user.ID, user.PhoneNumber, user.Role, user.AccountType, in.DeviceIP, in.DeviceUA)
	if err != nil {
		return nil, err
	}

	signupChannel := "phone"
	if verifiedEmail != "" {
		// The code reached this address: it is verified, no second e-mail code.
		signupChannel = "phone (code by e-mail, SMS undelivered)"
		if err := q.UpdateUserEmailVerified(ctx, user.ID); err != nil {
			s.logger.Error("mark e-mail verified after e-mail fallback signup", zap.Error(err))
		}
		s.logger.Info("account created with the e-mail fallback (phone not verified by SMS)",
			zap.String("user_id", user.ID.String()), zap.String("phone", redact.Phone(user.PhoneNumber)))
	}

	if user.Email != nil {
		go s.sendWelcomeEmail(*user.Email, user.FirstName)
		if verifiedEmail == "" {
			go func() {
				if err := s.sendEmailVerificationOTP(context.Background(), *user.Email, user.FirstName); err != nil {
					s.logger.Error("send email verification otp on register", zap.Error(err))
				}
			}()
		}
	}

	// Notify the ops inbox of every new customer, regardless of whether they
	// supplied an email themselves.
	go s.notifyAdminNewSignup(user.FirstName, user.LastName, user.PhoneNumber, user.Email, user.AccountType, signupChannel)

	return pair, nil
}

// ─── Login ────────────────────────────────────────────────────────────────────

type LoginInput struct {
	Phone    string
	PIN      string
	DeviceIP string
	DeviceUA string
}

func (s *AuthService) Login(ctx context.Context, in LoginInput) (*LoginResult, error) {
	q := db.New(s.pool)

	in.Phone = normalizePhone(in.Phone)
	user, err := q.GetUserByPhoneAny(ctx, phoneCandidates(in.Phone))
	if err != nil {
		return nil, ErrUserNotFound
	}
	if !user.IsActive {
		return nil, ErrAccountInactive
	}
	if user.PinHash == nil {
		return nil, ErrSocialAuthUser
	}
	// Brute-force protection: the PIN is checked only while the account is not
	// locked out, so a locked account cannot be probed at all.
	if err := s.checkLocked(ctx, scopeLoginPIN, user.ID.String()); err != nil {
		return nil, err
	}
	if !hash.CheckPIN(*user.PinHash, in.PIN) {
		if lockErr := s.recordFailure(ctx, scopeLoginPIN, user.ID.String()); lockErr != nil {
			return nil, lockErr
		}
		return nil, ErrInvalidPIN
	}
	s.clearFailures(ctx, scopeLoginPIN, user.ID.String())

	// If the user has 2FA enabled, issue a short-lived signed pending token
	// instead of a full session. The client must complete the TOTP step before
	// getting tokens. Stateless — no Redis needed.
	if sec, err := q.GetUserSecurity(ctx, user.ID); err == nil && sec.TOTPEnabled {
		ref, err := token.SignPending2FA(user.ID, s.cfg.JWT.Secret, 5*time.Minute)
		if err != nil {
			return nil, fmt.Errorf("issue 2fa pending token: %w", err)
		}
		return &LoginResult{Requires2FA: true, TOTPRef: ref}, nil
	}

	pair, newDevice, err := s.createSession(ctx, q, user.ID, user.PhoneNumber, user.Role, user.AccountType, in.DeviceIP, in.DeviceUA)
	if err != nil {
		return nil, err
	}

	if user.Email != nil {
		deviceName := parseDeviceName(in.DeviceUA)
		go s.sendLoginEmail(*user.Email, user.FirstName, deviceName, in.DeviceIP, in.DeviceUA, newDevice)
	}

	return &LoginResult{Pair: pair}, nil
}

// CompleteTOTPLogin exchanges a pending 2FA ref + a valid TOTP code for a full JWT pair.
func (s *AuthService) CompleteTOTPLogin(ctx context.Context, ref, code, deviceIP, deviceUA string) (*token.Pair, error) {
	userID, err := token.ParsePending2FA(ref, s.cfg.JWT.Secret)
	if err != nil {
		return nil, ErrInvalidToken
	}

	q := db.New(s.pool)
	user, err := q.GetUserByID(ctx, userID)
	if err != nil {
		return nil, ErrUserNotFound
	}

	sec, err := q.GetUserSecurity(ctx, userID)
	if err != nil || !sec.TOTPEnabled || sec.TOTPSecret == nil {
		return nil, ErrInvalidToken
	}
	if err := s.checkLocked(ctx, scopeLoginTOTP, userID.String()); err != nil {
		return nil, err
	}
	if !totp.Validate(code, *sec.TOTPSecret) {
		if lockErr := s.recordFailure(ctx, scopeLoginTOTP, userID.String()); lockErr != nil {
			return nil, lockErr
		}
		return nil, ErrInvalidToken
	}
	s.clearFailures(ctx, scopeLoginTOTP, userID.String())

	pair, newDevice, err := s.createSession(ctx, q, user.ID, user.PhoneNumber, user.Role, user.AccountType, deviceIP, deviceUA)
	if err != nil {
		return nil, err
	}
	if user.Email != nil {
		deviceName := parseDeviceName(deviceUA)
		go s.sendLoginEmail(*user.Email, user.FirstName, deviceName, deviceIP, deviceUA, newDevice)
	}
	return pair, nil
}

// ─── Google Sign-In ───────────────────────────────────────────────────────────

type GoogleSignInInput struct {
	IDToken  string
	DeviceIP string
	DeviceUA string
}

type GoogleSignInResult struct {
	Pair      *token.Pair
	IsNewUser bool
}

// GoogleSignIn verifies a Google ID token, creates or retrieves the user account,
// and returns a JWT pair. New users still need to submit KYC before financial features
// are unlocked (kyc_status starts as "pending").
func (s *AuthService) GoogleSignIn(ctx context.Context, in GoogleSignInInput) (*GoogleSignInResult, error) {
	q := db.New(s.pool)

	info, err := google.VerifyIDToken(ctx, in.IDToken, s.cfg.Google.ClientID)
	if err != nil {
		return nil, ErrInvalidToken
	}

	// Existing user by Google sub.
	if user, err := q.GetUserByGoogleSub(ctx, &info.Sub); err == nil {
		pair, newDevice, err := s.createSession(ctx, q, user.ID, user.PhoneNumber, user.Role, user.AccountType, in.DeviceIP, in.DeviceUA)
		if err != nil {
			return nil, err
		}
		if user.Email != nil {
			deviceName := parseDeviceName(in.DeviceUA)
			go s.sendLoginEmail(*user.Email, user.FirstName, deviceName, in.DeviceIP, in.DeviceUA, newDevice)
		}
		return &GoogleSignInResult{Pair: pair, IsNewUser: false}, nil
	}

	// Existing user by email — link the Google sub.
	if info.Email != "" {
		if user, err := q.GetUserByEmail(ctx, &info.Email); err == nil {
			// Link Google sub to existing account going forward.
			sub := info.Sub
			user.GoogleSub = &sub
			pair, newDevice, err := s.createSession(ctx, q, user.ID, user.PhoneNumber, user.Role, user.AccountType, in.DeviceIP, in.DeviceUA)
			if err != nil {
				return nil, err
			}
			if user.Email != nil {
				deviceName := parseDeviceName(in.DeviceUA)
				go s.sendLoginEmail(*user.Email, user.FirstName, deviceName, in.DeviceIP, in.DeviceUA, newDevice)
			}
			return &GoogleSignInResult{Pair: pair, IsNewUser: false}, nil
		}
	}

	// New user — create account with Google as provider.
	googleUser, err := q.CreateGoogleUser(ctx, db.CreateGoogleUserParams{
		Email:        &info.Email,
		FirstName:    info.GivenName,
		LastName:     info.FamilyName,
		GoogleSub:    &info.Sub,
		Role:         "user",
		AuthProvider: "google",
	})
	if err != nil {
		return nil, fmt.Errorf("create google user: %w", err)
	}

	// Provision default fiat accounts.
	// Every customer gets an account in all supported fiat currencies, including
	// NGN (Nigerian Naira), regardless of their country of residence.
	for _, currency := range []string{"XAF", "XOF", "USD", "GBP", "EUR", "NGN"} {
		if _, err := q.CreateAccount(ctx, db.CreateAccountParams{
			UserID:        googleUser.ID,
			Currency:      currency,
			AccountNumber: generateAccountNumber(),
		}); err != nil {
			s.logger.Error("create account for google user", zap.String("currency", currency), zap.Error(err))
		}
	}

	pair, _, err := s.createSession(ctx, q, googleUser.ID, googleUser.PhoneNumber, googleUser.Role, googleUser.AccountType, in.DeviceIP, in.DeviceUA)
	if err != nil {
		return nil, err
	}

	go s.sendWelcomeEmail(info.Email, googleUser.FirstName)
	emailForAdmin := info.Email
	go s.notifyAdminNewSignup(googleUser.FirstName, googleUser.LastName, googleUser.PhoneNumber, &emailForAdmin, googleUser.AccountType, "google")

	return &GoogleSignInResult{Pair: pair, IsNewUser: true}, nil
}

// ─── Logout ───────────────────────────────────────────────────────────────────

func (s *AuthService) Logout(ctx context.Context, userID uuid.UUID, sessionID string) error {
	q := db.New(s.pool)

	sid, err := uuid.Parse(sessionID)
	if err != nil {
		return ErrSessionNotFound
	}

	session, _ := q.GetUserSessionByID(ctx, sid)

	if err := q.RevokeUserSessionByID(ctx, db.RevokeUserSessionByIDParams{ID: sid, UserID: userID}); err != nil {
		return fmt.Errorf("revoke session: %w", err)
	}

	user, _ := q.GetUserByID(ctx, userID)
	if user.Email != nil && session.ID != uuid.Nil {
		deviceName := "Unknown"
		if session.DeviceName != nil {
			deviceName = *session.DeviceName
		}
		go func() {
			subj, html := email.LogoutNotification(*user.Email, user.FirstName, deviceName,
				time.Now().UTC().Format("02 Jan 2006 15:04 UTC"))
			_ = s.emailClient.Send(*user.Email, subj, html)
		}()
	}

	return nil
}

// ─── Refresh Token ────────────────────────────────────────────────────────────

// EnsureOwners promotes the configured phone numbers to the "owner" staff role.
// It is the founder-bootstrap: run once at startup, idempotent, and the only way
// an owner account is designated (OWNER_PHONES env, deploy-time only). Users must
// already exist (have registered); non-matching phones are logged and skipped.
func (s *AuthService) EnsureOwners(ctx context.Context, phones []string) {
	if len(phones) == 0 {
		return
	}
	q := db.New(s.pool)
	for _, raw := range phones {
		phone := normalizePhone(raw)
		row, err := q.PromoteUserToOwnerByPhone(ctx, phone)
		if err != nil {
			s.logger.Warn("owner bootstrap: no user for phone (will retry next boot once they register)",
				zap.String("phone", redact.Phone(phone)))
			continue
		}
		s.logger.Info("owner bootstrap: promoted user to owner",
			zap.String("user_id", row.ID.String()),
			zap.String("phone", redact.Phone(row.PhoneNumber)),
		)
	}
}

func (s *AuthService) RefreshToken(ctx context.Context, refreshToken string) (*token.Pair, error) {
	q := db.New(s.pool)

	// Only a refresh token may be exchanged (never an access / pending-2FA token).
	claims, err := token.ParseRefresh(refreshToken, s.cfg.JWT.Secret)
	if err != nil {
		return nil, ErrInvalidToken
	}

	userID, err := uuid.Parse(claims.UserID)
	if err != nil {
		return nil, ErrUserNotFound
	}

	// Validate the refresh token against the stored hash — detects token theft.
	rtHash := sha256Hex(refreshToken)
	session, err := q.GetUserSessionByRefreshTokenHash(ctx, rtHash)
	if err != nil || session.UserID != userID {
		return nil, ErrInvalidToken
	}

	user, err := q.GetUserByID(ctx, userID)
	if err != nil {
		return nil, ErrUserNotFound
	}
	// SECURITY: a disabled account must not be able to mint new tokens.
	if !user.IsActive {
		return nil, ErrAccountInactive
	}

	// Issue rotated pair with same session ID and role.
	pair, err := token.NewPair(user.ID, user.PhoneNumber, session.ID.String(), user.Role,
		s.cfg.JWT.Secret, s.cfg.JWT.AccessExpiry, s.cfg.JWT.RefreshExpiry)
	if err != nil {
		return nil, fmt.Errorf("generate token: %w", err)
	}

	// Rotate: update session to the new refresh token hash.
	_ = q.UpdateSessionRefreshTokenHash(ctx, db.UpdateSessionRefreshTokenHashParams{
		ID:               session.ID,
		RefreshTokenHash: sha256Hex(pair.RefreshToken),
	})

	pair.AccountType = user.AccountType
	return pair, nil
}

// ─── Forgot PIN ───────────────────────────────────────────────────────────────

func (s *AuthService) ForgotPIN(ctx context.Context, emailOrPhone string) error {
	q := db.New(s.pool)

	var userEmail, firstName, otpAddress string
	isPhone := !strings.Contains(emailOrPhone, "@")

	// Explicit refusal for countries SMS cannot reach — checked before the
	// account lookup so it reveals nothing about whether an account exists.
	if isPhone {
		if err := s.checkSMSDestination(canonicalPhone(emailOrPhone)); err != nil {
			return err
		}
	}

	if !isPhone {
		u, err := q.GetUserByEmail(ctx, &emailOrPhone)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrUserNotFound
		}
		if err != nil {
			return fmt.Errorf("find account for PIN reset: %w", err)
		}
		if u.Email == nil {
			return ErrUserNotFound
		}
		userEmail = *u.Email
		firstName = u.FirstName
		otpAddress = userEmail
	} else {
		u, err := q.GetUserByPhoneAny(ctx, phoneCandidates(emailOrPhone))
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrUserNotFound
		}
		if err != nil {
			return fmt.Errorf("find account for PIN reset: %w", err)
		}
		if u.Email != nil {
			userEmail = *u.Email
		}
		firstName = u.FirstName
		emailOrPhone = canonicalPhone(u.PhoneNumber)
		otpAddress = emailOrPhone
	}

	if err := s.allowSend(ctx, scopePINReset, otpAddress); err != nil {
		return err
	}
	code, err := secureOTP()
	if err != nil {
		return err
	}
	if _, err := q.CreateEmailOTP(ctx, db.CreateEmailOTPParams{
		Email:     otpAddress,
		Code:      s.otpDigest("pin_reset", otpAddress, code),
		Purpose:   "pin_reset",
		ExpiresAt: time.Now().Add(10 * time.Minute),
	}); err != nil {
		s.logger.Error("create pin reset otp", zap.Error(err))
		return fmt.Errorf("create pin reset otp: %w", err)
	}

	if isPhone {
		if err := s.sendOTPSMS(ctx, emailOrPhone, code); err != nil {
			return err
		}
	} else {
		subj, html := email.PINResetOTP(userEmail, firstName, code)
		if err := s.emailClient.Send(userEmail, subj, html); err != nil {
			s.logger.Error("send pin reset otp email", zap.Error(err))
			return fmt.Errorf("send pin reset otp email: %w", err)
		}
	}

	return nil
}

// ─── Reset PIN ────────────────────────────────────────────────────────────────

type ResetPINInput struct {
	EmailOrPhone string
	OTPCode      string
	NewPIN       string
	DeviceUA     string
}

func (s *AuthService) ResetPIN(ctx context.Context, in ResetPINInput) error {
	q := db.New(s.pool)

	var userEmail, otpAddress string
	var user db.User

	if strings.Contains(in.EmailOrPhone, "@") {
		u, err := q.GetUserByEmail(ctx, &in.EmailOrPhone)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrUserNotFound
			}
			return fmt.Errorf("find account for PIN reset: %w", err)
		}
		if u.Email == nil {
			return ErrUserNotFound
		}
		user = u
		userEmail = *u.Email
		otpAddress = userEmail
	} else {
		u, err := q.GetUserByPhoneAny(ctx, phoneCandidates(in.EmailOrPhone))
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrUserNotFound
			}
			return fmt.Errorf("find account for PIN reset: %w", err)
		}
		if u.Email != nil {
			userEmail = *u.Email
		}
		otpAddress = canonicalPhone(u.PhoneNumber)
		user = u
	}

	if err := s.checkLocked(ctx, scopePINReset, user.ID.String()); err != nil {
		return err
	}
	otp, err := q.GetValidEmailOTP(ctx, db.GetValidEmailOTPParams{
		Email:   otpAddress,
		Code:    s.otpDigest("pin_reset", otpAddress, in.OTPCode),
		Purpose: "pin_reset",
	})
	if err != nil {
		if lockErr := s.recordFailure(ctx, scopePINReset, user.ID.String()); lockErr != nil {
			return lockErr
		}
		return ErrInvalidOTP
	}
	s.clearFailures(ctx, scopePINReset, user.ID.String())

	_ = q.MarkEmailOTPUsed(ctx, otp.ID)

	pinHash, err := hash.PIN(in.NewPIN)
	if err != nil {
		return fmt.Errorf("hash pin: %w", err)
	}

	if err := q.UpdateUserPinHash(ctx, db.UpdateUserPinHashParams{ID: user.ID, PinHash: &pinHash}); err != nil {
		return fmt.Errorf("update pin: %w", err)
	}

	// Force re-login on all devices after PIN change.
	_ = q.RevokeAllUserSessions(ctx, user.ID)

	if userEmail != "" {
		subj, html := email.PINChanged(userEmail, user.FirstName,
			parseDeviceName(in.DeviceUA),
			time.Now().UTC().Format("02 Jan 2006 15:04 UTC"))
		go func() { _ = s.emailClient.Send(userEmail, subj, html) }()
	}

	return nil
}

// ─── Email Verification ───────────────────────────────────────────────────────

func (s *AuthService) SendEmailVerificationOTP(ctx context.Context, userID uuid.UUID) error {
	q := db.New(s.pool)

	user, err := q.GetUserByID(ctx, userID)
	if err != nil {
		return ErrUserNotFound
	}
	if user.Email == nil {
		return fmt.Errorf("no email on account")
	}

	return s.sendEmailVerificationOTP(ctx, *user.Email, user.FirstName)
}

// EmailVerifyResendCooldown is the minimum wait between verification emails.
const EmailVerifyResendCooldown = 60 * time.Second

// ErrEmailAlreadyVerified indicates the account's email is already verified.
var ErrEmailAlreadyVerified = errors.New("email already verified")

// ResendVerificationResult reports the outcome so the frontend can show a timer.
type ResendVerificationResult struct {
	Sent            bool
	CooldownSeconds int
	RetryAfter      int64 // seconds; >0 when blocked by the cooldown
}

// ResendEmailVerification re-sends the email verification code WITHOUT requiring
// a JWT — for the pre-auth "check your email" onboarding screen. Identify the
// account by email or phone. Rate-limited by EmailVerifyResendCooldown so codes
// aren't wasted, and it never reveals whether an account exists.
func (s *AuthService) ResendEmailVerification(ctx context.Context, emailOrPhone string) (*ResendVerificationResult, error) {
	q := db.New(s.pool)

	var user db.User
	var err error
	if strings.Contains(emailOrPhone, "@") {
		email := strings.ToLower(strings.TrimSpace(emailOrPhone))
		user, err = q.GetUserByEmail(ctx, &email)
	} else {
		user, err = q.GetUserByPhoneAny(ctx, phoneCandidates(emailOrPhone))
	}
	// Unknown account (or no email on file) → pretend it was sent (no leak).
	if err != nil || user.Email == nil {
		return &ResendVerificationResult{Sent: true, CooldownSeconds: int(EmailVerifyResendCooldown.Seconds())}, nil
	}

	if user.IsEmailVerified {
		return nil, ErrEmailAlreadyVerified
	}

	// Cooldown: block if a code was sent too recently.
	if last, lerr := q.GetLatestEmailOTPSentAt(ctx, db.GetLatestEmailOTPSentAtParams{
		Email:   *user.Email,
		Purpose: "verify_email",
	}); lerr == nil {
		if elapsed := time.Since(last); elapsed < EmailVerifyResendCooldown {
			retry := int64((EmailVerifyResendCooldown - elapsed).Seconds()) + 1
			return &ResendVerificationResult{Sent: false, RetryAfter: retry, CooldownSeconds: int(EmailVerifyResendCooldown.Seconds())}, nil
		}
	}

	if err := s.sendEmailVerificationOTP(ctx, *user.Email, user.FirstName); err != nil {
		return nil, err
	}
	return &ResendVerificationResult{Sent: true, CooldownSeconds: int(EmailVerifyResendCooldown.Seconds())}, nil
}

func (s *AuthService) VerifyEmail(ctx context.Context, userID uuid.UUID, code string) error {
	q := db.New(s.pool)

	user, err := q.GetUserByID(ctx, userID)
	if err != nil {
		return ErrUserNotFound
	}
	if user.Email == nil {
		return fmt.Errorf("no email on account")
	}

	if err := s.checkLocked(ctx, scopeEmailOTP, user.ID.String()); err != nil {
		return err
	}
	otp, err := q.GetValidEmailOTP(ctx, db.GetValidEmailOTPParams{
		Email:   *user.Email,
		Code:    s.otpDigest("verify_email", *user.Email, code),
		Purpose: "verify_email",
	})
	if err != nil {
		if lockErr := s.recordFailure(ctx, scopeEmailOTP, user.ID.String()); lockErr != nil {
			return lockErr
		}
		return ErrInvalidOTP
	}
	s.clearFailures(ctx, scopeEmailOTP, user.ID.String())

	_ = q.MarkEmailOTPUsed(ctx, otp.ID)

	return q.UpdateUserEmailVerified(ctx, user.ID)
}

// ─── Devices ──────────────────────────────────────────────────────────────────

func (s *AuthService) ListDevices(ctx context.Context, userID uuid.UUID) ([]db.UserSession, error) {
	q := db.New(s.pool)
	return q.ListActiveSessionsByUserID(ctx, userID)
}

func (s *AuthService) DisconnectDevice(ctx context.Context, userID uuid.UUID, sessionID string) error {
	q := db.New(s.pool)
	sid, err := uuid.Parse(sessionID)
	if err != nil {
		return ErrSessionNotFound
	}
	return q.RevokeUserSessionByID(ctx, db.RevokeUserSessionByIDParams{ID: sid, UserID: userID})
}

func (s *AuthService) DisconnectAllDevices(ctx context.Context, userID uuid.UUID, currentSessionID string) error {
	q := db.New(s.pool)
	if currentSessionID != "" {
		if sid, err := uuid.Parse(currentSessionID); err == nil {
			return q.RevokeAllOtherSessions(ctx, db.RevokeAllOtherSessionsParams{
				UserID:    userID,
				ExcludeID: sid,
			})
		}
	}
	return q.RevokeAllUserSessions(ctx, userID)
}

// ─── Profile ──────────────────────────────────────────────────────────────────

type UpdateProfileInput struct {
	UserID      uuid.UUID
	FirstName   string
	LastName    string
	Bio         *string
	AvatarURL   *string
	DateOfBirth *string
	Nationality *string
	BVN         *string
}

func (s *AuthService) GetProfile(ctx context.Context, userID uuid.UUID) (*db.User, error) {
	q := db.New(s.pool)
	user, err := q.GetUserFullByID(ctx, userID)
	if err != nil {
		return nil, ErrUserNotFound
	}
	return &user, nil
}

func (s *AuthService) UpdateProfile(ctx context.Context, in UpdateProfileInput) (*db.User, error) {
	q := db.New(s.pool)
	user, err := q.UpdateUserProfile(ctx, db.UpdateUserProfileParams{
		ID:          in.UserID,
		FirstName:   ptrString(in.FirstName),
		LastName:    ptrString(in.LastName),
		Bio:         in.Bio,
		AvatarURL:   in.AvatarURL,
		DateOfBirth: in.DateOfBirth,
		Nationality: in.Nationality,
		Bvn:         in.BVN,
	})
	if err != nil {
		return nil, fmt.Errorf("update profile: %w", err)
	}
	return &user, nil
}

// ─── Internal helpers ─────────────────────────────────────────────────────────

// createSession generates a JWT pair and persists a user_sessions row.
// Because the DB auto-generates the session UUID, we issue the pair twice:
// once to populate the row (any unique RT hash), then again with the real session.ID.
// Returns the token pair and whether the user already had other active sessions
// (used by callers to decide between LoginNotification and NewDeviceAlert).
func (s *AuthService) createSession(ctx context.Context, q *db.Queries, userID uuid.UUID, phone, role, accountType, deviceIP, deviceUA string) (*token.Pair, bool, error) {
	deviceName := parseDeviceName(deviceUA)

	// Check existing sessions before creating — determines which email alert to send.
	existingSessions, _ := q.ListActiveSessionsByUserID(ctx, userID)
	hasOtherSessions := len(existingSessions) > 0

	// ── Limit active sessions to 2 (Evict oldest if necessary) ──
	if len(existingSessions) >= 2 {
		for i := 1; i < len(existingSessions); i++ {
			_ = q.RevokeUserSessionByID(ctx, db.RevokeUserSessionByIDParams{
				ID:     existingSessions[i].ID,
				UserID: userID,
			})
			s.logger.Info("revoked oldest session to enforce 2-device limit", zap.String("user_id", userID.String()), zap.String("session_id", existingSessions[i].ID.String()))
		}
	}

	location := resolveLocationFromIP(deviceIP)

	// First issue: placeholder session ID so we can get the DB row ID.
	placeholder := uuid.New().String()
	tmpPair, err := token.NewPair(userID, phone, placeholder, role,
		s.cfg.JWT.Secret, s.cfg.JWT.AccessExpiry, s.cfg.JWT.RefreshExpiry)
	if err != nil {
		return nil, false, fmt.Errorf("generate token pair: %w", err)
	}

	session, err := q.CreateUserSession(ctx, db.CreateUserSessionParams{
		UserID:           userID,
		RefreshTokenHash: sha256Hex(tmpPair.RefreshToken),
		DeviceName:       ptrString(deviceName),
		DeviceIP:         ptrString(deviceIP),
		DeviceUA:         ptrString(deviceUA),
		DeviceLocation:   ptrString(location),
		ExpiresAt:        time.Now().Add(s.cfg.JWT.RefreshExpiry),
	})
	if err != nil {
		return nil, false, fmt.Errorf("create session: %w", err)
	}

	// Reissue with the real session.ID embedded in claims.
	pair, err := token.NewPair(userID, phone, session.ID.String(), role,
		s.cfg.JWT.Secret, s.cfg.JWT.AccessExpiry, s.cfg.JWT.RefreshExpiry)
	if err != nil {
		return nil, false, fmt.Errorf("reissue token pair: %w", err)
	}

	// Update the stored hash to match the final refresh token.
	_ = q.UpdateSessionRefreshTokenHash(ctx, db.UpdateSessionRefreshTokenHashParams{
		ID:               session.ID,
		RefreshTokenHash: sha256Hex(pair.RefreshToken),
	})

	pair.AccountType = accountType
	return pair, hasOtherSessions, nil
}

// sendLoginEmail fires the appropriate security email after a successful login.
// When the user already had other active sessions (concurrent devices), the more
// specific NewDeviceAlert is sent; otherwise the standard LoginNotification is used.
func (s *AuthService) sendLoginEmail(toEmail, firstName, deviceName, deviceIP, deviceUA string, newDevice bool) {
	loginTime := time.Now().UTC().Format("02 Jan 2006 15:04 UTC")
	var subj, html string
	if newDevice {
		subj, html = email.NewDeviceAlert(toEmail, firstName, deviceName, fallback(deviceIP, "Unknown"), loginTime)
	} else {
		subj, html = email.LoginNotification(toEmail, email.LoginNotificationData{
			FirstName:  firstName,
			DeviceName: deviceName,
			DeviceIP:   fallback(deviceIP, "Unknown"),
			DeviceUA:   deviceUA,
			Time:       loginTime,
		})
	}
	if err := s.emailClient.Send(toEmail, subj, html); err != nil {
		s.logger.Error("send login email", zap.String("to", toEmail), zap.Bool("new_device", newDevice), zap.Error(err))
	}
}

func (s *AuthService) sendWelcomeEmail(toEmail, firstName string) {
	subj, html := email.Welcome(toEmail, firstName)
	if err := s.emailClient.Send(toEmail, subj, html); err != nil {
		s.logger.Error("send welcome email", zap.String("to", toEmail), zap.Error(err))
	}
}

// notifyAdminNewSignup emails the ops inbox (ADMIN_NOTIFY_EMAIL) whenever a new
// customer completes signup. Best-effort; never blocks registration. Fires for
// every signup, even when the customer supplied no email of their own.
func (s *AuthService) notifyAdminNewSignup(firstName, lastName, phone string, custEmail *string, accountType, method string) {
	admin := s.cfg.App.AdminNotifyEmail
	if admin == "" || s.emailClient == nil {
		return
	}
	name := strings.TrimSpace(firstName + " " + lastName)
	if name == "" {
		name = phone
	}
	custEmailStr := "—"
	if custEmail != nil && *custEmail != "" {
		custEmailStr = *custEmail
	}
	if accountType == "" {
		accountType = "individual"
	}
	subject := "New customer signup: " + name
	body := fmt.Sprintf(`<div style="font-family:Arial,sans-serif;max-width:520px;margin:0 auto;color:#111">
  <h2 style="margin:0 0 12px">New customer signup</h2>
  <table style="font-size:14px;line-height:1.9;border-collapse:collapse">
    <tr><td style="color:#666;padding-right:16px">Name</td><td><strong>%s</strong></td></tr>
    <tr><td style="color:#666;padding-right:16px">Phone</td><td>%s</td></tr>
    <tr><td style="color:#666;padding-right:16px">Email</td><td>%s</td></tr>
    <tr><td style="color:#666;padding-right:16px">Account type</td><td>%s</td></tr>
    <tr><td style="color:#666;padding-right:16px">Signup method</td><td>%s</td></tr>
    <tr><td style="color:#666;padding-right:16px">When</td><td>%s</td></tr>
  </table>
</div>`, name, phone, custEmailStr, accountType, method, time.Now().UTC().Format("02 Jan 2006 15:04 UTC"))
	if err := s.emailClient.Send(admin, subject, body); err != nil {
		s.logger.Error("send new-signup admin email", zap.String("to", admin), zap.Error(err))
	}
}

func (s *AuthService) sendEmailVerificationOTP(ctx context.Context, toEmail, firstName string) error {
	q := db.New(s.pool)
	code, err := secureOTP()
	if err != nil {
		return err
	}
	if _, err := q.CreateEmailOTP(ctx, db.CreateEmailOTPParams{
		Email:     toEmail,
		Code:      s.otpDigest("verify_email", toEmail, code),
		Purpose:   "verify_email",
		ExpiresAt: time.Now().Add(10 * time.Minute),
	}); err != nil {
		return err
	}
	subj, html := email.EmailVerificationOTP(toEmail, firstName, code)
	if err := s.emailClient.Send(toEmail, subj, html); err != nil {
		s.logger.Error("send email otp", zap.String("to", toEmail), zap.Error(err))
		return fmt.Errorf("send email verification otp: %w", err)
	}
	return nil
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

//nolint:deadcode
func generateSecureToken() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func parseDeviceName(ua string) string {
	u := strings.ToLower(ua)
	switch {
	case strings.Contains(u, "iphone"):
		return "iPhone"
	case strings.Contains(u, "ipad"):
		return "iPad"
	case strings.Contains(u, "android"):
		return "Android"
	case strings.Contains(u, "windows"):
		return "Windows PC"
	case strings.Contains(u, "macintosh"), strings.Contains(u, "mac os"):
		return "Mac"
	case strings.Contains(u, "linux"):
		return "Linux"
	case u == "":
		return "Unknown Device"
	default:
		return "Browser"
	}
}

func ptrString(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// resolveLocationFromIP queries a free GeoIP service.
// It fails fast (2s timeout) so logins are not delayed if the service is down.
func resolveLocationFromIP(ip string) string {
	if ip == "" || ip == "127.0.0.1" || ip == "::1" || strings.HasPrefix(ip, "192.168.") || strings.HasPrefix(ip, "10.") {
		return "Unknown Location"
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://ip-api.com/json/"+ip, nil)
	if err != nil {
		return "Unknown Location"
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		return "Unknown Location"
	}
	defer resp.Body.Close()

	var result struct {
		Status  string `json:"status"`
		City    string `json:"city"`
		Country string `json:"country"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "Unknown Location"
	}

	if result.Status != "success" || result.City == "" || result.Country == "" {
		return "Unknown Location"
	}

	return fmt.Sprintf("%s, %s", result.City, result.Country)
}

// normalizePhone / canonicalPhone / phoneCandidates live in phone.go.

func fallback(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

func generateAccountNumber() string {
	return fmt.Sprintf("DFX%010d", mrand.Int63n(10000000000))
}

func generateReferralCode(firstName, lastName string) string {
	f := firstName
	if len(f) > 3 {
		f = f[:3]
	}
	l := lastName
	if len(l) > 3 {
		l = l[:3]
	}
	base := strings.ToUpper(f + l)
	num := mrand.Intn(1000)
	return fmt.Sprintf("%s%03d", base, num)
}

func (s *AuthService) Pool() *pgxpool.Pool {
	return s.pool
}

func (s *AuthService) RegisterMerchantStaff(ctx context.Context, token string, phone string, firstName string, lastName string, pin string, deviceIP, deviceUA string) (*token.Pair, error) {
	q := db.New(s.pool)

	staff, err := q.GetMerchantStaffByInviteToken(ctx, &token)
	if err != nil {
		return nil, ErrInvalidInviteToken
	}

	pinHash, err := hash.PIN(pin)
	if err != nil {
		return nil, fmt.Errorf("hash pin: %w", err)
	}

	emailPtr := &staff.Email
	user, err := q.CreateIndividualUser(ctx, db.CreateIndividualUserParams{
		PhoneNumber:  phone,
		Email:        emailPtr,
		FirstName:    firstName,
		LastName:     lastName,
		PinHash:      &pinHash,
		Role:         "user",
		AuthProvider: "phone",
	})
	if err != nil {
		return nil, fmt.Errorf("create user: %w", err)
	}

	// Every customer gets an account in all supported fiat currencies, including
	// NGN (Nigerian Naira), regardless of their country of residence.
	for _, currency := range []string{"XAF", "XOF", "USD", "GBP", "EUR", "NGN"} {
		if _, err := q.CreateAccount(ctx, db.CreateAccountParams{
			UserID:        user.ID,
			Currency:      currency,
			AccountNumber: generateAccountNumber(),
		}); err != nil {
			s.logger.Error("create account for merchant staff", zap.String("currency", currency), zap.Error(err))
		}
	}

	err = q.AcceptMerchantStaffInvite(ctx, db.AcceptMerchantStaffInviteParams{
		StaffUserID: &user.ID,
		InviteToken: &token,
	})
	if err != nil {
		return nil, fmt.Errorf("link staff user: %w", err)
	}

	pair, _, err := s.createSession(ctx, q, user.ID, user.PhoneNumber, user.Role, user.AccountType, deviceIP, deviceUA)
	if err != nil {
		return nil, err
	}

	return pair, nil
}
