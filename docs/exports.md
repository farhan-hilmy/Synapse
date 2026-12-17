# Exports

An export turns a project's events into a file: CSV with chosen columns, or JSON Lines of whole events. It's built in the background and stored in S3-compatible object storage.

## Request one

```sh
curl -H "$KEY" -X POST localhost:8080/v1/exports -d '{
  "format": "csv",
  "query":  { "type": "entropy.run.finished", "from": "2026-11-01T00:00:00Z" },
  "fields": ["payload.experiment", "payload.verdict", "payload.reason"]
}'
# {"export_id":"<id>","status":"queued"}
```

- **`query`** selects events by `type`, `status`, `source_connection_id`, `from` and `to`. A query that selects more than 100 000 events answers `422`; narrow it.
- **CSV** columns are `event_id, type, status, received_at`, then each of `fields`: dotted paths into `{id, type, status, received_at, payload}`. A missing value is an empty cell, and objects and arrays are written as JSON. A cell that would run as a formula in a spreadsheet (starting with `=`, `+`, `-`, `@`) gets a leading `'`, except plain numbers.
- **JSON** (`"format": "json"`) is one whole event per line, in a `.jsonl` file. It takes no `fields`.

## Follow it

`GET /v1/exports/{id}` shows `status` (`queued` → `running` → `succeeded` or `failed`), `row_count`, a readable `error`, and the file's size and SHA-256. A build that fails on storage or the database is tried 3 times, 30 s apart. `GET /v1/exports` lists the project's exports.

## Download it

| Request | Answer |
|---|---|
| `GET /v1/exports/{id}/download` | `302` to a presigned URL, valid for 15 minutes |
| `…/download?mode=url` | `{"url": "…", "expires_at": "…"}` |
| `…/download?mode=stream` | The file itself, through Synapse |

Presigned URLs point at `SYNAPSE_S3_PUBLIC_ENDPOINT` when it's set, otherwise at `SYNAPSE_S3_ENDPOINT`; see [Configuration](configuration.md#object-storage). A client that can reach neither should use `?mode=stream`. The dashboard always streams.

Exports and their files are deleted with the rest of a project's old data after its [retention period](operations.md#retention).
