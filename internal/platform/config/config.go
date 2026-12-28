// Package config reads Synapse's settings from SYNAPSE_* environment variables.
package config

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net/mail"
	"net/url"
	"strconv"
	"strings"
)

// Config is the validated process configuration.
type Config struct {
	HTTPAddr    string
	DatabaseURL string
	AdminToken  string // bearer token for /v1/admin and the dashboard
	MasterKey   []byte // 32-byte key that seals connection secrets
	S3          S3

	RunWorkers       bool // run background loops (delivery, polling) in this process
	DeliveryWorkers  int  // concurrent deliveries in this process; 0 turns delivery off here
	BlockPrivateURLs bool // refuse outgoing requests to private addresses (SSRF guard)

	PlatformEmail PlatformEmail // Synapse's shared email account; may be off

	// PublicURL is where people reach Synapse, e.g. https://synapse.example.com
	// (no trailing slash); sign-in links point there. May be empty.
	PublicURL string
	// LoginEmailFrom is the sender of sign-in emails. Set only together with
	// PublicURL and the platform email account; empty means email sign-in is off.
	LoginEmailFrom string
	// TrustProxyHeaders: Synapse runs behind a reverse proxy, so the client's
	// address is the last one in X-Forwarded-For (for sign-in rate limits).
	TrustProxyHeaders bool
}

// LoginEmail reports whether users can sign in with an emailed link.
func (c Config) LoginEmail() bool { return c.LoginEmailFrom != "" }

// PlatformEmail is the email account Synapse owns, used by email_out
// connections without a key of their own, in projects allowed to use it.
// Both fields are set, or neither (then it's off).
type PlatformEmail struct {
	Provider string // "resend"
	APIKey   string
}

// Enabled reports whether a platform email account is configured.
func (p PlatformEmail) Enabled() bool { return p.APIKey != "" }

// String keeps the key out of logs and error messages.
func (p PlatformEmail) String() string {
	if !p.Enabled() {
		return "off"
	}
	return p.Provider
}

// MinAdminTokenLen keeps the admin token out of guessing range.
const MinAdminTokenLen = 32

// S3 is the S3-compatible object storage (MinIO or RustFS) used for artifacts.
type S3 struct {
	Endpoint  string // host:port, without scheme
	AccessKey string
	SecretKey string
	Bucket    string
	UseSSL    bool
	Region    string // signing region; set so presigning never asks the server

	// PublicEndpoint is the host:port that clients outside Synapse's network
	// use, for presigned download URLs. Empty = same as Endpoint.
	PublicEndpoint string
	PublicUseSSL   bool
}

// Load reads and validates the configuration. getenv is os.Getenv in production.
// Every problem is reported at once, so a misconfigured deployment fails with
// the full list instead of one variable at a time.
func Load(getenv func(string) string) (Config, error) {
	r := reader{getenv: getenv}
	cfg := Config{
		HTTPAddr:    r.get("SYNAPSE_HTTP_ADDR", ":8080"),
		DatabaseURL: r.postgresURL("SYNAPSE_DATABASE_URL"),
		AdminToken:  r.minLen("SYNAPSE_ADMIN_TOKEN", MinAdminTokenLen),
		MasterKey:   r.key32("SYNAPSE_MASTER_KEY"),
		S3: S3{
			Endpoint:  r.hostPort("SYNAPSE_S3_ENDPOINT"),
			AccessKey: r.required("SYNAPSE_S3_ACCESS_KEY"),
			SecretKey: r.required("SYNAPSE_S3_SECRET_KEY"),
			Bucket:    r.get("SYNAPSE_S3_BUCKET", "synapse-artifacts"),
			UseSSL:    r.boolean("SYNAPSE_S3_USE_SSL", false),
			Region:    r.get("SYNAPSE_S3_REGION", "us-east-1"),

			PublicEndpoint: r.optionalHostPort("SYNAPSE_S3_PUBLIC_ENDPOINT"),
			PublicUseSSL:   r.boolean("SYNAPSE_S3_PUBLIC_USE_SSL", false),
		},
		RunWorkers:       r.boolean("SYNAPSE_RUN_WORKERS", true),
		DeliveryWorkers:  r.intRange("SYNAPSE_DELIVERY_WORKERS", 4, 0, 256),
		BlockPrivateURLs: r.boolean("SYNAPSE_BLOCK_PRIVATE_URLS", false),
		PlatformEmail:    r.platformEmail(),

		PublicURL:         r.publicURL("SYNAPSE_PUBLIC_URL"),
		TrustProxyHeaders: r.boolean("SYNAPSE_TRUST_PROXY_HEADERS", false),
	}
	cfg.LoginEmailFrom = r.loginEmailFrom(cfg)
	if len(r.errs) > 0 {
		return Config{}, fmt.Errorf("invalid configuration:\n%w", errors.Join(r.errs...))
	}
	return cfg, nil
}

// reader reads variables and collects every problem instead of stopping at the first.
type reader struct {
	getenv func(string) string
	errs   []error
}

func (r *reader) fail(format string, a ...any) { r.errs = append(r.errs, fmt.Errorf(format, a...)) }

func (r *reader) get(key, def string) string {
	if v := strings.TrimSpace(r.getenv(key)); v != "" {
		return v
	}
	return def
}

func (r *reader) required(key string) string {
	v := r.get(key, "")
	if v == "" {
		r.fail("%s is required", key)
	}
	return v
}

func (r *reader) boolean(key string, def bool) bool {
	v := r.get(key, "")
	if v == "" {
		return def
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		r.fail("%s must be true or false, got %q", key, v)
	}
	return b
}

func (r *reader) intRange(key string, def, lo, hi int) int {
	v := r.get(key, "")
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < lo || n > hi {
		r.fail("%s must be a whole number between %d and %d, got %q", key, lo, hi, v)
		return def
	}
	return n
}

func (r *reader) postgresURL(key string) string {
	v := r.required(key)
	if v == "" {
		return v
	}
	if u, err := url.Parse(v); err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		r.fail("%s must be a postgres:// URL", key)
	}
	return v
}

func (r *reader) minLen(key string, n int) string {
	v := r.required(key)
	if v != "" && len(v) < n {
		r.fail("%s must be at least %d characters", key, n)
	}
	return v
}

func (r *reader) key32(key string) []byte {
	v := r.required(key)
	if v == "" {
		return nil
	}
	b, err := base64.StdEncoding.DecodeString(v)
	if err != nil || len(b) != 32 {
		r.fail("%s must be 32 bytes, base64-encoded (generate one with: openssl rand -base64 32)", key)
		return nil
	}
	return b
}

// platformEmail reads SYNAPSE_PLATFORM_EMAIL_PROVIDER and _API_KEY. Errors
// never include the key.
func (r *reader) platformEmail() PlatformEmail {
	const provKey, apiKey = "SYNAPSE_PLATFORM_EMAIL_PROVIDER", "SYNAPSE_PLATFORM_EMAIL_API_KEY"
	p := PlatformEmail{Provider: r.get(provKey, ""), APIKey: r.get(apiKey, "")}
	switch {
	case p.Provider == "" && p.APIKey == "":
		return PlatformEmail{}
	case p.Provider == "" || p.APIKey == "":
		r.fail("%s and %s must be set together", provKey, apiKey)
		return PlatformEmail{}
	case p.Provider != "resend":
		r.fail("%s must be resend, got %q", provKey, p.Provider)
		return PlatformEmail{}
	case !strings.HasPrefix(p.APIKey, "re_") || len(p.APIKey) < 16 || strings.ContainsAny(p.APIKey, " \t\r\n"):
		r.fail("%s must be a Resend API key (re_...)", apiKey)
		return PlatformEmail{}
	}
	return p
}

// publicURL reads an absolute http(s) base URL and drops a trailing slash.
func (r *reader) publicURL(key string) string {
	v := r.get(key, "")
	if v == "" {
		return ""
	}
	u, err := url.Parse(v)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		r.fail("%s must be an absolute http or https URL without a query, such as https://synapse.example.com, got %q", key, v)
		return ""
	}
	return strings.TrimRight(v, "/")
}

// loginEmailFrom reads SYNAPSE_LOGIN_EMAIL_FROM, which needs the public URL
// (for the link) and the platform email account (to send it).
func (r *reader) loginEmailFrom(cfg Config) string {
	const key = "SYNAPSE_LOGIN_EMAIL_FROM"
	v := r.get(key, "")
	if v == "" {
		return ""
	}
	if a, err := mail.ParseAddress(v); err != nil || strings.ContainsAny(v, "\r\n") || !strings.Contains(a.Address, "@") {
		r.fail("%s must be an email address such as \"Synapse <login@example.com>\", got %q", key, v)
		return ""
	}
	if cfg.PublicURL == "" || !cfg.PlatformEmail.Enabled() {
		r.fail("%s needs SYNAPSE_PUBLIC_URL and the platform email account (SYNAPSE_PLATFORM_EMAIL_PROVIDER and _API_KEY)", key)
		return ""
	}
	return v
}

func (r *reader) hostPort(key string) string {
	return r.checkHostPort(key, r.required(key))
}

func (r *reader) optionalHostPort(key string) string {
	return r.checkHostPort(key, r.get(key, ""))
}

func (r *reader) checkHostPort(key, v string) string {
	if strings.Contains(v, "://") {
		r.fail("%s must be host:port without a scheme, got %q (use the matching _USE_SSL setting for https)", key, v)
	}
	return v
}
