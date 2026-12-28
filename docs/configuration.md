# Configuration

Synapse is configured with environment variables. For local development, a `.env` file in the working directory is read too, and variables already set in the environment win. Synapse refuses to start when a required variable is missing or invalid, and lists every problem at once.

## Core

| Variable | Default | Purpose |
|---|---|---|
| `SYNAPSE_HTTP_ADDR` | `:8080` | Listen address |
| `SYNAPSE_DATABASE_URL` | required | Postgres URL (`postgres://…`). Migrations are applied on start. |
| `SYNAPSE_ADMIN_TOKEN` | required | Bearer token for `/v1/admin/*` and the dashboard; at least 32 characters |
| `SYNAPSE_MASTER_KEY` | required | 32 bytes, base64 (`openssl rand -base64 32`). Encrypts connection secrets: keep it safe and don't change it, or stored secrets can't be opened. |

## Object storage

Any S3-compatible server: RustFS (as in the compose file) or MinIO.

| Variable | Default | Purpose |
|---|---|---|
| `SYNAPSE_S3_ENDPOINT` | required | `host:port` Synapse uses to reach the storage, without a scheme |
| `SYNAPSE_S3_ACCESS_KEY` / `SYNAPSE_S3_SECRET_KEY` | required | Credentials |
| `SYNAPSE_S3_BUCKET` | `synapse-artifacts` | Bucket for export files; created on start if missing |
| `SYNAPSE_S3_USE_SSL` | `false` | Use HTTPS |
| `SYNAPSE_S3_PUBLIC_ENDPOINT` | — | `host:port` that download links point at, when clients reach the storage at a different address than Synapse does |
| `SYNAPSE_S3_PUBLIC_USE_SSL` | `false` | Use HTTPS in download links |
| `SYNAPSE_S3_REGION` | `us-east-1` | Signing region. Signing links is local, so Synapse never needs to reach the public address. |

If the storage is down at startup, Synapse starts anyway and reports it on `/readyz`.

## Background work

| Variable | Default | Purpose |
|---|---|---|
| `SYNAPSE_RUN_WORKERS` | `true` | Run the background loops (delivery, polling, exports, retention) in this process |
| `SYNAPSE_DELIVERY_WORKERS` | `4` | Concurrent deliveries; `0` turns delivery off in this process |
| `SYNAPSE_BLOCK_PRIVATE_URLS` | `false` | Refuse outgoing requests to private, loopback and link-local addresses (an SSRF guard) |

Several Synapse processes can share one database. Each piece of work is claimed with a lease, so it's done once even if a process stops mid-way. You can, for example, run API-only processes with `SYNAPSE_RUN_WORKERS=false` next to worker processes.

## Email

The platform email account: one email account that Synapse owns, for projects an admin allows to use it. Optional; see [Sending email](email.md#the-platform-account).

| Variable | Default | Purpose |
|---|---|---|
| `SYNAPSE_PLATFORM_EMAIL_PROVIDER` | — | `resend` |
| `SYNAPSE_PLATFORM_EMAIL_API_KEY` | — | The account's API key (`re_…`). Create it with sending access only. |

Set both or neither. Without them there's no platform account, and every `email_out` connection needs its own API key.

## Dashboard sign-in

Users sign in to the dashboard with a link sent by email ([Users and roles](users.md#signing-in)). The email goes out through the platform email account above. Without these settings, only the admin token can sign in.

| Variable | Default | Purpose |
|---|---|---|
| `SYNAPSE_PUBLIC_URL` | — | Where people reach Synapse, such as `https://synapse.example.com`. Sign-in links point there. When it starts with `https://`, cookies are marked `Secure`. |
| `SYNAPSE_LOGIN_EMAIL_FROM` | — | The sender of sign-in emails, such as `Synapse <login@example.com>`. Its domain must be verified in the platform account. Setting it turns email sign-in on; it needs `SYNAPSE_PUBLIC_URL` and the platform account. |
| `SYNAPSE_TRUST_PROXY_HEADERS` | `false` | Synapse runs behind a reverse proxy: take the client's address from the last `X-Forwarded-For` entry. Sign-in requests are limited per address, so behind a proxy without this, everyone shares one limit. Turn it on only if the proxy sets that header; otherwise clients could pick their own address. |
