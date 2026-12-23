# Routes and delivery

## Routes

A route sends matching events to a destination: an `http_out` connection, as here, or an `email_out` connection (see [Sending email](email.md)).

```json
{
  "name": "failed-runs",
  "source_connection_id": "<poll_http or webhook_in connection>",
  "event_type": "entropy.run.finished",
  "filter": [{ "path": "payload.verdict", "op": "in", "value": ["failed", "inconclusive"] }],
  "destination_connection_id": "<http_out connection>",
  "max_attempts": 5
}
```

`source_connection_id`, `event_type` and `filter` are each optional; leaving one out means "any". When an event arrives, every enabled route that matches gets a delivery. This happens in the same database transaction that stores the event, so an event is never stored without its deliveries. A route changed later doesn't affect events already received.

### Filters

A filter is a list of conditions, all of which must hold. `path` is a dotted path into `{type, payload}` for routes, or into the list item for a poll's `ready` filter. A numeric segment indexes an array (`payload.tags.0`).

| `op` | True when |
|---|---|
| `eq` | the value equals `value` |
| `neq` | it doesn't, or the path is missing |
| `in` | it equals one of `value` (an array) |
| `exists` | the path is present and not `null` |

There's no type coercion: `3` doesn't equal `"3"`. An empty filter matches everything.

## How a delivery is sent

Workers send each delivery as a POST to the destination:

```
POST <destination url>
Content-Type: application/json
Synapse-Event-Id: 0193…          ← the same on every retry: deduplicate on this
Synapse-Delivery-Id: 0193…
Synapse-Attempt: 2
Synapse-Signature: t=1764480000,v1=<hex>      (when the destination has a signing_key)

{ "id": "0193…", "type": "app.order.created", "project": "demo",
  "received_at": "2026-11-30T03:00:00Z", "payload": { … } }
```

Delivery is **at least once**: a destination may see the same event more than once, for example after a timeout. Deduplicate on `Synapse-Event-Id`.

### Outcomes and retries

| Response | Outcome |
|---|---|
| `2xx` | Succeeded. |
| `408`, `429`, `5xx`, network error, timeout | Retried, after about 10 s, 20 s, 40 s, 80 s… (doubling, ±20 %, at most 1 h). |
| Any other `3xx` or `4xx` | Dead at once: retrying the same request won't help. |

After `max_attempts` the delivery is `dead`. Every attempt is recorded, with its time, duration, HTTP status, error and the first 2 KiB of the response. If a worker stops mid-attempt, the attempt is recorded as failed and retried. A destination that's disabled counts as a failed attempt, and one that's deleted makes its deliveries dead.

### Retrying by hand

```sh
curl -H "$KEY" -X POST localhost:8080/v1/deliveries/<delivery id>/retry
```

This gives a `dead` delivery a fresh set of attempts. Any other status answers `409`.

## Verifying a delivery

With a `signing_key`, `Synapse-Signature` is `t=<unix seconds>,v1=<hex HMAC-SHA256(signing_key, "<t>.<raw body>")>`. To verify, recompute it from the raw body and compare in constant time. Reject old timestamps to stop replays. In Go:

```go
mac := hmac.New(sha256.New, []byte(signingKey))
mac.Write([]byte(t + "." + string(rawBody)))
ok := hmac.Equal([]byte(v1), []byte(hex.EncodeToString(mac.Sum(nil))))
```
