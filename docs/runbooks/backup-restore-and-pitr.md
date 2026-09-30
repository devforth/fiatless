# Backup, PITR and restore runbook

This runbook defines the backup and restore **contract**: what must be true of
whatever backup system an operator selects, what evidence a restore must
produce, and how that evidence is checked.

No backup service has been selected or deployed for Fiatless, so this runbook
names none. Encrypted backups, WAL archiving, a DR topology and a **measured
restore drill against a stated RPO/RTO** are human-owned mainnet release gates in
`docs/V1-DEFINITION-OF-DONE.md`. Nothing in this repository asserts that any of
them exist. What this repository owns is the part that can be checked: the
evidence query, its local fixture, and the shape of the contract below.

## Why a restore needs evidence at all

A restore that "completed" is not a restore that is correct. The failures that
matter are silent:

- a snapshot taken mid-write brings back the right *number* of rows with the
  wrong contents;
- a partially replayed WAL restores a database that is internally consistent
  and behind;
- a logical dump restores a subset of tables and reports success;
- a restore lands on a database whose schema version is behind the images that
  will be started against it.

None of those is visible in exit codes or byte counts. Every one of them is
visible in a content digest taken before and after.

## The contract

An operator's backup system satisfies this contract when all of the following
hold. The repository cannot verify them — they are properties of a platform —
so they are stated as acceptance criteria for the human-owned mainnet release gate.

| # | Requirement |
| --- | --- |
| B1 | Backups are encrypted at rest, with keys held outside the database's blast radius |
| B2 | Continuous WAL archiving is enabled; the archive is on separate failure-domain storage from the primary |
| B3 | Point-in-time recovery is possible to any second within the retention window |
| B4 | Retention covers at least one full reconciliation cycle plus the time to notice a defect |
| B5 | Restore is possible into a *new* instance without touching the primary |
| B6 | Backup completion and archive lag are monitored, and lag alerts page |
| B7 | Restore evidence (below) is captured on a schedule, not only during incidents |
| B8 | The restore procedure is executable by someone who did not write it |

### RPO and RTO

These are the targets the platform must be provisioned to meet, and the numbers
the restore drill measures against. They are stated here so the drill has a
pass/fail line rather than a vibe.

| Class | RPO | RTO | Rationale |
| --- | --- | --- | --- |
| Money state (`project_asset_postings`, `withdrawals`, `chain_effects`, reservations) | **0 committed transactions** | 1 hour | A lost posting is a lost balance. Continuous WAL archiving, not periodic snapshots, is what makes this reachable |
| Full database | ≤ 5 minutes | 4 hours | Chain-derived state can be re-ingested; the ledger cannot be recomputed from it |
| Operator/admin state | ≤ 5 minutes | 4 hours | Audit evidence must survive with the money state it explains |

An RPO of zero committed transactions is a statement about the archive, not
about optimism: it is only achievable if WAL archiving is continuous and its
lag is alerted on. If the platform cannot meet it, the honest response is to
change the number here, not to assume it.

## Restore evidence

`application/deploy/restore/restore-contract.sql` reduces a database to a small
order-independent evidence set: the applied schema version, the full relation
inventory, and a row count plus content digest for every money-state table.

Capture it **before** the backup and **after** the restore, with identical
session settings, and diff the two:

```sh
EVIDENCE_OPTS='-c DateStyle=ISO,YMD -c TimeZone=UTC -c bytea_output=hex'

# Before: against the source database.
PGOPTIONS="$EVIDENCE_OPTS" psql -X -A -t -q -v ON_ERROR_STOP=1 \
  -f application/deploy/restore/restore-contract.sql "$SOURCE_DSN" > before.txt

# After: against the restored instance.
PGOPTIONS="$EVIDENCE_OPTS" psql -X -A -t -q -v ON_ERROR_STOP=1 \
  -f application/deploy/restore/restore-contract.sql "$RESTORED_DSN" > after.txt

diff before.txt after.txt
```

The session settings are not decoration. A row's `::text` rendering depends on
`DateStyle`, `TimeZone` and `bytea_output`, so two captures taken with
different settings differ for reasons that have nothing to do with the restore.

On a live database the capture and the backup must also share **one
snapshot**. The scanners commit every few seconds, so a capture taken a moment
before the backup differs from it, and the diff fails a perfect restore. A
logical dump can share the capture's exported snapshot; see
[Restore drill (logical dump)](#restore-drill-logical-dump). A physical backup
cannot: stop the writers for the capture, or read the result as the
point-in-time case below.

### Reading the result

| Result | Meaning |
| --- | --- |
| `diff` is empty | Every money-state table restored byte-identical. This is the only passing result |
| A `table ... rows=` count moved | The restore lost or gained committed rows. Identify which, from the line |
| A `digest=` changed with an unchanged count | Content was altered without a count change — a mid-write snapshot or a partial WAL replay. This is the failure a row count cannot see |
| `relations` changed | The restore is structurally incomplete, or the schema moved between the two captures |
| `schema_version` is behind | The restored database is older than the images that will run against it. Apply the migration job before starting the applications |
| The query errors with `relation ... does not exist` | A partial restore. This is deliberate: the query fails loudly rather than quietly returning one line fewer |
| Many `rows=` counts moved, all on tables the application writes continuously | The capture and the backup came from different moments. A drill mistake, not a restore gap: take both from one snapshot |
| Many `digest=` lines changed with unchanged counts, after a restore into a different image | The digests order rows by `t::text` in the database collation, and another libc or collation provider orders them differently. Restore into the source's exact image with `pg_restore -C` |

The evidence covers the schema version, the relation inventory and table
contents. It does not cover owners, grants, functions or triggers: a restore
run with `--no-owner --no-acl` diffs clean and still leaves the runtime role
without its grants. Empty `pg_restore` output is the other half of a pass.

For point-in-time recovery to a chosen timestamp the two captures will not
match, and should not: you asked for an earlier state. Capture evidence at the
recovery target anyway and keep it — it is the record of exactly what state the
system was returned to, and it is what a later reconciliation is measured
against.

## Restore drill (logical dump)

A logical dump restored into a new instance and checked with the evidence
above. The source is only read. On the compose stack the database publishes no
port and its credentials exist only in the container's environment, so every
command runs through `docker exec`. Run each step as one bash script.

- `SRC` is the database container; `IMG` is its exact image
  (`docker inspect -f '{{.Config.Image}}' "$SRC"`). Restore into that image
  and no other, for the collation reason above.
- `SQL` is `application/deploy/restore/restore-contract.sql`.
- Work under `umask 077`: the dump holds password hashes and TOTP secrets.

**1. Capture and dump from one snapshot.** A psql session fed from a fifo
holds a read-only `REPEATABLE READ` transaction open, runs the evidence query
in it, and exports the snapshot `pg_dump` uses:

```sh
EVIDENCE_OPTS='-c DateStyle=ISO,YMD -c TimeZone=UTC -c bytea_output=hex'
mkfifo in err
docker exec -i -e PGOPTIONS="$EVIDENCE_OPTS" "$SRC" sh -c \
  'exec psql -X -A -t -q -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d "$POSTGRES_DB"' \
  < in > before.txt 2> err &
exec 3> in 4< err
{ printf '%s\n' 'BEGIN ISOLATION LEVEL REPEATABLE READ, READ ONLY;' \
    'SELECT pg_export_snapshot() AS snap \gset' '\warn SNAPSHOT :snap'
  cat "$SQL"; printf '%s\n' '\warn EVIDENCE_DONE'; } >&3
while IFS= read -r line <&4; do
  case $line in 'SNAPSHOT '*) snap=${line#SNAPSHOT } ;; EVIDENCE_DONE) break ;; *) echo "$line" ;; esac
done
[ "$line" = EVIDENCE_DONE ] || exit 1   # the evidence query failed; its error is printed above
docker exec -e SNAP="$snap" "$SRC" sh -c \
  'exec pg_dump -Fc --snapshot="$SNAP" -U "$POSTGRES_USER" -d "$POSTGRES_DB"' > backup.dump
printf 'COMMIT;\n' >&3; exec 3>&- 4<&-; wait
```

**2. Restore into a new instance.** Roles are cluster-global, so the dump does
not carry them. Create them first, then let `pg_restore -C` create the database
with the archive's encoding, locale, owner and grants:

```sh
NAME=restore-drill-$(od -An -N3 -tx1 /dev/urandom | tr -d ' \n')
docker run -d --name "$NAME" --network none \
  -e POSTGRES_PASSWORD="$(od -An -N24 -tx1 /dev/urandom | tr -d ' \n')" \
  -v "$PWD/backup.dump:/drill/backup.dump:ro" "$IMG"
# Ready once `docker logs "$NAME"` shows "init process complete" and
# `docker exec "$NAME" pg_isready -U postgres` succeeds; the entrypoint restarts the server once before that.
docker exec "$SRC" sh -c 'exec pg_dumpall --roles-only --no-role-passwords -U "$POSTGRES_USER"' > roles.sql
docker exec -i "$NAME" psql -X -q -U postgres -d postgres < roles.sql
time docker exec "$NAME" pg_restore -U postgres -d postgres -C /drill/backup.dump
```

Keep `roles.sql` with the dump: without the roles, every owner and grant in the
dump restores as an error. The roles come back without passwords, so set each
login role's password from the secret store before an application connects.

**3. Capture after the restore, with the same settings, and diff:**

```sh
docker exec -i -e PGOPTIONS="$EVIDENCE_OPTS" "$NAME" sh -c \
  'db=$(psql -X -A -t -q -U postgres -c "select datname from pg_database where not datistemplate and datname <> current_database()")
   exec psql -X -A -t -q -v ON_ERROR_STOP=1 -U postgres -d "$db"' < "$SQL" > after.txt
diff before.txt after.txt
```

The drill passes when the diff is empty and `pg_restore` printed nothing.
Record the dump's size and duration, and the time from `docker run` to the
empty diff: that is the measured RTO for this size.

**4. Remove the instance and its volume:** `docker rm -f -v "$NAME"`.

## Local verification

`application/backend/internal/release/restore_contract_test.go` runs the same
file against a real PostgreSQL instance and proves the query can distinguish a
faithful restore from a lossy one: it detects a deleted row, an edited row
under an unchanged row count, and a missing table.

```sh
cd application/backend && go test -count=1 -p=1 ./internal/release
```

That is a test of the evidence query. It is not a restore drill and must never
be reported as one.

## What is still a human gate

- Selecting, provisioning and paying for the backup service.
- Encryption keys, their custody and their rotation.
- Running a real restore from a real backup into a real instance.
- Measuring that restore against the RPO/RTO table above and retaining the
  measurement.
- DR topology and failover.

Until those are done and their evidence retained, Fiatless is
code-complete/funded-soak-ready, not production-approved.
