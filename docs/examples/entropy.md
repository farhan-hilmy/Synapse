# Example: Entropy (polling)

[Entropy](https://farhan-hilmy.github.io/Entropy/) is a chaos-testing tool. It has a REST API but sends no webhooks. Synapse polls Entropy's finished runs, stores each as an event, delivers failed runs to a webhook, and exports the runs as CSV. **Entropy isn't changed.**

## The connection

A `poll_http` connection reads `GET /api/runs`. That returns the latest runs as a bare array, newest first, with no paging. A run is finished when `state` is `done`. Synapse fetches each new finished run's details from `GET /api/runs/{id}`:

```json
{
  "name": "entropy-runs", "kind": "poll_http",
  "config": {
    "list_url": "http://127.0.0.1:7400/api/runs", "items_path": "", "id_path": "id",
    "ready": [{ "path": "state", "op": "eq", "value": "done" }],
    "detail_url": "http://127.0.0.1:7400/api/runs/{id}",
    "event_type": "entropy.run.finished", "interval_sec": 30
  }
}
```

A route sends runs whose `payload.verdict` is `failed` or `inconclusive` to an `http_out` destination.

Entropy's list has no paging, so if more runs finish between two polls than the list shows, some are missed. When that may have happened, Synapse records a [warning](../connections.md#busy-lists-and-pagination); the fix is to poll more often.

## Try it

Everything is in [`examples/entropy/`](https://github.com/farhan-hilmy/Synapse/tree/main/examples/entropy):

| File | What it is |
|---|---|
| `entropy.yaml` | Entropy config: a Redis, a `probe` service, one experiment that passes and one that fails on purpose |
| `probe/` | A tiny service for Entropy to break |
| `receiver/` | A webhook destination that logs deliveries and can be told to fail |
| `setup.sh` | Connects Entropy to Synapse through the API only |
| `e2e_test.go` | The end-to-end acceptance test |

```sh
podman compose -f <Entropy repo>/examples/compose.yaml up -d redis
go run ./examples/entropy/probe
go run ./examples/entropy/receiver
entropy up -config examples/entropy/entropy.yaml -db <dir>/entropy.db
go run ./cmd/synapse serve
SYNAPSE_ADMIN_TOKEN=… sh examples/entropy/setup.sh
```

Run an experiment in Entropy. Within one poll interval, the run is an event in Synapse, and a failed run is delivered to the receiver.

## What the end-to-end test checks

- A passing run is ingested once, with no route.
- A failing run is delivered with a valid signature.
- A failing receiver makes the delivery retry until dead, with every attempt recorded, and a manual retry then delivers it.
- The runs export to CSV.
- Another project can't see any of it.
- Stopping Entropy turns the connection `down`.
- Stopping the storage fails an export with a readable error.

See the example's [README](https://github.com/farhan-hilmy/Synapse/blob/main/examples/entropy/README.md) to run it.
