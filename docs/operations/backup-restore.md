# Backup and restore

What to back up to bring an Omega application back, the recovery objectives
we propose, and procedures that were actually run. It covers the two documented
deployments:

- **`compose.yaml`**: PostgreSQL 17 (`postgres` service, `postgres` volume,
  continuous WAL archiving to the `postgres-wal` volume), the `files` volume for
  uploaded files, and the `api`, `worker`, `scheduler` services.
- **Single node with SQLite** (the default, `DB_SQLITE_PATH=database/omega.db`).

## What must be backed up

| Item | Where | Why | How |
|---|---|---|---|
| Database | `postgres` volume, or the SQLite file | every row: users, refresh token families, queued jobs, billing state, schedule leases | nightly `pg_basebackup` plus the archived WAL (`postgres-wal` volume) for point-in-time recovery, and a daily `pg_dump --format=custom`; SQLite online backup API |
| Archived WAL | `postgres-wal` volume | every change since the last base backup, one segment at least every 5 minutes (`archive_timeout=300`) | copy off the host at least every 5 minutes (`restic`, `rclone sync`) |
| Uploaded files | `files` volume (`STORAGE_ROOT`, default `storage/app`) | files written through `omega.Storage()` | `tar` of the volume, at the same time as the database |
| `AUTH_SECRET` | secret manager, **never** in the database backup | signs every access and refresh token. A restore with another secret is still consistent, but every session is invalidated: all users sign in again | secret manager with version history |
| Production environment (`.env` or orchestrator secrets) | secret manager | `POSTGRES_PASSWORD`, `STRIPE_*`, `MAIL_*`, OAuth client secrets, `METRICS_TOKEN` | same |

Nothing else holds state that matters. The in-memory cache, the currency rate
table and open SSE/WebSocket connections rebuild themselves after a restart.
`rate_limits` (the shared rate limiter counters) only holds windows of a few
minutes: it may be restored as is or emptied. `schedule_locks` may be restored as is or
emptied: a replica recreates its row on the next slot.

A backup holds personal data (see `docs/security/personal-data.md`): it must be
encrypted at rest, kept in another location than the database, and follow the
retention below. Restoring an old backup brings back rows that were purged
since (expired refresh tokens, swept failed jobs): the hourly and six-hourly
purge tasks remove them again within hours.

## Objectives

| Objective | Target | Basis |
|---|---|---|
| **RPO** (maximum data loss) | **5 min** with the WAL archiving of `compose.yaml` and a nightly base backup, when the database volume is lost and the archive survives; **10 min** when the whole host is lost, with the archive copied off the host every 5 minutes; 24 h if only the daily `pg_dump` is available | `archive_timeout=300` closes a WAL segment at least every 5 minutes; the point-in-time recovery drill below replays the archive to a chosen time. The figure holds only while `pg_stat_archiver` shows no failure and the off-host copy runs (alerts in `docs/operations/alerts.md`, check in `scripts/pg-backup-restore-check.sh`) |
| **RTO** (maximum downtime) | **1 h** | measured restore of the drill database below takes about a second; the hour covers fetching the dump, redeploying the image, checks, and a database of a few GB |
| Retention | 7 daily, 4 weekly, 12 monthly dumps | goes back before a corruption found late; shorten it if personal data retention requires it |
| Restore test | **monthly**, and before every PostgreSQL major upgrade | a backup only counts once it has been restored |

These are proposals: the product owner validates them against the real data
volume and the cost of a lost day.

## Backup procedures

### PostgreSQL: daily logical dump

```bash
# On the compose host. The password never appears on a command line.
docker compose exec -T postgres \
  pg_dump --format=custom --no-owner --no-privileges -U "$POSTGRES_USER" "$POSTGRES_DB" \
  > "omega-$(date -u +%Y%m%dT%H%M%SZ).dump"
```

Copy the file off the host (encrypted object storage, another region), apply
the retention, and alert when the newest dump is older than 26 h or less than
half the size of the previous one (`docs/operations/alerts.md`).

### Uploaded files

```bash
docker run --rm -v omega_files:/storage:ro -v "$PWD":/backup alpine \
  tar czf "/backup/omega-files-$(date -u +%Y%m%dT%H%M%SZ).tgz" -C /storage .
```

(The volume is named `<compose project>_files`; check with `docker volume ls`.)

### SQLite: online backup

The database runs in WAL mode (`internal/database/db.go` sets
`journal_mode(WAL)`): recent writes live in `omega.db-wal` until a checkpoint.
**Copying `omega.db` alone while the application runs can lose them or produce
a torn file.** Use SQLite's online backup, which is consistent while the
application keeps writing:

```bash
# with the sqlite3 CLI
sqlite3 database/omega.db ".backup 'backups/omega-$(date -u +%Y%m%dT%H%M%SZ).db'"
# or, where only Python is available (what the drill below used)
python3 -c "import sqlite3,sys; s=sqlite3.connect(sys.argv[1]); d=sqlite3.connect(sys.argv[2]); s.backup(d); d.close()" \
  database/omega.db backups/omega-$(date -u +%Y%m%dT%H%M%SZ).db
```

Then check the copy with `PRAGMA integrity_check;` (must answer `ok`) and ship
it off the machine. With the application stopped, copying `omega.db` together
with its `-wal` and `-shm` files is also safe.

### Short RPO: WAL archiving (PostgreSQL)

The daily dump alone gives an RPO of 24 h. For minutes, PostgreSQL archives
its write-ahead log continuously next to a nightly physical base backup
(point-in-time recovery, PITR), or the database is a managed service with PITR.

**Option 1, managed PostgreSQL**: enable PITR with at least 7 days of
retention and check in the provider console that the recovery window moves.

**Option 2, self-hosted WAL archiving**, **enabled in `compose.yaml`**: the
`postgres` service runs with the settings below and archives to the
`postgres-wal` volume (mounted at `/var/lib/postgresql/wal-archive`; the
service's entrypoint hands it to the `postgres` user before the stock
entrypoint starts). Settings:

| Setting | Value | Role |
|---|---|---|
| `wal_level` | `replica` | enough WAL to replay (PostgreSQL 17 default) |
| `archive_mode` | `on` | turns archiving on (restart needed) |
| `archive_command` | `test ! -f /var/lib/postgresql/wal-archive/%f && cp %p /var/lib/postgresql/wal-archive/%f` (or `wal-g wal-push %p`, `pgbackrest ... archive-push %p`) | ships each finished 16 MB segment; a failure is retried by PostgreSQL and shows in `pg_stat_archiver.failed_count` |
| `archive_timeout` | `300` | a segment at least every 5 minutes, which bounds the loss |

Plus, on the host:

1. a nightly base backup:
   `docker compose exec -T postgres pg_basebackup -U "$POSTGRES_USER" -D /var/lib/postgresql/wal-archive/base-$(date -u +%Y%m%dT%H%M%SZ) -Ft -z -X none`;
2. copy the archive volume off the host at least every 5 minutes (`restic`,
   `rclone sync`): an archive that stays on the host dies with it;
3. remove segments older than the oldest base backup kept
   (`pg_archivecleanup <archive dir> <first segment of that backup>`).

Check archiving with
`SELECT archived_count, failed_count, last_archived_time FROM pg_stat_archiver;`:
`last_archived_time` must stay under 10 minutes old and `failed_count` must not
grow (alert in `docs/operations/alerts.md`). `scripts/pg-backup-restore-check.sh`
checks both, then dumps the database, restores the dump into a scratch
database and compares the row count of every table:

```bash
docker compose exec -T postgres sh -s < scripts/pg-backup-restore-check.sh
```

It exits 2 when archiving is off, failing or late, 1 when the restore fails or
differs (`SKIP_ARCHIVE_CHECK=1` for a managed database with its own PITR).

Point-in-time recovery: stop the writers, extract the base backup into a fresh
data volume (keep the old one until the restore is validated), create
`recovery.signal`, set `restore_command = 'cp /var/lib/postgresql/wal-archive/%f %p'`,
`recovery_target_time = '<just before the incident>'` and
`recovery_target_action = 'promote'`, start PostgreSQL, wait for
`database system is ready to accept connections`, remove the recovery settings,
then continue with step 5 of the restore procedure below.

## Restore procedures

### PostgreSQL (compose)

1. **Stop the writers**: `docker compose stop api worker scheduler` (the queue
   and the scheduler write too).
2. **Recreate an empty database** (or restore into a new name and switch
   `DB_DATABASE`, which keeps the damaged one for analysis):
   ```bash
   docker compose exec -T postgres dropdb -U "$POSTGRES_USER" --if-exists "$POSTGRES_DB"
   docker compose exec -T postgres createdb -U "$POSTGRES_USER" "$POSTGRES_DB"
   ```
3. **Restore**:
   ```bash
   docker compose exec -T postgres pg_restore --no-owner --no-privileges --exit-on-error \
     -U "$POSTGRES_USER" -d "$POSTGRES_DB" < omega-YYYYMMDDTHHMMSSZ.dump
   ```
4. **Restore the files** into the `files` volume (same timestamp as the dump).
5. **Check the schema**: `docker compose run --rm migrate migrate:status`. If the
   dump is older than the image, `docker compose run --rm migrate` applies the
   missing migrations (it takes the migration lock, so a replica starting at
   the same time waits).
6. **Put back the same `AUTH_SECRET`** as before the incident (otherwise every
   user signs in again), then `docker compose up -d api worker scheduler`.
7. **Functional checks**: `GET /api/health` answers `{"status":"ok","database":"ok"}`,
   an admin signs in, `omega queue:failed` shows nothing unexpected, and
   `/api/metrics` reports `omega_queue_store_up 1`.
8. **Reconcile what happened after the dump**: Stripe keeps every event;
   resend the webhooks of the gap from the Stripe dashboard (`billing_events`
   makes them idempotent). Users created after the dump must register again.

### SQLite (single node)

1. Stop the application (`serve`, `queue:work`, `schedule:run`).
2. Move the damaged `omega.db`, `omega.db-wal` and `omega.db-shm` aside.
3. Copy the backup to `DB_SQLITE_PATH`, readable only by the service user
   (`chmod 600`).
4. `omega migrate:status`, then `omega migrate` if migrations are missing.
5. Start the application and run the checks of step 7 above.

## Restore drills

Both drills below were **run on 2026-12-16** with the binary built from this
repository (`go build ./cmd/omega`), in a throwaway directory, on a database
created by `omega migrate:fresh --seed` plus one queued job. They prove that a
backup taken with these commands restores to identical row counts and that the
application boots and reports healthy on it. They do **not** measure the RTO
on a production-sized database: time the first monthly production test and
write the duration here.

### SQLite

Steps: online backup with the backup API, `PRAGMA integrity_check`, delete the
database and its WAL files, copy the backup back, `omega migrate:status`,
compare row counts of every table, boot `omega serve` and probe `/api/health`.

```
1/6 build a database: migrate:fresh --seed
2/6 online backup while the database is open (SQLite backup API)
    integrity_check: ok
3/6 simulate the loss of the database
4/6 restore: copy the backup in place
5/6 verify: schema status and row counts
  [applied]  20260301000002_create_schedule_locks_table
    9 tables identical
6/6 boot the API on the restored file and probe /api/health
    health: {"database":"ok","status":"ok","version":"1.0.0"}
OK: SQLite backup restored and verified in 0.3s (steps 2-6)
```

### PostgreSQL 17

Against a `postgres:17-alpine` container (the image of `compose.yaml`):
`pg_dump --format=custom`, restore into a new `omega_restore` database with
`pg_restore --exit-on-error`, compare the row count of every table in `public`,
`omega migrate:status` and `omega serve` against `omega_restore`, probe
`/api/health`, drop `omega_restore`.

```
1/6 build a database: migrate:fresh --seed (PostgreSQL 17.11)
2/6 logical backup: pg_dump --format=custom
    24016 bytes
3/6 restore into an empty database (omega_restore)
4/6 compare row counts table by table
    9 tables identical
5/6 schema status on the restored database
  [applied]  20260301000002_create_schedule_locks_table
6/6 boot the API on the restored database and probe /api/health
    health: {"database":"ok","status":"ok","version":"1.0.0"}
OK: PostgreSQL backup restored and verified in 0.9s (steps 2-6)
```

The row-count comparison used for the drill, to rerun in the monthly test
(`$DB` is the source, then the restored database):

```sql
SELECT string_agg(format('%s %s', t, (xpath('/row/c/text()',
  query_to_xml(format('SELECT count(*) AS c FROM public.%I', t), false, true, '')))[1]::text),
  E'\n' ORDER BY t)
FROM (SELECT tablename AS t FROM pg_tables WHERE schemaname = 'public') s;
```

### PostgreSQL point-in-time recovery

`scripts/pg-pitr-drill.sh` replays the archive on throwaway containers and
volumes, with the archive settings of `compose.yaml`: 100 rows, a base backup
(`pg_basebackup -X none`, so every WAL byte comes from the archive), 50 more
rows, the recovery target noted, then every row deleted and the data volume
removed. The base backup is extracted into a fresh volume with
`recovery.signal`, `restore_command`, `recovery_target_time` and
`recovery_target_action = 'promote'`; the script checks that the 150 rows are
back, the deletion is not, and the server accepts writes on a new timeline.

Run on 2026-12-16 with `IMAGE=postgres:17-alpine` (PostgreSQL 17.11): the
image pinned in `compose.yaml` (17.12) could not be pulled in time on this
network, so the drill ran on the previous minor release of the same major
version (same WAL format and recovery settings). Rerun it with the default
image (`scripts/pg-pitr-drill.sh`) where it can be pulled.

```
1/5 start PostgreSQL with WAL archiving (postgres:17-alpine)
    17.11, archive_mode=on, archive_timeout=5min
2/5 write, base backup, write again
NOTICE:  all required WAL segments have been archived
    150 rows written, recovery target 2026-12-16 13:22:36.508858+00
3/5 incident: every row deleted, then the data volume lost
    archived up to 000000010000000000000004, 0 archive failures
4/5 restore the base backup into a fresh volume and replay to the target
5/5 verify
    rows by phase: after-base=50 before-base=100
    writable again, timeline 2
OK: point-in-time recovery verified (restore and replay 4s, drill 27s)
```

Not measured: the replay time of a production day of WAL. Time the first
monthly production test and write it here.

## Single points of failure to keep in mind

- The compose file runs **one PostgreSQL instance**: losing its volume means
  restoring from the last backup (RPO above). A managed database or a streaming
  replica removes that.
- `api`, `worker` and `scheduler` can each run several replicas: job claims,
  the schedule lease and the migration lock live in the database. What does not
  span replicas yet is listed in `docs/operations/incident.md` ("Known limits").

## Follow-up

- Log every monthly test (date, duration, dump size, result) in the team's
  operations log.
- Alert on a missing or abnormally small daily dump.
