---
title: "Backups and recovery"
external: [pg_stat_archiver.failed_count, last_archived_time, pg_read_all_data, GLACIER_STORAGE_CLASS,
  START_MANUAL_MANAGEMENT_SERVER, SLACK_WEBHOOK, GLACIER_EXPIRE_AFTER, FIATLESS_ALLOW_LOCAL_ROLE_BOOTSTRAP,
  FIATLESS_ENV_FILE, POSTGRES_USER]
---

# Backups and recovery

Fiatless ships no backup tooling. Backing up PostgreSQL, archiving its WAL and
restoring it are the job of the database service or of a tool built for it.
This page says what that choice must provide, which options fit, and what a
restore of Fiatless needs beyond the database coming back.

Choosing and running the backup service, holding its keys and measuring a
restore are yours to settle before the install takes real money
([Launch checklist](../install/launch-checklist.md#decisions)). The production
composition runs no database on purpose; the one image runs one on its volume,
with no point-in-time recovery ([The one image's database](#the-one-images-database)).

## Requirements {#requirements}

| # | Requirement | Why |
| --- | --- | --- |
| B1 | **Point-in-time recovery for money state.** Continuous WAL archiving to storage outside the database's failure domain, restorable to any second of the retention window, into a new instance | A dump loses everything since it was taken, and for payouts and deposit addresses that is money ([what a recovery point loses](#what-a-recovery-point-loses)) |
| B2 | **Client tools of the server's major version** (`pg_dump`, `pg_restore`, `psql`), PostgreSQL {{ facts.postgres_floor }} or later, wherever a dump is taken or restored | Fiatless needs PostgreSQL {{ facts.postgres_floor }} or later ([PostgreSQL versions](../install/deploy.md#postgresql-versions)). `pg_dump` refuses a server newer than itself, and its output is not guaranteed to load into an older major version |
| B3 | **Encryption at rest** for the database and every backup, WAL and dump copy, with the keys outside the database's blast radius | A backup holds every customer's data and the console users' password hashes and TOTP secrets |
| B4 | **Roles recreated with `bootstrap-db-roles.sh`** before a dump is restored into a new instance | A dump of one database carries no roles: without `fiatless_schema_owner`, `fiatless_runtime` and `fiatless_admin` the restore stops at its first statement that names one (`role "fiatless_schema_owner" does not exist`). A point-in-time restore of the whole instance brings them back |
| B5 | **A periodic restore test**: on a schedule, restore into a new instance (production keeps running), follow [Restoring Fiatless](#restoring-fiatless) steps 2 and 3, start an api against it with no seed or node URL (it sends nothing, serves reads, and answers `degraded` naming each network it does not run), and measure it against the targets below. The api refuses to start without `WEBHOOK_SIGNING_KEY`, and the copy holds the merchants' endpoints and undelivered events: before it starts, disable every endpoint in the copy as the schema owner (`UPDATE webhook_endpoints SET status = 'disabled', updated_at = clock_timestamp() WHERE status = 'active';`), then give it a throwaway key (`openssl rand -base64 32 \| tr '+/' '-_' \| tr -d '=\n'`), never production's | A backup nobody has restored is not known to restore |
| B6 | Retention of at least one reconciliation cycle plus the time to notice a defect; backup completion and WAL archive lag monitored, with lag alerts that page | |

The targets the service must be provisioned for, and the restore test is
measured against:

| Class | RPO | RTO |
| --- | --- | --- |
| Money state (`ledger_postings`, `withdrawals`, `chain_effects`, reservations) | **0 committed transactions** | 1 hour |
| Full database | ≤ 5 minutes | 4 hours |
| Operator and admin state | ≤ 5 minutes | 4 hours |

Only continuous WAL archiving reaches an RPO of zero committed transactions; a
dump reaches its own interval at best. Scanner catch-up, not the restore, sets
the RTO ([What sets the restore time](#restore-time)).

## Recommended options {#options}

### Managed PostgreSQL with point-in-time recovery

The first choice: Amazon RDS or Aurora PostgreSQL, Google Cloud SQL, Azure
Database for PostgreSQL (flexible server), DigitalOcean Managed PostgreSQL,
Supabase with its point-in-time recovery add-on, or Neon. Each archives the WAL
itself and restores the whole instance, roles included, to a chosen second as
a new instance. Check before choosing:

- it offers PostgreSQL {{ facts.postgres_floor }} or later where you deploy;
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

- **Its `pg_dump` must be your server's major version (B2).** The image
  installs whatever PostgreSQL client PGDG serves when the image is built.
  Check that `docker run --rm --entrypoint pg_dump <image> --version` prints
  it, or build the image with that client, such as `postgresql-client-19`.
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

## Holding payout sends for a planned backup {#holding-payout-sends-for-a-planned-backup}

A planned backup, a migration or a restore drill may need payouts to keep
queueing while none goes out, so that the backup holds every payout as not
yet sent. Switching a payout lane off (`EVM_OUTBOUND_ENABLED=false` and the
like) does not do it: the asset then refuses new payout requests
(`withdrawals off`). Hold the sends instead: switch **Hold sends** on, on
the console's Payouts page, with a reason (it takes `custom:payouts.hold`; no
seeded role but `security_admin` holds it).

No lane claims a payout until the switch is off again; requests still queue,
every replica follows at once, and holding and releasing each record an audit
row. A payout already claimed finishes its send: the Payouts page says how many
are still being signed, so take the backup once none is
(`SELECT count(*) FROM withdrawals WHERE status = 'signing'` reads 0). While a
due payout waits, each queued payout's page says **Sends are on hold**, each
lane logs `a payout waits for an operator's hold on payout sends` at INFO
every cycle, and the API shows it waiting as `network_unavailable`. Sweeps,
gas top-ups and Bitcoin's consolidation runs wait too. A backup taken under
the hold restores with it: once such a restore's recovery is accepted,
payouts still wait until **Hold sends** is switched off.

## Restoring Fiatless {#restoring-fiatless}

The service or tool restores a database. What Fiatless needs around it:

1. **Stop the writers, restore into a new instance.** Stop every `api` and
   `admin` replica, so nothing writes the old database past the recovery point
   you choose, and restore into a new instance, never over the primary. Keep
   the old instance while it still reads: what it recorded after the recovery
   point is what step 6 reconciles.
2. **Roles first, for a dump (B4).** A point-in-time restore brings the roles
   back with their passwords. For a dump, run `bootstrap-db-roles.sh` against
   the new instance first, as a superuser, with the passwords your secret store
   holds for the three roles (the api's, admin's and migrate job's DSNs use
   them), and `FIATLESS_ALLOW_LOCAL_ROLE_BOOTSTRAP=true`, which says you mean to
   create these roles here. It creates what is missing, sets the three
   passwords and creates the empty `fiatless` database, owned by
   `fiatless_schema_owner`, that the dump restores into
   ([A managed service's admin](#managed-service-admin)). Then, with the libpq
   variables (`PGHOST`, `PGPORT`, `PGSSLMODE`, a password file) naming the new
   instance, restore as `fiatless_schema_owner`, which owns every object,
   single-threaded, and vacuum and analyze before the api starts
   ([The vacuum after a dump](#vacuum)):

   ```sh
   # A plain dump, such as a dump scheduler's .sql.gz:
   gunzip -c fiatless.sql.gz | PGUSER=fiatless_schema_owner psql -X -q -v ON_ERROR_STOP=1 -d fiatless
   # A custom-format archive (pg_dump -Fc):
   PGUSER=fiatless_schema_owner pg_restore --exit-on-error --dbname=fiatless fiatless.dump

   PGUSER=fiatless_schema_owner psql -X -q -d fiatless -c 'VACUUM (ANALYZE)'
   ```

3. **The schema check.** `/readyz`'s `schema` check compares the database's
   migration version with the one the image expects; its detail, as every
   check's, needs a key that holds `admin:metrics`
   ([Before anything else](../alerts/index.md#before-anything-else)). A recovery point from
   before a deploy's migration answers 503 `database schema is at version <N>,
   behind the version <M> this binary expects`: run `fiatless migrate` as the
   deploy does ([Deploy steps](../install/deploy.md#deploy-steps)), or start the image that ran at
   the recovery point. `migration
   stream is dirty` means the point fell inside a migrate job: restore to a
   point before the job started or after it finished. A function, view or
   trigger it names is under [A definition the image does not match](#schema-definitions).
4. **Declare the restore before the api starts, after every restore.** First
   check that the database server's clock is synchronized (NTP): the recovery
   counts its wait from its opening by that clock
   ([What recovery-accept waits for](#what-recovery-accept-waits-for)). Then,
   with the image's own environment, and the time the restore tool restored to:

   ```sh
   fiatless recovery-begin -recovery-point 2026-10-27T09:30:00Z \
     -operator alice -reason "PITR to 09:30 after the primary was lost"
   ```

   For a dump, the point is the time the dump started: `pg_dump` reads one
   snapshot, taken when it starts, so a write committed while it ran is not in
   it. A dump scheduler's file time is usually when it finished: use its log's
   start time.

   Until `recovery-accept` no payout, sweep or new deposit address goes out;
   scanning, crediting and the API run. Declare every restore, even one the
   api would notice by itself
   ([Restores that hold nothing by themselves](#restores-that-open-no-recovery)).
5. **The scanners catch up.** Start the api with its lanes on, as before the
   restore: the recovery holds them, and the EVM payout lane must run to check
   each treasury's nonce, the Bitcoin one to read its node's mempool. Each
   network's scanner resumes from its checkpoint at the recovery point and
   reads every block since, so deposits made after the point are credited
   again as their blocks are read. While the recovery is open `/readyz` stays
   `ready` and `money_lanes` names it
   ([A scanner that cannot catch up](#scanner-after-restore)).
6. **Reconcile, then accept**, as
   [Recovering after a restore](#recovering-after-a-restore) says.

### What a recovery point loses {#what-a-recovery-point-loses}

Everything after the recovery point is still on chain, and no longer in the
database:

- **Payouts.** A payout sent after the point is queued again in the restored
  database, or unknown to it, and its lane would pay it a second time: on Tron
  as a new transaction, on Ethereum and BSC at the next nonce, once the payout
  lane has adopted the used one as an outside send, on XRPL at the account's
  next sequence, on Solana under a fresh blockhash, and on Bitcoin over other
  coins, beside the first version if that one still waits in a mempool. The
  recovery holds every payout until each treasury transfer the restored
  database did not know is matched to the payout it paid, or recorded as an
  incident. Until it is accepted, every balance reads `spendable` `false` and
  `available` `0`, so the console shows nothing ready to pay out.
- **Deposit addresses.** Each network derives deposit addresses from its seed
  in index order, so an address handed out after the point is handed out
  again, to whoever asks next, and what the first customer pays there is
  credited to the second (a reused address posts its whole history). The
  recovery hands out no new address until each network's floor is set at the
  highest index handed out before the failure. The addresses issued after the
  point stay unwatched: what is paid there is in custody, since the seed holds
  it, but credited to no one. Find whose they were from the old instance or
  the merchants' records.
- **Webhooks.** Merchants receive events again for the work redone after the
  point. Events not yet delivered at the point come again under their old
  ids; a payout matched to the transfer that paid it announces its whole
  lifecycle again (`payout.queued` to `payout.confirmed`) under new
  ids, so a merchant that acts once per event id acts twice. A payment made
  after the point is scanned again and announced under a new
  `transaction_id`, with the same `tx_hash`. Tell them a recovery happened,
  from which time, to key what they do with a payout on its id and status, not
  on the event's id, and that a payment's `transaction_id` changed.

This is why money state needs point-in-time recovery to the last second (B1),
not a dump.

### Recovering after a restore {#recovering-after-a-restore}

`fiatless recovery-status` shows the open recovery, what the restored database
did not know and the command for each step. Every door below records an
`audit_events` row and takes `-operator <you> -reason "<what you checked>"`.
Run them with the newest image
([When Fail payout refuses](#fail-payout-refusals)); one that runs for minutes
is under [A slow recovery command](#slow-recovery-commands).

1. **Each treasury transfer the restored database did not know**, once its
   network confirms it, is one of two things:
   - **The payment of a restored payout.** Status prints
     `recovery-match-payout -withdrawal <uuid> -tx <hash>` for every queued
     payout the transfer pays exactly (asset, amount and destination, from the
     treasury). The payout settles on that transfer as its lane would have
     (holds, postings, `payout.confirmed` to the merchant) and is never
     sent again, on every network. A refusal says what is left
     ([When recovery-match-payout refuses](#match-refusals)), and a payout
     settled this way opens no reorg case
     ([A matched transfer a deep reorg removes](#matched-transfer-reorged)).
   - **Anything else**: a payout requested after the point, a top-up, a send
     by hand. `recovery-record-outflow -network <uuid> -tx <hash>` records it as
     a treasury incident. When it pays a restored payout exactly and you
     checked that it paid another, add `-pays-no-restored-payout`
     ([A transfer that pays a failed payout](#transfer-pays-a-failed-payout)).

   Status also lists, as information, each confirmed transaction that spent
   from a deposit address and that no sweep here names
   ([Sweeps the old instance sent](#sweeps-after-the-point)).
2. **The payouts not yet sent here.** Status lists the restored payouts the
   lanes pay once the recovery is accepted. Check each against the old
   instance or the merchant; Fail payout fails one that must not go out (an
   hour after its request), but only once the recovery shows the old database
   did not pay it. Fail a restored payout only after every scanner has caught
   up and step 1 lists no transfer, and never one that step 1 offers to
   match: the door enforces it
   ([When Fail payout refuses](#fail-payout-refusals)). Check each restored
   Bitcoin payout against the old instance as well: a version one node dropped
   can still be mined from another's.
3. **A deposit index floor on every network**:
   `recovery-index-floor -network <uuid> -index <n>`, where `n` is the highest
   index handed out before the failure: the old instance's
   `wallet_meta.last_index`, the highest `index` among the api's
   `deposit address issued` log lines for that `blockchain_id`, or your
   merchants' records. The next address is handed out above it; a floor at
   the restored index says nothing was handed out after the point. Networks
   that derive from the same seed and path (EVM networks on one seed) hand out
   one address at an index and keep one counter, so a floor on one is the
   floor of each, and `n` is the highest index any of them handed out.
4. **`recovery-accept`.** It refuses, naming what is left, until every scanner
   has read the blocks of the first 5 minutes after the recovery opened, every
   listed transfer is decided, every network has a floor, and the EVM and
   Bitcoin payout lanes have read that no send of the old database is still
   pending ([What recovery-accept waits for](#what-recovery-accept-waits-for)).
   Keep `EVM_OUTBOUND_ENABLED` and `BITCOIN_OUTBOUND_ENABLED` on, and switch
   no chain family off
   ([A chain family off, or a network retired](#families-off-during-recovery)).
   Before you accept, list the EVM and Bitcoin networks of a family that is on
   that their payout lane has neither read clean nor, on EVM, seen a drift on
   since the opening, and run the lanes until none is listed:

   ```sql
   SELECT network.name, runtime.namespace
     FROM recovery_holds AS hold
     JOIN chain_runtime_identities AS runtime ON runtime.namespace IN ('eip155', 'bip122')
     JOIN blockchains AS network ON network.id = runtime.blockchain_id
     JOIN chains AS family ON family.id = network.chain_id AND family.is_active
    WHERE hold.accepted_at IS NULL
      AND NOT EXISTS (SELECT 1 FROM recovery_send_readings AS reading
                       WHERE reading.hold_id = hold.id AND reading.blockchain_id = network.id)
      AND NOT EXISTS (SELECT 1 FROM evm_treasury_nonce_drifts AS drift
                       WHERE drift.blockchain_id = network.id AND drift.observed_at > hold.opened_at)
    ORDER BY 1;
   ```

5. **Tell your merchants** a recovery happened and from which time: they
   receive some events again, a matched payout's lifecycle under new event
   ids (key on the payout's id and status, not on the event's id), a payment
   made after the point under a new `transaction_id`, and a
   payout they requested after the point is not in this database. One the
   treasury paid is recorded as an incident here (step 1), so they must not
   request it again: tell them to wait for the accept, which holds while a
   send of the old database may still land, and to request again only a
   payout you found no incident for.

`RecoveryHoldOpen` pages while a recovery is open. Check once that a plain
restart of your database opens none: `recovery-status` must say no recovery is
open ([Recoveries the api opens by itself](#recoveries-the-api-opens)).

### Accepting a recovery {#accepting-a-recovery}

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

3. deposit reconciliation raises no gap the restore added (`DepositGapsOpen`):
   a gap already open in the old instance, such as an XRPL treasury's history
   from before the network's first start, comes back with the restore and
   counts only if it grew; each treasury's custody figure on the console
   matches the chain, the same allowance made;
4. `recovery-accept` succeeded (above), and `recovery-status` says no
   recovery is open;
5. `/readyz` answers `ready`.

Measure the RTO to the last of these, not to the first `/readyz`.

## The one image's database {#the-one-images-database}

The one image runs PostgreSQL on its volume (`/var/lib/fiatless`), next to the secrets it generated on first start
(`/var/lib/fiatless/secrets`). It archives no WAL, so it has no point-in-time recovery: a copy of it is as recent as
the copy, and what came after is lost as [What a recovery point loses](#what-a-recovery-point-loses) says. Real money
runs the production composition with a PostgreSQL that meets [B1](#requirements), or this image on a host nobody else
uses ([Security model](../security/index.md#the-one-image)).

The secrets belong with the data: without `secrets/postgres-password` the restored database has no superuser you can
sign in as, without the role passwords the api and the console cannot connect, and a new `webhook-signing-key` gives
every webhook endpoint a new secret. Below, `<image>` is the image the install runs, and `...` the rest of its run
line ([The one image](../install/deploy.md#one-image)) without `-d`.

**Back up the whole volume, with the container stopped.** Complete, the secrets included, and the way back from a
failed upgrade. Keep the archive as you keep the seeds: it also holds console users' password hashes and TOTP secrets.

```sh
docker stop fiatless
docker run --rm --user 0 --volumes-from fiatless -v "$PWD":/backup --entrypoint tar <image> \
  -czf /backup/fiatless-data.tar.gz -C /var/lib/fiatless .
docker start fiatless
```

**Dump the database while it runs.** An archive copy of the database alone, and the way to another PostgreSQL major or
to your own PostgreSQL: dump as the database's superuser, through the socket inside the container. Its recovery point
is when the dump started, which its file name keeps.

```sh
docker exec fiatless /bin/sh -c 'PGPASSWORD=$(cat /var/lib/fiatless/secrets/postgres-password) exec pg_dump -h /run/fiatless -U postgres -Fc fiatless' \
  > fiatless-$(date -u +%Y%m%dT%H%M%SZ).dump
```

Restore such a dump into your own PostgreSQL as [Restoring Fiatless](#restoring-fiatless) says.

**Restore a volume copy** into a new volume, never over the one in use. A copy of a stopped volume keeps its database
cluster's identity, so the api opens no recovery by itself: create the container on the copy without starting it,
declare the restore, then start it. While the container is stopped, `fiatless-cli` runs the command in a new container
of the image on its volume, with the database alone started for it.

```sh
docker stop fiatless
docker volume create fiatless-data-restored
docker run --rm --user 0 -v fiatless-data-restored:/var/lib/fiatless -v "$PWD":/backup:ro --entrypoint tar <image> \
  -xzf /backup/fiatless-data.tar.gz -C /var/lib/fiatless
docker rm fiatless
docker create --name fiatless ... -v fiatless-data-restored:/var/lib/fiatless --env-file fiatless.env <image>
FIATLESS_ENV_FILE=fiatless.env fiatless-cli recovery-begin -recovery-point <the copy's time> \
  -operator <you> -reason "volume copy of <time>"
docker start fiatless
```

**Restore a dump into the one image**, which is also how an install moves to a new PostgreSQL major: a volume made by
another major is refused at start, so dump it with the image that made it and restore the dump with the new one. Carry
the old volume's secrets over, so the webhook key and the role passwords stay; start the image there with no settings
at all (no seed, so no network runs) and wait until it answers healthy; restore over the database it made; then
declare the restore, with the dump's start as its point, and start the install with your settings:

```sh
docker volume create fiatless-data-new
docker run --rm --user 0 -v fiatless-data:/old:ro -v fiatless-data-new:/new --entrypoint /bin/sh <image> \
  -c 'mkdir -p /new/secrets && cp -a /old/secrets/. /new/secrets/'
docker run -d --name fiatless-restore --user 0 --network none -v fiatless-data-new:/var/lib/fiatless <image>
docker exec -i fiatless-restore /bin/sh -c 'PGPASSWORD=$(cat /var/lib/fiatless/secrets/postgres-password) exec pg_restore -h /run/fiatless -U postgres -d fiatless --clean --if-exists --single-transaction --exit-on-error' \
  < fiatless-<time>.dump
docker rm -f fiatless-restore
docker stop fiatless
docker rm fiatless
docker create --name fiatless ... -v fiatless-data-new:/var/lib/fiatless --env-file fiatless.env <image>
FIATLESS_ENV_FILE=fiatless.env fiatless-cli recovery-begin -recovery-point <the dump's start> \
  -operator <you> -reason "restore of fiatless-<time>.dump"
docker start fiatless
```

After either restore, follow [Recovering after a restore](#recovering-after-a-restore), and keep the old volume until
the restored one is accepted.

## The local compose stack {#the-local-compose-stack}

A test stack on `application/deploy/local/compose.yml` runs its own database
container. Before a deploy, dump it. The file name carries the time
the dump started, which is its recovery point:

```sh
umask 077
docker exec <project>-db-1 sh -c 'exec pg_dump -U "$POSTGRES_USER" -d "$POSTGRES_DB" -Fc' \
  > <project>-pre-<commit>-$(date -u +%Y%m%dT%H%M%SZ).dump
```

The dump holds password hashes and TOTP secrets of console users: keep it off
shared storage. Below, `dc` stands for
`docker compose -p <project> -f application/deploy/local/compose.yml` with the
stack's own override files and `--env-file`, and `fiatless` for the stack's
`POSTGRES_USER`. To restore a dump:

1. **Set the old database aside.** Its volume is the old instance that step 1
   of [Restoring Fiatless](#restoring-fiatless) keeps while it still reads,
   and its name is fixed (`<project>_fiatless_db_data`), so copy it, check that
   the copy opens and reads, and only then remove the original (6.2 GB took 46
   seconds in the 2026-11-17 drill; read the old instance later the same way):

   ```sh
   dc stop
   docker volume create <project>_db_before_restore
   docker run --rm -v <project>_fiatless_db_data:/from:ro -v <project>_db_before_restore:/to \
     postgres:19.0-alpine3.25@sha256:ccbaa9d38cdd48ded82d58c008539b7548dc854a5691aa1807f07f64d4104f54 cp -a /from/. /to/
   docker run -d --name <project>-old-db -v <project>_db_before_restore:/var/lib/postgresql \
     postgres:19.0-alpine3.25@sha256:ccbaa9d38cdd48ded82d58c008539b7548dc854a5691aa1807f07f64d4104f54
   docker exec <project>-old-db sh -c 'until pg_isready -q -h 127.0.0.1 -U fiatless; do sleep 1; done'
   docker exec <project>-old-db psql -U fiatless -d fiatless -c 'SELECT count(*) FROM withdrawals'
   docker rm -fv <project>-old-db
   dc rm -f db
   docker volume rm <project>_fiatless_db_data
   ```

2. **Restore into a fresh volume.** Start only `db` and `db-role-bootstrap`,
   which creates the roles with the stack's own passwords and the empty
   database. Restore as the cluster superuser, who took the dump and may set
   every owner it names (production restores as `fiatless_schema_owner`,
   which owns every object, so a managed service's admin role is not needed),
   then vacuum and analyze as step 2 says:

   ```sh
   dc up -d --force-recreate db db-role-bootstrap
   docker exec -i <project>-db-1 sh -c 'exec pg_restore -U "$POSTGRES_USER" -d "$POSTGRES_DB" --exit-on-error' \
     < <the dump>
   docker exec <project>-db-1 sh -c 'exec psql -X -q -U "$POSTGRES_USER" -d "$POSTGRES_DB" -c "VACUUM (ANALYZE)"'
   ```

3. **Migrate, then declare the restore before the api starts** (steps 3 and
   4). The image's entrypoint is the `fiatless` binary, and the point is the
   dump's start time from its name:

   ```sh
   dc run --rm --no-deps migrate
   dc run --rm --no-deps fiatless recovery-begin -recovery-point 2026-11-17T04:20:52Z \
     -operator alice -reason "restore of teststack-pre-0123abcd-20261117T042052Z.dump"
   ```

   Started without it, the api opens a recovery by itself that reaches back
   to the api's last start, which can be well before the dump.

4. **Start the rest** with `dc up -d`, and follow
   [Recovering after a restore](#recovering-after-a-restore). Retire no
   network while the recovery is open
   ([A chain family off, or a network retired](#families-off-during-recovery)).

## Rare cases {#rare-cases}

### What sets the restore time {#restore-time}

A dump on any schedule reaches its own interval at best: a test stack dumped
only before deploys had gaps of 17 minutes to 4.5 days. Scanner catch-up, not
the restore, sets the RTO. In the drill of 2026-11-17, `pg_restore` of a 646 MB
dump (a 5.8 GB database, 7.1 million `chain_blocks` rows) took 7 minutes 12
seconds, and the RTO to the last acceptance check was 41 minutes: BSC testnet
started 6,253 blocks behind and was the last scanner to catch up. Estimate each
network's catch-up as the blocks made since the recovery point divided by the
rate its scanner reaches on your node. The recovery is accepted 5 minutes of
block time after it opens at the soonest
([What recovery-accept waits for](#what-recovery-accept-waits-for)).

### A managed service's admin {#managed-service-admin}

`bootstrap-db-roles.sh` keeps to the demo stack unless you set
`FIATLESS_ALLOW_LOCAL_ROLE_BOOTSTRAP=true`. On a managed service whose admin
role is not a superuser it can stop at a statement only a superuser runs, such
as its `ALTER ROLE` lines: create the roles and the database there by hand,
with the attributes, owner and grants the script shows
([Roles and grants](../connect/database.md#roles) has the statements).

### The vacuum after a dump {#vacuum}

A dump carries no planner statistics, and a restored table has no visibility
map. `ANALYZE` alone leaves the first `VACUUM` of `chain_blocks` to autovacuum
once the api runs: in the 2026-11-17 drill it took about 2.5 minutes of WAL
writes (with the data checksums PostgreSQL turns on by default since 18,
setting hint bits writes WAL) while the scanners' commits waited, just when
catch-up sets the RTO. Count the `VACUUM` in the measured RTO. Run it as the
owner, as step 2 does: a role that owns neither the table nor the database,
and holds no `MAINTAIN` on it, skips it with a `WARNING` and still exits 0.

Both were checked in a drill: the restored schema equals the source's apart
from how PostgreSQL re-prints some `IN (...)` lists, and `fiatless_runtime`
logs in and reads. Restore single-threaded: `chain_blocks` holds nearly all the
rows, so `pg_restore -j` is slower, not faster.

### A definition the image does not match {#schema-definitions}

The `schema` check also compares the functions, views and triggers
`fiatless migrate` recorded with the ones the image ships: one missing or of
another text answers 503 naming it, and the api refuses to start on it, until
the image's own `fiatless migrate` has run.

### Restores that hold nothing by themselves {#restores-that-open-no-recovery}

The api opens a recovery by itself only when it starts on a database that is
not the cluster it recorded at its last start (a point-in-time restore's new
timeline, a dump's new cluster, a failover), reaching back to that start;
declaring it names the real point. Other restores hold nothing by themselves,
so `recovery-begin` is mandatory after every restore: a restore from a snapshot
of the database's disk or volume, a storage clone, or a copy of the stopped
data directory started on another instance keeps both the cluster's system
identifier and its timeline (measured on PostgreSQL 18; a managed service's
snapshot restore is not checked here); a database that does not say which
cluster it is holds nothing either (the api logs `the database does not say
which cluster it is` at every start).

### A scanner that cannot catch up {#scanner-after-restore}

A scanner credits the deposits made after the point only if its node still
serves those blocks: a pruned node may not, and `/readyz`'s `money_lanes` check
then names the network as waiting on a node that cannot serve its next block.
A restore whose environment lost a network's settings runs no scanner for it;
`/readyz` then answers `degraded` and names it
([A network nothing runs](../install/deploy.md#a-network-nothing-runs)). Lane
health is restored with the rest: opening the recovery, at the api's start or
by `recovery-begin`, clears the failure streaks the old process recorded (the
opening's audit row counts them), so `tasks` names only a lane that fails here,
after three cycles. A scanner that cannot catch up keeps the recovery open:
fix its node.

### A slow recovery command {#slow-recovery-commands}

`recovery-status`, `recovery-accept` and the console's Fail payout read every
transaction the scanners stored since the point: a million took under half a
minute each on a test server, whatever the planner's statistics. If one runs
for minutes, refresh the statistics as the schema owner
(`ANALYZE chain_transactions, chain_events, chain_effects`) and run it again.

### When recovery-match-payout refuses {#match-refusals}

The door settles a payout on every network: the principal, the fee the chain
shows and, on Solana, the rent of the token account the transfer opened. It
settles only a transfer that moved from the treasury exactly that, which a lane
of ours always does: on Bitcoin one that spent the treasury's coins alone, on
XRPL a validated transaction of the treasury's account, which used up the
sequence the old database signed it at, on Solana the signature that landed
before its blockhash expired. It refuses:

- `payout_holds_its_own_send`: a Bitcoin payout queued between sends holds
  coins its own versions spend, and one may still land. Its lane settles it
  when one does; when a confirmed transaction that is none of its versions
  spent one of its coins and paid it, settle it with `settle-spent-payout`
  ([OutboundReconciliationNeedsAnOperator](../alerts/payouts.md#outboundreconciliationneedsanoperator)),
  which also takes that transaction off this list.
- `transfer_moves_more_than_the_payout`: the transfer paid something more from
  the treasury, or, on Bitcoin, also spent coins that were not the treasury's
  (the refusal names their address): a payment by hand. Record it with
  `recovery-record-outflow -pays-no-restored-payout`, then fail the payout with
  Fail payout on its console page and tell the merchant it was paid by hand.
- `transfer_already_posted`: the ledger posted the treasury's side of the
  transfer already (a recovery declared after the api read it); the credit of a
  customer address of yours that it paid posts anyway and does not count. This
  keeps the recovery open for an engineer: do not fail such a payout, since
  Fail payout tells the merchant nothing was sent.
- `scanner_not_current`: the payout's network's scanner was more than its
  confirmation count behind its node at that moment, or reported an error, and
  settling takes the same holds a payout's claim takes, which wait for it (on
  XRPL with a count of 1 this happens for part of every ledger). Nothing was
  written: run the same command again a few seconds later. If it keeps
  refusing, the scanner is falling behind or failing: its checkpoint's
  `scanner_lag` and `last_error` say which.

### A transfer that pays a failed payout {#transfer-pays-a-failed-payout}

`recovery-record-outflow` asks for `-pays-no-restored-payout` too when the
transfer pays exactly a payout that failed after the point the recovery reaches
back to, and status names that payout's failure and when it failed: if the
transfer did pay it, the merchant was told it failed and has its amount back,
so it was paid twice. Keep the recovery open and call an engineer. A recovery
the api opened by itself (`database_identity_changed`) reaches back to the
api's last start, before the point you restored to, so it also names a payout
that failed between that start and the recovery's opening, and marks it so:
compare its failure time with the point you restored to. One that failed before
that point was failed by the old database, which pays no failed payout, so the
transfer paid another one (a merchant's new request with the same destination
and amount, say): record it with the flag. One that failed after that point was
failed here, and the transfer paid it twice: keep the recovery open and call an
engineer.

The door refuses `treasury_wallet_not_recorded`, recording nothing, while no
`wallets` row at index 0 holds the network's treasury address: start the api
with that network configured, which records it, then repeat.

### Sweeps the old instance sent {#sweeps-after-the-point}

The confirmed transactions status lists that spent from a deposit address, and
that no sweep here names, are sweeps or consolidations the old instance sent
after the point. Nothing decides them: the deposit addresses' side posts once
its network confirms it, and the treasury's credit posts through the treasury
branch once the recovery is accepted, where the network's treasury is counted.
Where it is not, the books stay short by that credit: count the treasury with
**Count** on Home.

### When Fail payout refuses {#fail-payout-refusals}

For a restored payout's network, Fail payout refuses
`transfer_pays_this_payout`, naming
`recovery-match-payout -withdrawal <uuid> -tx <hash>`, for a payout a listed
transfer pays exactly, and `recovery_not_settled` while that network's scanner
has not read the recovery's first 5 minutes (and on Solana 151 blocks, on XRPL
21 ledgers, made after them) or does not run, while a transfer listed there is
undecided, on an EVM or Bitcoin network until its payout lane has read that no
send of the old database is still pending, on EVM also while that lane sees a
treasury transaction pending since the recovery opened that has not landed
(`TreasuryNonceDrift`, step 4), or while the database changed and no recovery
is open yet (an api start or `recovery-begin` opens one).

These checks are the image's. With a recovery open, finish a rolling update, or
roll forward, before you fail a restored payout: the console's Fail payout
reaches whichever `api` replica answers
([Rollback](../install/deploy.md#rollback)). No lane fails one as unsent while
the recovery is open, so one whose last attempt was paid after the point is
still matched; the database refuses such a failure too (`withdrawal <id> keeps
its last attempt while a point-in-time recovery is open`). One marked `every
attempt spent: never claimed again` is not paid after the accept: unless a
transfer matched it, it fails as unsent then, or, a Bitcoin payout that signed,
waits for an operator.

### A matched transfer a deep reorg removes {#matched-transfer-reorged}

A payout settled by `recovery-match-payout` opens no reorg case: no signing
record of this database names its transfer. If a reorg deeper than the
network's confirmation count later removes that transfer, the payout stays
confirmed and nothing tells you. On the default counts that takes a consensus
failure; treat a matched transfer that an explorer shows reverted as an
incident.

### What recovery-accept waits for {#what-recovery-accept-waits-for}

`recovery-accept` waits until every scanner has read the blocks of the first 5
minutes after the recovery opened, and the database's clock has passed them too
(a node's block times may run ahead of it), past a Tron payout's validity
window of 60 seconds: every scanner of a chain family that is on, and of a
network that holds a payout not yet final whatever its family's state, where at
least one must run. A Solana blockhash lives 150 blocks and an XRPL send 20
ledgers, counted in height, not time, so a Solana scanner must also hold 151
blocks, and an XRPL scanner 21 ledgers, made after those 5 minutes and stored
by the database after them by its own clock: a network that halted keeps the
recovery open until it has made them, however late its clock is. A Tron sweep
or gas top-up signs for the same 60 seconds as a payout, so Tron waits for
nothing more. Every count starts at the opening by the database server's clock:
keep it synchronized (NTP), since one more than 5 minutes slow against the
chains' block times would start them early, possibly before the old database's
last send.

On each EVM network with a payout not yet sent (one whose every attempt is
spent included, since it fails as unsent after the accept), the EVM payout lane
must have checked the treasury's nonce with no transaction of the old database
pending. An EVM send never expires, so only that check shows none is still
coming. The lane adopts the nonces the old database used once a block below the
followed reorg depth shows them taken, and each EVM deposit address's next
sweep does the same for a sweep the old database sent after the point, once the
scanner holds that sweep too, so no nonce cursor needs repair by hand. While
the recovery is open the lane reads the treasury nonce of every EVM network
whose scanner is current, at every cycle, payout or not, and a treasury
transaction it sees pending that has not landed keeps the recovery open
(`TreasuryNonceDrift`) wherever it was seen: it may be the old database's send
of a payout requested after the point, which the restored database does not
hold. Once it lands, step 1 lists it: decide it. If the nodes drop it, the
lane's next reading clears the drift. A sent transaction that landed holds
nothing more while its nonce is not yet below the followed reorg depth. With
`EVM_OUTBOUND_ENABLED` off, or the network's node unanswered, the drift last
seen stays and keeps the recovery open. Where no payout waits to be sent, the
accept does not wait for a reading: with the lane off, or its node unanswered,
since the opening, a send of the old database still pending there is never
seen. The same holds on Bitcoin, whose lane records no drift: a reading it does
not record while a transaction of the old database spends a treasury coin in
the mempool is all that shows one. That is why step 4 lists the networks no
reading covers. A Bitcoin network that stays listed while its lane runs and its
node answers holds such a transaction (the api logs its txid at every cycle),
or a treasury history still owed: wait until it confirms and decide it in step
1, or finish the walk ([The Bitcoin mempool reading](#bitcoin-mempool-reading)).
One sent from a deposit address holds only that address's sweeps until it lands
([DepositsNotSwept](../alerts/sweeps.md#depositsnotswept), item 8).

### The Bitcoin mempool reading {#bitcoin-mempool-reading}

A Bitcoin send never expires either: on each Bitcoin network with a payout not
yet sent, the Bitcoin payout lane (`BITCOIN_OUTBOUND_ENABLED` on) must have
asked its node, once its scanner has read past the recovery's first 5 minutes
and the UTXO ingester holds every transaction of the network's addresses mined
before then (a block the database stored before then counts, whatever time its
miner stamped), whether a mempool transaction spends any of the treasury's
coins, and found none that the restored database did not sign. A quiet network,
where nothing of the install's was mined meanwhile, needs no ingester run: the
reading runs once the scanner is past those minutes. One that stays unread with
the scanner past them waits on a transaction of the install's mined before then
that is not yet confirmed or not yet in the coin set: it confirms and is read by
itself, and a UTXO run that stops moving is
[A Bitcoin UTXO ingestion run cut by its deadline](../alerts/lanes.md#a-bitcoin-utxo-ingestion-run-cut-by-its-deadline).
It asks with `gettxspendingprevout`, which needs Bitcoin Core 24 or later and,
where the RPC user has an `rpcwhitelist`, that method in it; until the node
answers, the api logs `the Bitcoin node's mempool was not read for the open
recovery` with the node's error at every cycle and the recovery waits. It also
waits while the treasury's history still owes coins, since a coin the history
finds may be one the old database spent: until the network's treasury history
walk has completed (at the network's first start, or a walk run again) and the
UTXO ingester has replayed every page it imported. `recovery-status` names that
wait. A walk that is pending or running ends by itself (`fiatless history`
shows it); a failed one waits for you: fix its cause, then run
`history-resume -wallet <id>` with the id status prints. A replay that stops
moving is
[A Bitcoin UTXO ingestion run cut by its deadline](../alerts/lanes.md#a-bitcoin-utxo-ingestion-run-cut-by-its-deadline).
A walk that completes while the reading runs sends it back to the first coin.

The reading takes at most a quarter of the lane's 2-minute cycle, and never
more than half of what is left of it, and the next cycle resumes it where it
stopped (an api restart reads from the first coin again), so a slow node or a
treasury of dust delays it without failing the cycle; meanwhile the api logs
`the Bitcoin node's mempool reading for the open recovery used its share of the
cycle` at INFO, with the coins read so far and `outpoints_per_call`. When a
cycle's first call alone outlasts that share, the next cycle asks half as many
outpoints a call, down to one; a node that cannot answer one outpoint within it
never advances the reading (`coins_read` stops growing at
`outpoints_per_call=1`): fix or replace the node.

A payout the old database sent still waiting there would otherwise land beside
the same payout paid again over other coins. Such a transaction keeps the
recovery open until it confirms; the api logs its txid at every cycle (`a
transaction the restored database did not sign spends a treasury coin in the
Bitcoin node's mempool`), and once it confirms, decide it in step 1. One the old
database signed below the fee the network now clears can wait two weeks, until
the nodes drop it (Bitcoin Core's `-mempoolexpiry`, 336 hours), and every
network's payouts, sweeps and new addresses wait with the recovery: the
restored database holds no bytes to bump it. The node sees only its own
mempool: a version it dropped (a full mempool evicts the cheapest, and any
leaves after two weeks) can still be mined from another node's, so check each
restored Bitcoin payout against the old instance in step 2 as well. With
`BITCOIN_OUTBOUND_ENABLED` (or, on EVM, `EVM_OUTBOUND_ENABLED`) off nothing
reads it, and Fail payout waits for that reading too: turn it on (it claims no
payout while the recovery is open).

### A chain family off, or a network retired {#families-off-during-recovery}

Switch no chain family off, and retire no network, while a recovery is open: a
scanner runs only while the api runs its network. Where a family is off, now or
at the point, and its network holds a payout not yet final, run the network
until its scanner catches up: configure it and recreate the api, which turns
the family on; its payouts stay held until the accept. A console-added EVM
network has a family of its own (code `evm-<chain id>`) that a start does not
turn on: set `chains.is_active` back to `true` for that code first, as
[A network nothing runs](../install/deploy.md#a-network-nothing-runs) says, then
recreate the api. A network nothing runs is not read at all: a transfer its old
instance sent after the point is listed only once it runs again, after the
accept, as an outside outflow. Retire one only when the old instance shows it
sent nothing there after the point, checked on an explorer, and it holds no
payout not yet final; then re-check the list of networks in
[Accepting a recovery](#accepting-a-recovery).

### Recoveries the api opens by itself {#recoveries-the-api-opens}

A failover to a promoted standby opens a recovery too, since its timeline
changes, and so does a move to another server by dump and restore; a
major-version upgrade can, where it builds a new cluster. A move that copies the
data directory, or a snapshot of its disk, opens none, since the cluster keeps
its identity: where the copy is older than the database's last write it is a
restore, so run `recovery-begin` ([Restoring Fiatless](#restoring-fiatless),
step 4). Where nothing was lost (a synchronous standby, a move, an upgrade) each
floor is the network's current index, and the recovery is accepted once the
scanners are past the window.
