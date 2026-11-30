// Package config reads Synapse's settings from SYNAPSE_* environment variables.
package config

import (
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

// Config is the validated process configuration.
type Config struct {
	HTTPAddr    string
	DatabaseURL string
	S3          S3
}

// S3 is the S3-compatible object storage (MinIO or RustFS) used for artifacts.
type S3 struct {
	Endpoint  string // host:port, without scheme
	AccessKey string
	SecretKey string
	Bucket    string
	UseSSL    bool
}

// Load reads and validates the configuration. getenv is os.Getenv in production.
// Every problem is reported at once, so a misconfigured deployment fails with
// the full list instead of one variable at a time.
func Load(getenv func(string) string) (Config, error) {
	var errs []error
	get := func(key, def string) string {
		if v := strings.TrimSpace(getenv(key)); v != "" {
			return v
		}
		return def
	}
	required := func(key string) string {
		v := get(key, "")
		if v == "" {
			errs = append(errs, fmt.Errorf("%s is required", key))
		}
		return v
	}

	cfg := Config{
		HTTPAddr:    get("SYNAPSE_HTTP_ADDR", ":8080"),
		DatabaseURL: required("SYNAPSE_DATABASE_URL"),
		S3: S3{
			Endpoint:  required("SYNAPSE_S3_ENDPOINT"),
			AccessKey: required("SYNAPSE_S3_ACCESS_KEY"),
			SecretKey: required("SYNAPSE_S3_SECRET_KEY"),
			Bucket:    get("SYNAPSE_S3_BUCKET", "synapse-artifacts"),
		},
	}

	if v := get("SYNAPSE_S3_USE_SSL", "false"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			errs = append(errs, fmt.Errorf("SYNAPSE_S3_USE_SSL must be true or false, got %q", v))
		}
		cfg.S3.UseSSL = b
	}
	if cfg.DatabaseURL != "" {
		if u, err := url.Parse(cfg.DatabaseURL); err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
			errs = append(errs, errors.New("SYNAPSE_DATABASE_URL must be a postgres:// URL"))
		}
	}
	if strings.Contains(cfg.S3.Endpoint, "://") {
		errs = append(errs, fmt.Errorf("SYNAPSE_S3_ENDPOINT must be host:port without a scheme, got %q (use SYNAPSE_S3_USE_SSL for https)", cfg.S3.Endpoint))
	}

	if len(errs) > 0 {
		return Config{}, fmt.Errorf("invalid configuration:\n%w", errors.Join(errs...))
	}
	return cfg, nil
}
