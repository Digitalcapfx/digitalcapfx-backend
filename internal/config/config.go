package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/joho/godotenv"
)

// splitCSV splits a comma-separated env value into a trimmed, non-empty slice.
func splitCSV(v string) []string {
	if strings.TrimSpace(v) == "" {
		return nil
	}
	parts := strings.Split(v, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

type Config struct {
	App         AppConfig
	Server      ServerConfig
	Database    DatabaseConfig
	Redis       RedisConfig
	JWT         JWTConfig
	PaymentsAPI PaymentsAPIConfig
	CaaS        CaaSConfig
	HUB2        HUB2Config
	GCP         GCPConfig
	Brevo       BrevoConfig
	MetaMap     MetaMapConfig
	Sumsub      SumsubConfig
	Didit       DiditConfig
	KYCProvider string // "didit" (default) | "sumsub" | "metamap" | "manual" (staff review, no vendor)
	Google      GoogleConfig
	Nilos       NilosConfig
	Nomba       NombaConfig
	// OwnerPhones lists the phone numbers that should be promoted to the "owner"
	// staff role on startup (comma-separated OWNER_PHONES env). This is the only
	// way the founder account is designated — set at deploy time only.
	OwnerPhones []string
	// DefaultCountryCode is the numeric calling code (e.g. "234") used to expand
	// national, 0-prefixed phone numbers into canonical E.164. E.164 inputs work
	// for any country regardless of this. Env: DEFAULT_COUNTRY_CODE.
	DefaultCountryCode string
	// FirebaseCredentialsJSON is a service-account key for Firebase Cloud
	// Messaging (push). Leave empty to use Application Default Credentials
	// (Cloud Run workload identity). Env: FIREBASE_CREDENTIALS_JSON.
	FirebaseCredentialsJSON string
}

type AppConfig struct {
	Name    string
	BaseURL string
	// AdminNotifyEmail receives operational alerts that need a human (e.g. a
	// customer claiming a manual mobile-money payment awaiting confirmation).
	AdminNotifyEmail string
}

type ServerConfig struct {
	Port  string
	Env   string
	Debug bool
	// MaintenanceMode, when true, makes the /maintenance endpoint report the service
	// as under maintenance. Toggled purely via the MAINTENANCE_MODE env var (no
	// redeploy needed): set MAINTENANCE_MODE=true to turn on, false to turn off.
	MaintenanceMode    bool
	MaintenanceMessage string
	// SCAEnforced requires strong customer authentication (PIN + SMS code bound
	// to amount and beneficiary) on every outgoing payment (SCA_ENFORCED,
	// default true). Set to false only as an emergency switch.
	SCAEnforced bool
	// CryptoEnabled exposes the crypto services (CRYPTO_ENABLED, default false):
	// out of scope for a BCEAO payment institution.
	CryptoEnabled bool

	// CORSAllowedOrigins lists the browser origins allowed to call the API
	// directly (CORS_ALLOWED_ORIGINS, comma-separated). Empty = no cross-origin
	// access at all: the web app reaches the API server-side via its Next.js
	// proxy, so browsers never need CORS. "*" is refused.
	CORSAllowedOrigins []string
	// SwaggerEnabled exposes /swagger/* (SWAGGER_ENABLED). Defaults to true
	// outside production and false in production.
	SwaggerEnabled bool
	// TrustedProxyHops is how many proxies append to X-Forwarded-For in front of
	// the API (TRUSTED_PROXY_HOPS). The client IP is the entry that many places
	// from the right; anything further left is client-supplied and ignored.
	// Default 2 = Next.js proxy + Cloud Run front end. 0 ignores the header.
	TrustedProxyHops int
	// AdminTOTPRequired forces every staff member to enable TOTP before using
	// the admin API (ADMIN_TOTP_REQUIRED, default true).
	AdminTOTPRequired bool
	// GlobalIPRatePerMinute caps requests per client IP per minute on the whole
	// API (GLOBAL_IP_RATE_PER_MIN, default 300; 0 disables).
	GlobalIPRatePerMinute int
}

type DatabaseConfig struct {
	URL      string
	MaxConns int32
	MinConns int32
}

type RedisConfig struct {
	URL string
}

type JWTConfig struct {
	Secret        string
	AccessExpiry  time.Duration
	RefreshExpiry time.Duration
}

// PaymentsAPIConfig points to the Rach Payments service (WaaS).
type PaymentsAPIConfig struct {
	BaseURL       string
	APIKey        string
	WebhookSecret string
	MarketDataURL string
}

// CaaSConfig points to the Rach CaaS service (abstraction wallets / P2P by phone).
type CaaSConfig struct {
	BaseURL       string
	APIKey        string
	WebhookSecret string // HMAC-SHA256 secret for verifying inbound CaaS webhooks
}

// HUB2Config is the local payment gateway for XAF/XOF mobile money.
type HUB2Config struct {
	BaseURL   string
	APIKey    string
	SecretKey string
	Mode      string // sandbox | production
}

type GCPConfig struct {
	ProjectID string
	KYCBucket string
	// UploadsBucket is the GCS bucket for user uploads (KYC docs, avatars, …).
	UploadsBucket string
	// SignerSA is the service-account email used to sign V4 URLs via the IAM
	// SignBlob API (no key file needed). On Cloud Run this is the runtime SA.
	SignerSA string
}

// BrevoConfig holds Brevo credentials for transactional email (SMTP) and SMS (REST API v3).
// SMTP host: smtp-relay.brevo.com, port 587 (STARTTLS).
type BrevoConfig struct {
	SMTPHost      string
	SMTPPort      int
	FromName      string
	FromEmail     string
	SMTPUser      string // Brevo login email
	SMTPKey       string // Brevo SMTP API key
	APIKey        string // Brevo REST API key (v3) — used for transactional SMS
	SMSSenderName string // Alphanumeric sender ID shown on SMS recipient's phone (max 11 chars)
	// SMSUnsupportedCallingCodes lists country calling codes (e.g. "1", "91")
	// for which SMS is known not to be delivered: such numbers are refused
	// up front with an explicit error instead of a code that never arrives.
	// Env: SMS_UNSUPPORTED_CALLING_CODES (comma-separated, "+" optional).
	SMSUnsupportedCallingCodes []string
}

// MetaMapConfig holds credentials for MetaMap identity verification.
type MetaMapConfig struct {
	ClientID      string
	ClientSecret  string
	FlowID        string
	WebhookSecret string
}

// SumsubConfig holds credentials for Sumsub identity verification.
type SumsubConfig struct {
	AppToken      string
	SecretKey     string
	LevelName     string
	WebhookSecret string
}

// DiditConfig holds credentials and workflow configuration for Didit identity verification.
type DiditConfig struct {
	// PollInterval > 0 makes the backend pull pending decisions from the Didit
	// API (DIDIT_POLL_INTERVAL). On by default outside production, where Didit
	// cannot reach a localhost webhook; "0" disables it.
	PollInterval time.Duration
	WorkflowID    string
	APIKey        string
	WebhookSecret string
	CallbackURL   string
}

// GoogleConfig holds credentials for Google Sign-In token verification.
type GoogleConfig struct {
	ClientID string // OAuth2 client ID — used to validate aud claim
}

// NilosConfig holds credentials for the Nilos fiat banking API.
// Auth uses HMAC-SHA256: X-Api-Key = APIKey (ID), X-Api-Signature = HMAC-SHA256(path+body, APISecret).
type NilosConfig struct {
	BaseURL       string
	APIKey        string // key ID sent as X-Api-Key
	APISecret     string // signing secret for HMAC-SHA256
	OrgID         string // organisation id sent as x-nilos-org (required by multi-org keys)
	WebhookSecret string // secret for verifying inbound Nilos deposit webhooks
}

// NombaConfig holds credentials for the Nomba API (Nigerian NGN rails: virtual
// accounts + bank transfers). Auth is OAuth2 client-credentials; every request
// also carries the parent business account UUID (AccountID) in the accountId
// header. WebhookSecret is the signing key set when creating the webhook on the
// Nomba dashboard (used to verify inbound payment/payout events).
type NombaConfig struct {
	BaseURL       string
	ClientID      string
	ClientSecret  string
	AccountID     string
	WebhookSecret string
}

func Load() (*Config, error) {
	_ = godotenv.Load()

	var errs []string
	require := func(key string) string {
		v := os.Getenv(key)
		if v == "" {
			errs = append(errs, fmt.Sprintf("missing required env var: %s", key))
		}
		return v
	}

	cfg := &Config{}

	cfg.App.Name = getEnv("APP_NAME", "DigitalFX")
	cfg.App.BaseURL = getEnv("APP_BASE_URL", "https://api.digitalfx.finance")
	cfg.App.AdminNotifyEmail = getEnv("ADMIN_NOTIFY_EMAIL", "")

	cfg.Server.Port = getEnv("PORT", "8080")
	cfg.Server.Env = getEnv("ENV", "development")
	cfg.Server.Debug = getEnv("DEBUG", "false") == "true"
	cfg.Server.MaintenanceMode = getEnv("MAINTENANCE_MODE", "false") == "true"
	cfg.Server.SCAEnforced = getEnv("SCA_ENFORCED", "true") != "false"
	cfg.Server.CryptoEnabled = getEnv("CRYPTO_ENABLED", "false") == "true"
	for _, o := range strings.Split(getEnv("CORS_ALLOWED_ORIGINS", ""), ",") {
		if o = strings.TrimSpace(o); o != "" && o != "*" {
			cfg.Server.CORSAllowedOrigins = append(cfg.Server.CORSAllowedOrigins, o)
		}
	}
	cfg.Server.SwaggerEnabled = getEnv("SWAGGER_ENABLED", fmt.Sprint(cfg.Server.Env != "production")) == "true"
	cfg.Server.TrustedProxyHops = getEnvInt("TRUSTED_PROXY_HOPS", 2)
	cfg.Server.AdminTOTPRequired = getEnv("ADMIN_TOTP_REQUIRED", "true") != "false"
	cfg.Server.GlobalIPRatePerMinute = getEnvInt("GLOBAL_IP_RATE_PER_MIN", 300)
	cfg.Server.MaintenanceMessage = getEnv("MAINTENANCE_MESSAGE", "The service is currently undergoing scheduled maintenance. Please check back later.")

	cfg.Database.URL = require("DATABASE_URL")
	cfg.Database.MaxConns = int32(getEnvInt("DB_MAX_CONNS", 25))
	cfg.Database.MinConns = int32(getEnvInt("DB_MIN_CONNS", 5))

	cfg.Redis.URL = getEnv("REDIS_URL", "redis://localhost:6379/0")

	cfg.JWT.Secret = require("JWT_SECRET")
	cfg.JWT.AccessExpiry = time.Duration(getEnvInt("JWT_ACCESS_EXPIRY_MINUTES", 30)) * time.Minute
	cfg.JWT.RefreshExpiry = time.Duration(getEnvInt("JWT_REFRESH_EXPIRY_DAYS", 7)) * 24 * time.Hour

	cfg.PaymentsAPI.BaseURL = require("PAYMENTS_API_URL")
	cfg.PaymentsAPI.APIKey = require("PAYMENTS_API_KEY")
	cfg.PaymentsAPI.WebhookSecret = getEnv("PAYMENTS_WEBHOOK_SECRET", "")
	cfg.PaymentsAPI.MarketDataURL = getEnv("PAYMENTS_MARKET_DATA_URL", "https://api.rach.finance")

	cfg.CaaS.BaseURL = require("CAAS_API_URL")
	cfg.CaaS.APIKey = require("CAAS_API_KEY")
	cfg.CaaS.WebhookSecret = getEnv("CAAS_WEBHOOK_SECRET", "")

	cfg.HUB2.BaseURL = getEnv("HUB2_BASE_URL", "https://api.hub2.io")
	cfg.HUB2.APIKey = require("HUB2_API_KEY")
	cfg.HUB2.SecretKey = require("HUB2_SECRET_KEY")
	cfg.HUB2.Mode = getEnv("HUB2_MODE", "sandbox")

	cfg.GCP.ProjectID = getEnv("GCP_PROJECT_ID", "")
	cfg.GCP.KYCBucket = getEnv("KYC_BUCKET", "")
	cfg.GCP.UploadsBucket = getEnv("UPLOADS_BUCKET", cfg.GCP.KYCBucket)
	cfg.GCP.SignerSA = getEnv("GCP_SIGNER_SA", "")

	cfg.Brevo.SMTPHost = getEnv("BREVO_SMTP_HOST", "smtp-relay.brevo.com")
	cfg.Brevo.SMTPPort = getEnvInt("BREVO_SMTP_PORT", 587)
	cfg.Brevo.FromName = getEnv("BREVO_FROM_NAME", "DigitalFX")
	cfg.Brevo.FromEmail = getEnv("BREVO_FROM_EMAIL", "noreply@digitalfx.finance")
	cfg.Brevo.SMTPUser = getEnv("BREVO_SMTP_USER", "")
	cfg.Brevo.SMTPKey = getEnv("BREVO_SMTP_KEY", "")
	cfg.Brevo.APIKey = getEnv("BREVO_API_KEY", "")                    // REST v3 key for transactional SMS
	cfg.Brevo.SMSSenderName = getEnv("BREVO_SMS_SENDER", "DigitalFX") // max 11 chars
	for _, cc := range splitCSV(getEnv("SMS_UNSUPPORTED_CALLING_CODES", "")) {
		cc = strings.TrimPrefix(strings.TrimPrefix(cc, "+"), "00")
		if cc != "" {
			cfg.Brevo.SMSUnsupportedCallingCodes = append(cfg.Brevo.SMSUnsupportedCallingCodes, cc)
		}
	}

	cfg.MetaMap.ClientID = getEnv("METAMAP_CLIENT_ID", "")
	cfg.MetaMap.ClientSecret = getEnv("METAMAP_CLIENT_SECRET", "")
	cfg.MetaMap.FlowID = getEnv("METAMAP_FLOW_ID", "")
	cfg.MetaMap.WebhookSecret = getEnv("METAMAP_WEBHOOK_SECRET", "")

	cfg.Sumsub.AppToken = getEnv("SUMSUB_APP_TOKEN", "")
	cfg.Sumsub.SecretKey = getEnv("SUMSUB_SECRET_KEY", "")
	cfg.Sumsub.LevelName = getEnv("SUMSUB_LEVEL_NAME", "basic-kyc-level")
	cfg.Sumsub.WebhookSecret = getEnv("SUMSUB_WEBHOOK_SECRET", "")

	// Didit identity verification.
	//
	// Both secrets come from the environment and are NOT defaulted in code: they
	// are live credentials, and this repository is hosted publicly. They are set
	// on the Cloud Run service (DIDIT_API_KEY, DIDIT_WEBHOOK_SECRET).
	//
	// An empty API key now DISABLES session creation rather than degrading to a
	// shared hosted link that carries no vendor_data, and an empty webhook secret
	// makes signature verification fail closed.
	// "Free KYC" — the account default: OCR + PASSIVE liveness + face match,
	// all inside Didit's 500/month free allowance, so min_price is $0.00 and
	// sessions mint at a zero credit balance.
	//
	// Keep paid add-ons OFF on this workflow or it stops being free: white-label
	// branding (+$0.20) alone pushes min_price above zero, and with no credit
	// balance Didit then refuses session creation outright with a 400.
	cfg.Didit.WorkflowID = getEnv("DIDIT_WORKFLOW_ID", "ca0c9e48-9723-41a4-a5c0-be98577c65c4")
	cfg.Didit.APIKey = getEnv("DIDIT_API_KEY", "")
	cfg.Didit.WebhookSecret = getEnv("DIDIT_WEBHOOK_SECRET", "")
	cfg.Didit.CallbackURL = getEnv("DIDIT_CALLBACK_URL", "")
	defaultPoll := "20s"
	if cfg.Server.Env == "production" {
		defaultPoll = "0"
	}
	if d, err := time.ParseDuration(getEnv("DIDIT_POLL_INTERVAL", defaultPoll)); err == nil {
		cfg.Didit.PollInterval = d
	}

	cfg.KYCProvider = getEnv("KYC_PROVIDER", "didit")

	cfg.OwnerPhones = splitCSV(getEnv("OWNER_PHONES", ""))
	cfg.DefaultCountryCode = getEnv("DEFAULT_COUNTRY_CODE", "")
	cfg.FirebaseCredentialsJSON = getEnv("FIREBASE_CREDENTIALS_JSON", "")

	cfg.Google.ClientID = getEnv("GOOGLE_CLIENT_ID", "")

	cfg.Nilos.BaseURL = getEnv("NILOS_BASE_URL", "https://app-demo.nilos.io")
	cfg.Nilos.APIKey = getEnv("NILOS_API_KEY", "")
	cfg.Nilos.APISecret = getEnv("NILOS_API_SECRET", "")
	cfg.Nilos.OrgID = getEnv("NILOS_ORG_ID", "")
	cfg.Nilos.WebhookSecret = getEnv("NILOS_WEBHOOK_SECRET", "")

	cfg.Nomba.BaseURL = getEnv("NOMBA_BASE_URL", "https://api.nomba.com")
	cfg.Nomba.ClientID = getEnv("NOMBA_CLIENT_ID", "")
	cfg.Nomba.ClientSecret = getEnv("NOMBA_CLIENT_SECRET", "")
	cfg.Nomba.AccountID = getEnv("NOMBA_ACCOUNT_ID", "")
	cfg.Nomba.WebhookSecret = getEnv("NOMBA_WEBHOOK_SECRET", "")

	if len(errs) > 0 {
		return nil, fmt.Errorf("config errors:\n  %s", joinErrors(errs))
	}

	return cfg, nil
}

// KYCManualMode reports whether KYC runs without a vendor (KYC_PROVIDER=manual):
// customers upload their ID + a selfie holding it and staff approve/reject.
func (c *Config) KYCManualMode() bool {
	return strings.EqualFold(strings.TrimSpace(c.KYCProvider), "manual")
}

func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func getEnvInt(key string, fallback int) int {
	if v := os.Getenv(key); v != "" {
		if i, err := strconv.Atoi(v); err == nil {
			return i
		}
	}
	return fallback
}

func joinErrors(errs []string) string {
	s := ""
	for i, e := range errs {
		if i > 0 {
			s += "\n  "
		}
		s += e
	}
	return s
}
