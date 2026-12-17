# Example: GitHub (webhooks)

GitHub sends repository events (pushes, pull requests and so on) as webhooks. Synapse receives them on a `webhook_in` connection, stores each as an event, and routes them like any other. **GitHub needs no changes**: you only add a webhook in the repository settings.

## How GitHub sends webhooks

| What | Where GitHub puts it | Synapse setting |
|---|---|---|
| Signature | `X-Hub-Signature-256: sha256=<hex HMAC-SHA256 of the raw body>` | `auth: hmac_sha256`, `signature_header: X-Hub-Signature-256` |
| Event type | `X-GitHub-Event` (`push`, `pull_request`, `ping`…) | `event_type_header: X-GitHub-Event`, `event_type_prefix: github.` gives `github.push` |
| Delivery ID | `X-GitHub-Delivery`; a redelivery keeps the same ID | `idempotency_header: X-GitHub-Delivery`, so a redelivery is a duplicate |
| Body | The event as JSON | The event's payload |

```json
{
  "name": "github", "kind": "webhook_in",
  "config": {
    "auth": "hmac_sha256", "signature_header": "X-Hub-Signature-256",
    "event_type_header": "X-GitHub-Event", "event_type_prefix": "github.",
    "idempotency_header": "X-GitHub-Delivery"
  },
  "secret": { "key": "<the same secret you give GitHub>" }
}
```

## Set it up

GitHub must reach `POST /v1/hooks/{connection_id}` over HTTPS. **Expose only that path**: the admin API and the dashboard must stay private.

```sh
# 1. Create the connection (and, optionally, a route for pull requests).
SYNAPSE_API_KEY=syn_… GITHUB_WEBHOOK_SECRET=$(openssl rand -hex 24) sh examples/github/setup.sh

# 2. Add the webhook to the repository.
gh api -X POST repos/OWNER/REPO/hooks -f name=web -F active=true \
  -f 'events[]=push' -f 'events[]=pull_request' \
  -f config[url]="https://<public host>/v1/hooks/<connection id>" \
  -f config[content_type]=json -f config[secret]="$GITHUB_WEBHOOK_SECRET"
```

GitHub sends a `ping` straight away, which arrives as a `github.ping` event. The content type must be `json`; with `form`, the body isn't a JSON object and is rejected with `422`.

## Tested with GitHub

This was checked against the real Synapse repository:
- GitHub's `ping`, a `push` and a `pull_request` arrived as `github.ping`, `github.push` and `github.pull_request`.
- The pull request event was routed and delivered.
- A forged signature was rejected with `401`.

Redelivery detection is covered by an integration test that sends GitHub-shaped requests.

The script and notes are in [`examples/github/`](https://github.com/farhan-hilmy/Synapse/tree/main/examples/github).
