# Synapse

**Connect. Process. Understand.**

Synapse is a central integration platform. An application connects once (webhook, HTTP push, or Synapse polling its API), and Synapse handles ingestion, routing, retries, monitoring, reports and artifact storage for it.

**Documentation: https://farhan-hilmy.github.io/Synapse/** (the same pages are in [`docs/`](docs/); preview them with `make docs`).

The design is in [ARCHITECTURE.md](ARCHITECTURE.md). The API reference is [api/openapi.yaml](api/openapi.yaml) (OpenAPI 3.1), also served at `GET /v1/openapi.yaml`.

## Status

Early MVP. What works today:

- `synapse serve`: HTTP server with `GET /healthz` (liveness) and `GET /readyz` (checks Postgres and object storage).
- `synapse migrate`: applies the embedded SQL migrations. `serve` also applies them on start.
- `synapse mcp`: an MCP server over stdio, so AI agents such as Claude Code can check on a project (and, with `--allow-writes`, retry deliveries, poll and request exports). See [Use with AI agents](docs/ai-agents.md).
- Admin API (`/v1/admin/projects`, API keys) with the admin token, and `GET /v1/project` with a project API key.
- Connections and routes (`/v1/connections`, `/v1/routes`), event ingest (`POST /v1/events`, `POST /v1/hooks/{id}`), delivery workers with retries (`POST /v1/deliveries/{id}/retry`), polling of `poll_http` connections (`POST /v1/connections/{id}/poll` to poll now), monitoring (`GET /v1/events`, `GET /v1/events/{id}`, `GET /v1/connections/{id}/health`, `GET /v1/reports/summary`), CSV/JSON exports stored in object storage (`/v1/exports`, with presigned or streamed downloads), a dashboard at `/ui` (users sign in with an emailed link and see their own projects; the admin token sees all), and an hourly retention job that deletes finished events, logs and exports older than each project's `retention_days` (default 30, set with `PATCH /v1/admin/projects/{id}`).

```sh
curl -H "Authorization: Bearer $SYNAPSE_ADMIN_TOKEN" -X POST localhost:8080/v1/admin/projects -d '{"slug":"entropy","name":"Entropy"}'
curl -H "Authorization: Bearer $SYNAPSE_ADMIN_TOKEN" -X POST localhost:8080/v1/admin/projects/<id>/api-keys -d '{"name":"poller"}'
curl -H "Authorization: Bearer <token>" localhost:8080/v1/project
```

## Requirements

- Go 1.26+
- Podman or Docker, for the local Postgres and RustFS

## Run locally

```sh
podman compose -f deploy/compose.yaml up -d   # Postgres on :55432, RustFS on :59000 (console :59001)
cp .env.example .env                          # read automatically; real environment variables win
go run ./cmd/synapse serve                    # http://localhost:8080/readyz
```

Object storage can be any S3-compatible server: the compose file runs RustFS, and MinIO works with the same `SYNAPSE_S3_*` settings.

> **Podman on WSL:** if `localhost:55432` refuses connections while the containers are running, WSL isn't forwarding ports to Windows. Use the Podman VM's IP instead (`wsl -d podman-machine-default -- ip -4 addr show eth0`) in `.env`.

## Run in a container

The `Dockerfile` builds one static binary on a distroless base, running as a non-root user (about 20 MB). To run everything, Synapse included:

```sh
podman compose -f deploy/compose.yaml --profile app up -d --build   # Synapse on :8080
```

The `app` profile uses the development admin token and master key from `.env.example`. Set `SYNAPSE_ADMIN_TOKEN` and `SYNAPSE_MASTER_KEY` in your environment to override them. Download links are signed for `localhost:59000`, the port RustFS publishes on the host, so they work from outside compose (on Podman with WSL, set `SYNAPSE_S3_PUBLIC_ENDPOINT` to the Podman VM's IP and port).

## Continuous integration

`.github/workflows/ci.yml` runs on every push to `main` and on every pull request. It has three jobs:
- **Lint and unit tests:** `gofmt`, `go vet` (including the `integration` and `e2e` tags) and the unit tests with `-race`.
- **Integration tests:** run against Postgres 16 and RustFS service containers.
- **Container image:** builds the image and checks that it refuses to start without configuration.

## Configuration

| Variable | Default | Purpose |
|---|---|---|
| `SYNAPSE_HTTP_ADDR` | `:8080` | Listen address |
| `SYNAPSE_DATABASE_URL` | required | Postgres URL (`postgres://…`) |
| `SYNAPSE_ADMIN_TOKEN` | required | Bearer token for `/v1/admin/*`; at least 32 characters |
| `SYNAPSE_MASTER_KEY` | required | 32 bytes, base64 (`openssl rand -base64 32`); seals connection secrets |
| `SYNAPSE_S3_ENDPOINT` | required | `host:port` of the S3-compatible storage, without a scheme |
| `SYNAPSE_S3_ACCESS_KEY` / `SYNAPSE_S3_SECRET_KEY` | required | Storage credentials |
| `SYNAPSE_S3_BUCKET` | `synapse-artifacts` | Bucket for artifacts; created on start if missing |
| `SYNAPSE_S3_USE_SSL` | `false` | Use HTTPS for the storage |
| `SYNAPSE_S3_PUBLIC_ENDPOINT` | — | `host:port` clients use for download links, if different from `SYNAPSE_S3_ENDPOINT` |
| `SYNAPSE_S3_PUBLIC_USE_SSL` | `false` | Use HTTPS in download links |
| `SYNAPSE_S3_REGION` | `us-east-1` | Signing region |
| `SYNAPSE_RUN_WORKERS` | `true` | Run the background loops (delivery, polling) in this process |
| `SYNAPSE_DELIVERY_WORKERS` | `4` | Concurrent deliveries in this process; `0` turns delivery off here |
| `SYNAPSE_BLOCK_PRIVATE_URLS` | `false` | Refuse outgoing requests to private addresses (SSRF guard); keep `false` for local destinations such as Entropy |
| `SYNAPSE_PLATFORM_EMAIL_PROVIDER` / `SYNAPSE_PLATFORM_EMAIL_API_KEY` | — | Optional platform email account (`resend`, `re_…`) for projects an admin allows; set both or neither |

Synapse refuses to start when a required variable is missing or invalid, and lists every problem at once.

## Tests

```sh
go test ./...                                 # unit tests
SYNAPSE_TEST_DATABASE_URL='postgres://synapse:synapse@localhost:55432/synapse?sslmode=disable' \
SYNAPSE_TEST_S3_ENDPOINT=localhost:59000 SYNAPSE_TEST_S3_ACCESS_KEY=synapse SYNAPSE_TEST_S3_SECRET_KEY=synapse-secret \
  go test -tags integration ./...             # also runs tests against the compose Postgres and RustFS
```

Integration tests that need object storage skip themselves when `SYNAPSE_TEST_S3_ENDPOINT` is not set.

`make test` and `make test-integration` do the same where `make` is available.
