#!/usr/bin/env sh
# Check the PostgreSQL backups of an Omega deployment:
#   1. WAL archiving (compose.yaml turns it on) is running: archive_mode is on,
#      a segment was archived in the last 10 minutes (archive_timeout is 5)
#      and no failure happened since the last success;
#   2. a logical dump restores: dump the database, restore it into a scratch
#      database and compare the row count of every table.
# A backup is only proven once it restores (docs/operations/backup-restore.md).
#
# Usage (connection from the standard libpq variables, never on the command
# line):
#   PGHOST=... PGPORT=5432 PGUSER=omega PGPASSWORD=... PGDATABASE=omega \
#     scripts/pg-backup-restore-check.sh [dump-directory]
#
# With the project's compose stack (inside the container, PGUSER and
# PGDATABASE come from POSTGRES_USER and POSTGRES_DB):
#   docker compose exec -T postgres sh -s < scripts/pg-backup-restore-check.sh
#
# SKIP_ARCHIVE_CHECK=1 skips step 1 (a managed database with its own PITR).
# Exit status: 0 verified, 1 the restore failed or differs, 2 archiving is
# off or late.
set -eu

: "${PGUSER:=${POSTGRES_USER:-omega}}"
: "${PGDATABASE:=${POSTGRES_DB:-omega}}"
export PGUSER PGDATABASE

out_dir="${1:-${TMPDIR:-/tmp}}"
stamp="$(date -u +%Y%m%dT%H%M%SZ)"
dump="$out_dir/omega-$stamp.dump"
scratch="${PGDATABASE}_restore_check"

query() {
	psql -X -A -t -v ON_ERROR_STOP=1 -d "$1" -c "$2"
}

if [ "${SKIP_ARCHIVE_CHECK:-0}" != "1" ]; then
	echo "1/5 WAL archiving"
	mode="$(query "$PGDATABASE" "show archive_mode")"
	if [ "$mode" = "off" ]; then
		echo "FAIL: archive_mode is off: the RPO is the age of the last dump (24 h)" >&2
		exit 2
	fi
	state="$(query "$PGDATABASE" "
		select coalesce(extract(epoch from now() - last_archived_time)::bigint, -1)
			|| ' ' || case when last_failed_time is not null
				and (last_archived_time is null or last_failed_time > last_archived_time)
				then 'failing' else 'ok' end
			|| ' ' || archived_count || ' ' || failed_count
		from pg_stat_archiver")"
	# shellcheck disable=SC2086 # four space-separated fields, split on purpose.
	set -- $state
	age="$1" health="$2"
	echo "    archive_mode=$mode, last segment ${age}s ago, $3 archived, $4 failed"
	if [ "$health" != "ok" ]; then
		echo "FAIL: the last archive_command failed after the last success (see the postgres logs)" >&2
		exit 2
	fi
	if [ "$age" -lt 0 ] || [ "$age" -gt 600 ]; then
		echo "FAIL: no WAL segment archived in the last 10 minutes" >&2
		exit 2
	fi
else
	echo "1/5 WAL archiving: skipped (SKIP_ARCHIVE_CHECK=1)"
fi

echo "2/5 dump $PGDATABASE -> $dump"
pg_dump --format=custom --no-owner --no-privileges --file="$dump" "$PGDATABASE"

echo "3/5 restore into $scratch"
dropdb --if-exists "$scratch"
createdb "$scratch"
pg_restore --no-owner --no-privileges --exit-on-error --dbname="$scratch" "$dump"

count_rows() {
	query "$1" "
		select string_agg(format('%s=%s', t.table_name,
			(xpath('/row/c/text()', query_to_xml(format('select count(*) as c from %I.%I', t.table_schema, t.table_name), false, true, '')))[1]::text),
			E'\n' order by t.table_name)
		from information_schema.tables t
		where t.table_schema = 'public' and t.table_type = 'BASE TABLE'"
}

echo "4/5 compare row counts"
source_counts="$(count_rows "$PGDATABASE")"
restored_counts="$(count_rows "$scratch")"
if [ "$source_counts" != "$restored_counts" ]; then
	echo "MISMATCH between $PGDATABASE and $scratch:" >&2
	printf '%s\n' "$source_counts" > "$out_dir/source-counts-$stamp.txt"
	printf '%s\n' "$restored_counts" > "$out_dir/restored-counts-$stamp.txt"
	diff "$out_dir/source-counts-$stamp.txt" "$out_dir/restored-counts-$stamp.txt" >&2 || true
	exit 1
fi
tables="$(printf '%s\n' "$source_counts" | grep -c . || true)"
migrations="$(query "$scratch" 'select count(*) from migrations' 2>/dev/null || echo '?')"
echo "    $tables tables identical, $migrations migrations recorded"

echo "5/5 drop $scratch (the dump stays in $dump)"
dropdb "$scratch"
echo "OK: backup restored and verified"
