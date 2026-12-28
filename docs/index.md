# Synapse

**Connect. Process. Understand.**

Synapse is a central integration platform. An application connects to it once, and Synapse handles the rest of the integration for it: receiving events, routing them, delivering them with retries, monitoring every step, and building reports. Applications don't each write their own producers, consumers, retry loops or log stores.

```
 webhook ──►┐                                                     ┌──► your destinations
 HTTP push ─┼──► Synapse: event ──(routes)──► deliveries ──(retries)┤
 polling ──►┘        │                                            └──► reports & files
                     └──► history, health, dashboard
```

## What it does

- **Receives events three ways**: an application sends a webhook, pushes events to the API, or Synapse polls the application's REST API (for applications that can't send webhooks).
- **Routes them** by source, event type and simple filters, to HTTP destinations, or sends them as [email](email.md).
- **Delivers reliably**: signed requests, retries with backoff, a `dead` state you can retry by hand, and at-least-once delivery with an event ID for deduplication.
- **Shows what happened**: a timeline of every event and delivery attempt, connection health, a summary report, and a dashboard where each user sees their own projects.
- **Builds reports**: CSV or JSON Lines exports, stored in S3-compatible object storage (RustFS or MinIO), with secure download links.
- **Keeps itself tidy**: each project has a retention period for old data.

Each project is isolated: its API key only ever sees its own data.

## Where to start

- **New to Synapse?** Follow [Getting started](getting-started.md), then read [Concepts](concepts.md).
- **Connecting an application?** See [Connections](connections.md), and the two worked examples: [Entropy](examples/entropy.md) (polling) and [GitHub](examples/github.md) (webhooks).
- **Running Synapse?** See [Configuration](configuration.md) and [Running Synapse](operations.md).
- **Writing a client?** The [API reference](api.md) is generated from the OpenAPI spec.

The design behind all of this is in [ARCHITECTURE.md](https://github.com/farhan-hilmy/Synapse/blob/main/ARCHITECTURE.md).
