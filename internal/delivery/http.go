package delivery

import (
	"errors"
	"net/http"

	"synapse/internal/platform/httpx"
	"synapse/internal/project"
)

// Handler serves POST /v1/deliveries/{id}/retry.
type Handler struct {
	repo *Repo
	auth func(http.Handler) http.Handler
}

func NewHandler(repo *Repo, auth func(http.Handler) http.Handler) *Handler {
	return &Handler{repo: repo, auth: auth}
}

func (h *Handler) Register(mux *http.ServeMux) {
	mux.Handle("POST /v1/deliveries/{id}/retry", h.auth(httpx.Handle(h.retry)))
}

func (h *Handler) retry(w http.ResponseWriter, r *http.Request) error {
	projectID, ok := project.ID(r.Context())
	if !ok {
		panic("delivery: handler reached without project authentication")
	}
	id, err := httpx.PathUUID(r, "id", "delivery")
	if err != nil {
		return err
	}
	switch err := h.repo.Retry(r.Context(), projectID, id); {
	case errors.Is(err, ErrNotFound):
		return httpx.NotFound("delivery")
	case errors.Is(err, ErrNotDead):
		return httpx.Conflict("only a dead delivery can be retried")
	case errors.Is(err, ErrNoEndpoint):
		return httpx.Conflict("the delivery's destination connection was deleted")
	case err != nil:
		return err
	}
	httpx.WriteJSON(w, http.StatusAccepted, map[string]string{"delivery_id": id.String(), "status": string(StatusPending)})
	return nil
}
