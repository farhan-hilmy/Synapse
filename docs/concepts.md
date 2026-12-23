# Concepts

```
                ┌──────────────────── Project (isolation boundary, API keys) ────────────────────┐
 webhook_in ───►│                                                                                │
 POST /events ─►│  Event ──(routes: source + type + filter)──► Delivery ──► http_out / email_out │
 poll_http ────►│    stored once, deduplicated                  retried, every attempt recorded  │
                │                                                                                │
                │  Export ──► file in object storage     Health, timeline, summary report        │
                └────────────────────────────────────────────────────────────────────────────────┘
```

## Project

The isolation boundary. Every connection, route, event and export belongs to one project, and an API key only ever reaches its own project's data. A resource of another project answers `404`, never `403`, so its existence isn't revealed. Projects and their keys are managed with the admin token.

## Connection

A configured endpoint of an outside application. There are four kinds:

| Kind | Direction | Use it when |
|---|---|---|
| `webhook_in` | in | The application can send webhooks to Synapse. |
| `poll_http` | in | It can't; Synapse polls its REST API instead. |
| `http_out` | out | A destination Synapse delivers events to over HTTP. |
| `email_out` | out | A destination that sends `email.send` events as email. See [Sending email](email.md). |

Connections hold settings (`config`) and, optionally, credentials (`secret`). Secrets are encrypted at rest and never returned by the API. See [Connections](connections.md).

Events sent straight to `POST /v1/events` have no source connection.

## Event

One fact that was received: a `type` (such as `app.order.created`) and a JSON `payload`. Events are stored once and never change. Each has an **idempotency key**: if the same key arrives again, Synapse returns the existing event instead of creating another.

An event's status follows its deliveries:

| Status | Meaning |
|---|---|
| `no_route` | No route matched; nothing to deliver. |
| `pending` | At least one delivery is still in progress. |
| `delivered` | Every delivery succeeded. |
| `failed` | Every delivery has finished, and at least one is `dead`. |

## Route

A rule: events from this **source** (optional), of this **type** (optional), matching this **filter** (optional), go to this **destination**. One event can match several routes, and gets one delivery for each. A route also sets how many attempts a delivery gets.

## Delivery

One event on its way to one destination. It is retried with backoff until it succeeds or runs out of attempts (`dead`). A dead delivery can be retried by hand. See [Routes and delivery](delivery.md).

## Export and artifact

An export is a report job: a CSV or JSON Lines file of the events a query selects, built in the background. The file (the artifact) is stored in object storage and downloaded with a short-lived link. See [Exports](exports.md).
