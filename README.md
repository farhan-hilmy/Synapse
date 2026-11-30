# Synapse

**Connect. Process. Understand.**

Synapse is a central integration platform. An application connects once (webhook, HTTP push, or Synapse polling its API), and Synapse handles ingestion, routing, retries, monitoring, reports and artifact storage for it.

The design is in [ARCHITECTURE.md](ARCHITECTURE.md).

## Status

Early MVP. What works today:

- `synapse serve`: HTTP server with `GET /healthz` (liveness) and `GET /readyz` (checks Postgres and object storage).
- `synapse migrate`: applies the embedded SQL migrations. `serve` also applies them on start.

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

## Configuration

| Variable | Default | Purpose |
|---|---|---|
| `SYNAPSE_HTTP_ADDR` | `:8080` | Listen address |
| `SYNAPSE_DATABASE_URL` | required | Postgres URL (`postgres://…`) |
| `SYNAPSE_S3_ENDPOINT` | required | `host:port` of the S3-compatible storage, without a scheme |
| `SYNAPSE_S3_ACCESS_KEY` / `SYNAPSE_S3_SECRET_KEY` | required | Storage credentials |
| `SYNAPSE_S3_BUCKET` | `synapse-artifacts` | Bucket for artifacts; created on start if missing |
| `SYNAPSE_S3_USE_SSL` | `false` | Use HTTPS for the storage |

Synapse refuses to start when a required variable is missing or invalid, and lists every problem at once.

## Tests

```sh
go test ./...                                 # unit tests
SYNAPSE_TEST_DATABASE_URL='postgres://synapse:synapse@localhost:55432/synapse?sslmode=disable' \
  go test -tags integration ./...             # also runs tests against the compose Postgres
```

`make test` and `make test-integration` do the same where `make` is available.
