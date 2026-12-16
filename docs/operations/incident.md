# Incident handling

What to do when an alert of `docs/operations/alerts.md` fires or a user reports
an outage. It targets the documented deployment (`compose.yaml`: `api`,
`worker`, `scheduler`, PostgreSQL 17) and applies to a single SQLite node with
the obvious simplifications.

## Severity levels

| Level | Definition | Examples | Acknowledge | Update cadence |
|---|---|---|---|---|
| **P1** | the service is down or unusable for most users, data is being lost or corrupted, money or security is at stake now | `/api/health` failing, 5xx above 5%, database unreachable, jobs not processed with a growing backlog, refresh token replays across many accounts | 15 min, around the clock | every 30 min |
| **P2** | degraded service or a risk to handle within the working day | 5xx above 1%, slow routes, jobs failing for good, workers crashing, scheduler skipping slots | same working day | when something changes |
| **P3** | no user impact yet | failed jobs piling up, overdue restore test | within the week | none |

Anything touching personal data (a leak, unauthorised access, a lost backup)
is at least P1 and also starts the data breach procedure of
`docs/security/personal-data.md`.

## Roles and contacts

Fill these in before going to production. Keep only role names and links here;
personal phone numbers belong in the team's private operations page.

| Role | Holder | Reached by |
|---|---|---|
| Primary on-call (receives P1) | `<to fill>` | `<paging tool>` |
| Secondary on-call (no acknowledgement in 15 min) | `<to fill>` | `<paging tool>` |
| Incident commander escalation (restore, public communication) | `<product owner>` | `<to fill>` |
| Communication with users / customers | `<to fill>` | `<to fill>` |

| Supplier | Status page / support |
|---|---|
| Hosting (machines, volumes, managed PostgreSQL) | `<to fill>` |
| Stripe (when `BILLING_ENABLED=true`) | Stripe dashboard support, public Stripe status page |
| SMTP relay | `<to fill>` |
| Exchange rate provider (`CURRENCY_ENDPOINT`, default frankfurter.dev, ECB rates) | its status page; an outage only freezes the rates (see below) |
| DNS / TLS | `<to fill>` |

Escalation: a P1 without acknowledgement in 15 minutes goes to the secondary,
then to the incident commander escalation after 30 minutes.

**Incident commander**: the on-call who acknowledged. Coordinates, decides,
keeps the timeline; may hand off diagnosis. **Responder**: diagnoses and fixes
(often the same person in a small team). **Communication**: informs users; for
a P1 lasting more than 30 minutes, someone other than the commander.

## Steps

1. **Acknowledge** and open a dated incident thread: who, what, since when.
2. **Qualify**: which function is hit (sign-in, API reads/writes, jobs,
   scheduled tasks, billing, realtime), how many users, since when. Adjust the
   severity.
3. **Limit the impact** before looking for the cause:
   - **bad deployment**: roll back to the previous image tag
     (`docker compose up -d` with the old tag). Undo a migration with
     `omega migrate:rollback --force` only if the new version has not written
     data that depends on it; `migrate:rollback`, `migrate:reset`,
     `migrate:fresh` and `db:seed` refuse to run in production without `--force`.
   - **worker misbehaving** (a job hammering a provider, sending wrong emails):
     `docker compose stop worker`. Jobs stay in the `jobs` table and resume when
     a worker starts again; running jobs are put back on SIGTERM within
     `queue.shutdown_timeout` (30 s).
   - **one job kind failing in a loop**: let it fail (it stops after its max
     tries), or delete its pending rows after writing down their ids and
     payloads in the incident thread.
   - **scheduler misbehaving**: `docker compose stop scheduler`. Every replica
     can be stopped; tasks simply skip slots.
   - **abusive traffic**: lower `RATELIMIT_MAX` and the `app.ratelimit.*`
     settings and restart the API; block at the proxy for a known source.
     The counters live in the shared `rate_limits` table (PostgreSQL, MySQL),
     so a restart does not reset them: to lift a limit for a legitimate client
     now, delete its windows (`DELETE FROM rate_limits WHERE bucket LIKE
     '%<address>%'`; keys longer than 191 characters are stored as their
     SHA-256 digest). On SQLite or with `RATELIMIT_STORE=memory` they are in
     process memory and a restart does reset them.
   - **suspected credential leak**: rotate `AUTH_SECRET` (signs every user out,
     invalidates every token), `STRIPE_*`, `MAIL_PASSWORD`, `METRICS_TOKEN`,
     `POSTGRES_PASSWORD` as relevant.
   - **database lost or corrupted**: follow `docs/operations/backup-restore.md`.
4. **Diagnose**: logs filtered by `request_id`, `path` or `level=error`;
   `/api/metrics` per route; `omega queue:failed`; the SQL checks of
   `alerts.md`; supplier status pages.
5. **Fix and verify**: the alert resolves, `/api/health` answers
   `{"status":"ok","database":"ok"}`, `omega_queue_store_up` is 1 everywhere,
   the pending queue drains.
6. **Catch up** on what the incident left behind:
   - failed jobs: `omega queue:failed`, then `omega queue:retry --id <id>` (or
     `omega queue:retry` for all) once the cause is fixed. Handlers are at least once:
     check that a retried job's effect is not already there (an email sent
     twice is acceptable, a charge is not; billing calls carry idempotency keys);
   - Stripe: resend the failed webhooks from the Stripe dashboard (idempotent
     through `billing_events`);
   - scheduled tasks: slots missed while the scheduler was down are not
     replayed; run a task by hand if its work cannot wait for the next slot.
7. **Close**: announce the end in the thread and to everyone informed.

## Behaviour under failure (what to expect)

| Failure | What Omega does |
|---|---|
| Database down | `/api/health` returns 503 `database: unreachable`; requests needing the database fail with 5xx; workers log `queue: claiming a job` with a doubling back-off up to 30 s and resume by themselves; the scheduler skips slots (fails closed, never runs a task twice); `omega_queue_store_up` drops to 0 |
| Worker killed mid-job | the job's heartbeat stops; after `queue.stuck_after` (5 min) another worker takes it back (counted as an attempt; failed after max tries). The first worker's late outcome is discarded (fencing on the attempt counter) |
| Job hangs | its context is cancelled after its timeout (`queue.timeout`, 2 min, or the job's own); it is retried with exponential back-off (1 s doubling, 10 min cap, jitter) |
| Exchange rate provider down | the last rate table keeps being served; with none, amounts stay in the base currency; the provider is asked again at most once a minute |
| SMTP down | the welcome email job fails and retries with back-off, then lands in `queue:failed` |
| Stripe 429 / 5xx | the billing client retries with the same idempotency key |
| Rate limit store failing (database down, `rate_limits` table missing) | each process counts in memory meanwhile: limits become per replica, never off, and no request is refused because of the store; one warning a minute `ratelimit: the shared counters failed`, and `omega_ratelimit_store_errors_total` grows. It goes back to the shared counters by itself once the database answers; if the table is missing, run `omega migrate` |
| Two `migrate` at once (replicas booting) | the second waits for the migration lock (advisory lock, `GET_LOCK`, or a lock file for SQLite) up to 10 min |

## Known limits (state that does not span replicas)

- **Rate limiters** (`app.ratelimit.*`) count in the shared `rate_limits`
  table on PostgreSQL and MySQL (`RATELIMIT_STORE=auto`, the default), so the
  limits hold across replicas. They fall back to process memory, where N
  replicas give a client N times the limit, in three cases: SQLite (single
  process anyway), `RATELIMIT_STORE=memory` (or `RATELIMIT_GLOBAL_STORE=memory`
  for the limiter on every route), and while the database is failing (see the
  table above). Check `omega_ratelimit_shared` (1 = shared) on each replica.
  The per-account sign-in limit is always stored in the database
  (`login_attempts`).
- **Realtime (SSE/WebSocket)** messages cross replicas on PostgreSQL through
  `LISTEN/NOTIFY` (`BROADCAST_BUS=auto`, the default): every API replica logs
  `broadcast: cross-replica bus on PostgreSQL LISTEN/NOTIFY` at boot. Delivery
  is at most once: what is published while a replica's listener reconnects
  (warning `broadcast: bus`, retried every 0.5 s up to 30 s) is lost for that
  replica's clients. On SQLite or MySQL, or with `BROADCAST_BUS=memory`, the
  hub is per process (logged once at boot as `single replica`): a message
  reaches only the clients of the process that published it, and a worker
  reaches none.
- **Cache** (`omega.Remember`) is per process: a value forgotten on one
  replica stays cached on the others until its TTL.

On SQLite or MySQL, run a single API process; with the PostgreSQL bus several
replicas are fine for realtime. The cache stays per process on every engine.

## Communication

- P1: first message to affected users within 30 minutes (what is affected,
  what to do or avoid, next update time), then every 30 to 60 minutes.
- P2: only when users see it.
- Never paste a secret, a token, a full request with an `Authorization`
  header, or personal data in a chat channel or a ticket.

## Post-mortem

Required for every P1 and for any incident touching personal data or money.
Written within 5 working days, blameless:

- timeline (detection, qualification, mitigation, fix, closure) and the
  duration of each phase;
- impact: users, requests failed, jobs delayed or lost, data affected,
  downtime;
- root cause and aggravating factors;
- what worked, what was missing (alert absent or late, unclear procedure);
- corrective actions with an owner and a date, including updates to this
  document or `alerts.md` when a rule or step was missing.

Post-mortems are kept with the team's operations log.
