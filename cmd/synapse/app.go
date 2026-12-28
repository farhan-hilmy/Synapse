package main

import (
	"log/slog"
	"net/http"

	"github.com/jackc/pgx/v5/pgxpool"

	"synapse"
	"synapse/internal/connection"
	"synapse/internal/dashboard"
	"synapse/internal/delivery"
	"synapse/internal/export"
	"synapse/internal/ingest"
	"synapse/internal/monitor"
	"synapse/internal/platform/httpx"
	"synapse/internal/platform/objstore"
	"synapse/internal/platform/secrets"
	"synapse/internal/poller"
	"synapse/internal/project"
	"synapse/internal/routing"
	"synapse/internal/server"
	"synapse/internal/user"
)

// app is Synapse wired together: the HTTP modules, and the pieces the
// background workers share with them. serve uses it, and so does the test
// that checks every route against the OpenAPI spec.
type app struct {
	projects    *project.Store
	connections *connection.Store
	deliveries  *delivery.Repo
	poll        *poller.Poller
	exports     *export.Repo
	modules     []server.Module
}

func newApp(pool *pgxpool.Pool, store *objstore.Store, sealer *secrets.Sealer, client *http.Client,
	logger *slog.Logger, adminToken string, platformEmail bool) (*app, error) {
	a := &app{
		projects:    project.NewStore(pool),
		connections: connection.NewStore(pool),
		deliveries:  delivery.NewRepo(pool),
		exports:     export.NewRepo(pool),
	}
	projects := project.NewHandler(a.projects, adminToken)
	ingester := ingest.New(pool)
	a.poll = poller.New(poller.NewRepo(pool), ingester, sealer, client, logger, poller.Options{})

	ui, err := dashboard.New(dashboard.Services{
		Projects: a.projects, Connections: a.connections, Monitor: monitor.NewStore(pool),
		Exports: a.exports, Storage: store,
	}, adminToken)
	if err != nil {
		return nil, err
	}

	a.modules = []server.Module{
		specModule{},
		projects,
		user.NewHandler(user.NewStore(pool), projects.RequireAdmin),
		connection.NewHandler(a.connections, sealer, projects.RequireKey).WithPlatformEmail(a.projects, platformEmail),
		routing.NewHandler(routing.NewStore(pool), a.connections, projects.RequireKey),
		ingest.NewHandler(ingester, a.connections, sealer, projects.RequireKey),
		delivery.NewHandler(a.deliveries, projects.RequireKey),
		poller.NewHandler(a.poll, projects.RequireKey),
		monitor.NewHandler(monitor.NewStore(pool), projects.RequireKey),
		export.NewHandler(a.exports, store, 0, projects.RequireKey),
		ui,
	}
	return a, nil
}

// specModule serves the OpenAPI spec, with no authentication.
type specModule struct{}

func (specModule) Register(mux httpx.Router) {
	mux.Handle("GET /v1/openapi.yaml", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/yaml; charset=utf-8")
		_, _ = w.Write(synapse.OpenAPI)
	}))
}
