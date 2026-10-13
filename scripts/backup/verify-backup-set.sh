#!/usr/bin/env bash
# verify-backup-set.sh: restore one backup set into throwaway containers and check it.
#
#   scripts/backup/verify-backup-set.sh SET_DIR      a set written by scripts/backup/backup-set.sh
#   scripts/backup/verify-backup-set.sh --self-test  prove the checks refuse broken input (needs no docker)
#
# One PASS or FAIL line per check; the exit status is 1 on any FAIL.
#   set-files set-digests set-schema set-commit set-contract
#                 the set is whole and consistent; if one fails, nothing is started
#   api-image     the api-runtime image builds from the set's app commit
#   database      the set's exact postgres image starts, with no network
#   archive       backup.dump is a readable archive of the set's database
#   roles         roles.sql applies
#   restore       pg_restore -C exits 0 and prints nothing
#   contract      restore-contract.sql on the restore equals before.txt
#   schema        pg_dump -s of the restore equals the archive's schema up to two deparse forms, and the
#                 archive's NOT VALID constraints are still the only unvalidated ones
#   analyze       after ANALYZE, every table that holds rows has planner statistics
#   readyz        the api (no chain, mnemonic or node; one ledger:read key) answers ready, or degraded only
#                 because its chains check names every network of an active family the set has scanner
#                 checkpoints for
#   balances      GET /api/v1/balances equals the ledger: posting net and active holds, per asset
#   quiet         while the api ran, no table but task_health changed (and the catalog it seeds, if empty)
#   cleanup       nothing labelled with this run is left, also after a failure part-way
# Everything it starts carries the label fiatless.backup-verify=<run>, publishes no port and has no
# network: the api shares the database's loopback. Runbook: docs/runbooks/backup-restore-and-pitr.md.
set -uo pipefail
umask 077

REPO=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
CHECKS=$REPO/scripts/backup/verify-checks.py
CONTRACT=$REPO/application/deploy/restore/restore-contract.sql
EVIDENCE_OPTS='-c DateStyle=ISO,YMD -c TimeZone=UTC -c bytea_output=hex'
SUPER=backup_verify
FAILS=0 CHECKED=0 LABEL= TMP= CLEANED=

pass() {
    CHECKED=$((CHECKED + 1))
    printf 'PASS %-12s %s\n' "$1" "$2"
}
fail() {
    CHECKED=$((CHECKED + 1)) FAILS=$((FAILS + 1))
    printf 'FAIL %-12s %s\n' "$1" "$2"
}
meta() { awk -v key="$1" 'index($0, key "=") == 1 { print substr($0, length(key) + 2); exit }' "$SET/metadata.txt"; }
rand() { od -An -N"$1" -tx1 /dev/urandom | tr -d ' \n'; }
since() { awk -v a="$1" -v b="$EPOCHREALTIME" 'BEGIN { printf "%.1f", b - a }'; }
# Error text can quote a password hash or a row's value; no quoted literal reaches the output.
redact() { sed -E "s/'[^']*'/'…'/g; s/\"[^\"]*\"/\"…\"/g" | tr '\n' ' ' | cut -c1-400; }
migration_head() {
    git -C "$REPO" ls-tree --name-only "$1" application/backend/migrations/ 2>/dev/null |
        sed -n 's|.*/\([0-9]*\)_.*\.up\.sql$|\1|p' | sort -n | tail -1
}
q() { docker exec -i "$DB" psql -X -A -t -q -v ON_ERROR_STOP=1 -U "$SUPER" -d "$DBNAME" -c "$1"; }
evidence() {
    docker exec -i -e PGOPTIONS="$EVIDENCE_OPTS" "$DB" \
        psql -X -A -t -q -v ON_ERROR_STOP=1 -U "$SUPER" -d "$DBNAME" <"$CONTRACT"
}

preflight() {
    local entered=$FAILS file missing=() changed=()
    for file in backup.dump roles.sql before.txt metadata.txt; do
        [[ -f $SET/$file ]] || missing+=("$file")
    done
    if ((${#missing[@]})); then
        fail set-files "missing ${missing[*]}: not a complete set; take a new one with scripts/backup/backup-set.sh"
        return 1
    fi
    pass set-files "backup.dump, roles.sql, before.txt and metadata.txt are present"

    for file in backup.dump roles.sql before.txt; do
        [[ $(sha256sum <"$SET/$file" | cut -d' ' -f1) == "$(meta "$file.sha256")" ]] || changed+=("$file")
    done
    if ((${#changed[@]})); then
        fail set-digests "${changed[*]} no longer match the sha256 in metadata.txt: changed since the backup (truncated, edited or swapped)"
    else
        pass set-digests "each file matches its sha256 in metadata.txt"
    fi

    local version dirty seen
    version=$(meta schema_version) dirty=$(meta schema_dirty)
    seen=$(sed -n 's/^schema_version //p' "$SET/before.txt")
    if [[ $seen != "$version dirty=$dirty" ]]; then
        fail set-schema "metadata.txt says '$version dirty=$dirty' but before.txt says '$seen': the files are not from one backup"
    elif [[ $dirty != false ]]; then
        fail set-schema "the source was dirty at version $version: a migration stopped part-way, so the set holds a half-migrated schema; repair the source and take a new set"
    else
        pass set-schema "schema version $version, not dirty; metadata.txt and before.txt agree"
    fi

    local commit head
    commit=$(meta app_commit)
    if ! git -C "$REPO" rev-parse --verify --quiet "$commit^{commit}" >/dev/null; then
        fail set-commit "app commit '$commit' is not in $REPO: git fetch it and rerun"
    elif head=$(migration_head "$commit"); [[ $head != "$version" ]]; then
        fail set-commit "app commit ${commit:0:12} ships migrations up to $head but the set is at $version: the set names the wrong commit"
    else
        pass set-commit "app commit ${commit:0:12} ships migrations up to $version"
    fi

    local want have
    want=$(meta restore_contract_sha256) have=$(sha256sum <"$CONTRACT" | cut -d' ' -f1)
    if [[ $want != "$have" ]]; then
        fail set-contract "before.txt was captured with a restore-contract.sql of sha256 $want, this checkout's is $have: verify from a checkout that has it (git log -- application/deploy/restore/restore-contract.sql)"
    else
        pass set-contract "this checkout's restore-contract.sql is the one before.txt was captured with"
    fi
    ((FAILS == entered))
}

cleanup() {
    [[ -n $LABEL && -z $CLEANED ]] || return 0
    CLEANED=1
    docker ps -aq --filter "label=$LABEL" | xargs -r docker rm -f -v >/dev/null 2>&1
    docker volume ls -q --filter "label=$LABEL" | xargs -r docker volume rm >/dev/null 2>&1
    docker image ls -q --filter "label=$LABEL" | sort -u | xargs -r docker image rm -f >/dev/null 2>&1
    rm -rf "$TMP"
    local left
    left=$(($(docker ps -aq --filter "label=$LABEL" | wc -l) + $(docker volume ls -q --filter "label=$LABEL" | wc -l) +
        $(docker image ls -q --filter "label=$LABEL" | wc -l)))
    if ((left)); then
        fail cleanup "$left container(s), volume(s) or image(s) labelled $LABEL are left: docker rm -f -v, docker volume rm, docker image rm them"
    else
        pass cleanup "no container, volume or image labelled $LABEL is left"
    fi
}

finish() {
    local status=$?
    cleanup
    if ((status == 130)); then
        printf '\nInterrupted; everything this run started is removed.\n'
        exit 130
    fi
    if ((FAILS)); then
        printf '\n%d of %d checks FAILED for %s: this set does not restore as it should; each FAIL line names its cause.\n' \
            "$FAILS" "$CHECKED" "$SET"
    else
        printf '\nAll %d checks passed: %s restores, and the api built from its commit serves it.\n' "$CHECKED" "$SET"
    fi
    [[ -z ${RTO:-} ]] || printf '%s\n' "$RTO"
    exit $((FAILS > 0))
}

verify() {
    preflight || {
        printf 'The set is not whole, so nothing was started.\n'
        return
    }
    local run commit ref t t0 rc message dbready restore_s analyze_s api_s
    run=$(rand 3)
    LABEL=fiatless.backup-verify=$run
    DB=backup-verify-$run-db API=backup-verify-$run-api VOL=backup-verify-$run-data IMAGE=fiatless-backup-verify-api:$run
    TMP=$(mktemp -d)
    commit=$(meta app_commit) ref=$(meta postgres_image_ref) DBNAME=$(meta database)

    t=$EPOCHREALTIME
    git -C "$REPO" archive --format=tar "$commit" |
        docker buildx build --builder default --load -f application/deploy/Dockerfile --target api-runtime \
            --label "$LABEL" -t "$IMAGE" - >"$TMP/build.log" 2>&1
    local built=("${PIPESTATUS[@]}") build_s
    build_s=$(since "$t")
    if [[ ${built[*]} == "0 0" ]]; then
        pass api-image "api-runtime built from ${commit:0:12} in ${build_s}s"
    else
        fail api-image "the api-runtime build from ${commit:0:12} failed: $(tail -3 "$TMP/build.log" | redact)"
        IMAGE=
    fi

    t0=$EPOCHREALTIME
    docker volume create --label "$LABEL" "$VOL" >/dev/null
    if ! POSTGRES_PASSWORD=$(rand 24) docker run -d --name "$DB" --label "$LABEL" --network none \
        --mount "type=volume,src=$VOL,dst=/var/lib/postgresql" -e POSTGRES_USER="$SUPER" -e POSTGRES_PASSWORD \
        --mount "type=bind,src=$SET/backup.dump,dst=/set/backup.dump,readonly" "$ref" >/dev/null 2>"$TMP/db.err"; then
        fail database "$ref did not start: $(redact <"$TMP/db.err")"
        return
    fi
    # The entrypoint's first server listens on no TCP port, so this cannot pass before initialisation ends.
    for _ in $(seq 600); do
        docker exec "$DB" pg_isready -q -h 127.0.0.1 -U "$SUPER" 2>/dev/null && break
        sleep 0.2
    done
    if ! docker exec "$DB" pg_isready -q -h 127.0.0.1 -U "$SUPER" 2>/dev/null; then
        fail database "$ref did not accept connections within 120s: $(docker logs --tail 3 "$DB" 2>&1 | redact)"
        return
    fi
    dbready=$(since "$t0")
    pass database "$ref accepts connections after ${dbready}s, with no network"

    if docker exec "$DB" pg_restore -l /set/backup.dump >"$TMP/toc.txt" 2>"$TMP/toc.err"; then
        local name
        name=$(sed -n 's/^;[[:space:]]*dbname: //p' "$TMP/toc.txt")
        if [[ $name == "$DBNAME" ]]; then
            pass archive "an archive of database $name: $(grep -vc '^;' "$TMP/toc.txt") entries, $(grep -c 'STATISTICS DATA' "$TMP/toc.txt") of them planner statistics, $(sed -n 's/^;[[:space:]]*Dumped from database version: /from PostgreSQL /p' "$TMP/toc.txt")"
        else
            fail archive "backup.dump is an archive of database '$name', the set's is '$DBNAME': the dump belongs to another backup"
        fi
    else
        fail archive "pg_restore cannot read backup.dump: $(redact <"$TMP/toc.err")"
    fi

    local runtime_pw
    runtime_pw=$(rand 24)
    if docker exec -i "$DB" psql -X -q -v ON_ERROR_STOP=1 -U "$SUPER" -d postgres <"$SET/roles.sql" >/dev/null 2>"$TMP/roles.err" &&
        docker exec -i "$DB" psql -X -q -v ON_ERROR_STOP=1 -U "$SUPER" -d postgres \
            <<<"ALTER ROLE fiatless_runtime PASSWORD '$runtime_pw';" >/dev/null 2>>"$TMP/roles.err"; then
        pass roles "$(grep -c '^CREATE ROLE ' "$SET/roles.sql") roles from roles.sql applied; fiatless_runtime gets a throwaway password"
    else
        fail roles "roles.sql did not apply, or holds no fiatless_runtime: $(redact <"$TMP/roles.err")"
    fi

    t=$EPOCHREALTIME
    docker exec "$DB" pg_restore -U "$SUPER" -d postgres -C /set/backup.dump >"$TMP/restore.out" 2>&1
    rc=$? restore_s=$(since "$t")
    if ((rc == 0)) && [[ ! -s $TMP/restore.out ]]; then
        pass restore "pg_restore -C exited 0 and printed nothing, in ${restore_s}s"
    else
        fail restore "pg_restore -C exited $rc and printed $(wc -l <"$TMP/restore.out") line(s): $(head -3 "$TMP/restore.out" | redact)"
    fi

    if evidence >"$TMP/after.txt" 2>"$TMP/after.err" && cmp -s "$SET/before.txt" "$TMP/after.txt"; then
        pass contract "$(wc -l <"$TMP/after.txt") lines equal before.txt: schema version, relation inventory, and every table's rows and content digest"
    else
        fail contract "the restore does not match before.txt: $({ cat "$TMP/after.err"; diff "$SET/before.txt" "$TMP/after.txt" | grep '^[<>]' | head -4; } | redact)"
    fi

    local want have
    docker exec "$DB" pg_restore -s -f - /set/backup.dump >"$TMP/schema-archive.sql" 2>"$TMP/schema.err"
    docker exec "$DB" pg_dump -s -U "$SUPER" -d "$DBNAME" >"$TMP/schema-restored.sql" 2>>"$TMP/schema.err"
    want=$(grep -c 'NOT VALID' "$TMP/schema-archive.sql")
    have=$(q "SELECT count(*) FROM pg_constraint k JOIN pg_namespace n ON n.oid = k.connamespace WHERE n.nspname = 'public' AND NOT k.convalidated" 2>>"$TMP/schema.err")
    if message=$(python3 -I "$CHECKS" schema "$TMP/schema-archive.sql" "$TMP/schema-restored.sql") && [[ $want == "$have" ]]; then
        pass schema "pg_dump -s of the restore equals the archive's: $message; $have NOT VALID constraint(s), as in the archive"
    else
        fail schema "the restored schema is not the archive's: $message; unvalidated constraints $have, archive NOT VALID $want $(redact <"$TMP/schema.err")"
    fi

    local bare_before bare total
    bare_before=$(q "SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = 'public' AND c.relkind = 'r' AND c.reltuples > 0 AND NOT EXISTS (SELECT 1 FROM pg_statistic s WHERE s.starelid = c.oid)" 2>/dev/null)
    t=$EPOCHREALTIME
    if q 'ANALYZE' >/dev/null 2>"$TMP/analyze.err"; then
        analyze_s=$(since "$t")
        IFS='|' read -r bare total < <(q "SELECT count(*) FILTER (WHERE c.reltuples > 0 AND NOT EXISTS (SELECT 1 FROM pg_statistic s WHERE s.starelid = c.oid)), count(*) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = 'public' AND c.relkind = 'r'")
        if [[ $bare == 0 ]]; then
            pass analyze "ANALYZE took ${analyze_s}s; every table that holds rows has planner statistics (before it, ${bare_before:-?} of $total had none)"
        else
            fail analyze "$bare of $total tables hold rows but have no planner statistics after ANALYZE"
        fi
    else
        fail analyze "ANALYZE failed: $(redact <"$TMP/analyze.err")"
    fi

    if [[ -z $IMAGE ]]; then
        local check
        for check in readyz balances quiet; do fail "$check" "not run: the api image did not build"; done
        return
    fi
    q "SELECT DISTINCT concat_ws(' ', b.name, b.network) || '|' || b.id FROM chain_sync_checkpoints c JOIN blockchains b ON b.id = c.blockchain_id JOIN chains f ON f.id = b.chain_id WHERE f.is_active ORDER BY 1" >"$TMP/networks.txt" 2>/dev/null
    local key keys
    key=$(rand 32)
    keys="[{\"id\":\"backup-verify\",\"sha256\":\"$(printf '%s' "$key" | sha256sum | cut -d' ' -f1)\",\"scopes\":[\"ledger:read\"]}]"
    t=$EPOCHREALTIME
    # testnet: mainnet demands secrets this throwaway run must not have.
    DATABASE_PASSWORD=$runtime_pw API_AUTH_KEYS_JSON=$keys docker run -d --name "$API" --label "$LABEL" \
        --network "container:$DB" -e MODE=testnet -e PORT=8080 -e DATABASE_HOST=127.0.0.1 -e DATABASE_PORT=5432 \
        -e DATABASE_USER=fiatless_runtime -e DATABASE_PASSWORD -e DATABASE_NAME="$DBNAME" \
        -e DATABASE_SSLMODE=disable -e DATABASE_TIMEZONE=UTC -e API_AUTH_KEYS_JSON "$IMAGE" >/dev/null
    if message=$(python3 -I "$CHECKS" readyz "$API" "$TMP/networks.txt"); then
        api_s=$(since "$t")
        pass readyz "$message; ${api_s}s after docker run"
        RTO="RTO here: $(awk -v a="$dbready" -v b="$restore_s" -v c="$analyze_s" -v d="$api_s" 'BEGIN { printf "%.0f", a + b + c + d }')s from starting the database to an api answering reads (database ${dbready}s, pg_restore ${restore_s}s, ANALYZE ${analyze_s}s, api ${api_s}s), plus the image (built here in ${build_s}s; production pulls it). Scanner catch-up is not in it."
    else
        fail readyz "$message; api log: $(docker logs --tail 3 "$API" 2>&1 | sed "s/$runtime_pw/…/g" | tr '\n' ' ' | cut -c1-400)"
    fi

    local accounts restored
    q "SELECT a.blockchain_id || '|' || a.chain_asset_id || '|' || COALESCE((SELECT sum(CASE WHEN p.direction = 'credit' THEN p.amount ELSE -p.amount END) FROM project_asset_postings p WHERE p.project_asset_account_id = a.id), 0) || '|' || COALESCE((SELECT sum(h.amount) FROM active_project_asset_holds h WHERE h.project_asset_account_id = a.id), 0) FROM project_asset_accounts a ORDER BY 1" >"$TMP/ledger.txt" 2>/dev/null
    accounts=$(sed -n 's/^table project_asset_accounts rows=\([0-9]*\) .*/\1/p' "$SET/before.txt")
    restored=$(grep -c . "$TMP/ledger.txt")
    if [[ $restored != "$accounts" ]]; then
        fail balances "the restore holds $restored ledger accounts, before.txt ${accounts:-none}: the ledger did not restore whole"
    elif message=$(BACKUP_VERIFY_KEY=$key python3 -I "$CHECKS" balances "$API" "$TMP/ledger.txt"); then
        pass balances "$message"
    else
        fail balances "$message"
    fi

    evidence >"$TMP/after-api.txt" 2>/dev/null
    if [[ -z $(docker ps -q --filter "name=^$API\$" --filter status=running) ]]; then
        fail quiet "the api is not running, so its quiet proves nothing"
    elif message=$(python3 -I "$CHECKS" changed "$TMP/after.txt" "$TMP/after-api.txt"); then
        pass quiet "$message while the api ran $(since "$t")s"
    else
        fail quiet "$message"
    fi
}

# Each case: the check that must fail, and what its line must say | what broke | the change made inside a copy
# of a good set.
SELF_TEST_CASES=(
    "set-files|roles.sql is missing|rm roles.sql"
    "set-files|before.txt is missing|rm before.txt"
    "set-digests|the dump was truncated after the backup|truncate -s 8 backup.dump"
    "set-digests|a digest in metadata.txt is wrong|sed -i 's/^roles.sql.sha256=./&0/' metadata.txt"
    "set-schema|the source was dirty|sed -i 's/dirty=false/dirty=true/' before.txt && sed -i 's/^schema_dirty=.*/schema_dirty=true/' metadata.txt && redigest"
    "set-schema|metadata.txt and before.txt name different versions|sed -i 's/^schema_version=.*/schema_version=1/' metadata.txt"
    "set-commit .* is not in |the app commit is not in this repository|sed -i 's/^app_commit=.*/app_commit=0000000000000000000000000000000000000000/' metadata.txt"
    "set-commit|the app commit ships other migrations|sed -i 's/^schema_version .*/schema_version 1 dirty=false/' before.txt && sed -i 's/^schema_version=.*/schema_version=1/' metadata.txt && redigest"
    "set-contract|before.txt was captured with another restore-contract.sql|sed -i 's/^restore_contract_sha256=.*/restore_contract_sha256=0/' metadata.txt"
)

sum_lines() {
    local file
    for file in backup.dump roles.sql before.txt; do
        printf '%s.sha256=%s\n' "$file" "$(sha256sum <"$file" | cut -d' ' -f1)"
    done
}
redigest() { sed -i '/\.sha256=/d' metadata.txt && sum_lines >>metadata.txt; }

fake_set() {
    local commit version
    commit=$(git -C "$REPO" rev-parse HEAD) version=$(migration_head HEAD)
    mkdir -p "$1" && cd "$1" || return 1
    printf 'not an archive\n' >backup.dump
    printf 'CREATE ROLE fiatless_runtime;\n' >roles.sql
    printf 'schema_version %s dirty=false\nrelations 0\n' "$version" >before.txt
    printf '%s\n' "app_commit=$commit" "schema_version=$version" "schema_dirty=false" \
        "restore_contract_sha256=$(sha256sum <"$CONTRACT" | cut -d' ' -f1)" >metadata.txt
    sum_lines >>metadata.txt
}

self_test() {
    python3 -I "$CHECKS" selftest || return 1
    local sandbox output entry expected description mutation bad=0
    sandbox=$(mktemp -d)
    if ! output=$( (fake_set "$sandbox" && SET=$sandbox && preflight) 2>&1); then
        printf 'SELF-TEST ABORT: an unbroken set fails the preflight, so no case below proves anything:\n%s\n' "$output" >&2
        rm -rf "$sandbox"
        return 1
    fi
    rm -rf "$sandbox"
    printf 'ok   an unbroken set passes the preflight\n'
    for entry in "${SELF_TEST_CASES[@]}"; do
        expected=${entry%%|*} description=${entry#*|}
        mutation=${description#*|} description=${description%%|*}
        sandbox=$(mktemp -d)
        output=$( (fake_set "$sandbox" && eval "$mutation" && SET=$sandbox && preflight) 2>&1)
        rm -rf "$sandbox"
        if grep -q "^FAIL $expected" <<<"$output"; then
            printf 'ok   %-12s fails when %s\n' "${expected%% *}" "$description"
        else
            printf 'SELF-TEST FAIL: %s -> no FAIL %s:\n%s\n' "$description" "$expected" "$output" >&2
            bad=$((bad + 1))
        fi
    done
    ((bad == 0)) || return 1
    printf '\nAll %d cases failed the check that owns them.\n' "${#SELF_TEST_CASES[@]}"
}

case ${1:-} in
--self-test) self_test ;;
-h | --help) sed -n '2,/^set -uo/{/^#/s/^# \{0,1\}//p}' "${BASH_SOURCE[0]}" ;;
*)
    if [[ ! -d ${1:-} ]]; then
        printf 'verify-backup-set: give the directory of one backup set (see --help)\n' >&2
        exit 2
    fi
    SET=$(cd "$1" && pwd)
    trap finish EXIT
    trap 'exit 130' INT TERM
    verify
    ;;
esac
