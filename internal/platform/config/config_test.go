package config

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func validEnv() map[string]string {
	return map[string]string{
		"SYNAPSE_DATABASE_URL":  "postgres://synapse:synapse@localhost:5432/synapse",
		"SYNAPSE_S3_ENDPOINT":   "localhost:9000",
		"SYNAPSE_S3_ACCESS_KEY": "minio",
		"SYNAPSE_S3_SECRET_KEY": "minio-secret",
		"SYNAPSE_ADMIN_TOKEN":   strings.Repeat("a", MinAdminTokenLen),
		"SYNAPSE_MASTER_KEY":    base64.StdEncoding.EncodeToString(make([]byte, 32)),
	}
}

func TestLoadDefaults(t *testing.T) {
	cfg, err := Load(env(validEnv()))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.HTTPAddr != ":8080" || cfg.S3.Bucket != "synapse-artifacts" || cfg.S3.UseSSL {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
	if cfg.DeliveryWorkers != 4 || cfg.BlockPrivateURLs {
		t.Fatalf("worker defaults: %+v", cfg)
	}
	if cfg.S3.PublicEndpoint != "" || cfg.S3.PublicUseSSL || cfg.S3.Region != "us-east-1" {
		t.Fatalf("public endpoint defaults: %+v", cfg.S3)
	}
	if len(cfg.MasterKey) != 32 || len(cfg.AdminToken) != MinAdminTokenLen {
		t.Fatalf("secrets not loaded: key %d bytes, token %d chars", len(cfg.MasterKey), len(cfg.AdminToken))
	}
}

func TestLoadOverrides(t *testing.T) {
	m := validEnv()
	m["SYNAPSE_HTTP_ADDR"] = ":9999"
	m["SYNAPSE_S3_BUCKET"] = "b"
	m["SYNAPSE_S3_USE_SSL"] = "true"
	m["SYNAPSE_S3_PUBLIC_ENDPOINT"] = "files.example.com"
	m["SYNAPSE_S3_PUBLIC_USE_SSL"] = "true"
	m["SYNAPSE_S3_REGION"] = "eu-west-1"
	cfg, err := Load(env(m))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.S3.PublicEndpoint != "files.example.com" || !cfg.S3.PublicUseSSL || cfg.S3.Region != "eu-west-1" {
		t.Fatalf("public endpoint overrides not applied: %+v", cfg.S3)
	}
	if cfg.HTTPAddr != ":9999" || cfg.S3.Bucket != "b" || !cfg.S3.UseSSL {
		t.Fatalf("overrides not applied: %+v", cfg)
	}
}

func TestLoadReportsEveryProblem(t *testing.T) {
	_, err := Load(env(map[string]string{"SYNAPSE_S3_USE_SSL": "maybe"}))
	if err == nil {
		t.Fatal("expected an error")
	}
	for _, want := range []string{
		"SYNAPSE_DATABASE_URL is required",
		"SYNAPSE_S3_ENDPOINT is required",
		"SYNAPSE_S3_ACCESS_KEY is required",
		"SYNAPSE_S3_SECRET_KEY is required",
		"SYNAPSE_ADMIN_TOKEN is required",
		"SYNAPSE_MASTER_KEY is required",
		"SYNAPSE_S3_USE_SSL must be true or false",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
}

func TestLoadRejectsBadValues(t *testing.T) {
	cases := map[string]string{
		"SYNAPSE_DATABASE_URL":       "mysql://x",
		"SYNAPSE_S3_ENDPOINT":        "http://localhost:9000",
		"SYNAPSE_ADMIN_TOKEN":        "short",
		"SYNAPSE_DELIVERY_WORKERS":   "-1",
		"SYNAPSE_S3_PUBLIC_ENDPOINT": "https://files.example.com",
		"SYNAPSE_MASTER_KEY":         base64.StdEncoding.EncodeToString(make([]byte, 16)),
	}
	for key, val := range cases {
		m := validEnv()
		m[key] = val
		if _, err := Load(env(m)); err == nil || !strings.Contains(err.Error(), key) {
			t.Errorf("%s=%q: expected an error naming it, got %v", key, val, err)
		}
	}
}

func TestLoadPlatformEmail(t *testing.T) {
	cfg, err := Load(env(validEnv()))
	if err != nil || cfg.PlatformEmail.Enabled() || cfg.PlatformEmail.String() != "off" {
		t.Fatalf("off by default: %+v %v", cfg.PlatformEmail, err)
	}

	const key = "re_secret_platform_key_123456"
	m := validEnv()
	m["SYNAPSE_PLATFORM_EMAIL_PROVIDER"] = "resend"
	m["SYNAPSE_PLATFORM_EMAIL_API_KEY"] = key
	cfg, err = Load(env(m))
	if err != nil || !cfg.PlatformEmail.Enabled() || cfg.PlatformEmail.APIKey != key {
		t.Fatalf("configured: %v", err)
	}
	if s := cfg.PlatformEmail.String(); s != "resend" {
		t.Fatalf("String() = %q", s)
	}

	for name, vals := range map[string][2]string{
		"provider only":  {"resend", ""},
		"key only":       {"", key},
		"other provider": {"mailgun", key},
		"not a key":      {"resend", "sk_secret_platform_key_123456"},
	} {
		m := validEnv()
		m["SYNAPSE_PLATFORM_EMAIL_PROVIDER"], m["SYNAPSE_PLATFORM_EMAIL_API_KEY"] = vals[0], vals[1]
		_, err := Load(env(m))
		if err == nil || !strings.Contains(err.Error(), "SYNAPSE_PLATFORM_EMAIL") {
			t.Errorf("%s: got %v", name, err)
			continue
		}
		if strings.Contains(err.Error(), "secret_platform_key") {
			t.Errorf("%s: the error shows the key: %v", name, err)
		}
	}
}

func TestLoadDotEnv(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".env")
	content := "# comment\nSYNAPSE_TEST_A=from-file\nSYNAPSE_TEST_B=\"quoted\"\nnot a pair\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SYNAPSE_TEST_A", "from-env") // already set: must win
	os.Unsetenv("SYNAPSE_TEST_B")
	t.Cleanup(func() { os.Unsetenv("SYNAPSE_TEST_B") })

	if err := LoadDotEnv(path); err != nil {
		t.Fatal(err)
	}
	if got := os.Getenv("SYNAPSE_TEST_A"); got != "from-env" {
		t.Errorf("SYNAPSE_TEST_A = %q, want the environment value", got)
	}
	if got := os.Getenv("SYNAPSE_TEST_B"); got != "quoted" {
		t.Errorf("SYNAPSE_TEST_B = %q, want quotes stripped", got)
	}
	if err := LoadDotEnv(filepath.Join(t.TempDir(), "missing")); err != nil {
		t.Errorf("missing file should be ignored, got %v", err)
	}
}

func TestLoadLoginEmail(t *testing.T) {
	cfg, err := Load(env(validEnv()))
	if err != nil || cfg.LoginEmail() || cfg.PublicURL != "" || cfg.TrustProxyHeaders {
		t.Fatalf("off by default: %+v %v", cfg, err)
	}

	on := validEnv()
	on["SYNAPSE_PLATFORM_EMAIL_PROVIDER"] = "resend"
	on["SYNAPSE_PLATFORM_EMAIL_API_KEY"] = "re_0123456789abcdef"
	on["SYNAPSE_PUBLIC_URL"] = "https://synapse.example.com/"
	on["SYNAPSE_LOGIN_EMAIL_FROM"] = "Synapse <login@example.com>"
	on["SYNAPSE_TRUST_PROXY_HEADERS"] = "true"
	cfg, err = Load(env(on))
	if err != nil || !cfg.LoginEmail() || cfg.PublicURL != "https://synapse.example.com" || !cfg.TrustProxyHeaders {
		t.Fatalf("on: %+v %v", cfg, err)
	}

	for name, change := range map[string]map[string]string{
		"no public URL":       {"SYNAPSE_PUBLIC_URL": ""},
		"no platform account": {"SYNAPSE_PLATFORM_EMAIL_PROVIDER": "", "SYNAPSE_PLATFORM_EMAIL_API_KEY": ""},
		"bad sender":          {"SYNAPSE_LOGIN_EMAIL_FROM": "not an address"},
		"relative URL":        {"SYNAPSE_PUBLIC_URL": "synapse.example.com"},
		"URL with a query":    {"SYNAPSE_PUBLIC_URL": "https://synapse.example.com/?a=1"},
		"other scheme":        {"SYNAPSE_PUBLIC_URL": "ftp://synapse.example.com"},
	} {
		e := map[string]string{}
		for k, v := range on {
			e[k] = v
		}
		for k, v := range change {
			e[k] = v
		}
		if _, err := Load(env(e)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
