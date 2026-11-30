package httpx

import (
	"net/http"

	"github.com/google/uuid"
)

// PathUUID reads a UUID path parameter. A malformed id can't name an existing
// resource, so it is a 404 rather than a 400.
func PathUUID(r *http.Request, name, what string) (uuid.UUID, error) {
	id, err := uuid.Parse(r.PathValue(name))
	if err != nil {
		return uuid.Nil, NotFound(what)
	}
	return id, nil
}

// CursorUUID returns the cursor's id as a UUID, or an invalid_request error.
func CursorUUID(c *Cursor) error {
	if c == nil {
		return nil
	}
	if _, err := uuid.Parse(c.ID); err != nil {
		return InvalidRequest("cursor is invalid")
	}
	return nil
}
