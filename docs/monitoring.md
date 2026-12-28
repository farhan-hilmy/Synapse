# Monitoring

Every step Synapse takes is recorded, so "what happened to this event?" always has an answer.

## Events

`GET /v1/events` lists events newest first, without payloads. It filters by `type`, `status`, `source_connection_id`, `from` and `to` (RFC 3339), and pages with `limit` and `cursor`.

`GET /v1/events/{id}` is the event's **timeline**: its payload and source, each delivery (route, destination, status, attempts), and every attempt with its HTTP status, error and the start of the response.

```json
{
  "type": "entropy.run.finished", "status": "failed",
  "deliveries": [{
    "route": "failed-runs", "destination": "ops-webhook", "status": "dead", "attempts": 3,
    "last_error": "HTTP 503 Service Unavailable",
    "attempt_history": [{ "attempt": 1, "http_status": 503, "outcome": "retryable_error", "duration_ms": 41 }]
  }]
}
```

## Connection health

`GET /v1/connections/{id}/health?window=1h` (the window can be from `5m` to `7d`):

| Status | When |
|---|---|
| `down` | The last 3 polls or delivery attempts failed. |
| `degraded` | At least one failure in the window. |
| `healthy` | Activity in the window and no failures. |
| `unknown` | No activity. |

What's reported depends on the kind:
- `poll_http`: poll counts, failures, warnings, new items, and p50/p95 duration.
- `http_out` and `email_out`: successful and retried attempts, dead deliveries, and p50/p95 duration.
- `webhook_in`: events received. It's `healthy` while events arrive.

Every kind also gets `last_success_at` and `last_error`. A poll's `last_warning` (items may have been missed) is shown, but doesn't change the status.

## Summary report

`GET /v1/reports/summary?from=&to=` (default: the last 24 hours; at most 90 days) reports:
- events by status and type;
- deliveries succeeded and dead, the success rate, and the number of retries;
- end-to-end latency p50/p95, from received to completed;
- the most common delivery errors.

## Dashboard

A dashboard is at `/ui`. Sign in with an emailed link as a user, or with the admin token ([Users and roles](users.md#signing-in)).

- **Projects:** your projects (every project for admins), with their event counts for the last 24 hours.
- **Project:** the summary, a health card per connection, events filterable by type and status, and the latest exports with download links. Editors and owners can request an export here.
- **Event:** the timeline with every attempt, and the payload. Editors and owners can retry a dead delivery here.

What each role may do is in [Users and roles](users.md#in-the-dashboard). The pages run no JavaScript and escape all payload text.
