// Package config loads runtime configuration from environment variables (12-factor).
package config

import (
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"strings"
	"time"
)

// Config holds all runtime settings. Add new settings here and in .env.example.
type Config struct {
	Env         string // development | staging | production
	HTTPAddr    string
	LogLevel    slog.Level
	DatabaseURL string
	RedisURL    string

	JWTSecret  string
	JWTIssuer  string
	AccessTTL  time.Duration
	RefreshTTL time.Duration

	// CORSAllowedOrigins are the exact browser origins (web app) allowed to call the API.
	CORSAllowedOrigins []string
	// TrustProxy makes rate limiting read the client IP from X-Forwarded-For. Enable only behind
	// a proxy you control (ngrok, Caddy); otherwise clients could spoof their IP.
	TrustProxy bool

	// Files. StorageDriver is "local" (development: a directory served by this API) or "s3" (any S3-compatible
	// service). PublicBaseURL is how clients reach this API (used by the local driver's signed URLs).
	StorageDriver  string
	PublicBaseURL  string
	FilesLocalDir  string
	S3Endpoint     string // how the API reaches the store
	S3PublicURL    string // host in signed URLs; defaults to S3Endpoint
	S3Bucket       string
	S3Region       string
	S3AccessKey    string
	S3SecretKey    string
	S3VirtualHost  bool
	FilesURLTTL    time.Duration // download URL lifetime
	FilesUploadTTL time.Duration

	// PaymentGateway names the gateway for licence invoices: empty (none: paying answers 502) or "fake" (development and tests).
	// PaymentWebhookSecret signs and verifies its callbacks; empty means every callback is refused.
	PaymentGateway       string
	PaymentWebhookSecret string

	// BPJS is the VClaim partnership, used to check whether a family member's BPJS card is active. All four are set or none:
	// without them card status stays unknown (active: null) and a forced check answers 502.
	BPJSVClaimURL, BPJSConsID, BPJSSecretKey, BPJSUserKey string

	// WebBaseURL is where invite links point ({WebBaseURL}/join?token=...).
	WebBaseURL string
	// Mail: MailDriver is "log" (default; development) or "smtp".
	MailDriver string
	MailFrom   string
	SMTPHost   string
	SMTPPort   string
	SMTPUser   string
	SMTPPass   string

	// FCMCredentials is the Firebase service-account JSON itself, or a path to it. Empty: push is a no-op.
	FCMCredentials string
	// TOTPEncKey is the 64-hex-character (32 byte) key that encrypts authenticator secrets. Empty in development:
	// derived from JWT_SECRET. Required in production.
	TOTPEncKey string
	// TaxEncKey is the 64-hex-character key that encrypts doctors' tax IDs (NPWP/NIK). Optional: without it tax IDs cannot be
	// stored or read (the endpoints answer 503 encryption_not_configured).
	TaxEncKey string
	// SatuSehatEncKey is the 64-hex-character key that seals facilities' SATUSEHAT client secrets. Optional: without it the
	// connection endpoints answer 503 encryption_not_configured. SatuSehatAuthURL and SatuSehatFHIRURL point at the platform:
	// the defaults are the development sandbox, production URLs are set when the organisation is approved.
	SatuSehatEncKey, SatuSehatAuthURL, SatuSehatFHIRURL, SatuSehatKYCURL string
}

// Load reads configuration from the environment and validates it.
func Load() (Config, error) {
	cfg := Config{
		Env:         get("APP_ENV", "development"),
		HTTPAddr:    get("HTTP_ADDR", ":8080"),
		DatabaseURL: get("DATABASE_URL", ""),
		RedisURL:    get("REDIS_URL", ""),
		JWTSecret:   get("JWT_SECRET", ""),
		JWTIssuer:   get("JWT_ISSUER", "medikmu"),
	}

	if err := cfg.LogLevel.UnmarshalText([]byte(get("LOG_LEVEL", "info"))); err != nil {
		return Config{}, fmt.Errorf("invalid LOG_LEVEL: %w", err)
	}

	var err error
	if cfg.AccessTTL, err = duration("ACCESS_TOKEN_TTL", "15m"); err != nil {
		return Config{}, err
	}
	if cfg.RefreshTTL, err = duration("REFRESH_TOKEN_TTL", "720h"); err != nil { // 30 days
		return Config{}, err
	}

	for o := range strings.SplitSeq(get("CORS_ALLOWED_ORIGINS", ""), ",") {
		if o = strings.TrimRight(strings.TrimSpace(o), "/"); o == "" {
			continue
		}
		if o == "*" || (!strings.HasPrefix(o, "http://") && !strings.HasPrefix(o, "https://")) {
			return Config{}, fmt.Errorf("invalid CORS_ALLOWED_ORIGINS entry %q: use exact origins like https://app.example.com", o)
		}
		cfg.CORSAllowedOrigins = append(cfg.CORSAllowedOrigins, o)
	}
	cfg.TrustProxy = get("TRUST_PROXY", "false") == "true"
	cfg.PaymentGateway, cfg.PaymentWebhookSecret = get("PAYMENT_GATEWAY", ""), get("PAYMENT_WEBHOOK_SECRET", "")
	if cfg.PaymentGateway != "" && cfg.PaymentGateway != "fake" {
		return Config{}, fmt.Errorf("invalid PAYMENT_GATEWAY %q: only \"fake\" exists so far", cfg.PaymentGateway)
	}
	if cfg.PaymentGateway == "fake" && cfg.Env == "production" {
		return Config{}, fmt.Errorf("PAYMENT_GATEWAY=fake is not allowed in production")
	}

	cfg.BPJSVClaimURL, cfg.BPJSConsID, cfg.BPJSSecretKey, cfg.BPJSUserKey = get("BPJS_VCLAIM_URL", ""), get("BPJS_CONS_ID", ""), get("BPJS_SECRET_KEY", ""), get("BPJS_USER_KEY", "")
	if set := countSet(cfg.BPJSVClaimURL, cfg.BPJSConsID, cfg.BPJSSecretKey, cfg.BPJSUserKey); set != 0 && set != 4 {
		return Config{}, fmt.Errorf("BPJS_VCLAIM_URL, BPJS_CONS_ID, BPJS_SECRET_KEY and BPJS_USER_KEY must be set together")
	}
	if cfg.BPJSVClaimURL != "" && cfg.Env == "production" && !strings.HasPrefix(cfg.BPJSVClaimURL, "https://") {
		return Config{}, fmt.Errorf("BPJS_VCLAIM_URL must be https in production")
	}

	cfg.StorageDriver = get("STORAGE_DRIVER", "local")
	cfg.PublicBaseURL = strings.TrimRight(get("PUBLIC_BASE_URL", "http://localhost:8080"), "/")
	cfg.FilesLocalDir = get("FILES_LOCAL_DIR", "./data/files")
	cfg.S3Endpoint, cfg.S3PublicURL = get("S3_ENDPOINT", ""), get("S3_PUBLIC_ENDPOINT", "")
	cfg.S3Bucket, cfg.S3Region = get("S3_BUCKET", ""), get("S3_REGION", "us-east-1")
	cfg.S3AccessKey, cfg.S3SecretKey = get("S3_ACCESS_KEY", ""), get("S3_SECRET_KEY", "")
	cfg.S3VirtualHost = get("S3_VIRTUAL_HOSTED", "false") == "true"
	if cfg.FilesURLTTL, err = duration("FILES_URL_TTL", "5m"); err != nil {
		return Config{}, err
	}
	if cfg.FilesUploadTTL, err = duration("FILES_UPLOAD_TTL", "5m"); err != nil {
		return Config{}, err
	}
	switch cfg.StorageDriver {
	case "local":
	case "s3":
		if cfg.S3Endpoint == "" || cfg.S3Bucket == "" || cfg.S3AccessKey == "" || cfg.S3SecretKey == "" {
			return Config{}, fmt.Errorf("STORAGE_DRIVER=s3 needs S3_ENDPOINT, S3_BUCKET, S3_ACCESS_KEY and S3_SECRET_KEY")
		}
	default:
		return Config{}, fmt.Errorf("invalid STORAGE_DRIVER %q: use local or s3", cfg.StorageDriver)
	}
	cfg.WebBaseURL = strings.TrimRight(get("WEB_BASE_URL", "http://localhost:5173"), "/")
	cfg.MailDriver = get("MAIL_DRIVER", "log")
	cfg.MailFrom = get("MAIL_FROM", "Medikmu <no-reply@medikmu.local>")
	cfg.SMTPHost, cfg.SMTPPort = get("SMTP_HOST", ""), get("SMTP_PORT", "587")
	cfg.SMTPUser, cfg.SMTPPass = get("SMTP_USER", ""), get("SMTP_PASS", "")
	cfg.FCMCredentials = get("FCM_CREDENTIALS_JSON", "")
	cfg.TOTPEncKey = get("TOTP_ENC_KEY", "")
	cfg.TaxEncKey = get("TAX_ENC_KEY", "")
	cfg.SatuSehatEncKey = get("SATUSEHAT_ENC_KEY", "")
	cfg.SatuSehatAuthURL = get("SATUSEHAT_AUTH_URL", "https://api-satusehat-dev.dto.kemkes.go.id/oauth2/v1")
	cfg.SatuSehatFHIRURL = get("SATUSEHAT_FHIR_URL", "https://api-satusehat-dev.dto.kemkes.go.id/fhir-r4/v1")
	cfg.SatuSehatKYCURL = get("SATUSEHAT_KYC_URL", "")
	switch cfg.MailDriver {
	case "log":
	case "smtp":
		if cfg.SMTPHost == "" {
			return Config{}, fmt.Errorf("SMTP_HOST is required when MAIL_DRIVER=smtp")
		}
	default:
		return Config{}, fmt.Errorf("invalid MAIL_DRIVER %q: use log or smtp", cfg.MailDriver)
	}

	if cfg.DatabaseURL == "" {
		return Config{}, fmt.Errorf("DATABASE_URL is required")
	}
	if len(cfg.JWTSecret) < 32 {
		return Config{}, fmt.Errorf("JWT_SECRET must be at least 32 characters (generate: openssl rand -hex 32)")
	}
	// The placeholder in .env.example is public. Anyone who can reach the API (production, staging, or a dev
	// tunnel behind TRUST_PROXY) could forge tokens with it, so it is only accepted for plain local development.
	if (cfg.Env != "development" || cfg.TrustProxy) && isPlaceholderSecret(cfg.JWTSecret) {
		return Config{}, fmt.Errorf("JWT_SECRET is the public placeholder from .env.example; generate a real one: openssl rand -hex 32")
	}
	if cfg.TOTPEncKey != "" {
		if b, err := hex.DecodeString(cfg.TOTPEncKey); err != nil || len(b) != 32 {
			return Config{}, fmt.Errorf("TOTP_ENC_KEY must be 64 hex characters (generate: openssl rand -hex 32)")
		}
	}
	if cfg.TaxEncKey != "" {
		if b, err := hex.DecodeString(cfg.TaxEncKey); err != nil || len(b) != 32 {
			return Config{}, fmt.Errorf("TAX_ENC_KEY must be 64 hex characters (generate: openssl rand -hex 32)")
		}
	}
	if cfg.SatuSehatEncKey != "" {
		if b, err := hex.DecodeString(cfg.SatuSehatEncKey); err != nil || len(b) != 32 {
			return Config{}, fmt.Errorf("SATUSEHAT_ENC_KEY must be 64 hex characters (generate: openssl rand -hex 32)")
		}
	}
	for _, u := range []struct{ name, v string }{{"SATUSEHAT_AUTH_URL", cfg.SatuSehatAuthURL}, {"SATUSEHAT_FHIR_URL", cfg.SatuSehatFHIRURL}, {"SATUSEHAT_KYC_URL", cfg.SatuSehatKYCURL}} {
		if u.v == "" && u.name == "SATUSEHAT_KYC_URL" {
			continue
		}
		if p, err := url.Parse(u.v); err != nil || p.Host == "" || (p.Scheme != "https" && (p.Scheme != "http" || cfg.Env == "production")) {
			return Config{}, fmt.Errorf("%s must be an https URL", u.name)
		}
	}
	if cfg.Env == "production" && cfg.TOTPEncKey == "" {
		return Config{}, fmt.Errorf("TOTP_ENC_KEY is required in production: it encrypts two-step verification secrets (generate: openssl rand -hex 32)")
	}
	if cfg.Env == "production" && cfg.StorageDriver == "local" {
		return Config{}, fmt.Errorf("STORAGE_DRIVER=local is for development only (one disk, no replication): use s3 in production")
	}
	if cfg.Env == "production" && cfg.MailDriver == "log" {
		return Config{}, fmt.Errorf("MAIL_DRIVER=log is not allowed in production: password reset codes would never be delivered")
	}
	return cfg, nil
}

func isPlaceholderSecret(s string) bool {
	s = strings.ToLower(s)
	return strings.HasPrefix(s, "dev-only") || strings.HasPrefix(s, "change-me")
}

func get(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func duration(key, fallback string) (time.Duration, error) {
	d, err := time.ParseDuration(get(key, fallback))
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("invalid %s: must be a positive duration like 15m or 720h", key)
	}
	return d, nil
}

func countSet(vs ...string) int {
	n := 0
	for _, v := range vs {
		if v != "" {
			n++
		}
	}
	return n
}
