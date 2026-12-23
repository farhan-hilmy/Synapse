# Connections

A connection is a configured endpoint of an outside application. Create one with `POST /v1/connections`:

```json
{ "name": "…", "kind": "webhook_in | poll_http | http_out | email_out", "config": { … }, "secret": { … } }
```

- `config` is validated for its kind, and stored with defaults filled in. An invalid field answers `422` and names the field, e.g. `config.list_url`.
- `secret` is **write-only**: it's encrypted (AES-256-GCM, with `SYNAPSE_MASTER_KEY`) and never returned. Responses show only `"has_secret": true`. `"secret": null` in a `PATCH` removes it.
- `PATCH /v1/connections/{id}` changes `name`, `config` (replaced as a whole), `secret` or `enabled`. The `kind` can't change.
- Deleting a connection also deletes the routes that use it as their source. A route still delivering to it blocks the delete (`409`).

## `webhook_in`: the application sends webhooks

The application POSTs to `https://<synapse>/v1/hooks/{connection_id}`. This endpoint takes no project key: the connection's own secret authenticates the request.

```json
{
  "kind": "webhook_in",
  "config": {
    "auth": "hmac_sha256",
    "signature_header": "X-Signature",
    "event_type_path": "type",
    "idempotency_path": "id"
  },
  "secret": { "key": "a-shared-secret-of-16-or-more-chars" }
}
```

| Setting | Meaning |
|---|---|
| `auth` | `hmac_sha256`: the `signature_header` holds the hex HMAC-SHA256 of the raw body, optionally prefixed `sha256=`. `token`: the request sends `Authorization: Bearer <key>`. `svix`: a [Svix](https://www.svix.com) signature (Resend and others) in the `svix-id`, `svix-timestamp` and `svix-signature` headers; the key is the `whsec_…` signing secret, and the timestamp must be within 5 minutes. |
| `signature_header` | Where the HMAC signature is (default `X-Signature`). |
| `event_type` / `event_type_path` / `event_type_header` | Exactly one: a fixed type, a dotted path into the body, or a header name. |
| `event_type_prefix` | Put in front of a type read from the body or a header (`github.` + `push` = `github.push`). |
| `idempotency_path` / `idempotency_header` | Optional, one of them: where the delivery's unique ID is. Otherwise the `Idempotency-Key` header is used, and failing that, the body's SHA-256. |

The whole body is the event's payload, and it must be a JSON object of at most 1 MiB. A bad signature answers `401`. An unknown, disabled or non-webhook connection answers `404`. Idempotency keys are prefixed with the connection's ID, so two sources can't collide.

!!! warning "Expose only the webhook path"
    When applications outside your network send webhooks, make only `POST /v1/hooks/{id}` reachable from the internet.
    The admin API and the dashboard should stay private.

See the [GitHub example](examples/github.md) and the [Resend example](examples/resend.md) for real setups.

## `poll_http`: Synapse polls the application

For applications that can't send webhooks. Synapse fetches a list on an interval, and ingests each item that is ready and new.

```json
{
  "kind": "poll_http",
  "config": {
    "list_url": "http://127.0.0.1:7400/api/runs",
    "items_path": "",
    "id_path": "id",
    "ready": [{ "path": "state", "op": "eq", "value": "done" }],
    "detail_url": "http://127.0.0.1:7400/api/runs/{id}",
    "event_type": "entropy.run.finished",
    "interval_sec": 30,
    "timeout_sec": 10
  },
  "secret": { "headers": { "Authorization": "Bearer …" } }
}
```

Each poll:

1. `GET list_url` with the secret's headers.
2. Take the array at `items_path` (empty means the response is the array).
3. Keep the items that pass the `ready` [filter](delivery.md#filters) and have an ID at `id_path`.
4. Skip items already ingested. This costs no extra requests.
5. For each new item, `GET detail_url` (with `{id}` filled in) if it's set, and ingest the result, or the item itself.

Items are keyed `"<connection_id>:<id>"`, so polling is idempotent. A problem with one item doesn't stop the others, and the failed item is tried again on the next poll. Every poll is recorded; see [Monitoring](monitoring.md#connection-health). `POST /v1/connections/{id}/poll` runs a poll now and returns its record.

### Busy lists and pagination

If more items become ready between two polls than the list shows at once, some would be missed. There are two defences:

- **Pagination** follows the list page by page. It stops at the first page with nothing new (lists are expected newest first), or at `max_pages`.

    ```json
    "pagination": { "type": "cursor", "cursor_path": "next_cursor", "param": "cursor", "max_pages": 10 }
    "pagination": { "type": "page", "param": "page", "start": 1, "max_pages": 10 }
    ```

- **A warning** is recorded on the poll when items may have been missed. That's either every item being new while the list was as long as last time, or `max_pages` being reached while the last page was still all new. Connection health shows it; it doesn't count as a failure.

## `http_out`: a destination

```json
{
  "kind": "http_out",
  "config": { "url": "https://ops.example.com/hooks/synapse", "timeout_sec": 10 },
  "secret": { "signing_key": "…", "headers": { "Authorization": "Bearer …" } }
}
```

Both secret fields are optional. With a `signing_key`, every delivery carries a `Synapse-Signature` header; see [verifying deliveries](delivery.md#verifying-a-delivery). Secret headers can't override `Content-Type`, `Host` or `Synapse-*`.

## `email_out`: send email

A destination that sends `email.send` events as email, through Resend. Its secret is the project's own Resend API key. Without a secret it uses Synapse's [platform email account](email.md#the-platform-account), if an admin lets the project use it.

```json
{
  "kind": "email_out",
  "config": { "provider": "resend", "from": "Acme <notifications@acme.com>", "reply_to": ["support@acme.com"] },
  "secret": { "api_key": "re_…" }
}
```

See [Sending email](email.md) for the email format and how sending works.

## Outgoing requests and private addresses

Polling and deliveries make outgoing HTTP requests. Redirects are never followed. Set `SYNAPSE_BLOCK_PRIVATE_URLS=true` to refuse private, loopback and link-local addresses. It's checked on the resolved IP, so DNS tricks don't get around it. Leave it off if a source or destination runs on the same machine or network, as Entropy does in its example.
