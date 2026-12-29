# Audit log

Synapse records who did what: who signed in, who invited whom, who created or revoked a key, who changed a setting, a connection or a route. Owners see their project's log in the dashboard; admins see everything, in the dashboard and through the API.

## What each entry says

| Field | Example |
|---|---|
| When | `2026-12-29 09:14:03 UTC` |
| Who | a user (by email), the admin token (`Admin`), a project API key (by its prefix, `syn_ab12cd34…`), or someone not signed in |
| From | the client's IP address (behind a reverse proxy, set `SYNAPSE_TRUST_PROXY_HEADERS=true`) |
| Project | the project it happened in, if any |
| Action | e.g. `member.role_changed` |
| Target | what it was done to, e.g. the member's email or the key's name |
| Details | what changed, e.g. `{"changes": {"role": {"from": "editor", "to": "viewer"}}}` |

## What's recorded

| Area | Actions |
|---|---|
| Signing in | `login.succeeded` (email link, invitation or admin token), `login.failed` (a sign-in link that didn't work, a wrong admin token), `logout` |
| Members | `invitation.sent`, `invitation.cancelled`, `invitation.accepted`, `member.added`, `member.role_changed`, `member.removed`, `member.left` |
| API keys | `api_key.created`, `api_key.revoked` |
| Projects | `project.created`, `project.updated` (name, `retention_days`, `platform_email`, `allowed_senders`, with old and new values) |
| Users | `user.created`, `user.updated` (name), `user.disabled`, `user.enabled`, `user.platform_admin_granted`, `user.platform_admin_revoked` |
| Configuration (API) | `connection.created`, `connection.updated`, `connection.deleted`, `route.created`, `route.updated`, `route.deleted` |
| Operations | `delivery.retried`, `export.requested` |

For connections and routes, an update lists the fields that changed (for example `["name", "secret"]`), not their values.

**Never recorded:** secrets, tokens (API keys, sign-in links, invitations, sessions), and email contents. Events and their payloads aren't part of the audit log either: see [Monitoring](monitoring.md).

Every entry is written in the same database transaction as the change itself, so a change can't happen without its entry.

## Reading it

**In the dashboard:**

- **Owners** open **Activity** on a project's page. Editors and viewers don't have it.
- **Admins** (the admin token and platform admins) also have **Activity in all projects** on the projects page.

Filter by person (an email, a key prefix, or `admin`) and by action. Pages show 50 entries, newest first.

**With the API** (admin token):

```sh
curl -H "Authorization: Bearer $SYNAPSE_ADMIN_TOKEN" \
  "localhost:8080/v1/admin/audit?project_id=<project id>&action=api_key.created"
```

Parameters: `project_id`, `actor` (an email, a key prefix, or `admin`), `action`, `limit` (up to 200) and `cursor`. The answer is a page, like other lists: `{"items": [...], "next_cursor": "..."}`.

## How long it's kept

Entries are kept for **365 days**, whatever the project's `retention_days`, and then deleted by the hourly retention job. The log is append-only: the database refuses to change an entry, or to delete one before it's 365 days old.
