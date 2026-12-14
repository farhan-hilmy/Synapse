// Command synapse runs the Synapse integration platform.
//
//	synapse serve     run the HTTP API (applies pending migrations first)
//	synapse migrate   apply pending migrations and exit
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"synapse"
	"synapse/internal/connection"
	"synapse/internal/dashboard"
	"synapse/internal/delivery"
	"synapse/internal/export"
	"synapse/internal/ingest"
	"synapse/internal/monitor"
	"synapse/internal/platform/config"
	"synapse/internal/platform/db"
	"synapse/internal/platform/objstore"
	"synapse/internal/platform/outbound"
	"synapse/internal/platform/secrets"
	"synapse/internal/poller"
	"synapse/internal/project"
	"synapse/internal/retention"
	"synapse/internal/routing"
	"synapse/internal/server"
)

const usage = `usage: synapse <command>

commands:
  serve     run the HTTP API (applies pending migrations first)
  migrate   apply pending migrations and exit`

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(logger)

	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	if err := config.LoadDotEnv(".env"); err != nil {
		logger.Error("read .env", "error", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var err error
	switch os.Args[1] {
	case "serve":
		err = serve(ctx, logger)
	case "migrate":
		err = migrate(ctx, logger)
	default:
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		logger.Error("synapse stopped", "error", err)
		os.Exit(1)
	}
}

// migrate needs only the database, so it doesn't require the full config.
func migrate(ctx context.Context, logger *slog.Logger) error {
	url := os.Getenv("SYNAPSE_DATABASE_URL")
	if url == "" {
		return errors.New("SYNAPSE_DATABASE_URL is required")
	}
	pool, err := db.Open(ctx, url)
	if err != nil {
		return err
	}
	defer pool.Close()
	return applyMigrations(ctx, logger, pool)
}

func applyMigrations(ctx context.Context, logger *slog.Logger, pool *pgxpool.Pool) error {
	ms, err := db.LoadMigrations(synapse.Migrations())
	if err != nil {
		return err
	}
	ran, err := db.Migrate(ctx, pool, ms)
	if err != nil {
		return err
	}
	logger.Info("migrations applied", "applied", ran, "total", len(ms))
	return nil
}

func serve(ctx context.Context, logger *slog.Logger) error {
	cfg, err := config.Load(os.Getenv)
	if err != nil {
		return err
	}

	pool, err := db.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := applyMigrations(ctx, logger, pool); err != nil {
		return err
	}

	store, err := objstore.New(cfg.S3)
	if err != nil {
		return err
	}
	// Object storage is only needed for exports. If it is down at startup,
	// keep serving and let /readyz report it rather than refusing to start.
	bucketCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	if err := store.EnsureBucket(bucketCtx); err != nil {
		logger.Warn("object storage not ready", "error", err)
	}
	cancel()

	sealer, err := secrets.NewSealer(cfg.MasterKey)
	if err != nil {
		return err
	}
	projects := project.NewHandler(project.NewStore(pool), cfg.AdminToken)
	connections := connection.NewStore(pool)
	deliveries := delivery.NewRepo(pool)

	ingester := ingest.New(pool)
	client := outbound.NewClient(cfg.BlockPrivateURLs)
	poll := poller.New(poller.NewRepo(pool), ingester, sealer, client, logger, poller.Options{})
	exports := export.NewRepo(pool)

	// Background work stops when ctx is cancelled; in-flight attempts and polls finish first.
	var workers sync.WaitGroup
	defer workers.Wait()
	if cfg.RunWorkers {
		if cfg.DeliveryWorkers > 0 {
			dp := delivery.NewPool(deliveries, connections, sealer, client, logger, delivery.Options{Workers: cfg.DeliveryWorkers})
			workers.Go(func() { dp.Run(ctx) })
		}
		workers.Go(func() { poll.Run(ctx) })
		ew := export.NewWorker(exports, store, logger, export.Options{})
		workers.Go(func() { ew.Run(ctx) })
		rj := retention.New(pool, store, logger, retention.Options{})
		workers.Go(func() { rj.Run(ctx) })
		logger.Info("background workers started", "delivery_workers", cfg.DeliveryWorkers, "poller", true, "exports", true, "retention", true)
	}

	ui, err := dashboard.New(dashboard.Services{
		Projects: project.NewStore(pool), Connections: connections, Monitor: monitor.NewStore(pool),
		Exports: exports, Storage: store,
	}, cfg.AdminToken)
	if err != nil {
		return err
	}

	srv := &http.Server{
		Addr: cfg.HTTPAddr,
		Handler: server.New(logger,
			[]server.Checker{db.Checker{Pool: pool}, store},
			projects,
			connection.NewHandler(connections, sealer, projects.RequireKey),
			routing.NewHandler(routing.NewStore(pool), connections, projects.RequireKey),
			ingest.NewHandler(ingester, connections, sealer, projects.RequireKey),
			delivery.NewHandler(deliveries, projects.RequireKey),
			poller.NewHandler(poll, projects.RequireKey),
			monitor.NewHandler(monitor.NewStore(pool), projects.RequireKey),
			export.NewHandler(exports, store, 0, projects.RequireKey),
			ui,
		),
		ReadHeaderTimeout: 10 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() {
		logger.Info("synapse listening", "addr", cfg.HTTPAddr)
		errCh <- srv.ListenAndServe()
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
	}
	logger.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return srv.Shutdown(shutdownCtx)
}
