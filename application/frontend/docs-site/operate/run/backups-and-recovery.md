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
   the image, or a function that differs.
4. **Declare the restore, before the api starts, after every restore.** The database server's clock must be synchronized
   (NTP). With the api stopped ([Run a command](../install/deploy.md#commands)), give the time you restored to:

   ```sh
   fiatless recovery-begin -recovery-point 2026-10-27T09:30:00Z \
     -operator alice -reason "PITR to 09:30 after the primary was lost"
   ```

   For a dump, that is the time the dump started, not the time its file was finished. Until `recovery-accept`, no payout,
   sweep or new customer address goes out. Scanning, crediting and the API run.
5. **Start the api, with every network the lost database ran and its payout lanes on, and the console.** The recovery
   holds their sends, but they must run to look for the old database's pending ones. Each scanner reads every block since
   the recovery point, so later deposits are credited again. If its node no longer serves those blocks, `/readyz` names
   the network: give it a node that does.
6. **Accept the recovery,** as [Recovering after a restore](#recovering-after-a-restore) says.

### What a recovery point loses {#what-a-recovery-point-loses}

What happened after the recovery point is still on chain, but not in the database:

- **Payouts** sent after it are queued again, or unknown. Without a recovery they would be paid a second time.
- **Customer addresses** issued after it would be issued again, to other customers. The accept skips them. What is still
  paid to them is held by the seed and credited to nobody: find whose they were in the old instance or your merchants'
  records.
- **Webhooks** for work done after it come again, some under new event ids.

### Recovering after a restore {#recovering-after-a-restore}

Run each command with the newest image, and leave no api of an older release running.

1. **Look: `fiatless recovery-status`.** It takes no flags. It lists the treasury transfers the restored database did not
   know, the payouts that will wait for approval, the [held payments](../../held-payments.md) on their way to an address,
   the index new customer addresses start above, and what the accept still
   [waits for](#what-recovery-accept-waits-for). Run it again until nothing is left to wait for. Then check three things:
   - **Customer addresses.** Does a `deposit address issued` line since the backup, in the log of any api, show a higher
     index than the one listed? Then [raise the network's index](../security/custody.md#raise-the-deposit-index) to that
     one first. The line names the network by its id, as the list does.
   - **Bitcoin.** Look at the treasury address it prints on an explorer. Is an outgoing transaction there unconfirmed, or
     not in the list? Wait until the list shows it as confirmed.
   - **`GET /api/v1/networks`** lists every network that ran before.
2. **Accept,** with the `fiatless recovery-accept` command `recovery-status` prints. For each EVM network with a treasury,
   give the highest nonce of a transaction the old instance sent, as an explorer or the old database shows it, or `none`
   if it never sent. One only signed does not count:

   ```sh
   fiatless recovery-accept -operator alice -reason "every list read, explorers checked" \
     -old-evm-nonce 7c0e8f0a-0000-4000-8000-000000000001=412
   ```

   In one step it records every unknown transfer as a treasury incident, acknowledged in your name, sends every unsent
   payout to approval, one approved before the backup too, asks the merchant again about each held payment that was on its
   way to an address, except a Bitcoin one already signed, which goes on, and moves the address counters on. Then payouts, sweeps and new addresses run again. A refusal names its cause and changes nothing.
3. **Decide each payout that waits for approval,** on its page in the console. Ask the merchant first what it was told
   about the payout after the backup:
   - **Nothing, or that it was queued:** press **Approve**. If a transfer the accept recorded paid exactly this amount to
     this address, the payout is held and not sent: press **This transaction paid it**.
   - **It was paid:** press **This transaction paid it**, with the hash the merchant has.
   - **It failed:** press **Reject**, never **Approve**. The merchant has given the money back.

Then tell your merchants that a recovery happened, and from which time:

- some events come again, a payout's under new event ids: go by the payout's id and status;
- a payment made after that time has a new `transaction_id` and the same `tx_hash`, and a held one a new `held_payment_id`;
- a [held payment](../../held-payments.md#rare-cases) needs the same answer again as before. For one that comes back with
  `restored` or `money_already_left` they look on the chain first, also for a transaction in no block yet: on EVM the
  accept does not wait for one out of a customer address;
- a payout they requested after it is not in this database. They may request it again once you accepted: if the old
  database paid it, the new one is held, and you see the transfer beside it.

#### Whether a held payment's money is still there {#compare-a-held-payment}

After a restore a merchant may ask this about a held payment it had not answered before, or had sent to an address that
never got it. Compare, in the payment's coin:

1. The balance of the customer's address: on the customer's page in the console, or on an explorer.
2. What should lie there: the payments of that customer on **Held payments** that wait or are on their way, and those
   released but not swept yet, this one among them.

If the balance covers them, less network fees, the money is there: the merchant credits the customer. If it does not,
look on an explorer where the outgoing transactions went. To the treasury: the merchant credits it too. To any other
address: which payment that was, the merchant's own record of the address it named says.

The recovery is done when `recovery-status` says that no recovery is open, `/readyz` answers `ready`, and
[DepositGapsOpen](../alerts/deposits.md#depositgapsopen) names no gap that the restore added.

From then on restore only a copy made from the database now in use, or an older copy of the lost one. A newer copy of the
lost one knows nothing of what this one sent.

## The one image's database {#the-one-images-database}

The one image keeps its database and the secrets it generated on one volume, `/var/lib/fiatless`. It archives no WAL, so
a restore loses everything since the last copy. The secrets belong with the data: without them the api and the console
cannot connect, and every webhook endpoint gets a new secret. Below, `<image>` is the image the install runs, and `...`
the rest of its run line ([The one image](../install/deploy.md#one-image)) without `-d`.

**Copy the whole volume, with the container stopped.** This is the full backup, and the way back from a failed upgrade.
Keep it as safe as a seed.

```sh
umask 077
docker stop fiatless
docker run --rm --user 0 --volumes-from fiatless --entrypoint tar <image> -czf - -C /var/lib/fiatless . \
  > fiatless-data.tar.gz
docker start fiatless
```

**Or dump the database while it runs.** The file's name keeps the time the dump started, which is its recovery point.

```sh
umask 077
docker exec fiatless /bin/sh -c 'PGPASSWORD=$(cat /var/lib/fiatless/secrets/postgres-password) exec pg_dump -h /run/fiatless -U postgres -Fc fiatless' \
  > fiatless-$(date -u +%Y%m%dT%H%M%SZ).dump
```

The two restores below stop at the first step that fails: go on only once it works.

- Write each time as `2026-12-27T03:11:41Z`: `<the copy's time>` is when you stopped the container for the copy,
  `<the dump's start>` is the time in the dump's name.
- Take a volume name this host does not have yet. `docker volume create` says nothing about one that exists.

**Restore a volume copy** into a new volume, never over the one in use:

```sh
docker stop fiatless &&
docker volume create fiatless-data-restored &&
docker run --rm --user 0 -v fiatless-data-restored:/var/lib/fiatless -v "$PWD":/backup:ro --entrypoint tar <image> \
  -xzf /backup/fiatless-data.tar.gz -C /var/lib/fiatless &&
docker logs --since <the copy's time> fiatless > old-api.log 2>&1 &&
docker rm fiatless &&
docker create --name fiatless ... -v fiatless-data-restored:/var/lib/fiatless --env-file fiatless.env <image> &&
FIATLESS_ENV_FILE=fiatless.env fiatless-cli recovery-begin -recovery-point <the copy's time> \
  -operator <you> -reason "volume copy of <time>" &&
docker start fiatless
```

**Restore a dump into the one image.** This is also how it moves to a new PostgreSQL major: dump with the old image,
restore with the new one. Prepare the new volume:

```sh
docker volume create fiatless-data-new &&
docker run --rm --user 0 -v fiatless-data:/old:ro -v fiatless-data-new:/new --entrypoint /bin/sh <image> \
  -c 'mkdir -p /new/secrets && cp -a /old/secrets/. /new/secrets/' &&
docker run -d --name fiatless-restore --user 0 --network none -v fiatless-data-new:/var/lib/fiatless <image>
```

Wait until `docker ps` shows `fiatless-restore` as healthy, then restore:

```sh
docker exec -i fiatless-restore /bin/sh -c 'PGPASSWORD=$(cat /var/lib/fiatless/secrets/postgres-password) exec pg_restore -h /run/fiatless -U postgres -d fiatless --clean --if-exists --single-transaction --exit-on-error' \
  < fiatless-<time>.dump &&
docker rm -f fiatless-restore &&
docker stop fiatless &&
docker logs --since <the dump's start> fiatless > old-api.log 2>&1 &&
docker rm fiatless &&
docker create --name fiatless ... -v fiatless-data-new:/var/lib/fiatless --env-file fiatless.env <image> &&
FIATLESS_ENV_FILE=fiatless.env fiatless-cli recovery-begin -recovery-point <the dump's start> \
  -operator <you> -reason "restore of fiatless-<time>.dump" &&
docker start fiatless
```

After either one, follow [Recovering after a restore](#recovering-after-a-restore). Its first step asks for the highest
index of each network: `grep 'deposit address issued' old-api.log` shows them. Keep the old volume until the recovery is
accepted. To restore such a dump into your own PostgreSQL, follow [Restoring Fiatless](#restoring-fiatless).

## The local compose stack {#the-local-compose-stack}

A test stack on `application/deploy/local/compose.yml` keeps its database in a container. Dump it before a deploy:

```sh
umask 077
docker exec <project>-db-1 sh -c 'exec pg_dump -U "$POSTGRES_USER" -d "$POSTGRES_DB" -Fc' \
  > <project>-pre-<commit>-$(date -u +%Y%m%dT%H%M%SZ).dump
```

To restore a dump, let `dc` stand for `docker compose -p <project> -f application/deploy/local/compose.yml` with the
stack's own override files and `--env-file`, and `fiatless` for the stack's `POSTGRES_USER`.

1. **Set the old database aside.** The block removes it only after its copy opened and answered the count:

   ```sh
   dc stop &&
   docker volume create <project>_db_before_restore &&
   docker run --rm -v <project>_fiatless_db_data:/from:ro -v <project>_db_before_restore:/to \
     postgres:19.0-alpine3.25@sha256:6b82e2d3451fb17269ec8993e3aaad8e02f8d729c8c207a0a3cb83a3e938b6b8 cp -a /from/. /to/ &&
   docker run -d --name <project>-old-db -v <project>_db_before_restore:/var/lib/postgresql \
     postgres:19.0-alpine3.25@sha256:6b82e2d3451fb17269ec8993e3aaad8e02f8d729c8c207a0a3cb83a3e938b6b8 &&
   docker exec <project>-old-db sh -c 'until pg_isready -q -h 127.0.0.1 -U fiatless; do sleep 1; done' &&
   docker exec <project>-old-db psql -U fiatless -d fiatless -c 'SELECT count(*) FROM withdrawals' &&
   docker rm -fv <project>-old-db &&
   dc rm -f db &&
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
| Every one | Its scanner has read the first 5 minutes of blocks after the recovery opened, and each transfer the restored database did not know is confirmed |
| Solana, XRPL | Also 183 blocks, or 21 ledgers, made after those minutes |
| EVM, with a payout still to send | The payout lane has seen that no send of the old database is pending. Keep `EVM_OUTBOUND_ENABLED` on |
| Bitcoin, with any payout or held payment to send, sent or not, or once its payout lane has read the mempool | The payout lane has seen the same in its node's mempool, at a block the scanner here has read too, and every transaction it saw there is in such a block. Keep `BITCOIN_OUTBOUND_ENABLED` on |
| EVM, with a pending treasury transaction ([TreasuryNonceDrift](../alerts/payouts.md#treasurynoncedrift)) | It landed, or the nodes dropped it |

A queued Tron, Solana or XRPL payout whose earlier send could still land holds the accept too, for minutes, until that
send expires.

Switch no chain family off and retire no network meanwhile. A network that holds an unfinished payout must run until its
scanner has caught up. If a recovery command runs for minutes, run
`ANALYZE chain_transactions, chain_events, chain_effects` as the schema owner, then the command again.

### A Bitcoin send still in the mempool {#bitcoin-mempool-reading}

A Bitcoin send never expires. The payout lane asks the node which transactions in its mempool spend the treasury's coins
or a held payment's, with `gettxspendingprevout` and `getmempoolinfo`: Bitcoin Core 24 or later, and both in the RPC
user's `rpcwhitelist` if it has one. It asks at every cycle while the recovery is open.

- **`recovery-accept` refuses right after a new block.** An answer counts only while the scanner here holds the node's
  newest block: a transaction that just left the mempool is in that block. Wait for the scanner and run it again.
- **Before the accept, look at the treasury address on an explorer** for an unconfirmed outgoing transaction, and wait
  for one until it confirms. A node that crashed, was replaced or keeps no mempool shows none, so nothing here waits for
  it. `recovery-status` prints the address.
- **`recovery-status` names a transaction.** The old database sent it, for a payout or a held payment this one may not hold. The accept
  waits until it confirms, also when the node shows it no more. If its network does not run here, run it until its scanner
  has read that block. One with a fee too low for today can wait two weeks, until the nodes drop it, and every network's
  payouts wait with it. When no node or explorer has it any more, run `recovery-begin` again: it starts the readings over.
- **The node does not answer.** The log says so with the node's error: fix or replace the node. One that just restarted
  is still loading its saved mempool, and its answers count once it has.
- **`recovery-status` names the treasury's history walk.** A running walk ends by itself. For a failed one, fix the cause
  the network's page in the console names, then press **Retry** there.

### A backup taken during a recovery {#backup-taken-during-a-recovery}

Every restore has a recovery of its own. When `recovery-begin`, or the api at its start, finds one open, it closes it and
opens a new one. Run twice by mistake, `recovery-begin` does the same.

- **What you see.** `recovery-begin` prints `Closed recovery` with its id and the time it was opened. In
  `recovery-status` the new one's reason ends with the same.
- **What stays.** The new recovery reaches back to the earlier point of the two, so status may list transfers from before
  this restore. A payout you ended with **This transaction paid it** stays ended if the backup holds that. On another
  database cluster the accept still waits for the old database's Bitcoin transactions the closed recovery had seen.
- **What you look up.** On the same cluster `recovery-begin` forgets those transactions and prints them. Look each up on an
  explorer, and do not accept while one is unconfirmed.
- **What starts again by itself.** The first 5 minutes of blocks on every scanner, and the payout lanes' checks.

Does `recovery-status` show a recovery that was open since before this restore? Then this restore has none yet: run
`recovery-begin`. The same holds after a failover while the api kept running. `recovery-accept` refuses until then
(`this recovery was opened on another cluster`), unless the database hides which cluster it is.

### A transfer paid a payout marked failed {#paid-failed-payout}

The accept refuses, and names the payout, its `external_id` and the transfer. The old database told the merchant that the
payout failed, but a transaction paid it: the customer may have got the money twice. Tell the merchant, then accept with
`-paid-failed-payout <payout id>`, once for each payout it names.

### Two equal payouts, one transfer {#two-equal-payouts}

Two payouts of the same amount to the same address both look like the one transfer. Ask the merchant which hash it has for
each, and press **This transaction paid it** on the one the transfer paid. The other, once approved, goes out by itself.

A payout requested after the accept waits for no such approval: it goes out as soon as the other is ended. If it asks for
the same debt again, end it first with **It was not paid**.

### The transfer paid another amount {#paid-by-hand}

Someone paid the payout by hand, with more than its amount, or on Bitcoin from other coins than the treasury's. **This
transaction paid it** refuses it. Tell the merchant first that it was paid, then press **Reject**.

### A payout that may still land {#payout-may-still-land}

On EVM and Bitcoin a signed payout stays as it is after the accept: its lane sends the same transaction again, so it pays
once. When another transaction took its nonce or its coins, end it as [a stuck payout](../alerts/payouts.md#stuck-payout).

### The old EVM nonces are lost {#old-evm-nonces-lost}

Look the treasury address up on an explorer that shows pending transactions too, and state the nonce of its last outgoing
one. If that one has not landed, the accept waits for it.

### Customer addresses after the accept {#restored-addresses}

The accept moves each seed's address counter on, but it does not know how many addresses were issued after the backup:

- **A `deposit address issued` line since the backup shows a higher index than `recovery-status` lists for that
  network.** [Raise the network's index](../security/custody.md#raise-the-deposit-index) to that one before the accept.
- **A wallet of your own on the same seed** looks for customer addresses only a little past the last one it found. Tell it
  to look further: `recovery-accept` prints the index they now start above.
- **A network of the lost database that first runs here after the accept** may start at the seed's first address.
  [Raise its index](../security/custody.md#raise-the-deposit-index) before its first customer.

After the accept, an old sweep that status listed is credited to the treasury by itself where the treasury is counted;
elsewhere press **Count** on Home. On EVM, [count each treasury asset](money-lanes.md#treasury) before you ever need a
restore: if one never was, **Count** can refuse with `negative_gap`, until you send the treasury more than the difference.

### Recoveries the api opens by itself {#recoveries-the-api-opens}

The api opens a recovery when it starts on another database cluster than before: a promoted standby, a move by dump and
restore, some major upgrades. If nothing was lost, the lists are empty but for the payouts not yet sent: accept, and
approve those. A snapshot of
the disk, a storage clone or a copied data directory looks like the same cluster, and opens none: there only
`recovery-begin` protects you.
