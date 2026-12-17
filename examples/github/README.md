# Example: GitHub webhooks on Synapse

GitHub sends repository events (pushes, pull requests…) as webhooks. Synapse receives them on a `webhook_in` connection, stores each as an event, and can route them like any other. **GitHub needs no changes**; you only add a webhook in the repository settings.

## How GitHub sends webhooks

| What | Where GitHub puts it | Synapse setting |
|---|---|---|
| Signature | `X-Hub-Signature-256: sha256=<hex HMAC-SHA256 of the raw body>` | `auth: hmac_sha256`, `signature_header: X-Hub-Signature-256` |
| Event type | `X-GitHub-Event` header (`push`, `pull_request`, `ping`…) | `event_type_header: X-GitHub-Event`, `event_type_prefix: github.` → `github.push` |
| Delivery id | `X-GitHub-Delivery` header; a redelivery keeps the same id | `idempotency_header: X-GitHub-Delivery`, so a redelivery is a duplicate |
| Body | The event as JSON | The event's payload |

## Set it up

GitHub must reach `POST /v1/hooks/{connection_id}` over HTTPS. Expose **only that path**, never the whole server: the admin API and dashboard must stay private.

```sh
# 1. Create the connection (and, optionally, a route) in Synapse.
SYNAPSE_API_KEY=syn_… GITHUB_WEBHOOK_SECRET=$(openssl rand -hex 24) sh examples/github/setup.sh
# 2. Add the webhook to the repository, pointing at your public URL for /v1/hooks/<connection id>.
gh api -X POST repos/OWNER/REPO/hooks -f name=web -F active=true \
  -f 'events[]=push' -f 'events[]=pull_request' \
  -f config[url]="https://<public host>/v1/hooks/<connection id>" \
  -f config[content_type]=json -f config[secret]="$GITHUB_WEBHOOK_SECRET"
```

GitHub sends a `ping` at once, which arrives as a `github.ping` event. Check it in the dashboard, or:

```sh
curl -H "Authorization: Bearer $SYNAPSE_API_KEY" "$SYNAPSE_URL/v1/events?source_connection_id=<connection id>"
```

`content_type` must be `json`: with `form`, the body isn't a JSON object and is rejected with a `422`.
