# Backup, PITR and restore runbook

Fiatless ships no backup tooling. Backing up PostgreSQL, archiving its WAL and
restoring it are the job of the database service or of a tool built for it.
This runbook says what that choice must provide, which options fit, and what a
restore of Fiatless needs beyond the database coming back.

Choosing and running the backup service, holding its keys and measuring a
restore are human-owned mainnet release gates in
`docs/V1-DEFINITION-OF-DONE.md`. Nothing in this repository asserts that any of
them exist. `application/deploy/production/compose.yml` runs no database on
purpose.

## Requirements

| # | Requirement | Why |
| --- | --- | --- |
| B1 | **Point-in-time recovery for money state.** Continuous WAL archiving to storage outside the database's failure domain, restorable to any second of the retention window, into a new instance | A dump loses everything since it was taken, and for payouts and deposit addresses that is money ([what a recovery point loses](#what-a-recovery-point-loses)) |
| B2 | **PostgreSQL 18 client tools** (`pg_dump`, `pg_restore`, `psql`) wherever a dump is taken or restored | Production runs PostgreSQL 18, the version CI and the testnet run. `pg_dump` refuses a server newer than itself, and its output is not guaranteed to load into an older major version |
| B3 | **Encryption at rest** for the database and every backup, WAL and dump copy, with the keys outside the database's blast radius | A backup holds every customer's data and the console users' password hashes and TOTP secrets |
| B4 | **Roles recreated with `application/deploy/bootstrap-db-roles.sh`** before a dump is restored into a new instance | A dump of one database carries no roles: without `fiatless_schema_owner`, `fiatless_runtime` and `fiatless_admin` the restore stops at its first statement that names one (`role "fiatless_schema_owner" does not exist`). A point-in-time restore of the whole instance brings them back |
| B5 | **A periodic restore test**: on a schedule, restore into a new instance (production keeps running), follow [Restoring Fiatless](#restoring-fiatless) steps 2 and 3, start an api against it with no seed, node URL or webhook key (it sends nothing, serves reads, and answers `degraded` naming each network it does not run), and measure it against the targets below | A backup nobody has restored is not known to restore |
| B6 | Retention of at least one reconciliation cycle plus the time to notice a defect; backup completion and WAL archive lag monitored, with lag alerts that page | |

The targets the service must be provisioned for, and the restore test is
measured against:

| Class | RPO | RTO |
| --- | --- | --- |
| Money state (`project_asset_postings`, `withdrawals`, `chain_effects`, reservations) | **0 committed transactions** | 1 hour |
| Full database | ≤ 5 minutes | 4 hours |
| Operator and admin state | ≤ 5 minutes | 4 hours |

Only continuous WAL archiving reaches an RPO of zero committed transactions. A
dump on any schedule reaches its own interval at best: the nile2 testnet stack,
dumped only before deploys, had gaps of 17 minutes to 4.5 days (restore drill,
2026-10-13). That drill restored a 133 MB dump and served reads about a minute
after the database container started; scanner catch-up after a real outage
comes on top and was not measured.

## Recommended options

### Managed PostgreSQL with point-in-time recovery

The first choice: Amazon RDS or Aurora PostgreSQL, Google Cloud SQL, Azure
Database for PostgreSQL (flexible server), DigitalOcean Managed PostgreSQL,
Supabase with its point-in-time recovery add-on, or Neon. Each archives the WAL
itself and restores the whole instance, roles included, to a chosen second as
a new instance. Check before choosing:

- it offers PostgreSQL 18 where you deploy;
- point-in-time recovery is on, with the retention B6 needs: some plans keep a
  few days, and some have it off until you enable it;
- storage encryption is on (B3);
- a restore comes back as a new instance with a new endpoint, so the api's
  `DATABASE_HOST` and the migrate job's DSN change with it.

### Self-hosted WAL archiving

pgBackRest, WAL-G or Barman, beside a PostgreSQL you run yourself: base backups
plus continuous WAL archiving to object storage or a backup server, and
point-in-time restore. Encrypt the repository (pgBackRest and WAL-G encrypt
client-side; otherwise keep it on encrypted storage), keep it outside the
database host's failure domain, and alert on archive lag:
`pg_stat_archiver.failed_count` rising, or the age of `last_archived_time`.

### Dump schedulers, for archive copies only

A scheduled `pg_dump` is a second line beside B1, never instead of it: its RPO
is its interval. [devforth/docker-database-glacierizer](https://github.com/devforth/docker-database-glacierizer)
is one: on a cron it runs `pg_dump -Fp -Z9` of one database and uploads the file
to S3 in a Glacier storage class. If you run it:

- **Its `pg_dump` must be 18 (B2).** The image installs whatever PostgreSQL
  client PGDG serves when the image is built. Check that
  `docker run --rm --entrypoint pg_dump <image> --version` prints 18, or build
  the image with `postgresql-client-18`.
- **It encrypts nothing client-side.** The dump leaves the host as plain gzip:
  give the bucket default encryption (SSE-KMS) and an access policy as strict
  as the database's (B3).
- **`GLACIER_STORAGE_CLASS=instant`.** The default, `flexible`, and `deep` need
  a retrieval request, typically hours, before a restore can even start.
- **`START_MANUAL_MANAGEMENT_SERVER=false`.** Its manual-trigger server is on
  by default, on port 33399, with no authentication.
- **A role of its own.** `DATABASE_USER` needs to read every table, and no
  application role should be handed out for it: a login role granted
  `pg_read_all_data` and `CONNECT` on the database dumps all of it.
- **It dumps no roles and checks nothing.** B4 and B5 stay with you. Set
  `SLACK_WEBHOOK` (it reports every run, failed ones included) or alert on the
  age of the newest upload, and set `GLACIER_EXPIRE_AFTER` to your retention.

## Restoring Fiatless

The service or tool restores a database. What Fiatless needs around it:

1. **Stop the writers, restore into a new instance.** Stop every `api` and
   `admin` replica, so nothing writes the old database past the recovery point
   you choose, and restore into a new instance, never over the primary. Keep
   the old instance while it still reads: what it recorded after the recovery
   point is what step 5 reconciles.
2. **Roles first, for a dump (B4).** A point-in-time restore brings the roles
   back with their passwords. For a dump, run `bootstrap-db-roles.sh` against
   the new instance first, as a superuser, with the passwords your secret store
   holds for the three roles (the api's, admin's and migrate job's DSNs use
   them). Its guard keeps it to the demo stack unless you set
   `FIATLESS_ALLOW_LOCAL_ROLE_BOOTSTRAP=true`; setting it says you mean to
   create these roles here. It creates what is missing, sets the three
   passwords and creates the empty `fiatless` database, owned by
   `fiatless_schema_owner`, that the dump restores into. On a managed service
   whose admin role is not a superuser it can stop at a statement only a
   superuser runs, such as its `ALTER ROLE` lines: create the roles and the
   database there by hand, with the attributes, owner and grants the script
   shows. Then, with the libpq variables (`PGHOST`, `PGPORT`, `PGSSLMODE`, a
   password file) naming the new instance, restore as `fiatless_schema_owner`
   and refresh the planner statistics a dump does not carry:

   ```sh
   # A plain dump, such as a dump scheduler's .sql.gz:
   gunzip -c fiatless.sql.gz | PGUSER=fiatless_schema_owner psql -X -q -v ON_ERROR_STOP=1 -d fiatless
   # A custom-format archive (pg_dump -Fc):
   PGUSER=fiatless_schema_owner pg_restore --exit-on-error -d fiatless fiatless.dump

   PGUSER=fiatless_schema_owner psql -X -q -d fiatless -c ANALYZE
   ```

   Both were checked on PostgreSQL 18.6: the restored schema equals the
   source's apart from how PostgreSQL re-prints some `IN (...)` lists, and
   `fiatless_runtime` logs in and reads. Restore single-threaded: `chain_blocks`
   holds nearly all the rows, so `pg_restore -j` is slower, not faster.
3. **The schema check.** `/readyz`'s `schema` check compares the database's
   migration version with the one the image expects. A recovery point from
   before a deploy's migration answers 503 `database schema is at version <N>,
   behind the version <M> this binary expects`: run the `migrate` job
   ([production-deploy-and-rollback.md](production-deploy-and-rollback.md#deploy)
   step 4), or start the image that ran at the recovery point. `migration
   stream is dirty` means the point fell inside a migrate job: restore to a
   point before the job started or after it finished.
4. **The scanners catch up.** Each network's scanner resumes from its
   checkpoint at the recovery point and reads every block since, so deposits
   made after the point are credited again as their blocks are read, if the
   node still serves those blocks: a pruned node may not, and `/readyz`'s
   `money_lanes` check then names the network as waiting on a node that cannot
   serve its next block. A restore whose environment lost
   a network's settings runs no scanner for it; `/readyz` then answers
   `degraded` and names it
   ([A network nothing runs](production-deploy-and-rollback.md#a-network-nothing-runs)).
5. **What happened after the recovery point.** With a recovery point at the
   last second there is nothing to do. Otherwise read the next section before
   the api serves merchants again.

### What a recovery point loses

Everything after the recovery point is still on chain, and no longer in the
database:

- **Payouts.** A payout sent after the point is queued again in the restored
  database, or unknown to it, and its lane would pay it a second time: on Tron
  as a new transaction, on Ethereum and BSC at the next nonce, once the payout
  lane has adopted the used one as an outside send (`TreasuryNonceDrift` fires
  while it waits for that). Start the recovered api with payouts and sweeps
  off (`TRON_OUTBOUND_ENABLED`, `TRON_SWEEP_ENABLED`, `EVM_OUTBOUND_ENABLED`
  and `EVM_SWEEP_ENABLED` false, and `EVM_OUTBOUND_POLICIES_JSON` unset, since
  its policies require EVM outbound), match every treasury transaction after
  the recovery point against the restored withdrawals, and turn them back on
  only when every one is accounted for. No door marks a queued payout as paid
  by a transaction the database never recorded.
- **Deposit addresses.** Each network derives deposit addresses from its seed
  in index order, so an address handed out after the point is handed out
  again, to whoever asks next, and what the first customer pays there is
  credited to the second (a reused address posts its whole history). Until
  then its deposits are not watched. Find every address issued after the
  point, from the old instance or the merchants' records, before the api
  serves merchants again.
- **Webhooks.** Merchants receive events again for the work redone after the
  point. Tell them a recovery happened, and from which time.

This is why money state needs point-in-time recovery to the last second (B1),
not a dump.

### Accepting a recovery

A green `/readyz` is not proof of recovery: an api with no chain composed
still serves balances and transactions, and `GET /api/v1/networks` then lists
nothing. Accept a recovery only when:

1. `GET /api/v1/networks` lists every network that ran before;
2. each of those networks' checkpoints advances. Run this twice, a few minutes
   apart; every `last_successful_scan_at` must move:

   ```sql
   SELECT b.name, b.network, c.stream, c.last_successful_scan_at, c.halted_at
     FROM chain_sync_checkpoints c
     JOIN blockchains b ON b.id = c.blockchain_id
     JOIN chains f ON f.id = b.chain_id
    WHERE f.is_active
    ORDER BY 1, 2, 3;
   ```

3. deposit reconciliation raises no gap (`DepositGapsOpen`), and each
   treasury's custody figure on the console matches the chain;
4. every payout and address after the recovery point is accounted for (above);
5. `/readyz` answers `ready`.

Measure the RTO to the last of these, not to the first `/readyz`.

## The local compose stack

nile2 and other stacks on `application/deploy/local/compose.yml` run their own
database container. Before a deploy, dump it:

```sh
umask 077
docker exec <project>-db-1 sh -c 'exec pg_dump -U "$POSTGRES_USER" -d "$POSTGRES_DB" -Fc' \
  > <project>-pre-<commit>-$(date -u +%Y%m%dT%H%M%SZ).dump
```

To restore it, stop the stack, start only `db` and `db-role-bootstrap` on a
fresh volume (the bootstrap creates the roles with the stack's own passwords
and the empty database), restore as the cluster superuser, refresh the
statistics, and start the rest:

```sh
docker exec -i <project>-db-1 sh -c 'exec pg_restore -U "$POSTGRES_USER" -d "$POSTGRES_DB" --exit-on-error' \
  < <the dump>
docker exec <project>-db-1 sh -c 'exec psql -X -q -U "$POSTGRES_USER" -d "$POSTGRES_DB" -c ANALYZE'
```

The dump holds password hashes and TOTP secrets of console users: keep it off
shared storage.
