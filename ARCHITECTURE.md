# Synapse — Architecture

> **Synapse — Connect. Process. Understand.**

## 1. Purpose

Synapse is a central integration platform. An application connects to it once, through a webhook, an HTTP push or Synapse polling the application's API. From then on, Synapse handles ingestion, routing, retries, monitoring, reporting and artifact storage for it. The application doesn't write a producer, a consumer, a retry loop or a log store of its own.

The MVP has to prove one thing. **Entropy** (the chaos-testing tool) hands its run results to Synapse **without any code change to Entropy**. It can then get back processing status, failure details, reports and downloadable artifacts.

## 2. Key decisions

| # | Decision | Why | What would reverse it |
|---|---|---|---|
| D1 | **Modular monolith, one Go binary** (`synapse serve` runs the API, workers and dashboard) | Required by the brief; simplest to run and debug | Different scaling needs for ingest and workers. Workers can already be turned off with a flag. |
| D2 | **Postgres is both the store and the queue** (`FOR UPDATE SKIP LOCKED`). No RabbitMQ in the MVP. | The event and its deliveries are written in **one transaction**, so status is never half-written. That's what makes end-to-end tracking reliable. One less system to run. | Sustained load above roughly 1k events/s, or a need to fan out to external consumers. The queue sits behind a Go interface, so RabbitMQ can be added later. |
| D3 | **Fan out when the event is ingested**: matching routes create `deliveries` in the ingest transaction | An event's work is known and recorded the moment it is accepted | Route changes don't apply to events already ingested, which is acceptable. |
| D4 | **At-least-once delivery** | Exactly-once over HTTP isn't achievable. Receivers deduplicate on the `Synapse-Event-Id` header. | — |
| D5 | **Logical separation with Postgres schemas** `core`, `msg`, `ops`, `report` | Covers "separate logs, messages and reports" without running several databases | Retention or compliance rules may later need separate databases. |
| D6 | **Dashboard is server-rendered** (`html/template` + `embed`, no JS build), with only role-checked actions (retry, export, members, API keys) | Enough to inspect activity and act on it. Configuration goes through the API. | Users need to manage configuration from the UI. |
| D7 | **Standard library `net/http`** (Go 1.22+ routing patterns), `pgx/v5`, `minio-go/v7`, SQL migrations embedded in the binary | Few dependencies; the same style as Entropy | — |

## 3. Concepts

```
                ┌──────────────── Project (isolation boundary, API keys) ────────────────┐
                │                                                                        │
 webhook_in ──► │                                                                        │
 POST /events ─►│  Event ──(routes: source + type + filter)──► Delivery ──► http_out     │──► destination
 poll_http ───► │    │                                            │                      │
 (Synapse pulls)│    └─ stored in msg.events                      └─ attempts in ops.*   │
                │                                                                        │
                │  Export ──► Artifact (MinIO/RustFS)   Reports = queries over msg + ops │
                └────────────────────────────────────────────────────────────────────────┘
```

- **Project**: an isolation boundary. Every row has a `project_id`, and every API call is scoped to the project of its API key.
- **Connection**: a configured endpoint of an outside application. There are four kinds:
  - `webhook_in`: the application POSTs to Synapse, authenticated with an HMAC signature or a token.
  - `poll_http`: Synapse polls the application's REST API. This is for applications that can't send webhooks, such as Entropy.
  - `http_out`: a destination Synapse delivers events to, with signed requests.
  - `email_out`: a destination that sends `email.send` events as email, through a provider (Resend).
- **Event**: one fact that was received. It is immutable, has a `type` and a JSON `payload`, and is deduplicated by its idempotency key.
- **Route**: a rule of the form (source connection?, event type?, filter) → destination connection, with its own retry policy.
- **Delivery**: one event going to one destination. It has a status, an attempt count and the time of the next attempt.
- **Export / Artifact**: an asynchronous report job and the file it produces in object storage.

Events sent directly through `POST /v1/events` have no source connection. They behave like a built-in `api` source.

## 4. Module layout

```
cmd/synapse/main.go                 serve | migrate | mcp
internal/
  project/      projects, API keys, auth middleware (project from key)
  user/         users and project memberships (owner, editor, viewer)
  access/       the permission table: what each role may do (one place, asked by every module)
  audit/        the audit log: who acts (in the request context), Record, reading and GET /v1/admin/audit
  login/        email link sign-in, user sessions and project invitations for the dashboard
  connection/   CRUD, per-kind config validation, sealed secrets
  ingest/       POST /v1/events, POST /v1/hooks/{id}; event + deliveries in one transaction
  poller/       poll_http scheduler: list → ready filter → detail → ingest
  filter/       filter evaluator (§7.4), shared by routes and the poller's ready check
  routing/      route CRUD and matching
  delivery/     worker pool, http_out client, signing, backoff, lease reaper, manual retry
  monitor/      event timeline, connection health, summary report
  export/       export jobs, CSV/JSON writers, artifact upload, download
  dashboard/    HTML pages; per-user project access and role-checked actions
  email/        the email.send format, its validation, and providers (Resend)
  client/       Go client for the project API (used by mcpserver)
  mcpserver/    MCP tools over the project API; no database access, only HTTP
  platform/     db (pgx + migrations), crypto (AES-GCM, HMAC), objstore (minio-go), httpx (errors, JSON, pagination), config
migrations/     0001_init.sql, ...
deploy/         compose.yaml (postgres + minio) for local dev
examples/entropy/  setup script + demo receiver
```

Each module owns its tables and exposes a Go interface. Other modules call that interface and never touch its tables directly. The one exception is `ingest`, which writes `msg.events` and `msg.deliveries` in the same transaction, through `delivery`'s repository function that takes a `pgx.Tx`.

## 5. Database schema

PostgreSQL 16. IDs are UUIDv7, which sort by time and make good cursors. Every timestamp is `timestamptz`, in UTC.

```sql
CREATE SCHEMA core;    -- configuration
CREATE SCHEMA msg;     -- messages: events and their deliveries
CREATE SCHEMA ops;     -- operational logs: attempts, polls
CREATE SCHEMA report;  -- exports and artifacts

-- ───────────── core ─────────────
CREATE TABLE core.projects (
  id          uuid PRIMARY KEY,
  slug        text NOT NULL UNIQUE CHECK (slug ~ '^[a-z0-9][a-z0-9-]{1,62}$'),
  name        text NOT NULL,
  created_at  timestamptz NOT NULL DEFAULT now(),
  retention_days int NOT NULL DEFAULT 30 CHECK (retention_days BETWEEN 1 AND 365),
  platform_email  boolean NOT NULL DEFAULT false,  -- may use the platform email account (§7.5)
  allowed_senders text[]  NOT NULL DEFAULT '{}'    -- addresses or domains every email's from must match
);

CREATE TABLE core.api_keys (
  id           uuid PRIMARY KEY,
  project_id   uuid NOT NULL REFERENCES core.projects(id) ON DELETE CASCADE,
  name         text NOT NULL,
  prefix       text NOT NULL,                 -- "syn_ab12cd34", shown in lists
  token_hash   bytea NOT NULL UNIQUE,         -- sha256(token); the token is shown once
  created_at   timestamptz NOT NULL DEFAULT now(),
  last_used_at timestamptz,
  revoked_at   timestamptz,
  created_by   uuid REFERENCES core.users(id) ON DELETE SET NULL  -- who made it in the dashboard; NULL: the admin token
);

CREATE TABLE core.users (                    -- people who log in to the dashboard
  id             uuid PRIMARY KEY,
  email          text NOT NULL UNIQUE,        -- lowercase; how they log in, can't change
  name           text NOT NULL DEFAULT '',
  platform_admin boolean NOT NULL DEFAULT false,
  created_at     timestamptz NOT NULL DEFAULT now(),
  disabled_at    timestamptz                  -- disabled users keep their memberships but can't log in
);

CREATE TABLE core.memberships (
  project_id uuid NOT NULL REFERENCES core.projects(id) ON DELETE CASCADE,
  user_id    uuid NOT NULL REFERENCES core.users(id) ON DELETE CASCADE,
  role       text NOT NULL CHECK (role IN ('owner','editor','viewer')),
  created_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (project_id, user_id)
);  -- a project keeps at least one owner: changes lock the project row and refuse to remove the last

CREATE TABLE core.invitations (               -- an owner invites someone by email (§9)
  id           uuid PRIMARY KEY,
  project_id   uuid NOT NULL REFERENCES core.projects(id) ON DELETE CASCADE,
  user_id      uuid NOT NULL REFERENCES core.users(id) ON DELETE CASCADE,  -- created on invite if needed
  role         text NOT NULL CHECK (role IN ('owner','editor','viewer')),
  invited_by   uuid REFERENCES core.users(id) ON DELETE SET NULL,          -- NULL: the admin token
  token_hash   bytea NOT NULL UNIQUE,         -- sha256 of the emailed token
  created_at   timestamptz NOT NULL DEFAULT now(),
  expires_at   timestamptz NOT NULL,          -- 7 days
  accepted_at  timestamptz,
  cancelled_at timestamptz
);

CREATE TABLE core.audit_log (                 -- who did what (§10); append-only, kept 365 days
  id            uuid PRIMARY KEY,
  at            timestamptz NOT NULL DEFAULT now(),
  actor_kind    text NOT NULL,                -- user, admin, api_key, anonymous, system
  actor_user_id uuid,                         -- no foreign keys: entries outlive what they mention
  actor_label   text NOT NULL DEFAULT '',     -- a user's email, a key's prefix
  ip            text NOT NULL DEFAULT '',
  project_id    uuid,
  action        text NOT NULL,                -- e.g. member.role_changed
  target_type   text NOT NULL DEFAULT '',
  target_id     text NOT NULL DEFAULT '',
  target_label  text NOT NULL DEFAULT '',
  details       jsonb NOT NULL DEFAULT '{}'   -- what changed; never secrets, tokens or email contents
);  -- a trigger refuses UPDATE, TRUNCATE, and DELETE of entries younger than 365 days

CREATE TABLE core.connections (
  id                uuid PRIMARY KEY,
  project_id        uuid NOT NULL REFERENCES core.projects(id) ON DELETE CASCADE,
  name              text NOT NULL,
  kind              text NOT NULL CHECK (kind IN ('webhook_in','poll_http','http_out')),
  config            jsonb NOT NULL,           -- non-secret settings, validated per kind (§7)
  secret            bytea,                    -- AES-256-GCM sealed JSON; write-only via API
  enabled           boolean NOT NULL DEFAULT true,
  next_poll_at      timestamptz,              -- poll_http only
  poll_locked_until timestamptz,              -- poll_http only (lease)
  created_at        timestamptz NOT NULL DEFAULT now(),
  updated_at        timestamptz NOT NULL DEFAULT now(),
  UNIQUE (project_id, name),
  UNIQUE (project_id, id)                     -- target of the routes' project-scoped foreign keys
);
CREATE INDEX connections_poll_due ON core.connections (next_poll_at)
  WHERE kind = 'poll_http' AND enabled;

CREATE TABLE core.routes (
  id                        uuid PRIMARY KEY,
  project_id                uuid NOT NULL REFERENCES core.projects(id) ON DELETE CASCADE,
  name                      text NOT NULL,
  source_connection_id      uuid,                    -- NULL = any source; kind webhook_in or poll_http
  event_type                text,                    -- NULL = any type
  filter                    jsonb NOT NULL DEFAULT '[]', -- §7.4
  destination_connection_id uuid NOT NULL,           -- kind http_out
  max_attempts              int NOT NULL DEFAULT 5 CHECK (max_attempts BETWEEN 1 AND 20),
  enabled                   boolean NOT NULL DEFAULT true,
  created_at                timestamptz NOT NULL DEFAULT now(),
  updated_at                timestamptz NOT NULL DEFAULT now(),
  UNIQUE (project_id, name),
  -- Composite keys: a route can never point at another project's connection.
  FOREIGN KEY (project_id, source_connection_id)
    REFERENCES core.connections (project_id, id) ON DELETE CASCADE,
  FOREIGN KEY (project_id, destination_connection_id)
    REFERENCES core.connections (project_id, id) ON DELETE RESTRICT
);

-- ───────────── msg ─────────────
CREATE TABLE msg.events (
  id                   uuid PRIMARY KEY,
  project_id           uuid NOT NULL REFERENCES core.projects(id) ON DELETE CASCADE,
  source_connection_id uuid REFERENCES core.connections(id) ON DELETE SET NULL, -- NULL = direct API
  type                 text NOT NULL,
  idempotency_key      text NOT NULL,          -- defaults to the event id when the caller sends none
  payload              jsonb NOT NULL,         -- at most 1 MiB
  status               text NOT NULL CHECK (status IN ('no_route','pending','delivered','failed')),
  received_at          timestamptz NOT NULL DEFAULT now(),
  completed_at         timestamptz,            -- when the last delivery reached a terminal state
  UNIQUE (project_id, idempotency_key)
);
CREATE INDEX events_project_time ON msg.events (project_id, received_at DESC, id DESC);
CREATE INDEX events_project_type ON msg.events (project_id, type, received_at DESC);
CREATE INDEX events_project_status ON msg.events (project_id, status, received_at DESC);

CREATE TABLE msg.deliveries (
  id                        uuid PRIMARY KEY,
  project_id                uuid NOT NULL,
  event_id                  uuid NOT NULL REFERENCES msg.events(id) ON DELETE CASCADE,
  -- History outlives configuration: deleting a route or destination clears the
  -- reference, and route_name keeps the name the route had when the event arrived.
  route_id                  uuid REFERENCES core.routes(id) ON DELETE SET NULL,
  route_name                text NOT NULL,
  destination_connection_id uuid REFERENCES core.connections(id) ON DELETE SET NULL,
  status                    text NOT NULL CHECK (status IN ('pending','in_progress','succeeded','dead')),
  attempts                  int NOT NULL DEFAULT 0,
  max_attempts              int NOT NULL,
  next_attempt_at           timestamptz NOT NULL DEFAULT now(),
  locked_until              timestamptz,
  last_error                text,
  created_at                timestamptz NOT NULL DEFAULT now(),
  completed_at              timestamptz,
  UNIQUE (event_id, route_id)
);
CREATE INDEX deliveries_due ON msg.deliveries (next_attempt_at) WHERE status = 'pending';
CREATE INDEX deliveries_lease ON msg.deliveries (locked_until) WHERE status = 'in_progress';

-- ───────────── ops ─────────────
CREATE TABLE ops.delivery_attempts (
  id               bigserial PRIMARY KEY,
  project_id       uuid NOT NULL,
  delivery_id      uuid NOT NULL REFERENCES msg.deliveries(id) ON DELETE CASCADE,
  attempt          int NOT NULL,
  started_at       timestamptz NOT NULL,
  duration_ms      int NOT NULL,
  http_status      int,
  outcome          text NOT NULL CHECK (outcome IN ('success','retryable_error','permanent_error')),
  error            text,                      -- e.g. "HTTP 503: upstream unavailable", "dial tcp: timeout"
  response_excerpt text                       -- first 2 KiB of the response body
);
CREATE INDEX delivery_attempts_delivery ON ops.delivery_attempts (delivery_id, attempt);

CREATE TABLE ops.poll_runs (
  id            bigserial PRIMARY KEY,
  project_id    uuid NOT NULL,
  connection_id uuid NOT NULL REFERENCES core.connections(id) ON DELETE CASCADE,
  started_at    timestamptz NOT NULL,
  duration_ms   int NOT NULL,
  items_seen    int NOT NULL DEFAULT 0,       -- items in the list response
  trigger       text NOT NULL CHECK (trigger IN ('schedule','manual')),
  items_ready   int NOT NULL DEFAULT 0,       -- items that passed the ready filter
  items_new     int NOT NULL DEFAULT 0,       -- items that became new events (the rest were duplicates)
  error         text
);
CREATE INDEX poll_runs_connection ON ops.poll_runs (connection_id, started_at DESC);

-- ───────────── report ─────────────
CREATE TABLE report.exports (
  id           uuid PRIMARY KEY,
  project_id   uuid NOT NULL REFERENCES core.projects(id) ON DELETE CASCADE,
  format       text NOT NULL CHECK (format IN ('csv','json')),
  query        jsonb NOT NULL,                -- {type?, status?, source_connection_id?, from?, to?}
  fields       jsonb NOT NULL DEFAULT '[]',   -- CSV columns from payload paths, e.g. ["payload.verdict"]
  status       text NOT NULL CHECK (status IN ('queued','running','succeeded','failed')),
  error        text,                          -- readable reason when status = failed
  row_count    int,
  attempts     int NOT NULL DEFAULT 0,
  locked_until timestamptz,
  requested_at timestamptz NOT NULL DEFAULT now(),
  started_at   timestamptz,
  finished_at  timestamptz
);
CREATE INDEX exports_queued ON report.exports (requested_at) WHERE status = 'queued';

CREATE TABLE report.artifacts (
  id           uuid PRIMARY KEY,
  project_id   uuid NOT NULL REFERENCES core.projects(id) ON DELETE CASCADE,
  export_id    uuid NOT NULL UNIQUE REFERENCES report.exports(id) ON DELETE CASCADE,
  object_key   text NOT NULL,                 -- projects/{project_id}/exports/{export_id}.{ext}
  content_type text NOT NULL,
  size_bytes   bigint NOT NULL,
  sha256       text NOT NULL,
  created_at   timestamptz NOT NULL DEFAULT now()
);
```

### State machines

```
event:     no_route                         (no route matched at ingest — terminal)
           pending ──► delivered            (every delivery succeeded)
                   └─► failed               (all deliveries terminal, ≥1 dead)
           (a manual retry moves a failed event back to pending)

delivery:  pending ──claim──► in_progress ──2xx──────────────► succeeded
              ▲                   │──retryable, attempts < max──► pending (next_attempt_at = now + backoff)
              │                   │──permanent, or attempts = max─► dead
              └──── lease expired (worker crashed) ───┘
           dead ──POST /v1/deliveries/{id}/retry──► pending (attempt budget reset)

export:    queued ──► running ──► succeeded | failed   (up to 3 tries for infrastructure errors)
```

The event's `status` and `completed_at` are recalculated in the same transaction that moves a delivery to a terminal state.

## 6. Processing

All loops run as goroutines inside `synapse serve`. Each one claims work with a **lease** (`locked_until`), so several instances can run safely and a crashed worker's work is picked up again.

| Loop | Interval | Claims with |
|---|---|---|
| Delivery workers (`SYNAPSE_DELIVERY_WORKERS`, default 4) | every 1 s when idle | `UPDATE msg.deliveries SET status='in_progress', attempts=attempts+1, locked_until=now()+'90s' WHERE id IN (SELECT id … WHERE status='pending' AND next_attempt_at<=now() ORDER BY next_attempt_at LIMIT 1 FOR UPDATE SKIP LOCKED) RETURNING …`. The 90 s lease outlasts the longest destination timeout (60 s). |
| Lease reaper | every 15 s | records an expired `in_progress` delivery as a failed attempt ("lease expired"), then retries it, or marks it `dead` if that was its last attempt |

A worker only records an attempt while it still holds the lease (`status = 'in_progress' AND attempts = <its attempt>`). If the reaper got there first, the late result is discarded. Every transition that ends a delivery locks the event row and recalculates the event's status in the same transaction. Without the lock, two deliveries of one event finishing at once could each see the other as unfinished and leave the event `pending` forever.
| Poll scheduler | every 1 s | claims `poll_http` connections with `next_poll_at <= now()`, sets the next `next_poll_at` |
| Export worker | every 2 s | claims `queued` exports |
| Retention job | every hour | deletes data past each project's `retention_days` (below) |

**Retention.** One instance at a time runs the job, under a Postgres advisory lock. It deletes in batches of 1000 rows, so no statement holds locks for long:
- **Events:** finished events (`delivered`, `failed` or `no_route`) received before the cutoff are deleted, with their deliveries and attempts. A `pending` event is never deleted, however old it is, because it still has work to do.
- **Poll runs:** those started before the cutoff are deleted.
- **Exports:** finished exports (`succeeded` or `failed`) requested before the cutoff are deleted. The file in object storage goes first. If the file can't be deleted, the export row is kept, so the file isn't orphaned, and the next run tries again.
- **Audit log:** entries older than 365 days, whatever the project's retention. The table refuses to delete younger ones.
- **Logging:** each run logs what it deleted.

**Ingest transaction**
1. Validate: `type` matches `^[a-z0-9][a-z0-9._-]{0,127}$`, the payload is a JSON object of at most 1 MiB.
2. `INSERT … ON CONFLICT (project_id, idempotency_key) DO NOTHING RETURNING id`. On conflict, return the existing event with `duplicate: true`.
3. Evaluate the project's enabled routes. Insert one `delivery` per match. Set the event status to `pending`, or to `no_route` when nothing matched.
4. Commit, then respond.

**Delivery attempt**
- `http_out`: `POST` to the destination URL with the [envelope](#delivery-envelope-what-a-destination-receives). The default timeout is 10 s. `email_out`: send the email through the provider (§7.5).
- Outcomes:
  - `2xx` → `success`.
  - `408`, `429`, `5xx`, network errors and timeouts → `retryable_error`.
  - Other `4xx`, and `3xx` (redirects are never followed) → `permanent_error`, which goes straight to `dead`.
  - A deleted destination is a `permanent_error`. A disabled destination is a `retryable_error`, so its deliveries use up their attempts while it's off.
  - With `SYNAPSE_BLOCK_PRIVATE_URLS=true`, connecting to a private, loopback or link-local address fails. The check runs on the resolved IP when connecting.
- Backoff before attempt *n + 1* is `min(10s · 2^(n−1), 1h)` with ±20 % jitter. With the default `max_attempts = 5`, retries come after about 10 s, 20 s, 40 s and 80 s.
- Every attempt writes one `ops.delivery_attempts` row: its timing, HTTP status, error and a response excerpt.

**Poll cycle (`poll_http`)**
1. `GET list_url` with the connection's auth headers. A non-2xx answer, a timeout, or a response over 10 MiB fails the whole poll.
2. Take the item array, using the JSON path `items_path`, or the root when it is empty.
3. Keep the items that pass the `ready` filter (for Entropy, `state == "done"`) and have a string or number at `id_path`.
4. Drop items whose key `"<connection_id>:<id>"` already has an event. This one query means known items cost no detail requests.
5. For each remaining item: if `detail_url` is set, `GET` it (with `{id}` replaced by the URL-escaped id). Then ingest the result, or the list item itself, with that key.
6. Write one `ops.poll_runs` row, with `trigger` set to `schedule` or `manual`.

A problem with one item (no id, a failed detail request, an invalid payload) doesn't stop the others. The run's `error` holds the first problem plus a count of the rest. A failed item wasn't ingested, so the next poll tries it again. Polling is idempotent and needs no cursor.

**Busy lists.** If more items become ready between two polls than one list response holds, the extra ones would be missed. There are two defences:
- **Pagination** (optional, §7.2): the poll follows the list page by page. It stops at the first page with no new ready items, because lists are expected newest first, or at `max_pages`.
- **A warning:** the run records a `warning` (not an `error`) when items may have been missed. That's either every ready item being new while the list is exactly as long as on the last successful poll (without pagination), or reaching `max_pages` while the last page was still all new.

Connection health shows the latest warning as `last_warning` and counts warned polls. A warning doesn't change the status, because the poll itself worked.

The scheduler claims a due connection with a 5-minute lease (`poll_locked_until`) and sets the next `next_poll_at` at once, one interval after the poll *starts*. Different connections are polled in parallel. A new or re-enabled connection has no `next_poll_at`, so it's polled straight away.

## 7. Connection configuration

Secrets are sent once, are sealed with AES-256-GCM (key in `SYNAPSE_MASTER_KEY`), and are never returned. The API shows only `"has_secret": true`.

### 7.1 `webhook_in`
```json
{
  "kind": "webhook_in",
  "config": {
    "auth": "hmac_sha256",                 // or "token", or "svix" (whsec_ secret)
    "signature_header": "X-Signature",     // hmac: hex(hmac_sha256(secret, raw body)), optional "sha256=" prefix
    "event_type": "app.thing.happened",    // a fixed type, or…
    "event_type_path": "type",             // …read it from the body, or
    "event_type_header": "X-GitHub-Event", // …from a header (set exactly one of the three)
    "event_type_prefix": "github.",        // optional, before a type read from the body or a header
    "idempotency_path": "id"               // optional, or idempotency_header (e.g. X-GitHub-Delivery);
                                           // otherwise the Idempotency-Key header; otherwise sha256(body)
  },
  "secret": { "key": "…" }                 // hmac key, or the bearer token when auth = "token"
}
```

### 7.2 `poll_http`
```json
{
  "kind": "poll_http",
  "config": {
    "list_url": "http://127.0.0.1:7400/api/runs",
    "items_path": "",                      // "" = the response itself is the array
    "id_path": "id",
    "ready": [{ "path": "state", "op": "eq", "value": "done" }],
    "detail_url": "http://127.0.0.1:7400/api/runs/{id}",   // optional
    "event_type": "entropy.run.finished",
    "interval_sec": 30,                    // 5..3600
    "timeout_sec": 10,
    "pagination": {                        // optional; see "Busy lists" in §6
      "type": "cursor",                    // cursor: next cursor at cursor_path, sent as param
      "cursor_path": "next_cursor",        // page: param = start, start+1, … (start defaults to 1)
      "param": "cursor",                   // default "cursor" or "page"
      "max_pages": 10                      // 1..100
    }
  },
  "secret": { "headers": { "Authorization": "Bearer …" } } // optional
}
```

### 7.3 `http_out`
```json
{
  "kind": "http_out",
  "config": { "url": "https://ops.example.com/hooks/synapse", "timeout_sec": 10 },
  "secret": { "signing_key": "…", "headers": { "Authorization": "Bearer …" } }  // both optional
}
```

### 7.4 Filters (routes and poll `ready`)
A filter is a list of conditions, joined with AND. `path` is a dotted path. For a route, the root has `type` and `payload`. For poll `ready`, the root is the list item.
```json
[{ "path": "payload.verdict", "op": "in", "value": ["failed", "inconclusive"] }]
```
Operators: `eq`, `neq`, `in`, `exists`. An empty list matches everything. Nothing more expressive (OR, regex, transforms) in the MVP.

### 7.5 `email_out`
```json
{
  "kind": "email_out",
  "config": { "provider": "resend", "from": "Acme <n@acme.com>", "reply_to": ["support@acme.com"],
              "allowed_recipient_domains": [], "timeout_sec": 10 },
  "secret": { "api_key": "re_…" }   // or none: use the platform email account
}
```
Sends `email.send` events; a route to it must have `event_type: email.send`. The payload format (from, to, cc, bcc, reply_to, subject, text, html, headers, tags) belongs to Synapse, not to the provider, so the provider can be replaced without changing any service. It is parsed strictly at delivery time: a payload that doesn't match, or a recipient outside `allowed_recipient_domains`, is a `permanent_error` and never reaches the provider. The package `internal/email` holds the format and the providers.

- **No duplicate emails:** the delivery's ID is the provider's `Idempotency-Key`. Resend keeps keys for 24 hours, longer than the automatic retries of a delivery take (at most about 14 hours with 20 attempts).
- **Outcomes:** as for `http_out`, plus Resend's `409`: `concurrent_idempotent_requests` (the same key is in flight) is retryable; any other `409` (the key was used for a different email) is permanent.
- **Tags:** Synapse adds `tenant=<project slug>` to every email. Services can't set that tag.
- **Platform email account:** one account Synapse owns, configured by `SYNAPSE_PLATFORM_EMAIL_PROVIDER` and `SYNAPSE_PLATFORM_EMAIL_API_KEY`. A connection without a secret sends through it, which needs the project's `platform_email` and at least one of its `allowed_senders` (both set by the admin API only). This is checked when the connection is created and again at every attempt, so switching `platform_email` off stops the project's emails at once (`permanent_error`). Its name doesn't mention the provider, so projects on it move with Synapse when the provider changes.
- **Allowed senders:** when a project has `allowed_senders`, every email's `from` must match one, whichever key sends it: an exact address, or a whole domain (not its subdomains), case-insensitive. Otherwise `permanent_error`, before the provider is called. On the shared account this is what stops one tenant from sending as another.

### Delivery envelope (what a destination receives)
```
POST <url>
Content-Type: application/json
Synapse-Event-Id: 0193…        ← receivers deduplicate on this (at-least-once)
Synapse-Delivery-Id: 0193…
Synapse-Attempt: 2
Synapse-Signature: t=1764480000,v1=<hex hmac_sha256(signing_key, "<t>.<body>")>   (when signing_key is set)

{ "id": "0193…", "type": "entropy.run.finished", "project": "entropy",
  "received_at": "2026-11-30T03:00:00Z", "payload": { … } }
```

## 8. API contracts

The base path is `/v1`. Requests and responses are JSON.

**Reference:** [`api/openapi.yaml`](api/openapi.yaml) (OpenAPI 3.1) is the exact contract for every endpoint: parameters, bodies, responses, errors and authentication. Synapse serves it at `GET /v1/openapi.yaml`. Three checks keep it honest:
- A test fails if a route is served but missing from the spec, or the other way round.
- CI lints the spec with Redocly.
- An integration test sends the spec's examples to the real API.

This section is the overview.

**Authentication**
- Admin endpoints use `Authorization: Bearer $SYNAPSE_ADMIN_TOKEN`.
- Every other endpoint uses `Authorization: Bearer <project API key>`. The project comes from the key.
- A resource that belongs to another project returns `404`, never `403`, so its existence isn't revealed.

**Errors**
```json
{ "error": { "code": "validation_failed", "message": "config.list_url is required", "details": { "field": "config.list_url" } } }
```
| HTTP | `code` |
|---|---|
| 400 | `invalid_request` (malformed JSON or query) |
| 401 | `unauthorized` |
| 404 | `not_found` |
| 409 | `conflict` (duplicate name, delivery not in a retryable state, export not ready) |
| 413 | `payload_too_large` |
| 422 | `validation_failed` |
| 503 | `unavailable` (database or object storage down) |

**Pagination**: `?limit=` (default 50, max 200) and `?cursor=`. The response looks like `{ "items": [...], "next_cursor": "…" | null }`.

### 8.1 Admin
| Method | Path | Body → Response |
|---|---|---|
| POST | `/v1/admin/projects` | `{slug, name, owner_user_id?}` → `201` project. `409` if the slug is taken. `owner_user_id` makes that user the first owner; an unknown or disabled user is a `422` and creates nothing. |
| GET | `/v1/admin/projects` | → paginated list, newest first |
| GET | `/v1/admin/projects/{id}` | → project (includes `retention_days`) |
| PATCH | `/v1/admin/projects/{id}` | `{name?, retention_days?, platform_email?, allowed_senders?}` → project. `retention_days` must be between 1 and 365 (`422` otherwise). `allowed_senders` replaces the list (at most 100 addresses or domains; `null` clears it). The slug can't change. |
| POST | `/v1/admin/projects/{id}/api-keys` | `{name}` → `201 {id, project_id, name, prefix, created_at, last_used_at, revoked_at, token}`. The **token is shown only once**. |
| GET | `/v1/admin/projects/{id}/api-keys` | → `{items: [...]}`, the project's keys without tokens |
| DELETE | `/v1/admin/projects/{id}/api-keys/{key_id}` | → `204` (revokes the key; repeating it is harmless) |
| POST | `/v1/admin/users` | `{email, name?, platform_admin?}` → `201` user with `projects: []`. The email is lowercased; `409` if taken. |
| GET | `/v1/admin/users` | `?email=` → paginated list, newest first |
| GET | `/v1/admin/users/{id}` | → user with `projects: [{project_id, slug, name, role}]` |
| PATCH | `/v1/admin/users/{id}` | `{name?, platform_admin?, disabled?}` → user. The email can't change. |
| GET | `/v1/admin/projects/{id}/members` | → `{items: [{user_id, email, name, role, disabled, created_at}]}`, owners first |
| PUT | `/v1/admin/projects/{id}/members/{user_id}` | `{role}` → `201` member when added, `200` when changed. `409` when it would demote the last owner. |
| DELETE | `/v1/admin/projects/{id}/members/{user_id}` | → `204`. `409` for the last owner, `404` if not a member. |
| GET | `/v1/admin/audit` | `?project_id=&actor=&action=` → paginated audit entries, newest first (§10) |

Roles (`internal/access`): **viewer** views the project; **editor** also retries deliveries and requests exports; **owner** also manages members and API keys and reads the audit log. Project settings (name, retention, email) stay admin-only. Users sign in to the dashboard with an emailed link (§9); `platform_admin` users see every project there.

A project key can check itself with **`GET /v1/project`**, which returns the key's project or `401`.

### 8.2 Configuration (project key)
| Method | Path | Notes |
|---|---|---|
| POST | `/v1/connections` | `{name, kind, config, secret?}` → `201` connection (with `has_secret`) |
| GET | `/v1/connections` · `/v1/connections/{id}` | |
| PATCH | `/v1/connections/{id}` | Any of `name`, `config`, `secret`, `enabled`. `config` is replaced as a whole. `"secret": null` removes the secret (`422` for `webhook_in`, which needs one). `kind` can't change. |
| DELETE | `/v1/connections/{id}` | `409` if a route still uses it as its destination. Routes that use it as their source are deleted with it. |
| POST | `/v1/connections/{id}/poll` | Poll now, wait for the result and return the `poll_run` (`200`, even if the run recorded errors). `409` if the connection isn't `poll_http`, is disabled, or is already being polled. |
| POST | `/v1/routes` | `{name, source_connection_id?, event_type?, filter?, destination_connection_id, max_attempts?}` → `201` |
| GET / PATCH / DELETE | `/v1/routes` · `/v1/routes/{id}` | PATCH takes any create field; `null` clears `source_connection_id`, `event_type` or `filter`. Both connections must be in the project: the source a `webhook_in` or `poll_http`, the destination an `http_out` (else `422` naming the field). |

### 8.3 Ingest
**`POST /v1/events`** (project key)
```
Idempotency-Key: run-42        (optional; recommended)
{ "type": "app.order.created", "payload": { … } }
```
- `202 {"event_id": "…", "status": "pending" | "no_route", "duplicate": false}` for a new event.
- `200 {"event_id": "<existing>", "status": "<current>", "duplicate": true}` when the idempotency key was already used.

**`POST /v1/hooks/{connection_id}`** (no project key; authenticated by the connection's secret). The response matches `POST /v1/events`.
- Authentication:
  - `hmac_sha256`: the signature header holds `hex(hmac_sha256(key, raw body))`, optionally prefixed with `sha256=`.
  - `token`: `Authorization: Bearer <key>`.
  - `svix` (Resend and other Svix senders): `svix-signature` holds space-separated `v1,<base64>` entries, each an HMAC-SHA256 of `"<svix-id>.<svix-timestamp>.<raw body>"` keyed with the base64 part of the `whsec_…` secret; one match is enough (secret rotation). `svix-timestamp` must be within 5 minutes of now, either way, against replays. Use `idempotency_header: svix-id` so Svix's retries are duplicates.
  - A bad signature or token returns `401`.
- The whole body is the payload and must be a JSON object of at most 1 MiB.
- The event type comes from `event_type`, from the body at `event_type_path`, or from the `event_type_header` header, optionally with `event_type_prefix` in front (GitHub: `X-GitHub-Event` with `github.` gives `github.push`). A missing or invalid value returns `422` naming the field, e.g. `body.type` or `header.X-GitHub-Event`.
- The idempotency key comes from the body at `idempotency_path` or the `idempotency_header` header (GitHub: `X-GitHub-Delivery`, which redeliveries reuse), then the `Idempotency-Key` header, then the body's SHA-256. It is prefixed with the connection id, so two sources can't collide.
- An unknown or disabled connection, or one that isn't `webhook_in`, returns `404`.

### 8.4 Monitoring
**`GET /v1/events`** `?type=&status=&source_connection_id=&from=&to=&limit=&cursor=` → summaries, without the payload.

**`GET /v1/events/{id}`** returns the full timeline:
```json
{
  "id": "0193…", "type": "entropy.run.finished", "status": "failed",
  "source": { "connection_id": "0193…", "name": "entropy-runs", "kind": "poll_http" },
  "idempotency_key": "0193…:run_7f3a", "received_at": "…", "completed_at": "…",
  "payload": { "id": "run_7f3a", "experiment": "redis-down", "verdict": "failed", "reason": "…" },
  "deliveries": [{
    "id": "0193…", "route_id": "0193…", "route": "failed-runs",
    "destination_connection_id": "0193…", "destination": "ops-webhook",
    "status": "dead", "attempts": 5, "max_attempts": 5, "next_attempt_at": null,
    "last_error": "HTTP 503 Service Unavailable", "created_at": "…", "completed_at": "…",
    "attempt_history": [
      { "attempt": 1, "started_at": "…", "duration_ms": 41, "http_status": 503,
        "outcome": "retryable_error", "error": "HTTP 503 Service Unavailable", "response_excerpt": "…" }
    ]
  }]
}
```

**`POST /v1/deliveries/{id}/retry`** works only on `dead` deliveries (otherwise `409`). It moves the delivery to `pending` with a fresh attempt budget and returns `202`.

**`GET /v1/connections/{id}/health`** `?window=1h` (between 5m and 7d):
```json
{
  "connection_id": "…", "kind": "poll_http", "status": "healthy",
  "last_success_at": "…", "last_error": { "at": "…", "message": "dial tcp 127.0.0.1:7400: connection refused" },
  "window": "1h",
  "polls":      { "total": 120, "failed": 0, "items_new": 7, "p50_ms": 12, "p95_ms": 40 },
  "deliveries": null
}
```
What's filled in depends on the kind:
- `poll_http`: `polls` `{total, failed, items_new, p50_ms, p95_ms}`, plus `events` `{received, last_received_at}`.
- `webhook_in`: only `events`. A webhook is `healthy` when events arrived in the window, otherwise `unknown`.
- `http_out`: `deliveries` `{succeeded, retried, dead, p50_ms, p95_ms}`, where `succeeded` and `retried` count attempts and `dead` counts deliveries that ended dead in the window.

`route` and `destination` in the timeline are names; `route_id` and `destination_connection_id` become `null` once the route or connection is deleted, and `route` keeps the name it had.

Status rules:
- `down`: the last 3 polls or attempts failed, whenever they happened.
- `degraded`: at least one failure in the window. A poll with item errors counts as failed.
- `healthy`: activity in the window with no failures.
- `unknown`: no activity.

**`GET /v1/reports/summary`** `?from=&to=` (default: the last 24 h):
```json
{
  "from": "…", "to": "…",
  "events":     { "total": 31, "by_status": { "delivered": 4, "failed": 1, "no_route": 26, "pending": 0 },
                  "by_type": { "entropy.run.finished": 31 } },
  "deliveries": { "succeeded": 4, "dead": 1, "retries": 6, "success_rate": 0.8 },
  "latency_ms": { "p50": 230, "p95": 81000 },     // received_at → completed_at, completed events only
  "top_errors": [{ "error": "HTTP 503 Service Unavailable", "count": 5 }]
}
```
- `events` counts events received in the range.
- `deliveries.succeeded` and `deliveries.dead` count deliveries that finished in the range, and `success_rate` is `succeeded / (succeeded + dead)` (`null` when both are 0).
- `retries` counts failed attempts in the range that were followed by another attempt.
- `latency_ms` leaves out `no_route` events, which complete instantly.
- `top_errors` lists the 5 most common delivery errors.
- The range is at most 90 days.

### 8.5 Export and artifacts
**`POST /v1/exports`**
```json
{ "format": "csv",
  "query":  { "type": "entropy.run.finished", "from": "2026-11-01T00:00:00Z", "to": "2026-12-01T00:00:00Z" },
  "fields": ["payload.experiment", "payload.verdict", "payload.reason", "payload.startedAt"] }
```
→ `202 {"export_id": "…", "status": "queued"}`

The query is limited to 100 000 rows; a larger result is refused with `422`.
- **CSV** columns are `event_id, type, status, received_at`, followed by `fields`. When `fields` is empty, a `payload` column holds the JSON.
- **JSON** is a JSON Lines file (`.jsonl`, `application/x-ndjson`) of full events. It takes no `fields`.
- `fields` are dotted paths into `{id, type, status, received_at, payload}`, at most 50. A missing value is an empty cell, and objects and arrays are written as JSON.
- A cell that starts with `=`, `+`, `-`, `@` or a control character is prefixed with `'`, so spreadsheet apps don't run it as a formula. Plain numbers such as `-5` are left alone.
- Events are written oldest first.
- A build that fails on storage or the database is retried twice, 30 s apart. After the third failure the export is `failed`, with an `error` such as `object storage unavailable: … (after 3 attempts)`.
- **`GET /v1/exports`** lists the project's exports, newest first.

**`GET /v1/exports/{id}`**
```json
{ "id": "…", "status": "failed", "format": "csv", "row_count": null,
  "error": "object storage unavailable: dial tcp minio:9000: connection refused (after 3 attempts)",
  "requested_at": "…", "finished_at": "…", "artifact": null }
```
When it succeeds, `artifact` is `{id, size_bytes, sha256, content_type}`.

**`GET /v1/exports/{id}/download`**
- Default: `302` to a presigned URL that is valid for 15 minutes.
- `?mode=url`: `200 {"url": "…", "expires_at": "…"}`.
- `?mode=stream`: streams the file through Synapse, for clients that can't reach object storage.
- `409` if the export hasn't succeeded.
- Presigned URLs are signed for `SYNAPSE_S3_PUBLIC_ENDPOINT` when it's set (the address clients outside Synapse's network use), otherwise for `SYNAPSE_S3_ENDPOINT`. Signing is local, so Synapse doesn't need to reach the public address. A client that can reach neither should use `?mode=stream`.

### 8.6 Service
- `GET /healthz`: is the process alive.
- `GET /readyz`: checks Postgres and object storage. Returns `503` with the failing dependency.

## 9. Dashboard

The dashboard is at `/ui`. Its main pages:

1. **Projects**: a list with 24-hour event counts, and the user's role in each.
2. **Project overview**: the summary report, connection health cards, events with a type and status filter (50 per page), and the latest exports with download links. Editors and owners can request an export (`POST /ui/projects/{pid}/exports`).
3. **Event detail**: the timeline from §8.4 and the payload. Editors and owners can retry a dead delivery (`POST /ui/projects/{pid}/events/{eid}/deliveries/{id}/retry`).
4. **Members** (owners): change roles, remove members, invite by email and cancel invitations (`/ui/projects/{pid}/members`, `…/invitations`). Any member can leave (`POST /ui/projects/{pid}/leave`).
5. **API keys** (owners): create a key (its token is shown once, on the response page), list keys with who created them, revoke after a confirmation page (`/ui/projects/{pid}/keys`).

The actions call the same functions as the API (`delivery.Repo.Retry`, `export.Repo.Request`, `user.Store.SetMember`/`RemoveMember`, `project.NewAPIKey`), so the last-owner rule and key validation are the same everywhere. Members and keys pages answer 404 to editors and viewers, like a project they can't see. Every action checks, on the server, the session, the CSRF token, membership (404 otherwise) and the role through `access.Can` (403 otherwise). After success, it redirects back with a fixed notice.

How it works:
- **Sign-in with the admin token:** the session is an HttpOnly, `SameSite=Strict` cookie that lasts 12 hours, signed with a key derived from the admin token. Nothing is stored on the server, and changing the token signs everyone out.
- **Sign-in as a user (`internal/login`):**
  - `POST /ui/login/email` emails a one-time link through the platform email account. The answer is the same for unknown, disabled and rate-limited addresses, and the email is sent in the background so timing doesn't tell either. Limits: 5 links per address and 20 requests per IP address per hour, counted in `core.login_requests`.
  - The link (`GET /ui/login/link?token=…`) shows a button that POSTs the token, so mail scanners can't use it up. It works once, within 15 minutes.
  - Using it starts a server-side session (`core.sessions`) whose cookie is `u.<token>`. A session ends after 12 idle hours or 7 days, on logout, or when the user is disabled.
  - Only SHA-256 hashes of link and session tokens are stored.
- **Invitations (`internal/login`):** inviting an address creates its user if needed, cancels that user's earlier pending invitation to the project, and emails a link (`GET /ui/invite?token=…`) through the platform email account, at most 20 per project per hour. Like the sign-in link, it shows a button; the POST, in one transaction, marks the invitation accepted, adds the membership (holding the project row's lock, like membership changes) and starts a session. It works once, within 7 days, and not after it's cancelled or the user is disabled. This is the one place outside `internal/user` that writes `core.memberships`.
- **What a user sees:** only the projects they're a member of; any other project's pages answer 404. Platform admins and the admin token see and may do everything. The header shows who is signed in and their role in the current project.
- **CSRF:** every POST goes through Go's `http.CrossOriginProtection` (`Sec-Fetch-Site`, or `Origin` against `Host`). Forms of signed-in pages also carry a per-session token, an HMAC of the cookie.
- **Rendering:** pages are server-rendered with `html/template`, which escapes all payload text, and embedded in the binary. There is no JavaScript.
- **Security headers:** a strict Content-Security-Policy (only the dashboard's own stylesheet), `X-Frame-Options: DENY` and `no-store` caching.
- **Downloads** are streamed through Synapse, so the browser never needs to reach the object storage.
- **Data:** the pages read from the same services as the API and have no SQL of their own. The projects page lists up to 200 projects and runs one summary query for each, which is fine at MVP scale.

## 10. Security

- **API keys**: 32 random bytes as `syn_<base62>`. Only the SHA-256 hash is stored. Keys can be revoked.
- **Connection secrets**: AES-256-GCM, with the key from `SYNAPSE_MASTER_KEY` (32 bytes, base64). Secrets never appear in API responses, logs or exports.
- **Webhooks**: HMAC signatures are compared in constant time.
- **Project isolation**: every repository function takes `projectID` from the auth context. No query runs without it.
- **Audit log (`internal/audit`)**: who acts travels in the request context, set where the request is authenticated (the admin token and project keys in `internal/project`, sessions in `internal/dashboard`; sign-in pages record an anonymous actor with the client's address). Every recorded write calls `audit.Record` inside its own transaction, so a change can't commit without its entry. Recorded: sign-ins (and failed ones), sign-outs, invitations, membership and role changes, API keys, project settings (with old and new values), users, connections and routes (changed field names only), retries and exports. Entries hold no secrets, tokens or email contents; a test checks this. Owners read their project's log on the dashboard's Activity page; admins read all of it there and at `GET /v1/admin/audit`.
- **Users and roles**: managed only with the admin token. A project key can't reach `/v1/admin/*`. What a role may do is decided in one table (`internal/access`), so the dashboard and the API can't disagree.
- **Known MVP risk (SSRF)**: `poll_http` and `http_out` URLs may point to private addresses, because Entropy listens on `127.0.0.1`. `SYNAPSE_BLOCK_PRIVATE_URLS=true` turns that off where it matters.

## 11. Configuration (environment)

| Variable | Default | Purpose |
|---|---|---|
| `SYNAPSE_HTTP_ADDR` | `:8080` | Listen address |
| `SYNAPSE_DATABASE_URL` | — | Postgres DSN |
| `SYNAPSE_ADMIN_TOKEN` | — | Admin API and dashboard login |
| `SYNAPSE_MASTER_KEY` | — | base64 32-byte key used to seal connection secrets |
| `SYNAPSE_S3_ENDPOINT` / `_ACCESS_KEY` / `_SECRET_KEY` / `_BUCKET` / `_USE_SSL` | — / — / — / `synapse-artifacts` / `false` | MinIO or RustFS |
| `SYNAPSE_S3_PUBLIC_ENDPOINT` / `_PUBLIC_USE_SSL` | — / `false` | Host for presigned download URLs, when clients reach the storage at a different address |
| `SYNAPSE_S3_REGION` | `us-east-1` | Signing region |
| `SYNAPSE_DELIVERY_WORKERS` | `4` | Delivery concurrency; `0` turns the workers off on this instance |
| `SYNAPSE_RUN_WORKERS` | `true` | Run the background loops (delivery, polling) in this process |
| `SYNAPSE_BLOCK_PRIVATE_URLS` | `false` | SSRF guard for outgoing requests |
| `SYNAPSE_PLATFORM_EMAIL_PROVIDER` / `SYNAPSE_PLATFORM_EMAIL_API_KEY` | — | Platform email account (§7.5); both or neither |
| `SYNAPSE_PUBLIC_URL` | — | Where people reach Synapse; sign-in links point there. `https://` marks cookies `Secure`. |
| `SYNAPSE_LOGIN_EMAIL_FROM` | — | Sender of sign-in emails. Turns email sign-in on; needs the public URL and the platform email account. |
| `SYNAPSE_TRUST_PROXY_HEADERS` | `false` | Take the client's address from the last `X-Forwarded-For` entry (sign-in rate limits) |

Synapse refuses to start if a required variable is missing or invalid.

## 12. Example integration: Entropy

Entropy exposes `GET /api/runs` (the latest runs, newest first) and `GET /api/runs/{id}` (snapshot, timeline and assertion results). A run is finished when `state == "done"`, and its `verdict` is one of `passed | failed | inconclusive | aborted`. Entropy sends no webhooks and publishes nothing. Entropy is not modified.

**Setup** (`examples/entropy/setup.sh`, using the API only):
1. Create project `entropy` and an API key.
2. Create a `poll_http` connection `entropy-runs` with the config from §7.2.
3. Create an `http_out` connection `ops-webhook`, pointing at `examples/entropy/receiver`. This tiny Go receiver logs what it receives and can be told to fail (`?fail=503`) to show retries.
4. Create a route `failed-runs`: source `entropy-runs`, type `entropy.run.finished`, filter `payload.verdict in [failed, inconclusive]`, destination `ops-webhook`.

**Validation.** `examples/entropy/` also holds an Entropy config with two Redis-outage experiments, a `probe` service for Entropy to break, and an end-to-end test (build tag `e2e`) that runs against a real Entropy. In that test:
- A passing run is ingested with no route.
- A failing run is delivered with a signed envelope.
- With a failing receiver, the delivery retries until dead with every attempt recorded, then succeeds after a manual retry.
- The runs are exported to CSV and downloaded.
- Another project can't see any of it.
- Stopping Entropy turns the poll connection `down` with a "connection refused" `last_error`.
- Stopping the object storage fails an export with `object storage unavailable: … (after 3 attempts)`.

`examples/entropy/README.md` explains how to run it.

**A second example: GitHub webhooks** (`examples/github/`). It covers the `webhook_in` path with a real application:
- GitHub signs each delivery with `X-Hub-Signature-256` and sends the event type in `X-GitHub-Event`. Synapse reads these with `event_type_header` and `event_type_prefix`, so a push becomes `github.push`.
- GitHub's `X-GitHub-Delivery` header is read with `idempotency_header`, so a redelivery is detected as a duplicate.
- Only `POST /v1/hooks/{id}` should be reachable from the internet.

## 13. Out of scope for the MVP

Payload transformation or a mapping DSL; OR and regex filters; RabbitMQ or Kafka backends; Teams or chat notifications as built-in destinations (email is `email_out`, §7.5); email templates stored in Synapse; scheduled or recurring exports; editing configuration from the dashboard; multiple regions; OpenTelemetry export; rate limiting per project.

Each of these fits the design without a schema rewrite: a new connection `kind`, a new column, or a new worker.
