# Architecture

This document describes how Omega is put together as of the current `main`.
It is checked against the code: the import rules below are enforced by
`tests/arch/architecture_test.go`, and the generators by
`tests/generators/generators_test.go`. When the code and this page disagree,
the code is right and this page has a bug.

## One module, two halves

The repository is a single Go module named `omega`. It is at the same time
the framework and the skeleton of an application built on it.

| Directory | Role |
|---|---|
| `internal/` | the framework: kernel, router, generated API, auth, queue, scheduler, and the other services |
| `omega.go` | the facade: `omega.Boot`, `omega.DB()`, `omega.Dispatch`, `omega.Emit`, `omega.Notify`, `omega.Allows`, `omega.Model[T]`, `omega.Bind` / `omega.Make[T]`, type aliases (`omega.Job`, `omega.Message`, `omega.App`) |
| `app/` | the application: models, requests, services, presenters, controllers, policies, jobs, listeners, rules |
| `routes/` | the wiring: which routes, guards, middleware, workers and scheduled tasks exist |
| `database/` | migrations, seeds and factories, registered through `init()` |
| `config/` | one YAML file per namespace (`app.yaml` gives `app.*`) |
| `cmd/omega/` | the Cobra CLI, the `make:*` stubs and the `web:*` starter kits |
| `tests/` | `unit/`, `integration/`, `arch/` (import rules), `generators/` (generated code compiles) |

### Framework packages (`internal/`)

| Package | Responsibility |
|---|---|
| `kernel` | boot sequence, configuration loading and interpolation, logger (request log with credentials redacted from the query and the signed-in user id), service container, global middleware, JSON error handler, security headers, CORS check, rate limiters wiring |
| `ratelimit` | fixed-window rate limit counters, in memory or in the shared `rate_limits` table (atomic conditional updates, expired windows purged), with an in-process fallback when the database fails |
| `router` | Fiber wrapper, named routes and URL building, route model binding (`omega.Model[T]`) |
| `api` | the registry: schema discovery, REST handlers, OpenAPI document, GraphQL schema and its cost guard, embedded Swagger UI and GraphiQL, filters and limits |
| `auth` | JWT guard (HS256), revocable refresh tokens grouped in families, token version, cookie transport with CSRF, per-account sign-in attempts, OAuth providers through goth |
| `audit` | the audit trail (`audit_logs`): GORM callbacks on the tables of `config/audit.yaml` (users), each change in one transaction with its entry, secret columns redacted; actor (account id, client IP) put in the request context by the auth guard; `Record` for sign-ins, `Prune` for retention |
| `validation` | `Bind[T]`: parse and validate against `validate:"..."` tags, uniform 422 error, custom rules |
| `policy` | ability registry: `Define`, `Before` hooks, `Allows`, and the `can(ability)` middleware |
| `queue` | database-backed job queue: store, worker, retries with backoff, heartbeat, unique keys, metrics |
| `scheduler` | clock-aligned periodic and daily tasks, a database lock so each slot runs once across replicas |
| `events` | in-process bus with synchronous and deferred listeners |
| `cache` | in-memory key-value store with TTL and `Remember` (one build under concurrency) |
| `mail` | `log` and `smtp` drivers |
| `storage` | local disk confined to its root (no path or symlink escapes) |
| `broadcast` | hub for server-sent events and WebSocket |
| `notify` | notifications delivered through the `mail` and `broadcast` channels |
| `observability` | Prometheus metrics per route, collectors, JSON snapshot |
| `billing` | Stripe client over `net/http`, signed and idempotent webhook |
| `currency` | ECB reference rates, cache, conversion and formatting |
| `database` | GORM connection manager (SQLite, PostgreSQL, MySQL), migration runner with a cross-process lock, seeders |
| `mcp` | the Model Context Protocol server behind `omega mcp`, implemented by hand over JSON-RPC 2.0 |

## Import rules

Go itself rejects import cycles; the rules below go further and are checked
by `tests/arch/architecture_test.go`, which parses every production file of
the module with `go/parser`. `_test.go` files are not checked.

- **The framework does not depend on the application.** `internal/**` imports
  neither `app/**`, `routes`, `database/**` nor `cmd/**`, and never the
  facade. Rows the framework owns are declared in the framework
  (`auth.LoginAttempt`, `queue.Job`, `scheduler.ScheduleLock`) and
  `app/models` keeps aliases for them. No edge of this kind is tolerated: a
  new one fails the test.
- **The facade only wraps the framework.** `omega.go` imports `internal/**`
  and nothing from the application.
- **The application uses the framework, it does not boot it.** Code in `app/`
  may import framework packages (`validation`, `auth`, `policy`, `events`,
  `mail`, `billing`, `currency`, ...), but never `internal/kernel`,
  `internal/router`, `routes` or `cmd`.
- **Layers inside `app/`:**

  | Package | May import | Must not import |
  |---|---|---|
  | `models` | the standard library, GORM, framework types | any other `app/` layer |
  | `requests` | `models`, `internal/validation` | services, presenters, controllers, policies, jobs, listeners |
  | `services` | `models`, `requests`, framework packages | controllers, presenters, `routes` |
  | `presenters` | `models`, framework types | controllers, services, requests, policies |
  | `policies` | `models`, `internal/policy` | controllers, services, presenters, requests |
  | `controllers` | everything above | `routes`, `database` |
  | `jobs`, `listeners` | `models`, services, framework packages | `routes` |

- **Only controllers speak HTTP.** Inside `app/`, only `app/controllers/**`
  imports Fiber. A service takes a `context.Context`, so the same code runs
  from a request, a job, the CLI or the MCP server.
- **Controllers do not query the database.** They parse, call a service and
  answer; GORM belongs to the services. No controller is exempt any more
  (`app/controllers/currency` now goes through its service).
- **`database/`** (migrations, seeds, factories) stays below the services: it
  imports `models` and `internal/database`, never services, controllers,
  presenters or `routes`.
- **`routes`** wires everything and is imported only by `cmd/omega`.

The earlier wording "application code never imports `internal/` except
`validation`" did not match the code and has been replaced by the rules above.

## Boot

`omega.Boot` (`internal/kernel/app.go`) runs in this order:

1. Move to the project root (the nearest directory holding `config/app.yaml`).
2. Load `config/*.yaml`. `${VAR}` and `${VAR:-default}` placeholders are
   substituted on the raw bytes, then Viper reads the result; environment
   variables and `.env` win.
3. Open the default database connection (`internal/database`).
4. Build the services: events, scheduler, cache, currency, metrics,
   broadcast, policy registry, queue (when a database is open), mailer,
   storage disk.
5. Build the HTTP stack (skipped by `WithoutHTTP`): Fiber with the JSON error
   handler, body limit, timeouts and trusted proxies, then the global
   middleware.
6. Fill the global container, which the facade reads.

The CLI picks one of three boots (`cmd/omega/serve.go`):

| Boot | Used by | Registers |
|---|---|---|
| `bootWeb` | `serve` (and `dev`, which runs `serve` under air), `routes`, the MCP route and OpenAPI tools | `routes.RegisterAPI`: API, auth, docs, currency, billing, and (outside testing) the workers |
| `bootWorker` | `queue:work`, `queue:failed`, `queue:retry`, `queue:flush`, `schedule:run`, `schedule:list` | `routes.RegisterWorkers`: job handlers, event listeners, scheduled tasks |
| `bootCLI` | migrations, `db:seed`, the MCP schema tool | nothing beyond the kernel |

`serve` refuses to start while migrations are pending when
`database.require_migrated` is true (the default in production).

## Request lifecycle

Global middleware, in order (`internal/kernel/app.go`, `bootHTTP`):

1. `recover`: a panic becomes a 500 rendered by the error handler.
2. Security headers: `nosniff`, `X-Frame-Options`, referrer and permissions
   policies, HSTS outside local, a strict CSP on `/api/*` and `/graphql`.
3. CORS from `app.cors.origins` (`*` with credentials is refused at boot).
4. Request id, then the request logger.
5. Metrics per route.
6. `Cache-Control: no-store` on `/api/auth/*` and authenticated answers.
7. The optional global rate limiter (`RATELIMIT_MAX`).

Every limiter (global, credentials, registration, refresh) counts through
`App.RateLimiter` (`internal/kernel/ratelimit.go`). `app.ratelimit.store`
(`RATELIMIT_STORE`: `auto`, `database`, `memory`) picks the counters: `auto`
uses the `rate_limits` table on PostgreSQL and MySQL, so a limit holds across
every replica instead of being multiplied by their number, and memory on
SQLite (one process). `app.ratelimit.global_store` (`RATELIMIT_GLOBAL_STORE`)
may keep the global limiter in memory to spare one write per request. When
the shared counters fail, the process counts alone in memory meanwhile (a
per-replica limit, never no limit, and never a refusal caused by the store),
logs a warning once a minute and counts it in
`omega_ratelimit_store_errors_total`.

### A generated resource (REST)

`routes/api.go` mounts the registry on `/api` with
`guard.Required()`, `resolveActor` and `api.Authorize(can)`:

```
Fiber
  -> global middleware
  -> guard.Required()            JWT from the bearer header or the omega_access cookie (+ CSRF on unsafe methods)
  -> resolveActor                loads the user into Locals, so handlers and resolvers see it through the context
  -> api.Authorize(can)          asks "<plural>.list" / "<plural>.create" up front
  -> registry handler            internal/api/rest.go: list, show, create, update, delete
       -> load the row, scoped to the owner when the resource declares Owner(...)
       -> policy check on the row for view, update, delete (the row is the subject)
       -> validate the input against the column types and Guarded/Hidden options
       -> GORM query
  -> JSON (hidden columns never leave: password, secret, token, *_hash, *_key, and any api.Hidden)
```

### GraphQL

`POST /graphql` runs `registry.GraphQLGuard()` (depth, field, root field and
complexity limits computed before execution), the GraphQL authentication,
`resolveActor`, then the graphql-go handler through the `net/http` adaptor.
The resolvers ask the same gate as REST through `registry.Protect(...)`; a
registry without a gate refuses every resolver, so a schema can never be
served without policies.

### A hand-written endpoint

The authentication, billing and currency endpoints follow the application
layers:

```
route (routes/auth.go) -> limiter / throttle / guard / CSRF
  -> controller            parse:  validation.Bind[requests.X](c), 422 on failure
                           call:   service.Method(c.Context(), body)
                           answer: presenter.View(result), never a raw model
  -> service               business rules, transactions, framework services
  -> models                GORM rows
```

Errors are returned, not written: the kernel's error handler renders every
error as `{"error", "status"}` (plus `errors` per field for a 422) and hides
internal messages outside debug.

## Schema discovery

At boot, `routes.RegisterAPI` registers the models declared by hand
(`api.Register` / `api.RegisterWith`, for instance `users` with
`Owner("id")`, `Hidden(...)`, `Guarded(...)`), then calls
`registry.DiscoverWith` with the mode resolved by `api.ResolveDiscovery`:

| Mode | Publishes |
|---|---|
| `all` (default in local and testing) | every table that is not internal |
| `allowlist` | the tables in `api.discovery_tables` |
| `none` (default in production) | only the declared models |

Discovery reads the tables and column types from the GORM migrator. Internal
tables (`migrations`, `refresh_tokens`, `jobs`, `login_attempts`,
`schedule_locks`, `rate_limits`, the `billing_*` tables, and the like) are never published,
even when allow-listed. A discovered table is read-only. Each published
resource gets REST routes, a path in `/api/openapi.json` and a type, a list,
a count and (when writable) mutations in the GraphQL schema, all from the same
description, so the three can not drift apart.

## Authentication

- **Tokens.** `internal/auth` signs short-lived access tokens (HS256 with
  `AUTH_SECRET`, at least 32 bytes outside testing) and long-lived refresh
  tokens stored in `refresh_tokens`. A refresh rotates the token inside its
  family; replaying a rotated token revokes the whole family.
- **Token version.** Each user has a `token_version` signed into its access
  tokens. "Sign out everywhere" and a password change bump it, so older access
  tokens are refused on the next request, not at expiry.
- **Two transports.** Browsers get `HttpOnly` cookies (`omega_access`,
  `omega_refresh` scoped to `/api/auth`, and a readable `omega_csrf` for the
  double-submit header). API clients send `X-Omega-Auth: bearer` and receive
  the tokens in the body.
- **Brute force.** Per-address limiters on credentials, registration and
  refresh, shared by every replica through `rate_limits`, and a per-account
  counter of failed sign-ins in `login_attempts`.
- **OAuth.** `routes/auth.go` mounts `/api/auth/:provider` and its callback;
  the providers come from the environment (goth).
- **Policies.** `app/policies` registers abilities on `internal/policy`.
  Admins hold every ability through a `Before` hook. The same registry
  answers the REST middleware, the row checks and the GraphQL resolvers.

## Queue, events, scheduler

- **Queue** (`internal/queue`): jobs are rows in `jobs`. A worker claims one
  with `FOR UPDATE SKIP LOCKED` on PostgreSQL and MySQL, or an atomic
  `UPDATE ... RETURNING` on SQLite, keeps a heartbeat, and fences every status
  write on the attempt number. Failures retry with capped exponential backoff
  and jitter, then land in `failed`. `UniqueKey` makes a dispatch idempotent
  through a unique index. Delivery is at least once.
- **Events** (`internal/events`): `Listen` runs in the emitter's goroutine,
  `ListenAsync` after it; the bus waits for deferred listeners on shutdown.
  `routes/workers.go` turns `user.registered` into a `welcome_email` job.
- **Scheduler** (`internal/scheduler`): `Every` fires on multiples of its
  interval, `DailyAt` at a clock time. Before running a slot a replica takes it
  in `schedule_locks`, so with several schedulers each slot runs once. The
  tasks registered in `routes/workers.go` purge expired tokens and sign-in
  attempts, sweep old jobs and refresh exchange rates.

## Configuration

Each `config/<name>.yaml` is namespaced by its file name and read through
`omega.Cfg()` (`Int("app.port")`, `String("auth.secret")`). Placeholders are
interpolated before parsing, and the security-relevant defaults depend on
`APP_ENV`: discovery, public documentation and introspection are on in
`local` and `testing` only; cookies are `Secure` outside them. The server
refuses to boot without `AUTH_SECRET`, with `BILLING_ENABLED=true` and no
`STRIPE_WEBHOOK_SECRET`, or with an unknown discovery mode.

## Deployment topology

`compose.yaml` runs one image (`Dockerfile`, a static `CGO_ENABLED=0` binary)
as four services against PostgreSQL 17:

```
               +-----------+
               |  migrate  |  omega migrate (runs once, takes the migration lock)
               +-----+-----+
                     | completed successfully
     +---------------+----------------+
     v               v                v
+---------+   +-------------+   +-------------+
|   api   |   |   worker    |   |  scheduler  |
|  serve  |   | queue:work  |   | schedule:run|
|  :3000  |   | --concurr. 4|   |             |
+----+----+   +------+------+   +------+------+
     |               |                 |
     +---------------+-----------------+
                     v
              +-------------+
              | PostgreSQL  |  jobs, schedule_locks, rate_limits, refresh_tokens, login_attempts, app tables
              +-------------+
```

- `api` serves HTTP; it dispatches jobs but does not run them, and does not
  run the scheduler.
- `worker` runs the jobs; on SIGTERM it stops claiming and drains for
  `queue.shutdown_timeout` (the compose stop grace period is above it).
- `scheduler` can be replicated: each slot runs once thanks to
  `schedule_locks`.
- All coordination goes through the database: there is no Redis. Rate limit
  counters are shared in `rate_limits`; the cache and the event bus are in
  memory, per process. The broadcast hubs are linked through PostgreSQL
  `LISTEN/NOTIFY` (`broadcast.bus`, at most once, 7000 bytes a message), so a
  message from any api replica, the worker or the scheduler reaches the clients
  of every api replica; on SQLite and MySQL the hub stays per process.
- `worker` serves its own metrics on `QUEUE_METRICS_ADDR` (path `/metrics`),
  behind the same bearer `METRICS_TOKEN` as `/api/metrics`; without a token it
  refuses to listen beyond the loopback interface.
- PostgreSQL archives its WAL to the `postgres-wal` volume (at least one
  segment every 5 minutes), for point-in-time recovery
  (`docs/operations/backup-restore.md`).
- Files go to the `files` volume (`STORAGE_ROOT=/storage/app`).

Operational procedures (deploy and rollback, backup and restore, incidents,
alerts) are in [`docs/operations/`](operations/).
