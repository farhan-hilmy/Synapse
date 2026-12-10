# Example: Entropy on Synapse

[Entropy](https://farhan-hilmy.github.io/Entropy/) is a chaos-testing tool. It has a REST API but sends no webhooks and publishes nothing. Here Synapse polls Entropy's finished runs, stores them as events, delivers failed runs to a webhook, and exports them as CSV. **Entropy is not changed.** See ARCHITECTURE.md §12.

| File | What it is |
|---|---|
| `entropy.yaml` | Entropy config: a Redis, the `probe` service, and two experiments (`redis-outage-fails-fast` passes; `redis-outage-expects-uptime` fails on purpose) |
| `probe/` | A tiny service for Entropy to break: `GET /ping` answers 200 `PONG` through Redis, or 503 |
| `receiver/` | The webhook destination: logs deliveries, `POST /control?fail=503` makes it fail, `GET /received` lists what arrived |
| `setup.sh` | Connects Entropy to Synapse through Synapse's API only |
| `e2e_test.go` | The acceptance criteria A1–A9, against all of the above running |

## Run it

```sh
podman compose -f deploy/compose.yaml up -d                          # Synapse's Postgres and RustFS
podman compose -f <Entropy repo>/examples/compose.yaml up -d redis    # the Redis Entropy breaks (port 16379)
go run ./examples/entropy/probe                                      # :18090
go run ./examples/entropy/receiver                                   # :18099
entropy up -config examples/entropy/entropy.yaml -db <dir>/entropy.db # :7400
go run ./cmd/synapse serve                                           # :8080
SYNAPSE_ADMIN_TOKEN=... sh examples/entropy/setup.sh
```

Then run an experiment from Entropy's UI or API (`POST /api/experiments/{name}/run`). Within one poll interval the run is an event in Synapse, and a failed run is delivered to the receiver.

## The end-to-end test

With everything above running (Synapse on `SYNAPSE_URL`, default `http://127.0.0.1:18080`):

```sh
go test -tags e2e -run TestEntropyEndToEnd ./examples/entropy/   # A1–A5, A7, A9 (about 90 s; runs 3 experiments)
# stop Entropy, then:
E2E_ENTROPY_DOWN=1 go test -tags e2e -run TestA6 ./examples/entropy/
# stop the object storage, then:
E2E_STORAGE_DOWN=1 go test -tags e2e -run TestA8 ./examples/entropy/   # about 2 min: 3 attempts, 30 s apart
```

The test creates its own project, so it doesn't depend on `setup.sh`. It saves the API key and poll connection id to `E2E_STATE` (default: a file in the temp folder) for A6 and A8. Entropy runs really break the demo Redis for every service using it, for up to 90 s each.
