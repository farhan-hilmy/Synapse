# Running Synapse

## Commands

```sh
synapse serve     # the HTTP API, dashboard and background work; applies pending migrations first
synapse migrate   # apply pending migrations and exit (needs only SYNAPSE_DATABASE_URL)
synapse mcp       # an MCP server over stdio for AI agents (needs SYNAPSE_URL and SYNAPSE_API_KEY)
```

`synapse mcp` is described in [Use with AI agents](ai-agents.md).

`GET /healthz` answers while the process is alive. `GET /readyz` also checks Postgres and object storage, and answers `503` naming whichever is down.

## In a container

The `Dockerfile` builds one static binary on a distroless base that runs as a non-root user. The image is about 20 MB.

```sh
podman build -t synapse .
podman run --env-file .env -p 8080:8080 synapse
```

To run Synapse together with Postgres and RustFS:

```sh
podman compose -f deploy/compose.yaml --profile app up -d --build   # Synapse on :8080
```

The `app` profile uses the development admin token and master key from `.env.example`, which are public. Set `SYNAPSE_ADMIN_TOKEN` and `SYNAPSE_MASTER_KEY` in your environment for anything but local development. Download links are signed for `localhost:59000`, the port RustFS publishes on the host.

## Retention

Each project keeps data for `retention_days`: 30 by default, 1 to 365 allowed.

```sh
curl -H "$ADMIN" -X PATCH localhost:8080/v1/admin/projects/<project id> -d '{"retention_days": 7}'
```

An hourly job (and one at startup) deletes, for each project:
- finished events (`delivered`, `failed`, `no_route`) older than that, with their deliveries and attempts;
- old poll runs;
- finished exports with their files.

A `pending` event is never deleted, however old it is. If an export's file can't be deleted, the export is kept and tried again next time. Only one process runs the job at a time.

## Security checklist

- Use a long random `SYNAPSE_ADMIN_TOKEN`, and keep `SYNAPSE_MASTER_KEY` secret and stable.
- Keep the admin API (`/v1/admin/*`) and the dashboard (`/ui`) private. If webhooks come from the internet, expose only `POST /v1/hooks/{id}`.
- API keys are stored only as hashes and shown once. Revoke a key with `DELETE /v1/admin/projects/{id}/api-keys/{key_id}`.
- When someone leaves, disable their user (`PATCH /v1/admin/users/{id}` with `{"disabled": true}`, see [Users and roles](users.md)) and revoke any API keys they knew.
- Turn on `SYNAPSE_BLOCK_PRIVATE_URLS` unless a source or destination must be on a private address.
- Destinations should verify `Synapse-Signature` ([how](delivery.md#verifying-a-delivery)).
