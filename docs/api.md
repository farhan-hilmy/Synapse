# API reference

**[Open the API reference →](reference/api.html)**

It's generated from [`api/openapi.yaml`](https://github.com/farhan-hilmy/Synapse/blob/main/api/openapi.yaml) (OpenAPI 3.1) every time the site is built, so it always matches the spec. A test in the repository keeps the spec matching the routes Synapse actually serves. Download the spec here: [openapi.yaml](reference/openapi.yaml). A running Synapse also serves it at `GET /v1/openapi.yaml`.

## Conventions

- **Base path** `/v1`. Requests and responses are JSON.
- **Authentication:**
    - `/v1/admin/*` takes the admin token.
    - Everything else takes a project API key, and acts on that project only.
    - Webhooks (`POST /v1/hooks/{id}`) are authenticated by the connection's secret instead.
    - All of these use `Authorization: Bearer <token>`.
- **Errors** look like this. `details.field` names the invalid field on a `422`.

    ```json
    { "error": { "code": "validation_failed", "message": "…", "details": { "field": "config.list_url" } } }
    ```

    | Status | `code` |
    |---|---|
    | 400 | `invalid_request` |
    | 401 | `unauthorized` |
    | 404 | `not_found` (also for another project's resources) |
    | 409 | `conflict` |
    | 413 | `payload_too_large` |
    | 422 | `validation_failed` |
    | 503 | `unavailable` |

- **Lists** page with `?limit=` (default 50, max 200) and `?cursor=`, and answer `{"items": [...], "next_cursor": "…" | null}`.
- **Idempotency**: `POST /v1/events` takes an `Idempotency-Key` header. Repeating it returns the existing event with `"duplicate": true`.
