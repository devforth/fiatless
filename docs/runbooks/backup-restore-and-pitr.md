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

### Reading the result

| Result | Meaning |
| --- | --- |
| `diff` is empty | Every money-state table restored byte-identical. This is the only passing result |
| A `table ... rows=` count moved | The restore lost or gained committed rows. Identify which, from the line |
| A `digest=` changed with an unchanged count | Content was altered without a count change — a mid-write snapshot or a partial WAL replay. This is the failure a row count cannot see |
| `relations` changed | The restore is structurally incomplete, or the schema moved between the two captures |
| `schema_version` is behind | The restored database is older than the images that will run against it. Apply the migration job before starting the applications |
| The query errors with `relation ... does not exist` | A partial restore. This is deliberate: the query fails loudly rather than quietly returning one line fewer |

For point-in-time recovery to a chosen timestamp the two captures will not
match, and should not: you asked for an earlier state. Capture evidence at the
recovery target anyway and keep it — it is the record of exactly what state the
system was returned to, and it is what a later reconciliation is measured
against.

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
