---
title: "Backups and recovery"
external: [pg_stat_archiver.failed_count, last_archived_time, pg_read_all_data, GLACIER_STORAGE_CLASS,
  START_MANUAL_MANAGEMENT_SERVER, SLACK_WEBHOOK, GLACIER_EXPIRE_AFTER, FIATLESS_ALLOW_LOCAL_ROLE_BOOTSTRAP,
  FIATLESS_ENV_FILE, POSTGRES_USER, DATABASE_USER]
---

# Backups and recovery

Fiatless ships no backup tool: your database service, or a tool you run beside PostgreSQL, takes the backups. This page
says what they must provide and how to restore.

**After any restore, run `recovery-begin` before the api starts** ([step 4](#restoring-fiatless)). A restored database
does not know what was sent after the copy was taken, and would send it again.

## Requirements {#requirements}

| You need | Why |
| --- | --- |
| Point-in-time recovery: the WAL archived without a break, outside the database's host, and restored to any second into a new instance | A dump loses everything since it was taken, and for payouts and customer addresses [that is money](#what-a-recovery-point-loses) |
| `pg_dump`, `pg_restore` and `psql` of the server's major version, {{ facts.postgres_floor }} or later | `pg_dump` refuses a newer server |
| Encryption of the database and every copy, with the keys kept elsewhere | A copy holds your customers' data and the console accounts' password hashes and authenticator secrets |
| A retention longer than you need to notice a mistake, and an alert when a backup or the WAL archive is late | |
| A [restore test](#restore-test) on a schedule | A backup nobody has restored may not restore |

Aim to lose no committed transaction of money, and to be back within an hour. Only WAL archiving loses none. The
scanners' catch-up usually takes longer than the restore.

### Test a restore {#restore-test}

Restore into a new instance while production runs, and follow steps 2 and 3 of
[Restoring Fiatless](#restoring-fiatless). The copy holds your merchants' webhook endpoints: disable them first, as the
schema owner
(`UPDATE webhook_endpoints SET status = 'disabled', updated_at = clock_timestamp() WHERE status = 'active';`). Then start
an api on it with no seed, no node URL and a throwaway `WEBHOOK_SIGNING_KEY`
(`openssl rand -base64 32 | tr '+/' '-_' | tr -d '=\n'`), never production's. It sends nothing, serves reads, and answers
`degraded`, naming each network it does not run. Measure how long all of it took.

## Recommended options {#options}

- **Managed PostgreSQL with point-in-time recovery** is the first choice. Check that it offers PostgreSQL
  {{ facts.postgres_floor }}, that point-in-time recovery and encryption are on, and how many days it keeps. A restore
  comes back as a new instance: change the host in the api's `DATABASE_DSN`, the console's `DATABASE_URL` and the migrate
  job's URL.
- **Your own PostgreSQL with pgBackRest, WAL-G or Barman.** Encrypt the repository, keep it off the database's host, and
  alert when `pg_stat_archiver.failed_count` rises or `last_archived_time` grows old.
- **Scheduled dumps, only as an extra copy.** With
  [docker-database-glacierizer](https://github.com/devforth/docker-database-glacierizer):
  `docker run --rm --entrypoint pg_dump <image> --version` must print your server's major version. Set
  `START_MANUAL_MANAGEMENT_SERVER=false`, since that server asks for no password, `GLACIER_STORAGE_CLASS=instant`, since
  the others take hours to read back, and `GLACIER_EXPIRE_AFTER` to your retention. Encrypt the bucket, which gets a plain
  `pg_dump -Fp -Z9` file. Give `DATABASE_USER` a role of its own with `pg_read_all_data`, and alert on `SLACK_WEBHOOK` or
  the age of the newest file.

## Holding payout sends for a planned backup {#holding-payout-sends-for-a-planned-backup}

Before a planned backup, a migration or a drill, switch **Hold sends** on, on the console's **Payouts** page, with a
reason. It takes `custom:payouts.hold`, which only `security_admin` holds at first. Payouts, sweeps and gas top-ups then
wait on every network, and new payout requests still queue. A payout already claimed finishes its send, so take the
backup once `SELECT count(*) FROM withdrawals WHERE status = 'signing'` reads 0.

Do not switch a payout lane off instead: its assets then refuse new payout requests. A backup taken under the hold comes
back held: after its recovery is accepted, switch **Hold sends** off.

## Restoring Fiatless {#restoring-fiatless}

1. **Stop every api and console, and restore into a new instance,** never over the old one. Keep the old one while it
   still reads: step 6 compares with it.
2. **For a dump, create the roles first.** A point-in-time restore brings them back. A dump carries none: create the three
   roles, with the passwords your secret store holds, and the empty database, with the SQL under
   [Roles](../connect/database.md#roles) or, as a superuser, with `bootstrap-db-roles.sh` and
   `FIATLESS_ALLOW_LOCAL_ROLE_BOOTSTRAP=true`. Then restore as the schema owner, with `PGHOST`, `PGSSLMODE` and a password
   file naming the new instance:

   ```sh
   # A plain dump, such as a dump scheduler's .sql.gz:
   gunzip -c fiatless.sql.gz | PGUSER=fiatless_schema_owner psql -X -q -v ON_ERROR_STOP=1 -d fiatless
   # A custom-format archive (pg_dump -Fc):
   PGUSER=fiatless_schema_owner pg_restore --exit-on-error --dbname=fiatless fiatless.dump

   PGUSER=fiatless_schema_owner psql -X -q -d fiatless -c 'VACUUM (ANALYZE)'
   ```

3. **Check the schema.** Is the copy from before an upgrade? Run `fiatless migrate` as the deploy does
   ([Deploy steps](../install/deploy.md#deploy-steps)), or start the image that ran then: `/readyz` names a schema behind
   the image, or a function that differs. `migration stream is dirty` means that the point fell inside a migration:
   restore to a point before or after it.
4. **Declare the restore, before the api starts, after every restore.** The database server's clock must be synchronized
   (NTP). With the api stopped ([Run a command](../install/deploy.md#commands)), give the time you restored to:

   ```sh
   fiatless recovery-begin -recovery-point 2026-10-27T09:30:00Z \
     -operator alice -reason "PITR to 09:30 after the primary was lost"
   ```

   For a dump, that is the time the dump started, not the time its file was finished. Until `recovery-accept`, no payout,
   sweep or new customer address goes out. Scanning, crediting and the API run. Nothing checked for an earlier restore
   counts for this one ([A backup taken during a recovery](#backup-taken-during-a-recovery)).
5. **Start the api, with its payout lanes on** as before. The recovery holds their sends, but they must run to look for
   the old database's pending ones. Each scanner reads every block since the recovery point, so later deposits are
   credited again. If its node no longer serves those blocks, `/readyz` names the network: give it a node that does.
6. **Reconcile, then accept,** as the next sections say.

### What a recovery point loses {#what-a-recovery-point-loses}

What happened after the recovery point is still on chain, but not in the database:

- **Payouts** sent after it are queued again, or unknown. Without a recovery they would be paid a second time.
- **Customer addresses** issued after it would be issued again, to other customers. What is paid to them is held by the
  seed and credited to nobody: find whose they were in the old instance or your merchants' records.
- **Webhooks** for work done after it come again, some under new event ids.

### Recovering after a restore {#recovering-after-a-restore}

`fiatless recovery-status`, which takes no flags, lists what the restored database did not know and prints the command
for each step. Run it and the commands below with the newest image, and give each command below
`-operator <you> -reason "<what you checked>"`. A refusal names its cause and the next step.

1. **Decide each treasury transfer the restored database did not know,** once its network confirms it:
   - **It paid a restored payout.** `recovery-match-payout -withdrawal <uuid> -tx <hash>` settles the payout on it, and
     nothing sends it again.
   - **It was something else:** a payout requested after the point, a gas top-up, a send by hand.
     `recovery-record-outflow -network <uuid> -tx <hash>` records it as a treasury incident. Add
     `-pays-no-restored-payout` only when you checked that it did not pay the payout status names.
2. **Check the payouts not yet sent here.** They go out once the recovery is accepted. Compare each with the old instance
   or the merchant, Bitcoin ones above all: a node can miss a transaction that another one still holds. End one that must
   not go out with **It was not paid** on its page, an hour after its request at the earliest. The page refuses while the old
   database may have paid it, so leave no api of an older release running: it may not know that check.
3. **Set a floor for customer addresses on every network:** `recovery-index-floor -network <uuid> -index <n>`, where `n`
   is the highest index handed out before the failure. Read it in the old instance's `wallet_meta.last_index`, in the
   api's `deposit address issued` log lines, or in your merchants' records. EVM networks on one seed share one count: a
   floor on one is the floor of all, so take the highest of them.
4. **Accept.** `recovery-accept` refuses, naming what is left, until steps 1 to 3 are done and
   [no old send can still land](#what-recovery-accept-waits-for). For each EVM network with a treasury add
   `-old-evm-nonce <network id>=<n>`: the highest nonce the treasury used, as the old instance or an explorer shows it, or
   `none` if it never sent. Before you accept, list the EVM and Bitcoin networks whose payout lane has not yet looked for
   a pending send, and run the lanes until none is listed:

   ```sql
   SELECT network.name, runtime.namespace
     FROM recovery_holds AS hold
     JOIN chain_runtime_identities AS runtime ON runtime.namespace IN ('eip155', 'bip122')
     JOIN blockchains AS network ON network.id = runtime.blockchain_id
     JOIN chains AS family ON family.id = network.chain_id AND family.is_active
    WHERE hold.accepted_at IS NULL
      AND NOT EXISTS (SELECT 1 FROM recovery_send_readings AS reading
                       WHERE reading.hold_id = hold.id AND reading.blockchain_id = network.id
                         AND (runtime.namespace = 'eip155' OR EXISTS (
                              SELECT 1 FROM chain_blocks AS block
                               WHERE block.blockchain_id = network.id AND block.position = reading.tip_position
                                 AND block.block_hash = reading.tip_hash AND block.status = 'canonical')))
      AND NOT EXISTS (SELECT 1 FROM evm_treasury_nonce_drifts AS drift
                       WHERE drift.blockchain_id = network.id AND drift.observed_at > hold.opened_at)
    ORDER BY 1;
   ```

5. **Tell your merchants** that a recovery happened, and from which time:
   - some events come again, a matched payout's under new event ids: go by the payout's id and status;
   - a payment made after that time has a new `transaction_id` and the same `tx_hash`;
   - a payout they requested after it is not in this database. They may request it again only after the accept, and only
     when you found no incident for it: one you recorded in step 1 was paid.

### Accepting a recovery {#accepting-a-recovery}

`/readyz` alone does not prove a recovery. It is done when all of these hold:

1. `GET /api/v1/networks` lists every network that ran before.
2. Each scanner advances. Run this twice, a few minutes apart; every `last_successful_scan_at` must move:

   ```sql
   SELECT b.name, b.network, c.stream, c.last_successful_scan_at, c.halted_at
     FROM chain_sync_checkpoints c
     JOIN blockchains b ON b.id = c.blockchain_id
     JOIN chains f ON f.id = b.chain_id
    WHERE f.is_active
    ORDER BY 1, 2, 3;
   ```

3. [DepositGapsOpen](../alerts/deposits.md#depositgapsopen) names no gap that the restore added, and each treasury's
   balance on the console matches the chain.
4. `recovery-accept` succeeded, and `recovery-status` says that no recovery is open.
5. `/readyz` answers `ready`.

## The one image's database {#the-one-images-database}

The one image keeps its database and the secrets it generated on one volume, `/var/lib/fiatless`. It archives no WAL, so
a restore loses everything since the last copy. The secrets belong with the data: without them the api and the console
cannot connect, and every webhook endpoint gets a new secret. Below, `<image>` is the image the install runs, and `...`
the rest of its run line ([The one image](../install/deploy.md#one-image)) without `-d`.

**Copy the whole volume, with the container stopped.** This is the full backup, and the way back from a failed upgrade.
Keep it as safe as a seed.

```sh
docker stop fiatless
docker run --rm --user 0 --volumes-from fiatless -v "$PWD":/backup --entrypoint tar <image> \
  -czf /backup/fiatless-data.tar.gz -C /var/lib/fiatless .
docker start fiatless
```

**Or dump the database while it runs.** The file's name keeps the time the dump started, which is its recovery point.

```sh
docker exec fiatless /bin/sh -c 'PGPASSWORD=$(cat /var/lib/fiatless/secrets/postgres-password) exec pg_dump -h /run/fiatless -U postgres -Fc fiatless' \
  > fiatless-$(date -u +%Y%m%dT%H%M%SZ).dump
```

**Restore a volume copy** into a new volume, never over the one in use:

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

**Restore a dump into the one image.** This is also how it moves to a new PostgreSQL major: dump with the old image,
restore with the new one. Before the `pg_restore`, wait until `docker ps` shows `fiatless-restore` as healthy.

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

After either one, follow [Recovering after a restore](#recovering-after-a-restore). Keep the old volume until the recovery
is accepted. To restore such a dump into your own PostgreSQL, follow [Restoring Fiatless](#restoring-fiatless).

## The local compose stack {#the-local-compose-stack}

A test stack on `application/deploy/local/compose.yml` keeps its database in a container. Dump it before a deploy:

```sh
umask 077
docker exec <project>-db-1 sh -c 'exec pg_dump -U "$POSTGRES_USER" -d "$POSTGRES_DB" -Fc' \
  > <project>-pre-<commit>-$(date -u +%Y%m%dT%H%M%SZ).dump
```

To restore a dump, let `dc` stand for `docker compose -p <project> -f application/deploy/local/compose.yml` with the
stack's own override files and `--env-file`, and `fiatless` for the stack's `POSTGRES_USER`.

1. **Set the old database aside.** Remove it only after its copy opened and answered the count:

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

2. **Restore into a fresh volume:**

   ```sh
   dc up -d --force-recreate db db-role-bootstrap
   docker exec -i <project>-db-1 sh -c 'exec pg_restore -U "$POSTGRES_USER" -d "$POSTGRES_DB" --exit-on-error' \
     < <the dump>
   docker exec <project>-db-1 sh -c 'exec psql -X -q -U "$POSTGRES_USER" -d "$POSTGRES_DB" -c "VACUUM (ANALYZE)"'
   ```

3. **Migrate, then declare the restore before the api starts.** The point is the time in the dump's name:

   ```sh
   dc run --rm --no-deps migrate
   dc run --rm --no-deps fiatless recovery-begin -recovery-point 2026-11-17T04:20:52Z \
     -operator alice -reason "restore of teststack-pre-0123abcd-20261117T042052Z.dump"
   ```

4. **Start the rest** with `dc up -d`, and follow [Recovering after a restore](#recovering-after-a-restore).

## Rare cases {#rare-cases}

### What recovery-accept waits for {#what-recovery-accept-waits-for}

A send of the old database may still land. The accept waits until none can, by the database server's clock:

| Network | It waits until |
| --- | --- |
| Every one | Its scanner has read the first 5 minutes of blocks after the recovery opened |
| Solana, XRPL | Also 183 blocks, or 21 ledgers, made after those minutes |
| EVM, with a payout still to send | The payout lane has seen that no send of the old database is pending. Keep `EVM_OUTBOUND_ENABLED` on |
| Bitcoin, with any payout, sent or not, or once its payout lane has read the mempool | The payout lane has seen the same in its node's mempool, at a block the scanner here has read too, and every transaction it saw there is in such a block. Keep `BITCOIN_OUTBOUND_ENABLED` on |
| EVM, with a pending treasury transaction ([TreasuryNonceDrift](../alerts/payouts.md#treasurynoncedrift)) | It landed and you decided it in step 1, or the nodes dropped it |

Switch no chain family off and retire no network meanwhile. A network that holds an unfinished payout must run until its
scanner has caught up. If a recovery command runs for minutes, run
`ANALYZE chain_transactions, chain_events, chain_effects` as the schema owner, then the command again.

### A Bitcoin send still in the mempool {#bitcoin-mempool-reading}

A Bitcoin send never expires. The payout lane asks the node which transactions in its mempool spend the treasury's coins,
with `gettxspendingprevout` and `getmempoolinfo`: Bitcoin Core 24 or later, and both in the RPC user's `rpcwhitelist` if
it has one. It asks at every cycle while the recovery is open.

- **`recovery-accept` refuses right after a new block.** An answer counts only while the scanner here holds the node's
  newest block: a transaction that just left the mempool is in that block. Wait for the scanner and run it again.
- **Before the accept, look at the treasury address on an explorer** for an unconfirmed outgoing transaction, and wait
  for one until it confirms. A node that crashed, was replaced or keeps no mempool shows none, so nothing here waits for
  it. `recovery-status` prints the address.
- **`recovery-status` names a transaction.** The old database sent it, for a payout this one may not hold. The accept
  waits until it confirms, also when the node shows it no more: decide it then in step 1. One with a fee too low for
  today can wait two weeks, until the nodes drop it, and every network's payouts wait with it. When no node or explorer
  has it any more, run `recovery-begin` again: it starts the readings over.
- **The node does not answer.** The log says so with the node's error: fix or replace the node. One that just restarted
  is still loading its saved mempool, and its answers count once it has.
- **`recovery-status` names the treasury's history walk.** A running walk ends by itself. For a failed one, fix the cause
  `fiatless history` names, then run `history-resume -wallet <id>`.

### A backup taken during a recovery {#backup-taken-during-a-recovery}

Every restore has a recovery of its own. When `recovery-begin`, or the api at its start, finds one open, it closes it and
opens a new one. Run twice by mistake, `recovery-begin` does the same.

- **What you see.** `recovery-begin` prints `Closed recovery` with its id and the time it was opened. In
  `recovery-status` the new one's reason ends with the same.
- **What stays.** Each transfer you matched or recorded stays decided. The new recovery reaches back to the earlier point
  of the two, so status may list transfers from before this restore.
- **What you enter again.** The floor on every network, as in step 3: the highest index handed out before this failure.
  The number you set during the closed recovery is too low if addresses went out after it.
- **What starts again by itself.** The first 5 minutes of blocks on every scanner, and the payout lanes' checks.

Does `recovery-status` show a recovery that was open since before this restore? Then this restore has none yet: run
`recovery-begin`. The same holds after a failover while the api kept running. `recovery-accept`
(`this recovery was opened on another cluster`) and **It was not paid** refuse until then, unless the database hides which
cluster it is.

### When a transfer does not match its payout {#match-refusals}

- **It moved more than the payout,** or on Bitcoin spent coins that are not the treasury's: someone paid it by hand.
  Record it with `recovery-record-outflow -pays-no-restored-payout`, tell the merchant it was paid, then press **It was
  not paid** on the payout's page.
- **A Bitcoin payout still holds its own send.** Its lane settles it when that lands. When another confirmed transaction
  spent its coin and paid it, press **This transaction paid it** on its page
  ([A stuck payout](../alerts/payouts.md#stuck-payout)).
- **`transfer_already_posted`:** the recovery was declared too late. Keep it open, do not fail the payout, and call an
  engineer.
- **It pays a payout that has failed.** If the payout failed after the point you restored to, it was paid twice: keep the
  recovery open and call an engineer. If it failed before, the transfer paid another one: record it with
  `-pays-no-restored-payout`.

After the accept, an old sweep that status listed is credited to the treasury by itself where the treasury is counted;
elsewhere press **Count** on Home. A payout matched to a transfer that a deep reorg later removes is not sent again: the
alert [OutboundReconciliationNeedsAnOperator](../alerts/payouts.md#payoutoffchain) pages, and you treat it as an
incident.

### Recoveries the api opens by itself {#recoveries-the-api-opens}

The api opens a recovery when it starts on another database cluster than before: a promoted standby, a move by dump and
restore, some major upgrades. If nothing was lost, set each floor to the network's current index and accept. A snapshot of
the disk, a storage clone or a copied data directory looks like the same cluster, and opens none: there only
`recovery-begin` protects you.
