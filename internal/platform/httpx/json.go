package httpx

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
)

// HandlerFunc is an http handler that returns an error instead of writing it.
type HandlerFunc func(w http.ResponseWriter, r *http.Request) error

// Handle adapts a HandlerFunc. A returned *Error is written as-is; any other
// error is logged and answered with a generic 500.
func Handle(h HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := h(w, r); err != nil {
			WriteError(w, r, err)
		}
	}
}

// WriteJSON writes v as JSON with the given status.
func WriteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if v != nil {
		_ = json.NewEncoder(w).Encode(v)
	}
}

// WriteError writes err in the API error format.
func WriteError(w http.ResponseWriter, r *http.Request, err error) {
	e, unexpected := asError(err)
	if unexpected {
		slog.ErrorContext(r.Context(), "request failed", "method", r.Method, "path", r.URL.Path, "error", err)
	}
	WriteJSON(w, e.Status, map[string]*Error{"error": e})
}

// DecodeJSON reads a JSON body of at most maxBytes into dst. Unknown fields
// and trailing data are rejected so typos in a request fail loudly.
func DecodeJSON(w http.ResponseWriter, r *http.Request, dst any, maxBytes int64) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		switch {
		case isMaxBytes(err):
			return PayloadTooLarge(maxBytes)
		case errors.Is(err, io.EOF):
			return InvalidRequest("request body is empty")
		default:
			return InvalidRequest("invalid JSON body: %v", err)
		}
	}
	if dec.More() {
		return InvalidRequest("request body must contain a single JSON value")
	}
	return nil
}

func isMaxBytes(err error) bool {
	_, ok := errors.AsType[*http.MaxBytesError](err)
	return ok
}
