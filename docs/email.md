# Sending email

Services connected to Synapse can send email without integrating an email provider themselves. A service sends an `email.send` event, and Synapse sends the email, with the same retries, attempt history and monitoring as any other delivery.

```
 service ──► POST /v1/events ──► route ──► email_out connection ──► Resend ──► inbox
             type: email.send     (event_type: email.send)
```

The email format belongs to Synapse, not to a provider. Services never see which provider sends their email, so the provider can change without changing any service. Today the provider is [Resend](https://resend.com).

## Two ways to send

| | Platform account | The project's own account |
|---|---|---|
| Resend account and key | Synapse's, set once in the environment | The project's, on its connection |
| Sending domain | One of Synapse's verified domains | The project's own domain |
| Set up by | An admin switches it on per project | The project, alone |
| Connection | `email_out` **without** a secret | `email_out` with `secret.api_key` |

Most services should use the **platform account**: no Resend setup per service, and when Synapse's provider changes, they move with it. A project that must send from its own domain under its own Resend account uses its own key. Both can exist side by side, even in one project.

You need a project and an API key first; see [Getting started](getting-started.md).

## The platform account

### Configure it (once)

Set the account in Synapse's environment (see [Configuration](configuration.md#email)) and restart:

```sh
SYNAPSE_PLATFORM_EMAIL_PROVIDER=resend
SYNAPSE_PLATFORM_EMAIL_API_KEY=re_…
```

In Resend, create the key with **sending access** only, and limit it to the domains Synapse sends from. Verify those domains in Resend. Without these variables there is no platform account, and every `email_out` connection needs its own key.

### Let a project use it

An admin switches it on per project and lists the senders the project may use:

```sh
curl -H "$ADMIN" -X PATCH localhost:8080/v1/admin/projects/<project id> -d '{
  "platform_email": true,
  "allowed_senders": ["acme@notify.example.com"]
}'
```

| Setting | Default | Meaning |
|---|---|---|
| `platform_email` | `false` | The project may send through the platform account. |
| `allowed_senders` | `[]` | The addresses or domains the project's emails may come from. A domain allows that domain only, not its subdomains (list them separately). Required for the platform account. |

Only admins can change these; a project's own API key can read them (`GET /v1/project`) but not change them. That is what keeps tenants apart on a shared account: the key can send from any domain verified in it, so Synapse checks every email's `from` against the project's `allowed_senders` before it's sent. Give each tenant its own address (or subdomain), so no tenant can send as another.

### Connect

The project then creates an `email_out` connection **without** a secret, and a route to it as in step 3 below:

```sh
curl -H "$KEY" -X POST localhost:8080/v1/connections -d '{
  "name": "email", "kind": "email_out",
  "config": { "provider": "resend", "from": "Acme <acme@notify.example.com>", "reply_to": ["support@acme.com"] }
}'
```

This is refused unless the project has `platform_email` on and at least one allowed sender. If an admin switches `platform_email` off later, the project's emails fail at once (not retried), with the reason in the timeline.

### Each tenant still has its own look

On the shared account, a tenant keeps its own:

- **sender name**: `"Acme <acme@notify.example.com>"` shows as *Acme* in the inbox;
- **reply address**: `reply_to` can be any address, such as `support@acme.com`, so answers go to the tenant;
- **content**: subject, text and HTML come from the tenant's service;
- **statistics**: every email carries a `tenant` tag with the project's slug.

### A tenant that wants its own domain

To send as `@acme.com` while staying on the platform account, verify `acme.com` (or a subdomain such as `mail.acme.com`) in Synapse's Resend account (the tenant adds the DNS records Resend shows), then add it to the tenant's allowed senders:

```sh
curl -H "$ADMIN" -X PATCH localhost:8080/v1/admin/projects/<project id> -d '{ "allowed_senders": ["acme.com"] }'
```

Or the tenant uses its own Resend account, as below.

## The project's own account

The sender address (and so the domain), the Resend key and the allowed recipient domains are set on the connection. The project's `allowed_senders`, when an admin has set them, apply here too.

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

The API key is the connection's secret. It's encrypted, and never shown by the API, the dashboard or the [AI agent tools](ai-agents.md). Neither is the platform account's key.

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
    - a `from` that isn't one of the project's `allowed_senders`, or a connection without a key in a project that may no longer use the platform account (the email never reaches Resend);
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

To try the platform account the same way, put the key in `SYNAPSE_PLATFORM_EMAIL_API_KEY` instead, give the project `"allowed_senders": ["onboarding@resend.dev"]` and `"platform_email": true`, and leave out the connection's `secret`.

Add the route as above, then send an email `to` your own Resend sign-up address, or to one of the test addresses below. Check the result in the event's timeline (`GET /v1/events/{id}`), in your inbox, and under **Emails** in Resend, where it carries the `tenant` tag.

### Test addresses

Resend has test addresses that never reach a real inbox: `delivered@resend.dev` (delivered), `bounced@resend.dev` (bounces) and `complained@resend.dev` (marked as spam). They count against your Resend quota. Addresses at `example.com` are refused by Resend.
