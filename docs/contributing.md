# Contributing

The code is at [github.com/farhan-hilmy/Synapse](https://github.com/farhan-hilmy/Synapse). The design, and why it's built the way it is, is in [ARCHITECTURE.md](https://github.com/farhan-hilmy/Synapse/blob/main/ARCHITECTURE.md).

## Layout

```
cmd/synapse/         serve | migrate; app wiring (newApp)
internal/
  project/           projects, API keys, authentication
  connection/        connections, per-kind config, sealed secrets
  routing/  filter/  routes and the filter evaluator
  ingest/            POST /v1/events, webhooks
  delivery/          delivery workers, retries, manual retry
  poller/            poll_http scheduler and pagination
  monitor/           event list and timeline, health, summary
  export/            export jobs and downloads
  retention/         the retention job
  dashboard/         the read-only /ui
  platform/          config, db, httpx, objstore, outbound, secrets
migrations/          SQL migrations, embedded in the binary
api/openapi.yaml     the API spec, embedded and served
examples/            Entropy and GitHub
```

## Tests

```sh
go test ./...                                                     # unit tests
podman compose -f deploy/compose.yaml up -d                       # Postgres and RustFS
SYNAPSE_TEST_DATABASE_URL='postgres://synapse:synapse@localhost:55432/synapse?sslmode=disable' \
SYNAPSE_TEST_S3_ENDPOINT=localhost:59000 SYNAPSE_TEST_S3_ACCESS_KEY=synapse SYNAPSE_TEST_S3_SECRET_KEY=synapse-secret \
  go test -tags integration ./...                                 # plus integration tests
```

Integration tests share one database, so don't run another Synapse with background workers against it at the same time. Its workers would pick up the tests' work.

## Continuous integration

Every pull request runs:
- `gofmt`, `go vet` (with the `integration` and `e2e` tags) and the unit tests with `-race`;
- a Redocly lint of the API spec;
- the integration tests against Postgres 16 and RustFS;
- an image build.

The docs site builds with `mkdocs build --strict`, so broken links fail.

## The docs

These pages live in [`docs/`](https://github.com/farhan-hilmy/Synapse/tree/main/docs) and are published from `main`. Preview them with:

```sh
make docs    # generates the API reference, then serves the site on http://127.0.0.1:8000
```

The API reference page is generated from `api/openapi.yaml`; change the spec, not the page.
