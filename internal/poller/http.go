package poller

import (
	"errors"
	"net/http"

	"synapse/internal/platform/httpx"
	"synapse/internal/project"
)

// Handler serves POST /v1/connections/{id}/poll.
type Handler struct {
	poller *Poller
	auth   func(http.Handler) http.Handler
}

func NewHandler(p *Poller, auth func(http.Handler) http.Handler) *Handler {
	return &Handler{poller: p, auth: auth}
}

func (h *Handler) Register(mux *http.ServeMux) {
	mux.Handle("POST /v1/connections/{id}/poll", h.auth(httpx.Handle(h.pollNow)))
}

// pollNow runs a poll at once and answers with its result. A poll that ran
// but hit errors is still a 200: the errors are in the result.
func (h *Handler) pollNow(w http.ResponseWriter, r *http.Request) error {
	projectID, ok := project.ID(r.Context())
	if !ok {
		panic("poller: handler reached without project authentication")
	}
	id, err := httpx.PathUUID(r, "id", "connection")
	if err != nil {
		return err
	}
	c, err := h.poller.repo.claimOne(r.Context(), projectID, id, h.poller.opts.Lease)
	switch {
	case errors.Is(err, ErrNotFound):
		return httpx.NotFound("connection")
	case errors.Is(err, ErrNotPoll):
		return httpx.Conflict("only poll_http connections can be polled")
	case errors.Is(err, ErrDisabled):
		return httpx.Conflict("the connection is disabled")
	case errors.Is(err, ErrBusy):
		return httpx.Conflict("a poll of this connection is already running")
	case err != nil:
		return err
	}
	run, err := h.poller.PollNow(r.Context(), c)
	if err != nil {
		return err
	}
	httpx.WriteJSON(w, http.StatusOK, run)
	return nil
}
