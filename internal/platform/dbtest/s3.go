package dbtest

import (
	"context"
	"os"
	"testing"

	"synapse/internal/platform/config"
	"synapse/internal/platform/objstore"
)

// S3 returns a store on the test object storage (SYNAPSE_TEST_S3_ENDPOINT,
// _ACCESS_KEY, _SECRET_KEY; bucket synapse-test), or skips the test.
func S3(t testing.TB) *objstore.Store {
	t.Helper()
	endpoint := os.Getenv("SYNAPSE_TEST_S3_ENDPOINT")
	if endpoint == "" {
		t.Skip("SYNAPSE_TEST_S3_ENDPOINT is not set")
	}
	s, err := objstore.New(config.S3{
		Endpoint: endpoint, Bucket: "synapse-test",
		AccessKey: os.Getenv("SYNAPSE_TEST_S3_ACCESS_KEY"), SecretKey: os.Getenv("SYNAPSE_TEST_S3_SECRET_KEY"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.EnsureBucket(context.Background()); err != nil {
		t.Fatal(err)
	}
	return s
}

// DeadS3 returns a store that can't be reached, for failure tests.
func DeadS3(t testing.TB) *objstore.Store {
	s, err := objstore.New(config.S3{Endpoint: "127.0.0.1:1", Bucket: "synapse-test", AccessKey: "x", SecretKey: "y"})
	if err != nil {
		t.Fatal(err)
	}
	return s
}
