# Getting started

This runs Synapse on your machine, creates a project, and sends an event through to a destination.

## Requirements

- Go 1.26 or newer
- Podman or Docker, for Postgres and RustFS (S3-compatible storage)

## 1. Start Synapse

```sh
git clone https://github.com/farhan-hilmy/Synapse.git && cd Synapse
podman compose -f deploy/compose.yaml up -d   # Postgres on :55432, RustFS on :59000
cp .env.example .env                          # development settings, read automatically
go run ./cmd/synapse serve                    # listens on :8080
```

Check that it's ready:

```sh
curl localhost:8080/readyz
# {"checks":{"object_storage":"ok","postgres":"ok"},"status":"ready"}
```

!!! note "Podman on WSL"
    If `localhost:55432` refuses connections while the containers are running, WSL isn't forwarding
    ports to Windows. Use the Podman VM's address instead (`wsl -d podman-machine-default -- ip -4 addr show eth0`)
    in `.env`.

To run Synapse itself in a container too, see [Running Synapse](operations.md#in-a-container).

## 2. Create a project and an API key

Admin calls use the admin token (`SYNAPSE_ADMIN_TOKEN` in `.env`).

```sh
ADMIN="Authorization: Bearer dev-admin-token-change-me-0123456789"
curl -H "$ADMIN" -X POST localhost:8080/v1/admin/projects -d '{"slug":"demo","name":"Demo"}'
# {"id":"<project id>", "slug":"demo", ...}
curl -H "$ADMIN" -X POST localhost:8080/v1/admin/projects/<project id>/api-keys -d '{"name":"demo"}'
# {"token":"syn_…", ...}   ← shown only once
```

Everything else uses the project's API key:

```sh
KEY="Authorization: Bearer syn_…"
curl -H "$KEY" localhost:8080/v1/project
```

## 3. Add a destination and a route

A destination is an `http_out` connection. A route says which events go there. This sends every event to a test endpoint:

```sh
curl -H "$KEY" -X POST localhost:8080/v1/connections -d '{
  "name": "test-destination", "kind": "http_out",
  "config": {"url": "https://example.com/hook"}
}'
# {"id":"<connection id>", ...}

curl -H "$KEY" -X POST localhost:8080/v1/routes -d '{
  "name": "everything", "destination_connection_id": "<connection id>"
}'
```

## 4. Send an event and follow it

```sh
curl -H "$KEY" -H "Idempotency-Key: order-42" -X POST localhost:8080/v1/events \
  -d '{"type": "app.order.created", "payload": {"order_id": 42}}'
# {"event_id":"<event id>","status":"pending","duplicate":false}

curl -H "$KEY" localhost:8080/v1/events/<event id>
```

The timeline shows the delivery to `test-destination` and every attempt, with its HTTP status. Sending the same `Idempotency-Key` again returns the same event with `"duplicate": true`.

## 5. Look around

- The dashboard is at [localhost:8080/ui](http://localhost:8080/ui); sign in with the admin token.
- The API spec is at `localhost:8080/v1/openapi.yaml`, and in the [API reference](api.md).
- To let an AI agent such as Claude Code look at the project, see [Use with AI agents](ai-agents.md).

Next, read [Concepts](concepts.md), then [Connections](connections.md) to connect a real application.
