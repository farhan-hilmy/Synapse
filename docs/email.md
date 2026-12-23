# Sending email

Services connected to Synapse can send email without integrating an email provider themselves. A service sends an `email.send` event, and Synapse sends the email, with the same retries, attempt history and monitoring as any other delivery.

```
 service ──► POST /v1/events ──► route ──► email_out connection ──► Resend ──► inbox
             type: email.send     (event_type: email.send)
```

The email format belongs to Synapse, not to a provider. Services never see which provider sends their email, so the provider can change without changing any service. Today the provider is [Resend](https://resend.com).

## Set it up

You need a project and an API key first; see [Getting started](getting-started.md).

Everything about sending email is set on the connection, not in Synapse's environment: the sender address (and so the domain), the Resend API key and the allowed recipient domains. Each project brings its own Resend account and sender. There is nothing to add to `.env`.

1. In Resend, verify the domain you send from, and create an API key. A key with **sending access** only is enough. To try it before verifying a domain, see [below](#try-it-before-you-verify-a-domain).
2. Create an `email_out` connection with the key:

    ```sh
    curl -H "$KEY" -X POST localhost:8080/v1/connections -d '{
      "name": "email", "kind": "email_out",
      "config": {
        "provider": "resend",
        "from": "Acme <notifications@acme.com>",
        "reply_to": ["support@acme.com"]
      },
      "secret": { "api_key": "re_…" }
    }'
    ```

3. Route `email.send` events to it. A route to an `email_out` connection must have `event_type: email.send`.

    ```sh
    curl -H "$KEY" -X POST localhost:8080/v1/routes -d '{
      "name": "email", "event_type": "email.send",
      "destination_connection_id": "<connection id>"
    }'
    ```

| Setting | Meaning |
|---|---|
| `provider` | `resend`. |
| `from` | The default sender, used when an email doesn't set one. |
| `reply_to` | The default reply-to addresses. |
| `allowed_recipient_domains` | Optional. When set, emails can only go to these domains (exact match; list subdomains separately). Use it when the services sending through the connection should only reach known domains. |
| `timeout_sec` | How long to wait for the provider (default 10). |

The API key is the connection's secret. It's encrypted, and never shown by the API, the dashboard or the [AI agent tools](ai-agents.md).

## Send an email

```sh
curl -H "$KEY" -H "Idempotency-Key: order-42-receipt" -X POST localhost:8080/v1/events -d '{
  "type": "email.send",
  "payload": {
    "to": ["customer@example.com"],
    "subject": "Your receipt",
    "html": "<p>Thanks for order 42</p>",
    "tags": { "kind": "receipt" }
  }
}'
```

| Field | |
|---|---|
| `from` | `"Name <address>"` or an address. Defaults to the connection's `from`. |
| `to` | Required. An address or a list. `to`, `cc` and `bcc` together: at most 50. |
| `cc`, `bcc` | Optional. An address or a list. |
| `reply_to` | Optional. Defaults to the connection's `reply_to`. |
| `subject` | Required. One line. |
| `text`, `html` | At least one. Without `text`, plain text is made from the HTML. |
| `headers` | Optional custom headers, such as `X-Entity-Ref-ID`. Headers set from the fields above (From, To, Subject, …) can't be overridden. |
| `tags` | Optional, at most 20. Names and values: ASCII letters, digits, `_` and `-`. |

Unknown fields are refused, so a typo like `"body"` fails instead of sending an empty email.

Synapse adds a `tenant` tag with the project's slug to every email, so Resend's statistics can be split by project.

## What happens to an email

- **It's sent once.** The delivery's ID is Resend's idempotency key. If an attempt times out after Resend has already sent the email, the retry doesn't send it again. Resend remembers keys for 24 hours, which is longer than a delivery's automatic retries take.
- **Temporary problems are retried** with the usual [backoff](delivery.md): Resend being down (5xx), rate limits and quotas (429).
- **Problems that retrying can't fix fail at once**, without using up the other attempts:
    - an email that doesn't match the format, such as a missing subject or a recipient domain that isn't allowed (the email never reaches Resend);
    - Resend refusing it, for example because the sender's domain isn't verified or the API key is wrong.
- **Everything is in the event's timeline:** each attempt with Resend's answer, including the email's ID in Resend, or its error message.

```json
"attempt_history": [{
  "attempt": 1, "outcome": "permanent_error", "http_status": 403,
  "error": "Resend: HTTP 403 Forbidden (validation_error): The acme.com domain is not verified."
}]
```

Connection health, the summary report and exports count email deliveries like any others.

!!! note "Retrying a dead email by hand"
    A dead delivery can be [retried](delivery.md) with `POST /v1/deliveries/{id}/retry`. It keeps its idempotency key, so within 24 hours Resend won't send an email it already sent. After 24 hours, a manual retry sends the email again.

## Testing

### Try it before you verify a domain

Resend lets every account send from its shared address `onboarding@resend.dev`, but **only to the email address the Resend account was signed up with**. Any other recipient is refused with HTTP 403, which Synapse records as a permanent error.

```sh
curl -H "$KEY" -X POST localhost:8080/v1/connections -d '{
  "name": "email", "kind": "email_out",
  "config": { "provider": "resend", "from": "Synapse <onboarding@resend.dev>" },
  "secret": { "api_key": "re_…" }
}'
```

Add the route as above, then send an email `to` your own Resend sign-up address, or to one of the test addresses below. Check the result in the event's timeline (`GET /v1/events/{id}`), in your inbox, and under **Emails** in Resend, where it carries the `tenant` tag.

### Test addresses

Resend has test addresses that never reach a real inbox: `delivered@resend.dev` (delivered), `bounced@resend.dev` (bounces) and `complained@resend.dev` (marked as spam). They count against your Resend quota. Addresses at `example.com` are refused by Resend.
