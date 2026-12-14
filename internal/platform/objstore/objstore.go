// Package objstore wraps the S3-compatible object storage (MinIO or RustFS)
// that holds Synapse's artifacts.
package objstore

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"

	"synapse/internal/platform/config"
)

// Store is one bucket in S3-compatible storage.
type Store struct {
	client    *minio.Client // what Synapse uses to reach the storage
	presigner *minio.Client // signs download URLs for clients; the public endpoint when set
	bucket    string
}

// New creates the clients. It does not contact the server.
func New(cfg config.S3) (*Store, error) {
	newClient := func(endpoint string, secure bool) (*minio.Client, error) {
		c, err := minio.New(endpoint, &minio.Options{
			Creds:  credentials.NewStaticV4(cfg.AccessKey, cfg.SecretKey, ""),
			Secure: secure,
			// A known region means presigning is pure computation: no request
			// to find the bucket's region, so the public endpoint never has to
			// be reachable from Synapse.
			Region: cfg.Region,
		})
		if err != nil {
			return nil, fmt.Errorf("object storage client for %s: %w", endpoint, err)
		}
		return c, nil
	}
	client, err := newClient(cfg.Endpoint, cfg.UseSSL)
	if err != nil {
		return nil, err
	}
	presigner := client
	if cfg.PublicEndpoint != "" {
		// The signature covers the host, so links must be signed for the
		// public host itself; rewriting the host afterwards would break them.
		if presigner, err = newClient(cfg.PublicEndpoint, cfg.PublicUseSSL); err != nil {
			return nil, err
		}
	}
	return &Store{client: client, presigner: presigner, bucket: cfg.Bucket}, nil
}

// EnsureBucket creates the bucket if it doesn't exist.
func (s *Store) EnsureBucket(ctx context.Context) error {
	exists, err := s.client.BucketExists(ctx, s.bucket)
	if err != nil {
		return fmt.Errorf("check bucket %q: %w", s.bucket, err)
	}
	if exists {
		return nil
	}
	if err := s.client.MakeBucket(ctx, s.bucket, minio.MakeBucketOptions{}); err != nil {
		return fmt.Errorf("create bucket %q: %w", s.bucket, err)
	}
	return nil
}

// Upload stores the local file at key.
func (s *Store) Upload(ctx context.Context, key, path, contentType string) error {
	_, err := s.client.FPutObject(ctx, s.bucket, key, path, minio.PutObjectOptions{ContentType: contentType})
	return err
}

// PresignGet returns a URL that downloads key for the next expiry, saved as filename.
func (s *Store) PresignGet(ctx context.Context, key string, expiry time.Duration, filename string) (*url.URL, error) {
	params := url.Values{}
	params.Set("response-content-disposition", `attachment; filename="`+filename+`"`)
	return s.presigner.PresignedGetObject(ctx, s.bucket, key, expiry, params)
}

// Open streams key's content. The caller closes it.
func (s *Store) Open(ctx context.Context, key string) (io.ReadCloser, error) {
	obj, err := s.client.GetObject(ctx, s.bucket, key, minio.GetObjectOptions{})
	if err != nil {
		return nil, err
	}
	// GetObject is lazy; Stat surfaces a missing object or a dead server now.
	if _, err := obj.Stat(); err != nil {
		obj.Close()
		return nil, err
	}
	return obj, nil
}

// Delete removes key. Deleting a key that doesn't exist is not an error.
func (s *Store) Delete(ctx context.Context, key string) error {
	return s.client.RemoveObject(ctx, s.bucket, key, minio.RemoveObjectOptions{})
}

// Name is used by GET /readyz.
func (s *Store) Name() string { return "object_storage" }

// Check reports whether the storage answers and the bucket exists.
func (s *Store) Check(ctx context.Context) error {
	exists, err := s.client.BucketExists(ctx, s.bucket)
	if err != nil {
		return err
	}
	if !exists {
		return fmt.Errorf("bucket %q does not exist", s.bucket)
	}
	return nil
}
