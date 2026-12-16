#!/usr/bin/env sh
# Point-in-time recovery drill for the WAL archiving of compose.yaml, on
# throwaway containers and volumes (nothing of a running stack is touched):
#   1. start PostgreSQL with the archive settings of compose.yaml;
#   2. write rows, take a base backup (pg_basebackup -X none: the WAL comes
#      from the archive only), write more rows, note the time;
#   3. "incident": delete every row, then lose the data volume;
#   4. restore the base backup into a fresh volume and replay the archive up
#      to the noted time;
#   5. check that every row written before that time is back, the deletion
#      is not, and the server accepts writes again.
#
# Usage: scripts/pg-pitr-drill.sh
# IMAGE overrides the image (default: the one pinned in compose.yaml).
# Needs docker; prints no secret (the password is random and stays in the
# containers' environment).
set -eu

image="${IMAGE:-postgres:17.12-alpine@sha256:af0fdbc877fc571fd90e131fc083cd84b6ab35e2123a34192592c016cffb8428}"
run="omega-pitr-$$"
data="$run-data"
restored="$run-restored"
wal="$run-wal"
password="$(od -An -N24 -tx1 /dev/urandom | tr -d ' \n')"
archive_dir=/var/lib/postgresql/wal-archive

cleanup() {
	docker rm -f "$run" "$run-restored" >/dev/null 2>&1 || true
	docker volume rm "$data" "$restored" "$wal" >/dev/null 2>&1 || true
}
trap cleanup EXIT INT TERM

# start NAME VOLUME: PostgreSQL with compose.yaml's archive settings.
start() {
	docker run -d --name "$1" \
		-e POSTGRES_USER=omega -e POSTGRES_DB=omega -e POSTGRES_PASSWORD="$password" \
		-v "$2":/var/lib/postgresql/data -v "$wal":"$archive_dir" \
		--entrypoint sh "$image" \
		-c "chown postgres:postgres $archive_dir && exec docker-entrypoint.sh \"\$@\"" postgres-entrypoint \
		postgres -c wal_level=replica -c archive_mode=on \
		-c "archive_command=test ! -f $archive_dir/%f && cp %p $archive_dir/%f" \
		-c archive_timeout=300 >/dev/null
}

# ready NAME: wait until the server accepts connections over TCP (the
# entrypoint's temporary init server listens on the socket only).
ready() {
	tries=0
	until docker exec "$1" pg_isready -h 127.0.0.1 -U omega -d omega >/dev/null 2>&1; do
		tries=$((tries + 1))
		if [ "$tries" -gt 120 ]; then
			docker logs "$1" >&2
			echo "FAIL: $1 did not become ready" >&2
			exit 1
		fi
		sleep 0.5
	done
}

sql() {
	name="$1"
	shift
	docker exec -i "$name" psql -X -A -t -q -v ON_ERROR_STOP=1 -h 127.0.0.1 -U omega -d omega "$@"
}

started="$(date +%s)"

echo "1/5 start PostgreSQL with WAL archiving ($image)"
start "$run" "$data"
ready "$run"
echo "    $(sql "$run" -c 'show server_version'), archive_mode=$(sql "$run" -c 'show archive_mode'), archive_timeout=$(sql "$run" -c 'show archive_timeout')"

echo "2/5 write, base backup, write again"
sql "$run" -c "create table drill (id serial primary key, phase text not null)"
sql "$run" -c "insert into drill (phase) select 'before-base' from generate_series(1, 100)"
docker exec -u postgres "$run" pg_basebackup -h 127.0.0.1 -U omega -D "$archive_dir/base" -Ft -z -X none
sql "$run" -c "insert into drill (phase) select 'after-base' from generate_series(1, 50)"
sleep 1
target="$(sql "$run" -c "select to_char(clock_timestamp() at time zone 'UTC', 'YYYY-MM-DD HH24:MI:SS.US') || '+00'")"
sleep 1
echo "    150 rows written, recovery target $target"

echo "3/5 incident: every row deleted, then the data volume lost"
sql "$run" -c "delete from drill"
# Close the current segment so the deletion is archived too: the restore must
# stop before it, not merely lack it.
sql "$run" -c "select pg_switch_wal()" >/dev/null
tries=0
until [ "$(sql "$run" -c "select count(*) from pg_ls_dir('pg_wal/archive_status') f where f like '%.ready'")" = "0" ]; do
	tries=$((tries + 1))
	[ "$tries" -gt 60 ] && { echo "FAIL: WAL not archived" >&2; exit 1; }
	sleep 0.5
done
failed="$(sql "$run" -c "select failed_count from pg_stat_archiver")"
echo "    archived up to $(sql "$run" -c 'select last_archived_wal from pg_stat_archiver'), $failed archive failures"
docker rm -f "$run" >/dev/null
docker volume rm "$data" >/dev/null

echo "4/5 restore the base backup into a fresh volume and replay to the target"
docker volume create "$restored" >/dev/null
docker run --rm -v "$restored":/var/lib/postgresql/data -v "$wal":"$archive_dir":ro \
	--entrypoint sh "$image" -c "
		set -e
		cd /var/lib/postgresql/data
		tar xzf $archive_dir/base/base.tar.gz
		touch recovery.signal
		{
			echo \"restore_command = 'cp $archive_dir/%f %p'\"
			echo \"recovery_target_time = '$target'\"
			echo \"recovery_target_action = 'promote'\"
		} >> postgresql.auto.conf
		chown -R postgres:postgres .
		chmod 700 ."
restore_started="$(date +%s)"
start "$run-restored" "$restored"
ready "$run-restored"
tries=0
until [ "$(sql "$run-restored" -c 'select pg_is_in_recovery()')" = "f" ]; do
	tries=$((tries + 1))
	[ "$tries" -gt 120 ] && { echo "FAIL: still in recovery" >&2; exit 1; }
	sleep 0.5
done
restore_seconds=$(($(date +%s) - restore_started))

echo "5/5 verify"
counts="$(sql "$run-restored" -c "select phase || '=' || count(*) from drill group by phase order by phase" | tr '\n' ' ')"
echo "    rows by phase: $counts"
if [ "$counts" != "after-base=50 before-base=100 " ]; then
	echo "FAIL: expected after-base=50 before-base=100" >&2
	exit 1
fi
sql "$run-restored" -c "insert into drill (phase) values ('after-restore')"
timeline="$(sql "$run-restored" -c "select timeline_id from pg_control_checkpoint()")"
echo "    writable again, timeline $timeline"
printf 'OK: point-in-time recovery verified (restore and replay %ss, drill %ss)\n' \
	"$restore_seconds" "$(($(date +%s) - started))"
