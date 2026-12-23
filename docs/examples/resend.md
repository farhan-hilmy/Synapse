# Example: Resend (email status webhooks)

Sending an email doesn't mean it arrived. [Resend](https://resend.com) reports what happened next (delivered, bounced, marked as spam, delayed) with webhooks. Synapse receives them on a `webhook_in` connection, stores each as an event, and routes the ones a service cares about, for example bounces to the service that sent the email.

Resend signs its webhooks with [Svix](https://www.svix.com), which many other services use too. `auth: svix` checks that signature.

## How Resend sends webhooks

| What | Where Resend puts it | Synapse setting |
|---|---|---|
| Signature | `svix-signature: v1,<base64 HMAC-SHA256 of "<svix-id>.<svix-timestamp>.<body>">` | `auth: svix`, with the `whsec_…` signing secret as the connection's secret |
| Time | `svix-timestamp` (Unix seconds) | Must be within 5 minutes of Synapse's clock, either way, so a captured request can't be replayed later |
| Event type | The body's `type`: `email.delivered`, `email.bounced`, `email.complained`, `email.delivery_delayed`… | `event_type_path: type`, `event_type_prefix: resend.` gives `resend.email.bounced` |
| Message ID | `svix-id`; a retry keeps the same ID | `idempotency_header: svix-id`, so a retry is a duplicate |
| Body | The status as JSON, with the email's ID in `data.email_id` | The event's payload |

```json
{
  "name": "resend-status", "kind": "webhook_in",
  "config": {
    "auth": "svix",
    "event_type_path": "type", "event_type_prefix": "resend.",
    "idempotency_header": "svix-id"
  },
  "secret": { "key": "whsec_…" }
}
```

During a secret rotation, Svix sends one signature per secret, separated by spaces; one valid signature is enough.

## Set it up

Resend must reach `POST /v1/hooks/{connection_id}` over HTTPS. **Expose only that path**: the admin API and the dashboard must stay private.

1. Create the connection above. You don't have the signing secret yet, so give it a placeholder `whsec_` secret for now, or create it right after step 2.
2. In Resend, under **Webhooks**, add an endpoint `https://<public host>/v1/hooks/<connection id>` and choose the events. Resend shows the endpoint's **signing secret** (`whsec_…`).
3. Put that secret on the connection:

    ```sh
    curl -H "$KEY" -X PATCH localhost:8080/v1/connections/<connection id> -d '{"secret": {"key": "whsec_…"}}'
    ```

4. Route the statuses a service needs, for example bounces and spam complaints to the app that sends the email:

    ```sh
    curl -H "$KEY" -X POST localhost:8080/v1/routes -d '{
      "name": "bounces", "source_connection_id": "<connection id>",
      "event_type": "resend.email.bounced",
      "destination_connection_id": "<the app'"'"'s http_out connection>"
    }'
    ```

    Add a second route for `resend.email.complained`. Statuses without a route are still stored and can be searched, monitored and exported.

A request with a wrong or missing signature, or a timestamp more than 5 minutes off, is answered `401`. Check that the server's clock is synchronized.

## Emails sent through Synapse

The email's ID in the webhook (`data.email_id`) is the one Synapse recorded in the `email.send` delivery's attempt, so a status can be matched to the email that caused it.

!!! note "The platform email account"
    Webhooks for emails sent through the [platform account](../email.md#the-platform-account) arrive at the one endpoint you set up in Synapse's Resend account, for every tenant. Sending each tenant's statuses to its own project isn't built in yet. But every email carries a `tenant` tag with the project's slug, and Resend includes it in the webhook as `data.tags.tenant`. So in the project that receives them, a route filter such as `[{"path": "payload.data.tags.tenant", "op": "eq", "value": "acme"}]` can send Acme's bounces to Acme's app.

## Tested with Resend

This was checked against Resend itself, through a temporary public URL:
- Synapse sent two emails through the platform account, to `delivered@resend.dev` and `bounced@resend.dev`.
- Resend's signed webhooks arrived as `resend.email.sent`, `resend.email.delivered` and `resend.email.bounced`.
- Each was keyed by its `svix-id`. The bounce carried `data.tags.tenant`.
- A forged request to the same URL was refused with `401`.

An integration test also sends Resend-shaped requests signed like Svix. It checks that they're accepted and typed, that a retry is a duplicate, and that bounces are routed on. A wrong secret, a changed body, an old or future timestamp, or a missing signature is refused. Unit tests check the signature against [Svix's published example](https://docs.svix.com/receiving/verifying-payloads/how-manual).
