#!/usr/bin/env bash
# backup-set.sh: write one complete, verifiable backup set of the Fiatless database.
#
#   scripts/backup/backup-set.sh --container NAME [--database DB] --commit REV OUT_DIR
#     The database runs in container NAME (the local compose stack's db service, e.g. nile2-db-1).
#     Every client command runs inside it through docker exec, with the container's own credentials, against
#     DB: by default the container's POSTGRES_DB, which the compose stack sets (a hand-restored instance does not).
#
#   scripts/backup/backup-set.sh --image IMAGE --commit REV [--no-role-passwords] OUT_DIR
#     An operator-supplied database (application/deploy/production/compose.yml runs none), named by the
#     libpq environment: PGHOST, PGPORT, PGUSER, PGDATABASE, PGPASSWORD or PGPASSFILE, PGSSLMODE,
#     PGSSLROOTCERT. The client tools run in a throwaway container of IMAGE, a postgres image of the
#     server's major version, on the host network. --no-role-passwords is for a database that hides
#     password hashes (most managed ones); set each login role's password after a restore.
#
# The server and IMAGE are PostgreSQL 18 or newer: pg_dump --statistics exists from 18 on.
#
# REV is the commit the running api was built from; its migrations must end at the database's version.
# OUT_DIR must not exist; it is created mode 700, and every file in it is mode 600:
#   backup.dump   pg_dump -Fc --statistics, from the snapshot before.txt was captured in
#   roles.sql     pg_dumpall --roles-only; it carries password hashes: never print it or share it
#   before.txt    application/deploy/restore/restore-contract.sql, from that snapshot
#   metadata.txt  sha256 of each file, the postgres image digest, the app commit, the schema version and
#                 dirty flag, and the snapshot's UTC time
#
# Check a set with scripts/backup/verify-backup-set.sh. Runbook: docs/runbooks/backup-restore-and-pitr.md.
set -euo pipefail
umask 077

REPO=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
CONTRACT=$REPO/application/deploy/restore/restore-contract.sql

die() {
    printf 'backup-set: %s\n' "$*" >&2
    exit 1
}

CONTAINER= IMAGE= COMMIT= OUT= ROLE_PASSWORDS=yes DATABASE=
while (($#)); do
    case $1 in
    --container | --image | --commit | --database)
        (($# >= 2)) || die "$1 needs a value"
        case $1 in
        --container) CONTAINER=$2 ;; --image) IMAGE=$2 ;; --commit) COMMIT=$2 ;; --database) DATABASE=$2 ;;
        esac
        shift 2
        ;;
    --no-role-passwords) ROLE_PASSWORDS=no && shift ;;
    -h | --help) sed -n '2,/^$/s/^# \{0,1\}//p' "${BASH_SOURCE[0]}" && exit 0 ;;
    -*) die "unknown option $1 (see --help)" ;;
    *)
        [[ -z $OUT ]] || die "give one output directory"
        OUT=$1
        shift
        ;;
    esac
done

[[ -n $CONTAINER$IMAGE && ( -z $CONTAINER || -z $IMAGE ) ]] ||
    die "name the source: --container NAME or --image IMAGE (see --help)"
[[ -z $DATABASE || -n $CONTAINER ]] || die "--database goes with --container; with --image, PGDATABASE names the database"
[[ -n $COMMIT ]] || die "--commit is required: the commit the running api was built from; the verify builds the api from it"
[[ -n $OUT ]] || die "name the output directory (see --help)"
[[ ! -e $OUT ]] || die "$OUT exists; a set is never overwritten"
APP_COMMIT=$(git -C "$REPO" rev-parse --verify --quiet "$COMMIT^{commit}") ||
    die "commit $COMMIT is not in $REPO: git fetch it, or name the commit the running api was built from"
HEAD_VERSION=$(git -C "$REPO" ls-tree --name-only "$APP_COMMIT" application/backend/migrations/ |
    sed -n 's|.*/\([0-9]*\)_.*\.up\.sql$|\1|p' | sort -n | tail -1)
[[ -n $HEAD_VERSION ]] || die "commit ${APP_COMMIT:0:12} holds no application/backend/migrations; name the commit the running api was built from"

if [[ -n $CONTAINER ]]; then
    REF=$(docker ps --filter "name=^${CONTAINER}\$" --filter status=running --format '{{.Image}}')
    [[ -n $REF ]] || die "no running container named $CONTAINER (docker ps); the local compose stack's is <project>-db-1"
    SOURCE="container $CONTAINER"
else
    REF=$IMAGE
    SOURCE="libpq ${PGHOST:-default host}:${PGPORT:-5432}/${PGDATABASE:-default database} as ${PGUSER:-default user}"
    LIBPQ=()
    for var in PGHOST PGHOSTADDR PGPORT PGUSER PGDATABASE PGPASSWORD PGPASSFILE PGSERVICE PGSERVICEFILE \
        PGSSLMODE PGSSLROOTCERT PGSSLCERT PGSSLKEY PGCONNECT_TIMEOUT; do
        [[ -n ${!var:-} ]] || continue
        LIBPQ+=(-e "$var")
        if [[ -f ${!var} ]]; then LIBPQ+=(-v "${!var}:${!var}:ro"); fi
    done
fi

# One PostgreSQL client command against the source, under nice; PGOPTS sets the session's options.
pg() {
    local opts=()
    [[ -z ${PGOPTS:-} ]] || opts=(-e "PGOPTIONS=$PGOPTS")
    if [[ -n $CONTAINER ]]; then
        docker exec -i "${opts[@]}" "$CONTAINER" sh -c \
            'export PGUSER="${POSTGRES_USER:-postgres}"; export PGDATABASE="${1:-${POSTGRES_DB:-$PGUSER}}"; shift
             exec nice -n 10 "$@"' sh "$DATABASE" "$@"
    else
        docker run --rm -i --network host --user "$(id -u):$(id -g)" "${LIBPQ[@]}" "${opts[@]}" \
            "$IMAGE" nice -n 10 "$@"
    fi
}

WORK=$(mktemp -d)
CREATED= SESSION= DONE=
cleanup() {
    exec 3>&- 4<&-
    [[ -z $SESSION ]] || wait "$SESSION" 2>/dev/null || true
    rm -rf "$WORK"
    if [[ -n $CREATED && -z $DONE ]]; then
        rm -rf "$OUT"
        printf 'backup-set: removed the incomplete set %s\n' "$OUT" >&2
    fi
}
trap cleanup EXIT

mkdir -m 700 "$OUT" || die "cannot create $OUT"
CREATED=1

# The evidence and the dump share one snapshot: psql holds a read-only transaction open and exports it.
mkfifo "$WORK/in" "$WORK/err"
PGOPTS='-c DateStyle=ISO,YMD -c TimeZone=UTC -c bytea_output=hex' \
    pg psql -X -A -t -q -v ON_ERROR_STOP=1 <"$WORK/in" >"$OUT/before.txt" 2>"$WORK/err" &
SESSION=$!
exec 3>"$WORK/in" 4<"$WORK/err"
{
    printf '%s\n' 'BEGIN ISOLATION LEVEL REPEATABLE READ, READ ONLY;' \
        "SELECT pg_export_snapshot() AS snap, current_database() AS db, current_setting('server_version') AS server, to_char(now() AT TIME ZONE 'UTC', 'YYYY-MM-DD\"T\"HH24:MI:SS\"Z\"') AS at \\gset" \
        'SELECT version::text AS version, dirty::text AS dirty FROM public.schema_migrations \gset' \
        '\warn SNAPSHOT :snap' '\warn DATABASE :db' '\warn SERVER :server' '\warn AT :at' \
        '\warn VERSION :version :dirty'
    cat "$CONTRACT"
    printf '%s\n' '\warn EVIDENCE_DONE'
} >&3
SNAP= DB= SERVER= AT= VERSION= DIRTY= line=
while IFS= read -r line <&4; do
    case $line in
    'SNAPSHOT '*) SNAP=${line#SNAPSHOT } ;;
    'DATABASE '*) DB=${line#DATABASE } ;;
    'SERVER '*) SERVER=${line#SERVER } ;;
    'AT '*) AT=${line#AT } ;;
    'VERSION '*) read -r VERSION DIRTY <<<"${line#VERSION }" ;;
    EVIDENCE_DONE) break ;;
    *) printf '  %s\n' "$line" >&2 ;;
    esac
done
[[ $line == EVIDENCE_DONE ]] || die "the restore contract query failed (psql's error is above); nothing was dumped"
[[ $VERSION == "$HEAD_VERSION" ]] ||
    die "the database is at schema version $VERSION but commit ${APP_COMMIT:0:12} ships migrations up to $HEAD_VERSION: pass --commit the commit the running api was built from"

if ! pg pg_dump -Fc --statistics --snapshot="$SNAP" >"$OUT/backup.dump" 2>"$WORK/dump.err"; then
    cat "$WORK/dump.err" >&2
    ! grep -q 'unrecognized option.*statistics' "$WORK/dump.err" ||
        die "pg_dump failed: a set needs PostgreSQL 18 or newer, server and --image alike (pg_dump --statistics)"
    die "pg_dump failed (its error is above)"
fi
printf 'COMMIT;\n' >&3
exec 3>&-
while IFS= read -r line <&4; do printf '  %s\n' "$line" >&2; done
exec 4<&-
wait "$SESSION" || die "the evidence session did not end cleanly"
SESSION=
[[ $(sed -n 's/^schema_version //p' "$OUT/before.txt") == "$VERSION dirty=$DIRTY" ]] ||
    die "before.txt does not hold the schema version the session read ($VERSION dirty=$DIRTY)"

ROLE_ARGS=(--roles-only)
[[ $ROLE_PASSWORDS == yes ]] || ROLE_ARGS+=(--no-role-passwords)
# pg_dumpall ignores PGDATABASE: name the database pg_dump read, so a password file line for it serves here too.
[[ -n $CONTAINER || -z ${PGDATABASE:-} ]] || ROLE_ARGS+=(-l "$PGDATABASE")
if ! pg pg_dumpall "${ROLE_ARGS[@]}" >"$OUT/roles.sql" 2>"$WORK/roles.err"; then
    cat "$WORK/roles.err" >&2
    ! grep -q 'permission denied for table pg_authid' "$WORK/roles.err" ||
        die "pg_dumpall --roles-only cannot read the password hashes in pg_authid: rerun with --no-role-passwords, and set each login role's password from the secret store after a restore"
    die "pg_dumpall --roles-only failed (its error is above)"
fi
ROLES=$(grep -c '^CREATE ROLE ' "$OUT/roles.sql" || true)
((ROLES > 0)) || die "roles.sql holds no CREATE ROLE"

# The image digest comes from docker image ls; a container is never inspected (its env holds secrets).
IFS='|' read -r IMG_TAG IMG_REPO IMG_DIGEST IMG_ID < <(
    docker image ls --digests --no-trunc --format '{{.Repository}}:{{.Tag}}|{{.Repository}}|{{.Digest}}|{{.ID}}' |
        awk -F'|' -v ref="$REF" -v latest="$REF:latest" \
            '$1 == ref || $1 == latest || $2 "@" $3 == ref || index($4, "sha256:" ref) == 1 { print; exit }'
) || die "image $REF is not in docker image ls"
if [[ $IMG_DIGEST == sha256:* ]]; then IMG_REF=$IMG_REPO@$IMG_DIGEST; else IMG_REF=$IMG_ID; fi

sum() { sha256sum <"$1" | cut -d' ' -f1; }
{
    printf '# Fiatless backup set. Check it with scripts/backup/verify-backup-set.sh <this directory>\n'
    printf '%s\n' \
        "format=1" \
        "snapshot_utc=$AT" \
        "created_utc=$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
        "source=$SOURCE" \
        "database=$DB" \
        "server_version=$SERVER" \
        "postgres_image=$IMG_TAG" \
        "postgres_image_ref=$IMG_REF" \
        "postgres_image_id=$IMG_ID" \
        "app_commit=$APP_COMMIT" \
        "schema_version=$VERSION" \
        "schema_dirty=$DIRTY" \
        "restore_contract_sha256=$(sum "$CONTRACT")" \
        "role_passwords=$ROLE_PASSWORDS" \
        "roles=$ROLES" \
        "backup.dump.sha256=$(sum "$OUT/backup.dump")" \
        "roles.sql.sha256=$(sum "$OUT/roles.sql")" \
        "before.txt.sha256=$(sum "$OUT/before.txt")"
} >"$OUT/metadata.txt"
DONE=1

printf 'backup set %s\n' "$OUT"
printf '  snapshot %s: database %s on PostgreSQL %s, schema %s dirty=%s\n' "$AT" "$DB" "$SERVER" "$VERSION" "$DIRTY"
printf '  backup.dump %s bytes; before.txt %s lines; roles.sql %s roles (password hashes: never print it)\n' \
    "$(stat -c %s "$OUT/backup.dump")" "$(wc -l <"$OUT/before.txt")" "$ROLES"
printf '  app commit %s; postgres image %s\n' "$APP_COMMIT" "$IMG_REF"
printf '  took %ss. Check it: scripts/backup/verify-backup-set.sh %s\n' "$SECONDS" "$OUT"
if [[ $DIRTY != false ]]; then
    printf 'backup-set: WARNING the schema is dirty (a migration stopped part-way), so the verify refuses this set: repair it (docs/runbooks/production-deploy-and-rollback.md, "If a migration failed halfway") and take a new one\n' >&2
fi
