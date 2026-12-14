package httpx

import "net/http"

// Router is where modules mount their routes. *http.ServeMux satisfies it;
// tests use a recorder to list every route the server serves.
type Router interface {
	Handle(pattern string, handler http.Handler)
}
