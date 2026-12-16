# Deployment and rollback

How to ship a new version of an Omega application, check it, and go back to the previous one. It
targets the documented deployment: `compose.yaml` (`migrate`, `api`, `worker`, `scheduler`,
PostgreSQL 17) and the image built from the `Dockerfile` (`api` target, `FROM scratch`, user
`10001`).

## Before deploying

1. CI is green on `main` for the commit to deploy: Go (format, vet, build, race tests),
   vulnerability check (govulncheck), Go on PostgreSQL (migrate, reset, migrate again), the three
   generated frontends, and the image job (the image migrates, boots and answers `/api/health`).
2. List the migrations added since the running version:

   ```bash
   git diff --name-only <running-commit>..<new-commit> -- database/migrations
   ```

   For each one, read its rollback function and write down whether undoing it destroys data the new
   version will write (a dropped column or table). If it does, going back means restoring a backup,
   not `migrate:rollback`.
3. Take a database backup just before (`pg_dump -Fc` of the `omega` database) and check that it is
   not empty.

## Build one image per commit

Every release gets an immutable tag, the commit SHA. The commit is also written into the image as
the `org.opencontainers.image.revision` label (build argument `COMMIT`). `compose.yaml` reads the
tag from `OMEGA_TAG` (`omega:latest` when unset) and the commit from `COMMIT`:

```bash
export COMMIT=$(git rev-parse HEAD)
export OMEGA_TAG=sha-$(git rev-parse --short=12 HEAD)
docker compose build                       # builds omega:$OMEGA_TAG with COMMIT
docker inspect -f '{{ index .Config.Labels "org.opencontainers.image.revision" }}' "omega:$OMEGA_TAG"
# with a registry: docker tag "omega:$OMEGA_TAG" <registry>/omega:$OMEGA_TAG && docker push ...
echo "$OMEGA_TAG $COMMIT $(date -u +%FT%TZ)" >> deploy-history.txt   # kept on the host, not in git
```

Without compose: `docker build --build-arg COMMIT=$COMMIT -t omega:$OMEGA_TAG .`

The base images are pinned by tag and digest (`golang:1.26.12-alpine@sha256:...`,
`postgres:17.12-alpine@sha256:...`), so rebuilding the same commit gives the same toolchain.
Dependabot proposes digest bumps weekly.

CI builds the image with `COMMIT=${{ github.sha }}` but pushes nothing: there is no registry and no
write token yet. Wiring one (GHCR or the host's registry) is a decision for the repository owner.

Keep at least the last three images on the host or in the registry: they are the rollback targets.

## Deploy

With `OMEGA_TAG` and `COMMIT` still exported (or set in the host's environment file), and
`AUTH_SECRET` and `POSTGRES_PASSWORD` set (compose refuses to start without them, neither has a
default):

```bash
docker compose run --rm migrate            # applies pending migrations, one runner at a time (database lock)
docker compose up -d api worker scheduler
```

- `serve` refuses to start in production while migrations are pending
  (`database.require_migrated`), so a forgotten migrate step fails loudly instead of serving a schema
  the code does not expect.
- The worker and the scheduler get 45 s after SIGTERM (`stop_grace_period`, above
  `queue.shutdown_timeout`): running jobs finish or go back to the queue. Scheduler replicas are
  safe, each task slot runs once (`schedule_locks`).
- The image's `HEALTHCHECK` runs `omega health` (GET `/api/health` on `127.0.0.1:$APP_PORT`, exit 0
  on a 200). Compose turns it off for `migrate`, `worker` and `scheduler`, which have no HTTP
  listener.

## Verify (within 10 minutes)

- `docker compose ps`: `api` is `healthy`, `worker` and `scheduler` are `running`.
- `curl -fsS https://<host>/api/health` answers `{"status":"ok","database":"ok"}`. A 503 with
  `"database":"unreachable"` means the API cannot reach PostgreSQL.
- `docker inspect -f '{{ index .Config.Labels "org.opencontainers.image.revision" }}' $(docker compose ps -q api)`
  prints the commit you meant to deploy (`dev` means the image was built without `COMMIT`: rebuild).
- `docker compose run --rm migrate migrate:status` shows no pending migration.
- `docker compose logs --since 10m api worker scheduler` shows no panic and no burst of errors.
- `docker compose run --rm worker queue:failed` shows no new failed jobs.

If any check fails, roll back first (next section) and look for the cause afterwards.

## Roll back

### Case 1: no new migration, or only additive ones

An older version ignores columns and tables it does not know. Start the previous image:

```bash
OMEGA_TAG=<previous tag, from deploy-history.txt> docker compose up -d --no-build api worker scheduler
```

### Case 2: a new migration the previous version cannot run with

1. Stop the writers: `docker compose stop api worker scheduler`.
2. Undo the new version's migrations **with the new image** (only it knows their rollback
   functions):

   ```bash
   docker compose run --rm migrate migrate:rollback --step <n> --force
   docker compose run --rm migrate migrate:status
   ```

   `--force` is required when `APP_ENV=production`; there is no `-f` shortcut on purpose.
   `migrate:reset` and `migrate:fresh` drop everything: never use them on a production database.
3. Start the previous image as in case 1. Its `serve` checks that no migration it knows is pending.

Only do this if the new version has not yet written data that depends on those migrations.
Otherwise choose between rolling forward (a fixed version) and restoring the backup taken before the
deployment, which loses every write made since. Write the decision down in the incident thread.

### After a rollback

- `omega queue:failed`, then `omega queue:retry --id <id>` for jobs that failed during the window.
- Open a post-mortem if users were affected.

## Supply chain records

- `go.mod` pins the Go toolchain (`go 1.26.12`); CI reads it through `go-version-file`, the
  Dockerfile uses the same version.
- `docs/sbom/omega.cdx.json` is a CycloneDX 1.5 SBOM of the Go modules in `go.mod`. Regenerate it
  when dependencies change:

  ```bash
  osv-scanner scan source --all-packages --format cyclonedx-1-5 -L go.mod > docs/sbom/omega.cdx.json
  ```

## Not in place yet

- No automated deployment workflow: the steps above are manual.
- Branch protection: `main` is not protected (no required review, no required status checks, no
  ruleset), so a direct push to `main` skips CI. A repository admin should enable it in the GitHub
  settings: require a pull request, require the CI jobs `Go`, `Avis de securite`,
  `Go on PostgreSQL`, `Interface (*)` and `Image` to pass, and block force pushes and deletion.
