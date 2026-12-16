# Alerts

Alert rules for an Omega deployment, written against the metrics the code
actually exports. Thresholds are starting points: tune them after a few weeks
of real traffic. What to do when one fires is in `docs/operations/incident.md`.

## Signal sources

| Source | Series | Access |
|---|---|---|
| API, `GET /api/metrics` (`internal/observability/metrics.go`) | `omega_requests_total`, `omega_errors_total` (5xx), `omega_request_seconds_total`, each by `method` and `route`; `omega_requests_in_flight`, `omega_goroutines`, `omega_memory_bytes`, `omega_gc_total`, `omega_uptime_seconds` | bearer `METRICS_TOKEN` (or an admin session when `METRICS_ADMINS=true`); **one scrape target per API replica**, counters are per process |
| Queue (`internal/queue/metrics.go`), appended to `/api/metrics` and served by `omega queue:work` on `QUEUE_METRICS_ADDR` (path `/metrics`) | counters per process: `omega_queue_jobs_processed_total`, `_failed_total`, `_retried_total`, `_interrupted_total`, `_reclaimed_total`, `_lost_total`, `omega_queue_store_errors_total`; read from the database by every process: `omega_queue_jobs{status="pending|running|failed"}`, `omega_queue_store_up` | bearer `METRICS_TOKEN` on the worker endpoint too (constant-time compare, 401 otherwise); without a token, `queue:work` refuses to start the endpoint on anything but a loopback address |
| Rate limiters (`internal/kernel/ratelimit.go`), appended to `/api/metrics` | `omega_ratelimit_shared` (gauge: 1 when the limiters count in the shared `rate_limits` table, 0 in process memory); counters per process: `omega_ratelimit_store_errors_total` (hits counted in memory because the shared counters failed), `omega_ratelimit_rejected_total` (requests answered 429) | same as `/api/metrics` |
| `GET /api/health` | `200 {"status":"ok","database":"ok"}`, or `503` with `"database":"unreachable"` | public, probe it from outside (blackbox exporter, uptime service) |
| JSON logs (zerolog, stdout) | `level`, `message`, `request_id`, `user_id` (signed-in account, empty for a visitor), `path` (query values of credential-like parameters replaced by `REDACTED`), `status` | log pipeline |
| SQL checks | scheduler lease freshness, stuck jobs | read-only database user, through `sql_exporter` / `postgres_exporter` custom queries or a cron job |
| `postgres_exporter`, `node_exporter` | database and host | infrastructure |

There is no latency histogram: latency is followed as a per-route average,
`rate(omega_request_seconds_total[5m]) / rate(omega_requests_total[5m])`.

Severity: **P1** pages the on-call now (users cannot use the service, data or
money at risk); **P2** is handled within the working day; **P3** within the week.

## Prometheus rules

Scrape configuration expected by these rules: job `omega-api` on every API
replica (`/api/metrics`, bearer `METRICS_TOKEN`), job `omega-worker` on every
worker's `QUEUE_METRICS_ADDR` (path `/metrics`, the same bearer token), job `omega-health` for the blackbox probe of
`/api/health`. Check the file with `promtool check rules omega-alerts.yml`.

```yaml
groups:
  - name: omega-api
    rules:
      - alert: OmegaApiDown
        expr: up{job="omega-api"} == 0
        for: 2m
        labels: { severity: P1 }
        annotations:
          summary: "API replica {{ $labels.instance }} does not answer /api/metrics"

      - alert: OmegaHealthFailing
        # blackbox exporter probing GET /api/health; 503 means the database is unreachable
        expr: probe_success{job="omega-health"} == 0
        for: 2m
        labels: { severity: P1 }
        annotations:
          summary: "/api/health fails from outside (API or database down)"

      - alert: OmegaHigh5xxRatio
        expr: |
          sum(rate(omega_errors_total{job="omega-api"}[5m]))
            / clamp_min(sum(rate(omega_requests_total{job="omega-api"}[5m])), 1e-9) > 0.05
        for: 5m
        labels: { severity: P1 }
        annotations:
          summary: "More than 5% of API responses are 5xx"

      - alert: OmegaElevated5xxRatio
        expr: |
          sum(rate(omega_errors_total{job="omega-api"}[5m]))
            / clamp_min(sum(rate(omega_requests_total{job="omega-api"}[5m])), 1e-9) > 0.01
        for: 15m
        labels: { severity: P2 }
        annotations:
          summary: "More than 1% of API responses are 5xx"

      - alert: Omega5xxOnAuthOrBilling
        expr: sum(rate(omega_errors_total{job="omega-api",route=~"/api/auth/.*|/api/billing/.*"}[5m])) > 0
        for: 10m
        labels: { severity: P1 }
        annotations:
          summary: "Sign-in or billing routes return 5xx"

      - alert: OmegaSlowRoute
        expr: |
          sum by (route) (rate(omega_request_seconds_total{job="omega-api"}[5m]))
            / clamp_min(sum by (route) (rate(omega_requests_total{job="omega-api"}[5m])), 1e-9) > 1
          and sum by (route) (rate(omega_requests_total{job="omega-api"}[5m])) > 0.1
        for: 15m
        labels: { severity: P2 }
        annotations:
          summary: "Average latency of {{ $labels.route }} above 1s"

      - alert: OmegaSaturated
        expr: omega_requests_in_flight{job="omega-api"} > 200 or omega_goroutines > 20000
        for: 10m
        labels: { severity: P2 }
        annotations:
          summary: "{{ $labels.instance }} has too much work in flight"

      - alert: OmegaRestartLoop
        expr: resets(omega_uptime_seconds[15m]) > 3
        labels: { severity: P1 }
        annotations:
          summary: "{{ $labels.instance }} restarted more than 3 times in 15 minutes"

      - alert: OmegaRateLimitStoreFailing
        # the shared counters (table rate_limits) fail: each replica limits
        # alone meanwhile, so a limit is multiplied by the number of replicas
        expr: sum by (instance) (increase(omega_ratelimit_store_errors_total{job="omega-api"}[10m])) > 0
        for: 5m
        labels: { severity: P2 }
        annotations:
          summary: "{{ $labels.instance }} cannot reach the shared rate limit counters (database down, or the rate_limits migration missing)"

      - alert: OmegaRateLimitNotShared
        # several replicas but the limiters count in memory (RATELIMIT_STORE=memory, or SQLite)
        expr: count(up{job="omega-api"} == 1) > 1 and min(omega_ratelimit_shared{job="omega-api"}) == 0
        for: 15m
        labels: { severity: P3 }
        annotations:
          summary: "Rate limits are counted per replica: each limit is multiplied by the number of API replicas"

      - alert: OmegaRateLimitedSurge
        # many 429: a brute-force attempt or a scraping client (or a limit too tight)
        expr: sum(rate(omega_ratelimit_rejected_total{job="omega-api"}[5m])) > 5
        for: 10m
        labels: { severity: P2 }
        annotations:
          summary: "More than 5 requests a second are refused by the rate limiters"

      - alert: OmegaMemoryHigh
        # replace 512 MiB with 80% of the container memory limit
        expr: omega_memory_bytes > 512 * 1024 * 1024
        for: 15m
        labels: { severity: P2 }
        annotations:
          summary: "{{ $labels.instance }} heap above the threshold"

  - name: omega-queue
    rules:
      - alert: OmegaWorkerDown
        expr: up{job="omega-worker"} == 0
        for: 2m
        labels: { severity: P1 }
        annotations:
          summary: "Worker {{ $labels.instance }} is down: jobs are not processed"

      - alert: OmegaJobsTableUnreadable
        # every process reads the depth from the database; 0 means it could not
        expr: max by (instance) (omega_queue_store_up) == 0
        for: 2m
        labels: { severity: P1 }
        annotations:
          summary: "{{ $labels.instance }} cannot read the jobs table (database down?)"

      - alert: OmegaQueueBacklog
        expr: max(omega_queue_jobs{status="pending"}) > 500
        for: 10m
        labels: { severity: P1 }
        annotations:
          summary: "{{ $value }} jobs pending for 10 minutes: workers stopped or too slow"

      - alert: OmegaQueueNotDraining
        # pending jobs exist but no worker completed anything
        expr: max(omega_queue_jobs{status="pending"}) > 0 and sum(rate(omega_queue_jobs_processed_total{job="omega-worker"}[15m])) == 0
        for: 15m
        labels: { severity: P1 }
        annotations:
          summary: "Jobs are pending and no worker completed one in 15 minutes"

      - alert: OmegaJobsFailing
        expr: sum(increase(omega_queue_jobs_failed_total{job="omega-worker"}[1h])) > 0
        labels: { severity: P2 }
        annotations:
          summary: "{{ $value }} jobs gave up in the last hour (omega queue:failed)"

      - alert: OmegaJobsFailingFast
        expr: sum(increase(omega_queue_jobs_failed_total{job="omega-worker"}[15m])) > 20
        labels: { severity: P1 }
        annotations:
          summary: "More than 20 jobs failed for good in 15 minutes"

      - alert: OmegaFailedJobsPiling
        expr: max(omega_queue_jobs{status="failed"}) > 100
        for: 1h
        labels: { severity: P3 }
        annotations:
          summary: "{{ $value }} failed jobs kept (swept after 7 days)"

      - alert: OmegaJobsRetryStorm
        expr: sum(rate(omega_queue_jobs_retried_total{job="omega-worker"}[10m])) > 1
        for: 10m
        labels: { severity: P2 }
        annotations:
          summary: "Jobs keep failing and retrying (a provider down?)"

      - alert: OmegaWorkersDying
        # jobs taken back from workers whose heartbeat stopped: crashes, OOM kills
        expr: sum(increase(omega_queue_jobs_reclaimed_total[30m])) > 0
        labels: { severity: P2 }
        annotations:
          summary: "{{ $value }} jobs reclaimed from dead workers in 30 minutes"

      - alert: OmegaJobOutcomeLost
        # the worker could not record a job's outcome: the job may run again
        expr: sum(increase(omega_queue_store_errors_total[15m])) > 0 or sum(increase(omega_queue_jobs_lost_total[15m])) > 0
        labels: { severity: P2 }
        annotations:
          summary: "Job outcomes could not be recorded (database errors or lost claims)"
```

`omega_queue_jobs` is read from the shared database by every process, so the
rules take `max()` across instances rather than `sum()`.

## Checks that need SQL or the host

| Alert | Check | Threshold | Severity |
|---|---|---|---|
| Scheduler stopped | `SELECT name, updated_at FROM schedule_locks WHERE name = 'refresh-exchange-rates' OR name = 'purge-expired-tokens'` (the row is updated by the replica that takes each slot) | `updated_at` older than 2 h for the hourly `purge-expired-tokens` | P2 (expired tokens and login attempts are no longer purged) |
| Job stuck running | `SELECT count(*) FROM jobs WHERE status = 'running' AND claimed_at < now() - interval '15 minutes'` | `> 0` for 15 min (the reclaimer should have taken it back after `stuck_after`) | P2 |
| Oldest pending job | `SELECT extract(epoch FROM now() - min(run_at)) FROM jobs WHERE status = 'pending' AND run_at <= now()` | `> 600` s | P1 |
| Daily dump missing | newest dump in the backup store older than 26 h | — | P1 |
| Dump abnormal | newest dump smaller than half the previous one | — | P2 |
| WAL archiving late (enabled in `compose.yaml`, `archive_timeout=300`) | `pg_stat_archiver`: `failed_count` grows, or `last_archived_time` older than 10 min; `scripts/pg-backup-restore-check.sh` checks both (exit status 2) | — | P1 (the RPO is no longer 5 minutes) |
| WAL archive not copied off the host | newest segment in the off-host copy older than 10 min | — | P1 |
| Restore test overdue | no entry in the operations log for 35 days | — | P3 |
| Disk | database or `files` volume above 80% (P2) / 90% (P1) | — | P2 / P1 |
| PostgreSQL connections | `numbackends` above 80% of `max_connections` (each replica opens up to `max_open_conns`, 25 by default) | — | P2 |
| TLS certificate | expires in less than 14 days (P2) / 3 days (P1) | — | P2 / P1 |

## Log patterns worth an alert

| Message | Meaning | Severity |
|---|---|---|
| `security: a rotated refresh token was replayed` | a stolen refresh token was used; the whole login family was revoked | P2, P1 if repeated across accounts |
| `queue: giving up` | a job exhausted its attempts | P2 (same as `OmegaJobsFailing`) |
| `scheduler: could not take the task lock, slot skipped` | the scheduler cannot reach the database; tasks are skipped (fail closed) | P2 |
| `scheduler: task failed` / `task panicked` | a scheduled task returned an error or panicked | P2 |
| `queue: some jobs ignored their cancelled context` | a handler does not honour its context; its row is reclaimed later | P3 |
| `ratelimit: the shared counters failed, counting in this process meanwhile` | the `rate_limits` table cannot be read or written (database down, migration missing): limits are per replica until it recovers | P2 (same as `OmegaRateLimitStoreFailing`) |
| `rejected a Stripe webhook` repeated | signature failures: wrong secret after a rotation, or probing | P2 |

## Wiring

1. Load the rules above in Prometheus (`rule_files`) and validate them with
   `promtool check rules`.
2. Route `severity="P1"` to the paging receiver, `P2`/`P3` to the team channel
   (Alertmanager or the hosting tool).
3. Test one alert end to end in a staging environment, for example by stopping
   the worker: `OmegaWorkerDown` must reach the on-call within 5 minutes.
