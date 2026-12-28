# Users and roles

A **user** is a person, identified by their email. A user can belong to several projects, with one **role** in each. Users are managed by an admin, with the admin token.

!!! note "Logging in comes next"
    Users and roles exist now, but users can't log in yet. Email magic-link login and a dashboard for each user are the next steps. Until then the admin token and project API keys work as before, and `platform_admin` has no effect.

## Roles

| Role | May |
|---|---|
| **viewer** | View the project: events, timelines, deliveries, connections (never their secrets), health, reports and exports |
| **editor** | Everything a viewer may, plus retry failed deliveries and request exports |
| **owner** | Everything an editor may, plus manage members and API keys, and read the audit log |

Project settings (name, retention, email settings) stay with admins. A **platform admin** is a user who will have admin powers over every project once they log in.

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
