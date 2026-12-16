# Permission matrix

Who may call each endpoint Omega serves, checked against the code and pinned
by tests. "Member" is a signed-in account with role `user`; "admin" holds every
ability (`app/policies/policies.go`, the `Before` hook and `Grant(admin, "*")`).
"Policy" means the answer comes from `app.Policy` (`internal/policy`), asked
with the ability named.

Authentication is a bearer access token (`Authorization: Bearer`) or, in cookie
mode, the `omega_access` cookie plus `X-CSRF-Token` on unsafe methods
(`internal/auth/auth.go`, `internal/auth/cookies.go`). An access token is
refused when its account is gone, its token version is stale (sign out
everywhere, password change) or its login family was revoked (sign-out, a
replayed refresh token).

## Auth (`routes/auth.go`)

| Route | Who | Limits and notes |
|---|---|---|
| `GET /api/auth/providers` | anonymous | list of enabled providers |
| `GET /api/auth/csrf` | anonymous | sets the readable `omega_csrf` cookie |
| `GET /api/auth/me` | authenticated | own account through the presenter |
| `POST /api/auth/register` | anonymous | `register` limiter + credential limiter (per address); password 12 chars to 72 bytes, not common; always 202 with the same body, free or taken address (no enumeration), no session opened |
| `POST /api/auth/login` | anonymous | credential limiter (per address) + failures per account **and address**, slowed down past 10 addresses' worth (`AllowSpread`); same answer and timing for unknown email and wrong password |
| `POST /api/auth/refresh` | holder of a refresh token | `refresh` limiter; CSRF when the token rides in the cookie; cookie in, cookie out (never tokens in the body); single use, replay revokes the family; refused past `auth.max_session` or after a token version bump |
| `POST /api/auth/logout` | holder of a refresh token | CSRF on cookies; revokes the family, its access tokens refused at once |
| `POST /api/auth/logout-all` | authenticated | bumps the token version, revokes every refresh token |
| `POST /api/auth/password` | authenticated | credential limiter; current password required; signs out everywhere, issues a fresh pair |
| `GET /api/auth/:provider` | anonymous | enabled providers only; state drawn by the server, kept in a signed HttpOnly Lax cookie scoped to the provider (10 min) |
| `GET /api/auth/:provider/callback` | anonymous with a matching trip cookie | state compared in constant time; provider calls bounded to 10 s; an address the provider did not verify is refused (403, the same answer whether an account holds it or not, nothing created); an unverified local account with the same email is reclaimed (password replaced, sessions cut) |

## Generated resources (`internal/api`, mounted in `routes/api.go`)

Every REST route sits behind `guard.Required()`, `resolveActor` and
`api.Authorize(can)`; GraphQL (`POST /graphql`) behind `guard.Required()`
(introspection only is public in local and testing), and every resolver asks
the same gate (`Registry.Protect`). List and create are asked up front; view,
update and delete once the row is loaded, with the row as policy subject. A row
outside the actor's ownership scope answers 404 (REST) or `null` (GraphQL).

| Resource | list | view | create | update | delete |
|---|---|---|---|---|---|
| `users` (registered, `Owner("id")`) | member: own row only; admin: all | member: own row; admin: all | admin | member: own row; admin: all | admin, never their own account; soft delete (the address can register again) |
| discovered table with `user_id` | policy `<table>.list` (admin by default), rows where `user_id` = actor unless `<table>.any` | same, `<table>.view` | not served (read-only) unless `AllowWrites` | not served | not served |
| other discovered table | policy `<table>.list` (admin by default) | policy `<table>.view` | not served | not served | not served |

The same rows and abilities apply to GraphQL: `<plural>`, `<plural>_count`,
`<singular>(id)`, `create_<singular>`, `update_<singular>`, `delete_<singular>`.
There are no nested relations: a GraphQL object only carries its own visible
columns.

Writes (mass assignment, `internal/api/input.go`): only writable fields are
kept; hidden, read-only and `deleted_at` columns are dropped; `Guarded`
columns are written only by holders of `<plural>.any`; the owner column is
stamped with the actor's id. On `users`, `role`, `email_verified_at`, `email`
and `currency` are guarded (the currency goes through `PUT
/api/settings/currency`).

Reads: `?per_page` is capped at 200, `?page` at 100000, GraphQL `limit` at 200
and `offset` at 20 000 000. Filters and sort only reach visible columns, at most
10 filters, 100 `__in` values, 128-character patterns with 8 wildcards. GraphQL
depth, field count, root fields and cost are bounded (`config/api.yaml`). A
database refusal answers a generic message on both transports.

### What discovery never publishes

Internal tables, even when allow-listed (`internalTable` in
`internal/api/discover.go`): `migrations`, `schema_migrations`,
`refresh_tokens`, `jobs`, `failed_jobs`, `schedule_locks`, `sessions`, `cache`,
`password_resets`, `password_reset_tokens`, `personal_access_tokens`,
`oauth_tokens`, `login_attempts`, `rate_limits`, `audit_logs`, every
`billing_*` table, `sqlite_*`, `pg_*`.

Columns hidden on every resource (REST bodies, filters, sort, GraphQL fields
and arguments, OpenAPI schemas and parameters): `password`, `secret`,
`token`, `salt`, `signature`, `otp`, `pin`, `api_key`, `private_key`, ...
and every name ending in `_password`, `_secret`, `_token`, `_hash`, `_key`,
`_salt`, `_signature`, `_code`, `_credential`, `_payload`; personal data
(`phone*`, `address*`, `ip`, `date_of_birth`, ...) unless lifted with
`Visible`; `email`/`*_email` on discovered tables.

Discovery mode: left empty it publishes every non-internal table only when
`APP_ENV` is local, development or testing; anywhere else (production,
staging, preview...) it publishes nothing unless `API_DISCOVERY` says so.

## Billing (`routes/billing.go`, only when `BILLING_ENABLED=true`)

| Route | Who | Notes |
|---|---|---|
| `POST /api/billing/webhook` | Stripe (signature) | HMAC-SHA256 over the raw body, timestamp within 5 min (max 15), body ≤ 256 KiB, livemode must match the key, each event applied once (ledger in the same transaction), a canceled subscription is never revived by a late event |
| `GET /api/billing/plans` | anonymous (own currency when signed in) | a price without a usable rate is quoted in the charged currency |
| `GET /api/billing/subscription` | authenticated | own subscription |
| `POST /api/billing/checkout` | authenticated | plan named, never priced; refused (409) while a subscription is live |
| `POST /api/billing/portal` | authenticated | own Stripe customer only |
| `POST /api/billing/cancel`, `/resume` | authenticated | own subscription only |

## Currency (`routes/currency.go`)

| Route | Who | Notes |
|---|---|---|
| `GET /api/currencies` | anonymous | catalogue and rates |
| `PUT /api/settings/currency` | authenticated | own account; a currency not on offer is refused |

## Realtime (`routes/realtime.go`, `internal/broadcast`)

| Route | Who | Notes |
|---|---|---|
| `GET /api/events?channels=` | authenticated | every channel must pass policy `broadcast.listen` (subject: the channel); a member hears `users.<own id>` only, admins every channel; no channel named means the caller's own channel, never the whole hub |
| `GET /api/ws` | authenticated, Origin allow-listed | same grant on opening and on every `subscribe`; messages ≤ 4 KiB, 64 channels per connection |

Both: at most 8 connections per account; the grant is asked again every 30 s
(account still there, same token version, access token not expired, each held
channel still allowed): a fallen account is disconnected, a revoked channel
dropped. Open more channels by redefining `broadcast.listen` through
`policies.Extend`.

## Operations and docs (`routes/security.go`, `routes/api.go`)

| Route | Who | Notes |
|---|---|---|
| `GET /api/health` | anonymous | version only in local and testing |
| `GET /api/metrics`, `/api/stats` | `METRICS_TOKEN` bearer (constant-time) or policy `metrics.view` (admin) | not served when neither is configured |
| `GET /api/openapi.json`, `/api/docs`, `/api/docs/assets/:file`, `GET /graphql` (GraphiQL) | public in local and testing; elsewhere policy `docs.view` (admin), 404 to anyone else | |

## Not exposed over HTTP

- Workers, scheduler and queue (`routes/workers.go`): in-process only.
- MCP (`omega mcp`, `internal/mcp`): JSON-RPC over stdin/stdout, no listener.

## Tests that pin the matrix

- `tests/integration/rg_authapi_permissions_test.go`: anonymous refusals on
  REST and GraphQL, member A vs member B on REST and GraphQL (filters, sort,
  count included), mass assignment, internal tables absent from REST, GraphQL
  and OpenAPI, secret columns masked in all three, discovered tables owned by
  `user_id`, discovery off outside development, realtime channel refusals,
  login CSRF, cookie refresh, logout ending the access token, GraphQL database
  errors masked.
- `tests/integration/graphql_policies_test.go`, `api_hardening_test.go`,
  `security_*_test.go`: pre-existing checks of the same rules.
- `internal/broadcast/grant_internal_test.go`, `internal/auth/*_internal_test.go`,
  `app/services/auth/rg_authapi_internal_test.go`,
  `app/services/billing/rg_authapi_internal_test.go`,
  `tests/unit/rg_authapi_auth_test.go`.
