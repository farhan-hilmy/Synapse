# Users and roles

A **user** is a person, identified by their email. A user can belong to several projects, with one **role** in each. Users are managed by an admin, with the admin token.

Users sign in to the dashboard with a link sent by email ([below](#signing-in)). There they see the projects they are members of, and can do what their role allows ([In the dashboard](#in-the-dashboard)).

## Roles

| Role | May |
|---|---|
| **viewer** | View the project: events, timelines, deliveries, connections (never their secrets), health, reports and exports |
| **editor** | Everything a viewer may, plus retry failed deliveries and request exports |
| **owner** | Everything an editor may, plus manage members and API keys, and read the [audit log](audit.md) |

Project settings (name, retention, email settings) stay with admins. A **platform admin** is a user who sees every project in the dashboard, like the admin token.

Every project keeps **at least one owner**. Demoting or removing the last owner answers `409`: make someone else an owner first.

## Create a user

```sh
ADMIN="Authorization: Bearer $SYNAPSE_ADMIN_TOKEN"
curl -H "$ADMIN" -X POST localhost:8080/v1/admin/users -d '{"email": "ana@example.com", "name": "Ana Lima"}'
# {"id":"<user id>","email":"ana@example.com","name":"Ana Lima","platform_admin":false,…,"projects":[]}
```

The email is stored in lowercase, must be a bare address (not `Ana <ana@example.com>`), and can belong to only one user (`409` otherwise). It can't change later, because it's how the person logs in.

Find a user by email with `GET /v1/admin/users?email=ana@example.com`. `GET /v1/admin/users/{id}` shows the user and the projects they belong to.

## Give someone a project

Make the user the first owner when you create the project:

```sh
curl -H "$ADMIN" -X POST localhost:8080/v1/admin/projects \
  -d '{"slug": "acme", "name": "Acme", "owner_user_id": "<user id>"}'
```

If that user doesn't exist or is disabled, the answer is `422` and no project is created.

Add a member to an existing project, or change their role, with `PUT`:

```sh
curl -H "$ADMIN" -X PUT localhost:8080/v1/admin/projects/<project id>/members/<user id> -d '{"role": "editor"}'
```

It answers `201` when the user is added and `200` when their role changes.

| Request | Does |
|---|---|
| `GET /v1/admin/projects/{id}/members` | Lists the members, owners first |
| `PUT /v1/admin/projects/{id}/members/{user_id}` | Adds a member or changes their role |
| `DELETE /v1/admin/projects/{id}/members/{user_id}` | Removes a member (`404` if they aren't one) |

## Disable a user

```sh
curl -H "$ADMIN" -X PATCH localhost:8080/v1/admin/users/<user id> -d '{"disabled": true}'
```

A disabled user keeps their memberships, so turning them back on (`{"disabled": false}`) restores their access, but they can't log in or be made a new project's first owner. They still count as an owner, so disabling someone never leaves a project without one. The same `PATCH` changes `name` and `platform_admin`.

Project API keys are separate from users: they belong to the project, not to a person, and keep working whatever happens to the users.

## Signing in

There are no passwords. On the dashboard's sign-in page (`/ui/login`), a user enters their email address and gets a one-time link:

1. If the address belongs to an active user, Synapse emails a link. The page always answers "if that address has an account, a sign-in link is on its way", so it can't be used to find out who has an account.
2. The link works **once**, within **15 minutes**. Opening it shows a **Sign in** button; the sign-in happens when it's pressed, so mail scanners that open links don't use it up.
3. The session lasts **12 hours** after it was last used, and **7 days** at most. **Log out** ends it.

The admin token still signs in too (under "Sign in with the admin token"), and sees every project.

**Limits:** at most 5 links per address and 20 requests per IP address per hour. Requests beyond that get the same answer, and no email.

**Security:**

- Only SHA-256 hashes of links and sessions are stored.
- The session cookie is `HttpOnly` and `SameSite=Strict`, and `Secure` when `SYNAPSE_PUBLIC_URL` is `https://`.
- Forms posted from another site are refused, and signed-in forms carry a per-session token.
- Disabling a user ends all their sessions and voids their unused links at once. Turning them back on doesn't revive old sessions.

**Setting it up:** the sign-in email goes out through the [platform email account](email.md#the-platform-account). Set `SYNAPSE_PUBLIC_URL` and `SYNAPSE_LOGIN_EMAIL_FROM` ([Configuration](configuration.md#dashboard-sign-in)). Without them, the sign-in page says so and only the admin token works.

## In the dashboard

| | viewer | editor | owner | admin |
|---|:-:|:-:|:-:|:-:|
| See the project: summary, connections and their health, events, timelines, exports | ✓ | ✓ | ✓ | ✓ |
| Download exports | ✓ | ✓ | ✓ | ✓ |
| Retry a dead delivery (on the event's page) | | ✓ | ✓ | ✓ |
| Request an export (on the project's page) | | ✓ | ✓ | ✓ |
| Manage members and invitations, create and revoke API keys | | | ✓ | ✓ |
| Leave the project | ✓ | ✓ | ✓ | |
| Read the project's [audit log](audit.md) (Activity) | | | ✓ | ✓ |

**admin** is the admin token or a platform admin.

- The project list shows only the projects a user belongs to, with their role. A project they don't belong to answers "not found", so its existence isn't revealed.
- The header shows who is signed in and their role in the project being viewed.
- Buttons a role may not use aren't shown, and the server refuses the action anyway, whatever the page shows.
- Owners (and admins) get **Members** and **API keys** links on the project's page. For everyone else those pages and their actions answer "not found".

## Managing members

On a project's **Members** page an owner can:

- **Change a member's role**: pick it in the list and press **Change**.
- **Remove a member**: they lose access to the project at once.
- **Invite someone** by email, with a role. If the address has no account yet, one is created. The email has a link that works **once**, within **7 days**. Opening it shows a **Join and sign in** button; pressing it adds the membership and signs the person in, so they don't need a separate sign-in link. Inviting the same address again replaces the earlier invitation, and people who are already members, or whose account is disabled, can't be invited.
- **Cancel a pending invitation**: its link stops working.

At most 20 invitations per project per hour. Invitations use the same email setup as [signing in](#signing-in); without it, the page says so and members are managed with the admin API above.

Any member can **leave** a project from its page. The rule that every project keeps at least one owner holds everywhere: the last owner can't demote themselves, be removed, or leave until someone else is an owner.

## Managing API keys

On a project's **API keys** page an owner can:

- **Create a key** with a name. Its token is shown **once**, on the page right after it's created: copy it then. Synapse stores only a hash.
- **See the keys**: name, prefix, when each was created and last used, and who created it (a user's email, or "Admin" for keys made with the admin token). The API shows the creator as `created_by`.
- **Revoke a key**, after a confirmation page. Requests with it are refused from that moment; this can't be undone.

Keys still belong to the project, not to the person who created them: they keep working when that person leaves or is disabled.
