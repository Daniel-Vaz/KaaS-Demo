#!/usr/bin/env bash
# KubeHarbor's PostgreSQL entrypoint: the official image's own docker-entrypoint.sh, preceded by a
# MAJOR-VERSION UPGRADE whenever the volume holds a database this image cannot open yet. It is the
# entrypoint of the `postgres` service in deploy/compose.yaml AND of the chart's StatefulSet - one
# file, mounted from here by both - so a bump of the image tag is all a major upgrade takes.
#
# A PostgreSQL data directory only opens under the major version that wrote it, and the official
# images cannot upgrade one in place (pg_upgrade needs the OLD binaries too). So on start:
#
#   * this image's data directory exists           -> hand straight to docker-entrypoint.sh
#   * the volume holds no PostgreSQL data at all   -> hand over; the image initialises it as usual
#   * it holds data from THIS OR AN OLDER major    -> migrate it, then hand over
#   * anything else (a newer major, an ambiguous   -> refuse, and say why
#     pair, a source already migrated away)
#
# The invariant the whole script exists for: AN EMPTY DATABASE IS ONLY EVER INITIALISED ON A VOLUME
# HOLDING NO POSTGRESQL DATA. An empty store is not a harmless blank slate on this platform - orphan
# GC reads "no cluster rows" as "every VM is an orphan" and destroys the estate. The official 18+
# entrypoint already refuses to initialise beside an old /var/lib/postgresql/*/docker, but it cannot
# see every layout this platform has used (the chart kept its data in `pgdata/` until 18), and <=17
# images have no such guard at all. This scan covers them all.
#
# The migration is a dump/restore, not pg_upgrade: the source major's server binaries come from
# apt.postgresql.org (the source list every official image already carries - so the host needs to
# reach it ONCE, at upgrade time), the old cluster is started on a private socket, dumped with THIS
# image's pg_dump (the newer pg_dump is the one PostgreSQL recommends), and restored into a cluster
# initialised by the image's own docker-ensure-initdb.sh - so it is set up byte-for-byte as a fresh
# one would be. A dump sidesteps everything pg_upgrade needs to match between the two clusters
# (locale, and 18's new default of data checksums on); at this platform's scale the extra time is
# seconds to minutes.
#
# Load-bearing ordering, each step guarding the one after it:
#   1. The new cluster is built in a STAGING directory and promoted by one rename, only after the
#      restore committed (--single-transaction) and every table's row count matched the source. A
#      crash anywhere before the rename leaves no data directory, so the next start simply retries.
#   2. The SOURCE is never modified (beyond the crash recovery any start performs) - it is the
#      rollback point: pin the previous image and it opens its own directory again.
#   3. The source is marked as migrated AFTER the promotion, never before. "Every source marked, no
#      copy" is a state the scan refuses (it cannot tell a crash from a deleted database), so marking
#      first would turn every interrupted upgrade into a refusal only a human can clear.
#
# Production would run a managed PostgreSQL (the chart's `postgres.enabled=false`) and do major
# upgrades with its own tooling (pg_upgrade --link, logical replication) in a planned window.
set -Eeuo pipefail
shopt -s inherit_errexit

ROOT=/var/lib/postgresql
MARKER=KAAS_MIGRATED_TO

log() { printf 'kaas-postgres: %s\n' "$*" >&2; }
die() {
	log "ERROR: $*"
	exit 1
}

[ -n "${PG_MAJOR:-}" ] || die "PG_MAJOR is unset - this entrypoint wraps the official postgres image"

# Every image keeps its data in the 18+ layout, <=17 included: one major-specific directory under a
# single mount at $ROOT. That is what lets the old and new majors sit side by side on one volume -
# which the upgrade, and a rollback, both depend on.
export PGDATA="$ROOT/$PG_MAJOR/docker"
STAGING="$PGDATA.kaas-upgrade"
WORK="$ROOT/kaas-upgrade"

POSTGRES_USER="${POSTGRES_USER:-postgres}"
POSTGRES_DB="${POSTGRES_DB:-$POSTGRES_USER}"

# Every table's exact row count, one "schema.table count" line each - compared across the source and
# the restored copy, so a promotion is never taken on pg_restore's exit status alone.
COUNT_SQL="SELECT format('%I.%I', n.nspname, c.relname) || ' ' ||
	(xpath('/row/n/text()', query_to_xml(format('SELECT count(*) AS n FROM ONLY %I.%I', n.nspname, c.relname), false, true, '')))[1]::text
	FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
	WHERE c.relkind = 'r' AND n.nspname NOT IN ('pg_catalog', 'information_schema') AND n.nspname NOT LIKE 'pg\_toast%'
	ORDER BY 1"

# data_dirs prints "<major> <dir> <migrated|live>" for every PostgreSQL data directory on the volume
# other than this image's own. A directory is a cluster when it has global/pg_control (each database
# under base/ carries a PG_VERSION file too), and the depth covers every layout ever used here: the
# volume root (<=17 Compose), pgdata/ (the chart until 18) and <major>/docker (18+).
data_dirs() {
	local f d v
	while IFS= read -r f; do
		d=${f%/PG_VERSION}
		case "$d" in
		"$PGDATA" | *.kaas-upgrade | "$WORK" | "$WORK"/*) continue ;;
		esac
		[ -f "$d/global/pg_control" ] || continue
		v=$(tr -d '[:space:]' <"$f")
		# PostgreSQL <10 wrote "9.6"; nothing on this platform ever ran one, and guessing is worse.
		[[ $v =~ ^[0-9]+$ ]] || die "unrecognised PG_VERSION '$v' in $d - refusing to guess"
		if [ -e "$d/$MARKER" ]; then
			echo "$v $d migrated"
		else
			echo "$v $d live"
		fi
	done < <(find "$ROOT" -maxdepth 3 -name PG_VERSION -type f 2>/dev/null)
}

# migrate runs as the postgres user (re-executed via gosu): dump the source, restore into STAGING,
# verify, promote, mark. $1 is the source's major, $2 its directory.
migrate() {
	# Not `local`: the EXIT trap reads these, and on the success path it fires after this returns.
	from=$1 src=$2 run_bin="" run_dir=""
	local others

	# Both temporary servers listen on a private socket only - nothing outside this script can reach a
	# half-dumped source or a half-restored copy.
	server_start() { # bin dir log port
		run_bin=$1 run_dir=$2
		"$1/pg_ctl" -D "$2" -l "$3" -w -t 3600 start >/dev/null \
			-o "-c listen_addresses='' -c unix_socket_directories='$WORK' -p $4"
	}
	server_stop() {
		"$run_bin/pg_ctl" -D "$run_dir" -m fast -w stop >/dev/null
		run_bin="" run_dir=""
	}
	sql() { # port statement
		psql -XAtq -v ON_ERROR_STOP=1 -h "$WORK" -p "$1" -U "$POSTGRES_USER" -d "$POSTGRES_DB" -c "$2"
	}
	# A failed or interrupted attempt leaves no data directory behind - only its logs, for diagnosis.
	cleanup() {
		local rc=$?
		if [ -n "$run_dir" ]; then server_stop || true; fi
		rm -rf "$STAGING" "$WORK/kaas.dump"
		[ "$rc" -eq 0 ] || log "upgrade failed; $src is untouched, and the next start retries (logs in $WORK)"
	}
	trap cleanup EXIT
	trap 'exit 143' TERM INT

	export PGPASSWORD="${POSTGRES_PASSWORD:-}"
	rm -rf "$STAGING" "${WORK:?}"/*

	log "dumping PostgreSQL $from data from $src"
	server_start "/usr/lib/postgresql/$from/bin" "$src" "$WORK/source.log" 5433
	# The upgrade carries the platform's database only. Anything else in the old cluster would be lost
	# silently, so its presence is a refusal rather than a warning.
	others=$(sql 5433 "SELECT string_agg(datname, ', ') FROM pg_database
		WHERE datname NOT IN ('template0', 'template1', 'postgres', current_database())")
	[ -z "$others" ] || die "$src also holds database(s) $others - this upgrade carries only '$POSTGRES_DB'; migrate them by hand"
	sql 5433 "$COUNT_SQL" >"$WORK/source.counts"
	pg_dump -h "$WORK" -p 5433 -U "$POSTGRES_USER" -d "$POSTGRES_DB" --format=custom --file="$WORK/kaas.dump"
	server_stop

	log "restoring into a fresh PostgreSQL $PG_MAJOR cluster"
	# The image's own initialisation, pointed at STAGING. PGPORT keeps its temporary server off 5432, so
	# a health check cannot see a half-built database and report the service ready.
	PGDATA="$STAGING" PGPORT=5434 docker-ensure-initdb.sh >"$WORK/initdb.log" 2>&1 ||
		die "initialising $STAGING failed: $(tail -n 5 "$WORK/initdb.log")"
	server_start "/usr/lib/postgresql/$PG_MAJOR/bin" "$STAGING" "$WORK/target.log" 5434
	pg_restore -h "$WORK" -p 5434 -U "$POSTGRES_USER" -d "$POSTGRES_DB" --exit-on-error --single-transaction "$WORK/kaas.dump"
	sql 5434 ANALYZE
	sql 5434 "$COUNT_SQL" >"$WORK/target.counts"
	server_stop

	cmp -s "$WORK/source.counts" "$WORK/target.counts" ||
		die "row counts differ after the restore - not promoting it:"$'\n'"$(diff "$WORK/source.counts" "$WORK/target.counts" || true)"

	mv "$STAGING" "$PGDATA"
	printf 'migrated to PostgreSQL %s at %s on %s\n' "$PG_MAJOR" "$PGDATA" "$(date -u +%FT%TZ)" >"$src/$MARKER"
	if [ "$from" = "$PG_MAJOR" ]; then
		log "moved PostgreSQL $from data from $src to $PGDATA ($(wc -l <"$WORK/target.counts") tables, row counts verified)"
	else
		log "upgraded PostgreSQL $from -> $PG_MAJOR ($(wc -l <"$WORK/target.counts") tables, row counts verified)"
	fi
	log "$src is left as it was, as a rollback point - delete it once you no longer need one"
}

if [ "${1:-}" = --kaas-migrate ]; then
	migrate "$2" "$3"
	exit 0
fi

# Same argument handling as docker-entrypoint.sh: no command or a flag means "run the server".
if [ "$#" -eq 0 ] || [ "${1:0:1}" = - ]; then
	set -- postgres "$@"
fi

if [ "$1" = postgres ] && [ ! -s "$PGDATA/PG_VERSION" ]; then
	# A command substitution, not `< <(...)`: a refusal inside the scan must stop this script, and a
	# process substitution would swallow it and carry on with half a listing.
	listing=$(data_dirs)
	found=()
	[ -z "$listing" ] || mapfile -t found < <(sort -k1,1nr <<<"$listing")
	if [ "${#found[@]}" -gt 0 ]; then
		live=()
		for entry in "${found[@]}"; do
			[ "${entry##* }" = live ] && live+=("${entry% *}")
		done
		[ "${#live[@]}" -gt 0 ] ||
			die "this volume has held PostgreSQL data (${found[*]% *}), all of it already migrated away, but $PGDATA does not exist - refusing to initialise an empty database beside it. Delete a source's $MARKER to migrate from it again, or empty the volume to start afresh"

		read -r from src <<<"${live[0]}"
		[ "$from" -le "$PG_MAJOR" ] ||
			die "this volume holds PostgreSQL $from data in $src, newer than this image's $PG_MAJOR - refusing to initialise an empty database beside it. Run the postgres:$from image (or newer)"
		if [ "${#live[@]}" -gt 1 ]; then
			read -r second _ <<<"${live[1]}"
			[ "$second" != "$from" ] ||
				die "this volume holds two unmigrated PostgreSQL $from data directories (${live[*]}) - refusing to guess which is current"
		fi

		[ "$(id -u)" = 0 ] || die "PostgreSQL $from data in $src needs migrating to $PG_MAJOR, which needs root (to install the $from binaries)"
		mkdir -p "$WORK" "${PGDATA%/*}"
		chown postgres:postgres "$WORK" "${PGDATA%/*}"
		chmod 0700 "$WORK"
		if [ ! -x "/usr/lib/postgresql/$from/bin/pg_ctl" ]; then
			log "installing the PostgreSQL $from server from apt.postgresql.org, to read the old data"
			{ apt-get update && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends "postgresql-$from"; } \
				>"$WORK/apt.log" 2>&1 ||
				die "could not install postgresql-$from (this host must reach apt.postgresql.org once, to upgrade): $(tail -n 5 "$WORK/apt.log")"
		fi
		gosu postgres "${BASH_SOURCE[0]}" --kaas-migrate "$from" "$src"
	fi
fi

exec docker-entrypoint.sh "$@"
