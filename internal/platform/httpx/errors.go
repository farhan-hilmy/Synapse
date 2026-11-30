// Package httpx holds the HTTP conventions shared by every Synapse endpoint:
// the error format, JSON encoding and decoding, and cursor pagination.
package httpx

import (
	"errors"
	"fmt"
	"net/http"
)

// Error is an API error. It is written as
//
//	{"error": {"code": "...", "message": "...", "details": {...}}}
type Error struct {
	Status  int            `json:"-"`
	Code    string         `json:"code"`
	Message string         `json:"message"`
	Details map[string]any `json:"details,omitempty"`
}

func (e *Error) Error() string { return fmt.Sprintf("%s: %s", e.Code, e.Message) }

// InvalidRequest is a malformed body or query (400).
func InvalidRequest(format string, a ...any) *Error {
	return &Error{Status: http.StatusBadRequest, Code: "invalid_request", Message: fmt.Sprintf(format, a...)}
}

// Unauthorized is a missing or bad credential (401).
func Unauthorized() *Error {
	return &Error{Status: http.StatusUnauthorized, Code: "unauthorized", Message: "missing or invalid credentials"}
}

// NotFound is a missing resource, or one that belongs to another project (404).
func NotFound(what string) *Error {
	return &Error{Status: http.StatusNotFound, Code: "not_found", Message: what + " not found"}
}

// Conflict is a request that clashes with the current state (409).
func Conflict(format string, a ...any) *Error {
	return &Error{Status: http.StatusConflict, Code: "conflict", Message: fmt.Sprintf(format, a...)}
}

// PayloadTooLarge is a body over the endpoint's limit (413).
func PayloadTooLarge(limit int64) *Error {
	return &Error{Status: http.StatusRequestEntityTooLarge, Code: "payload_too_large",
		Message: fmt.Sprintf("request body exceeds %d bytes", limit)}
}

// ValidationFailed is a well-formed request with an invalid field (422).
func ValidationFailed(field, format string, a ...any) *Error {
	return &Error{Status: http.StatusUnprocessableEntity, Code: "validation_failed",
		Message: fmt.Sprintf(format, a...), Details: map[string]any{"field": field}}
}

// Unavailable is a dependency (database, object storage) that is down (503).
func Unavailable(format string, a ...any) *Error {
	return &Error{Status: http.StatusServiceUnavailable, Code: "unavailable", Message: fmt.Sprintf(format, a...)}
}

// internalError hides the cause from the client; it is logged instead.
var internalError = &Error{Status: http.StatusInternalServerError, Code: "internal_error", Message: "internal error"}

// asError returns err as an *Error, mapping unknown errors to internal_error.
// The second result reports whether err was an unknown (unexpected) error.
func asError(err error) (*Error, bool) {
	if e, ok := errors.AsType[*Error](err); ok {
		return e, false
	}
	return internalError, true
}
