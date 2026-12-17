# Use with AI agents

`synapse mcp` runs an [MCP](https://modelcontextprotocol.io) server. With it, an AI agent such as Claude Code can look at a project and answer questions like "why did this event fail?" or "is the orders connection healthy?". If you allow it, the agent can also retry deliveries, poll a connection or request an export.

The server talks to a running Synapse through the HTTP API, with one project's API key. The agent can only see and change what that key can, and only in that project. The server doesn't connect to the database and doesn't run any workers.

## Set it up

You need:

- a running Synapse (see [Getting started](getting-started.md));
- an API key for the project (see [Getting started](getting-started.md#2-create-a-project-and-an-api-key));
- the `synapse` binary, from `go build -o synapse ./cmd/synapse`.

Then add the server to Claude Code:

```sh
claude mcp add synapse \
  -e SYNAPSE_URL=http://localhost:8080 \
  -e SYNAPSE_API_KEY=syn_... \
  -- /path/to/synapse mcp
```

To let the agent change things as well, put `--allow-writes` at the end of the command (`-- /path/to/synapse mcp --allow-writes`).

Any MCP client that starts a server over stdio works the same way. Give it the command `synapse mcp`, plus the two environment variables.

!!! note "Using the container image"
    The image's binary works too: `podman run -i --rm -e SYNAPSE_URL -e SYNAPSE_API_KEY synapse mcp`. `-i` is required, because the protocol uses stdin. From inside a container, `localhost` is the container itself, so point `SYNAPSE_URL` at an address the container can reach.

## Settings

| Setting | |
|---|---|
| `SYNAPSE_URL` | Where Synapse is, e.g. `http://localhost:8080`. Required. |
| `SYNAPSE_API_KEY` | A project API key (`syn_...`). Required. |
| `--allow-writes` | Also offer the tools that change something. Off by default. |

The server checks the URL and the key when it starts. If either is wrong, it stops at once with a message saying which one. Logs go to stderr, because stdout carries the protocol.

## Tools

These tools are always available. None of them changes anything.

| Tool | What it returns |
|---|---|
| `get_project` | The key's project. |
| `list_connections` | Connections, newest first. Secrets are never shown; `has_secret` says whether one is set. |
| `get_connection` | One connection, with its [health](monitoring.md#connection-health) over a window (default `1h`). |
| `list_routes` | Routes, newest first. |
| `list_events` | Events, newest first, without payloads. Filters: `type`, `status`, `source_connection_id`, `from`, `to`. |
| `get_event` | One event's [timeline](monitoring.md#events): payload, deliveries and every attempt. |
| `get_summary` | Activity between two times, default the last 24 hours. |
| `list_exports`, `get_export` | Exports and their status. |

These are only available with `--allow-writes`:

| Tool | What it does |
|---|---|
| `retry_delivery` | Retries a dead delivery, with a fresh attempt budget. |
| `poll_now` | Polls a `poll_http` connection now, and returns what the poll found. |
| `create_export` | Requests a CSV or JSON Lines file of events (see [Exports](exports.md)). |

Without `--allow-writes`, the write tools aren't listed at all, so an agent can't call them.

## Limits

These keep a busy project from filling the agent's context:

- **Lists** return 20 items by default and at most 50. To get more, the agent asks for the next page with `next_cursor`.
- **Event payloads** over 32 KiB are left out of `get_event`, with a note giving the payload's size. To see such a payload, export the event.

When the API refuses a request, the agent gets the API's message as a tool error, for example `only a dead delivery can be retried (HTTP 409, conflict)`. The server keeps running.

## What to ask

- "Which events failed in the last hour, and why?"
- "Is the `orders-hook` connection healthy? When did it last get an event?"
- "Summarize yesterday's deliveries and their most common errors."
- With `--allow-writes`: "The receiver is back up. Retry the dead deliveries from this morning."
