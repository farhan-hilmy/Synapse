//go:build integration

package objstore

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"synapse/internal/platform/config"
)

// forward accepts connections on a new local port and pipes them to target,
// so the same storage answers on a second address, as a public endpoint would.
func forward(t *testing.T, target string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			in, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer in.Close()
				out, err := net.Dial("tcp", target)
				if err != nil {
					return
				}
				defer out.Close()
				go io.Copy(out, in) //nolint:errcheck
				io.Copy(in, out)    //nolint:errcheck
			}()
		}
	}()
	return ln.Addr().String()
}

// A link signed for the public endpoint downloads through that endpoint, and
// the internal endpoint is never in it.
func TestPresignedURLWorksThroughPublicEndpoint(t *testing.T) {
	endpoint := os.Getenv("SYNAPSE_TEST_S3_ENDPOINT")
	if endpoint == "" {
		t.Skip("SYNAPSE_TEST_S3_ENDPOINT is not set")
	}
	public := forward(t, endpoint)
	s, err := New(config.S3{
		Endpoint: endpoint, PublicEndpoint: public, Bucket: "synapse-test", Region: "us-east-1",
		AccessKey: os.Getenv("SYNAPSE_TEST_S3_ACCESS_KEY"), SecretKey: os.Getenv("SYNAPSE_TEST_S3_SECRET_KEY"),
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := s.EnsureBucket(ctx); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "a.csv")
	if err := os.WriteFile(path, []byte("a,b\n1,2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	key := "test/public-endpoint-" + time.Now().Format("150405.000000") + ".csv"
	if err := s.Upload(ctx, key, path, "text/csv"); err != nil {
		t.Fatal(err)
	}

	u, err := s.PresignGet(ctx, key, time.Minute, "a.csv")
	if err != nil {
		t.Fatal(err)
	}
	if u.Host != public {
		t.Fatalf("URL host = %s, want the public endpoint %s", u.Host, public)
	}
	res, err := http.Get(u.String())
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	if res.StatusCode != 200 || string(body) != "a,b\n1,2\n" {
		t.Fatalf("download through public endpoint: %d %q", res.StatusCode, body)
	}
}
