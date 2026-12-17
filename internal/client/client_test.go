package client

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestNewChecksArguments(t *testing.T) {
	for _, tc := range []struct{ url, key, want string }{
		{"", "k", "URL is empty"},
		{"http://x", "", "API key is empty"},
		{"localhost:8080", "k", "not an absolute http or https URL"},
		{"ftp://x", "k", "not an absolute http or https URL"},
	} {
		if _, err := New(tc.url, tc.key, nil); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("New(%q, %q) = %v, want %q", tc.url, tc.key, err, tc.want)
		}
	}
}

func TestBasePathIsKept(t *testing.T) {
	var path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	c, err := New(srv.URL+"/synapse/", "k", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Project(context.Background()); err != nil {
		t.Fatal(err)
	}
	if path != "/synapse/v1/project" {
		t.Fatalf("path %q", path)
	}
}

func TestErrors(t *testing.T) {
	status, body := 0, ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	c, _ := New(srv.URL, "k", nil)
	ctx := context.Background()

	status, body = 422, `{"error":{"code":"validation_failed","message":"bad format","details":{"field":"format"}}}`
	_, err := c.CreateExport(ctx, ExportRequest{Format: "xml"})
	var apiErr *Error
	if !errors.As(err, &apiErr) || apiErr.Status != 422 || apiErr.Code != "validation_failed" {
		t.Fatalf("err = %#v", err)
	}
	if want := "synapse API: bad format (HTTP 422, validation_failed, field format)"; err.Error() != want {
		t.Fatalf("message %q, want %q", err.Error(), want)
	}

	status, body = 502, `<html>bad gateway</html>`
	_, err = c.Project(ctx)
	if !errors.As(err, &apiErr) || apiErr.Status != 502 || apiErr.Message != "Bad Gateway" {
		t.Fatalf("non-JSON error: %#v", err)
	}

	status, body = 200, `not json`
	if _, err = c.Project(ctx); err == nil || !strings.Contains(err.Error(), "isn't JSON") {
		t.Fatalf("non-JSON success: %v", err)
	}

	srv.Close()
	if _, err = c.Project(ctx); err == nil || !strings.Contains(err.Error(), "unreachable") {
		t.Fatalf("closed server: %v", err)
	}
}
