package objstore

import (
	"context"
	"strings"
	"testing"
	"time"

	"synapse/internal/platform/config"
)

func cfg(public string) config.S3 {
	return config.S3{
		Endpoint: "127.0.0.1:1", AccessKey: "key", SecretKey: "secret", Bucket: "artifacts", Region: "us-east-1",
		PublicEndpoint: public,
	}
}

// Presigning must not contact any server: neither endpoint here is reachable,
// and the call would fail (or hang) if it tried.
func TestPresignUsesPublicEndpointWithoutContactingIt(t *testing.T) {
	s, err := New(cfg("downloads.example.com:9443"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	u, err := s.PresignGet(ctx, "projects/p/exports/x.csv", 15*time.Minute, "x.csv")
	if err != nil {
		t.Fatalf("presign: %v", err)
	}
	if u.Host != "downloads.example.com:9443" || u.Scheme != "http" {
		t.Fatalf("URL = %s, want the public host", u)
	}
	q := u.Query()
	if q.Get("X-Amz-Signature") == "" || !strings.Contains(q.Get("X-Amz-Credential"), "/us-east-1/s3/") ||
		!strings.Contains(q.Get("response-content-disposition"), "x.csv") {
		t.Fatalf("URL is missing signing parameters: %s", u)
	}
}

func TestPresignDefaultsToEndpoint(t *testing.T) {
	s, err := New(cfg(""))
	if err != nil {
		t.Fatal(err)
	}
	u, err := s.PresignGet(context.Background(), "k", time.Minute, "f")
	if err != nil || u.Host != "127.0.0.1:1" {
		t.Fatalf("URL = %v, %v; want the internal endpoint", u, err)
	}
}

func TestPublicUseSSL(t *testing.T) {
	c := cfg("downloads.example.com")
	c.PublicUseSSL = true
	s, err := New(c)
	if err != nil {
		t.Fatal(err)
	}
	u, err := s.PresignGet(context.Background(), "k", time.Minute, "f")
	if err != nil || u.Scheme != "https" {
		t.Fatalf("URL = %v, %v; want https", u, err)
	}
}
