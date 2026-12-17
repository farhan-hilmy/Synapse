package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestMCPStartupChecks(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer syn_good" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"code":"unauthorized","message":"invalid API key"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"slug":"shop"}`))
	}))
	defer srv.Close()
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()

	for _, tc := range []struct {
		name, url, key, want string
	}{
		{"no url", "", "syn_good", "SYNAPSE_URL is required"},
		{"no key", srv.URL, "", "SYNAPSE_API_KEY is required"},
		{"bad url", "localhost:8080", "syn_good", "SYNAPSE_URL: "},
		{"rejected key", srv.URL, "syn_bad", "SYNAPSE_API_KEY was rejected"},
		{"unreachable", closed.URL, "syn_good", "unreachable"},
		{"ok", srv.URL, "syn_good", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := map[string]string{"SYNAPSE_URL": tc.url, "SYNAPSE_API_KEY": tc.key}
			_, err := newMCPClient(context.Background(), func(k string) string { return env[k] })
			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("unexpected error: %v", err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}
