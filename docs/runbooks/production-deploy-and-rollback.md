# Production deploy and rollback runbook

This runbook covers the repository-owned half of a production-mode deployment:
what the composition guarantees, what an operator must supply, how a schema
change is applied and how it is reversed.

It does not describe a deployed system. No cloud, registry, identity provider,
secret manager or ingress controller has been selected for Fiatless,
so nothing here names one. Every one of those, plus image signature and
provenance verification, the mainnet canary, the rollback rehearsal and
two-person approval, is a **human-owned mainnet release gate** in
`docs/V1-DEFINITION-OF-DONE.md`. Following this runbook produces a running
mainnet-mode deployment; it does not produce an approved one. What the pilot
needs beyond it (nodes and their flags, the token listings, keys, backups and
the owner's open decisions) is in
[mainnet-launch-checklist.md](mainnet-launch-checklist.md).

## Files

| File | Role |
| --- | --- |
| `application/deploy/production/compose.yml` | Reference composition: topology, migration/rollback jobs, ordering |
| `application/deploy/production/production.env.reference` | The operator interface: every value you must supply, and its accepted shape |
| `application/deploy/production/fixture.env` | Fixture inputs that let the composition render offline in CI. Never deploy it |
| `scripts/release/verify-production-contract.sh` | Checks all of the above, offline, and fails when the contract is violated |

`compose.yml` is a *reference*. Compose, Kubernetes, Nomad or a systemd unit
set are all acceptable; what must survive translation is the contract below.

## What the composition guarantees

1. **Migration is a job, not a start-up side effect.** Two API replicas
   starting at once would otherwise race `migrate up`, and a failed migration
   would surface as a crash-looping API instead of a failed job with output.
   `api` and `admin` wait on `service_completed_successfully`.
2. **No image is built at deploy time.** Images arrive as digest-pinned
   *inputs*. The repository invents no digest and vouches for none.
3. **No value has a default.** Every input uses `${VAR:?...}`. A missing input
   fails `docker compose config --quiet` before anything starts. A default is how a
   test credential reaches production.
4. **Nothing is published off loopback.** Both services bind `127.0.0.1`, so
   they are unreachable without the operator's TLS terminator in front of the
   host. That is what makes "mainnet ingress is TLS" a property of this
   repository rather than a sentence in a document. No service shares the
   host's network, process or IPC namespace: `network_mode: host` would
   listen on every interface and drop the binding without a word.
5. **Both images run non-root and carry their own health check**, so a
   deployment that forgets to declare a probe still gets one. The composition
   cannot undo that: no service sets a `user`, `privileged`, `cap_add` or
   `security_opt`.
6. **`api` is restarted when it exits.** A chain left out at startup is
   composed again once its node answers, and only startup composes, so the
   process then exits with code 75 for the restart policy (below). A
   translation must keep a policy that restarts an exited process; 75 is
   non-zero, so restart-on-failure qualifies. A stop drains requests for up to
   15 s, then waits up to 12 s for running tasks, so `api` gets
   `stop_grace_period: 30s`; a translation must allow as long between SIGTERM
   and SIGKILL, or a payout or sweep claim a killed task held waits out its
   lease before anything retries it.
7. **No value is written into the composition.** As `docker compose config --quiet`
   reads it, every environment value and `env_file` path is one
   `${VAR:?message}` input; a service sets only `image`, `env_file`,
   `environment`, `ports`, `depends_on`, `restart`, `profiles`, `networks`,
   `secrets` and `stop_grace_period`, so none builds an image or sets an entrypoint, a health check
   or a start or stop hook; only `migrate` and `migrate-down` also take
   `volumes` and a command, made of `-path=/migrations`,
   `-database=${VAR:?message}`, `up` or `down` and `${VAR:?message}`; no
   config or secret carries inline content; and no URL in it carries a
   password. `application/deploy/production` holds only `compose.yml`,
   `fixture.env` and `production.env.reference`, and the last two hold only
   blank lines, comments and `KEY=value` lines. Every `*_URL` and
   `*_PROFILES_JSON` value in the reference is empty or a scheme and a
   `REPLACE-WITH-` host (the admin's `http://api:8080` hop apart), since a
   provider's URL often carries its key, and secret-shaped names are matched
   in any case. No file the contract reads holds a BIP39 seed phrase, in any
   spelling and comments included.

## What the operator supplies

Read `production.env.reference` top to bottom; it is the authoritative list.
In summary:

- **Three image digests** — `registry/repo@sha256:...` for the `api-runtime`,
  `admin-runtime` and migrate images you built and verified.
- **Two rendered environment files** — sections B and C of the reference,
  written by your secret manager at deploy time, mode `0400`, owned by the
  deploy identity. Their contents never enter this repository.
- **Three secrets directories** — `FIATLESS_API_SECRETS_DIR`,
  `FIATLESS_ADMIN_SECRETS_DIR` and `FIATLESS_MIGRATE_SECRETS_DIR`, mounted
  read-only at `/run/secrets/fiatless_api`, `fiatless_admin` and
  `fiatless_migrate`. A secret written there and named by its `NAME_FILE`
  setting stays out of `docker inspect`, which shows every environment value.
  Each may be empty.
- **A PostgreSQL 18 database**, the version CI and the testnet run (the
  migration job refuses an older one, see migration 149), with
  point-in-time recovery and the rest of what
  [backup-restore-and-pitr.md](backup-restore-and-pitr.md#requirements) asks.
  Fiatless ships no backup tooling. If a private CA signed its certificate, as
  on many managed services, put the CA bundle in each secrets directory and name
  it: `DATABASE_SSLROOTCERT` for the api, `sslrootcert=` in the console's and
  the migration job's URLs. Without it `verify-full` refuses the database.
  The console runs with JIT off: it asks for it when it connects (startup
  option `-c jit=off`), and its role carries it too (`ALTER ROLE
  fiatless_admin SET jit = off`, in the role set below), because a pooler can
  drop the option without a word. PgBouncer 1.25.2 in transaction mode ran the
  console's sessions with JIT on both with `ignore_startup_parameters =
  options` and with `track_extra_parameters = jit`. A pooler that refuses the
  option stops the console at start, naming it: once the role carries the
  setting, let the pooler ignore the option.
  Keep autovacuum on: the write, confirmation and incident paths plan on its
  statistics, so after provisioning thousands of deposit addresses at once run
  `ANALYZE wallets, wallet_meta, deposit_wallets`. PostgreSQL's default lock
  table (`max_locks_per_transaction` 64) holds what Fiatless takes; a lane
  failing with `out of shared memory` (SQLSTATE 53200) is
  [in runbook 5A](canonical-evm-runtime-provisioning.md#a-lane-failing-with-out-of-shared-memory).
  If the database runs as a service in the `api`'s own compose project, change
  that service in a deploy of its own, or stop the `api` first
  (`docker compose ... stop api`): an `up` that recreates a changed database
  stops it in the same second as the `api`, whose graceful stop then runs
  without its database and leaves its claims to wait out their leases.
- **A schema-owner DSN** for the migration job, with `sslmode=verify-full`.
  `docker inspect` shows the job's command, so write it with no password and
  keep the password in a `pgpass` file in the migrate secrets directory, as
  the reference shows.
- **Database roles** — create `fiatless_schema_owner`, `fiatless_runtime` and
  `fiatless_admin` before the first migration;
  `application/deploy/bootstrap-db-roles.sh` shows the exact role and grant set
  but is guarded to local/demo use. The API connects only as
  `fiatless_runtime`, AdminForth only as `fiatless_admin`, and migrations only
  as `fiatless_schema_owner`; the runtime cannot migrate and the migrator does
  not serve traffic. Give `fiatless_admin` JIT off on the role, as the script
  does: `ALTER ROLE fiatless_admin SET jit = off;` (once, as a role that may
  alter it; on an existing install too). It applies to sessions that start
  after it: behind a pooler, close the pooler's open server connections once
  (PgBouncer: `RECONNECT`), or they keep JIT on until their `server_lifetime`
  (an hour by default) ends.
- **A TLS terminator** in front of the two loopback ports.
- **A wallet seed phrase per network**, through the API environment file like
  every other secret, or a file in its secrets directory that
  `<NETWORK>_WALLET_MNEMONIC_FILE` names. The seed is held in the API process:
  anyone with access to the host or its environment can take that network's
  deposits and treasury, and
  the API logs one WARN per network at startup to say so. An external signer
  (MPC, HSM or a signing service) is planned.
  Generate each network's seed fresh and offline, and never reuse a test,
  development or nile2 seed, nor rebuild an install from an earlier one's: its
  new database issues the seed's first addresses again, and each address's
  earlier payments are read and announced to merchants as payments to the new
  customer. Store it as its lower-case words separated by
  single spaces, with nothing around them, and write any passphrase in
  printable ASCII: on mainnet, a seed in any other spelling, a public test
  phrase, or a passphrase the rule refuses (not in Unicode NFKD form, anything
  around it, or a character the
  [launch checklist](mainnet-launch-checklist.md#seeds) lists) leaves its
  network out, and `/readyz` names the setting. A mainnet dynamic EVM signer
  profile names its seed in a variable ending in `_MNEMONIC` and its
  passphrase in one ending in `_PASSPHRASE`, or every dynamic network is left
  out.

## Deploy

```sh
cd application/deploy/production

# Run every step from a clean shell: compose takes a variable your shell
# exports before --env-file, so a leftover FIATLESS_MIGRATIONS_DIR or image
# variable silently replaces the operator file's value. One way, which reads
# no profile and no ~/.bashrc (an interactive bash reads it and brings back
# what it exports):
#   env -i PATH="$PATH" HOME="$HOME" bash --noprofile --norc
# Add NAME="$NAME" before bash for each of DOCKER_HOST, DOCKER_CONTEXT,
# DOCKER_CONFIG, DOCKER_TLS_VERIFY, DOCKER_CERT_PATH and SSH_AUTH_SOCK you use.
# In that shell, env | grep -E '^(FIATLESS_|COMPOSE_)' must print nothing.

# 0. The contract must be intact before anything is deployed.
../../../scripts/release/verify-production-contract.sh

# 1. Check the render with the real inputs, never printing it whole: a full
#    render inlines every env_file value, the seed phrases included. The first
#    command fails loudly on any missing value and prints nothing else; the
#    other two print only the images and the directory mounted at
#    /migrations: check they are the ones you mean to deploy.
docker compose --env-file /path/to/operator.env -f compose.yml config --quiet
docker compose --env-file /path/to/operator.env -f compose.yml config --images
docker compose --env-file /path/to/operator.env -f compose.yml config --format json |
  jq -r '.services.migrate.volumes[].source'

# 2. Prove the migration set matches the images you are about to run, in the
#    directory step 1 shows mounted at /migrations. The manifest is the same
#    file CI freezes; a mismatch here means the migrations directory you
#    mounted is not the one the images were built from.
( cd /path/to/migrations && sha256sum -c CHECKSUMS.txt )

# 3. Note the recovery point BEFORE the schema changes: the time now, inside
#    your point-in-time recovery window, or an on-demand snapshot from your
#    database service. It is the state to recover to if step 4 goes wrong
#    (see the backup runbook). Whichever you restore, declare it with
#    recovery-begin before the api starts: a snapshot keeps the cluster's
#    identity, so the api opens no recovery for it by itself.

# 4. Apply the schema change as a job and read its output.
docker compose --env-file /path/to/operator.env -f compose.yml up migrate

# 5. Start the applications. They will not start if step 4 did not succeed.
docker compose --env-file /path/to/operator.env -f compose.yml up -d api admin
```

`/readyz` is the deployment's acceptance signal, not `/livez`: it answers for
schema currency and lane availability, not merely for a listening socket. The
`api` image's health check calls it, so `docker compose up --wait`, and
anything else that waits for a healthy container, fails while `/readyz`
answers `degraded`. One cause is a new environment that dropped a network the
database scanned before ([A network nothing runs](#a-network-nothing-runs)).
Read the `/readyz` body: it names the check that failed and the next step.

Page on `/readyz`, but route merchant traffic on `/livez`, never on `/readyz`
or the container's health status. One network's lane waiting on its node takes
`/readyz` to 503 on every replica while the API still serves every merchant
call: a block its node cannot trace does so from its third failed try, at the
earliest about 70 s after the first ("A block its node cannot trace" in
[canonical-evm-runtime-provisioning.md](canonical-evm-runtime-provisioning.md)).
A proxy that routes on readiness drops the whole API for it.

Upgrading from a release before migration 101
(`101_a_lag_inside_the_confirmation_depth_is_healthy`), stop every old `api`
replica before the first new one starts: the two releases must not run
together. The same holds in reverse: rolling back to an image from before
migration 101, stop every replica of the newer release before an older one
starts. The reference composition runs one `api`, which step 5 stops before it
starts the new one; a rolling update of several replicas overlaps them. In an
overlap an old replica's scanner fences a reorg without waiting for a new
replica's money lanes, and its rewind then stamps a time before their writes:
a reorg in that window can halt the network's scanner with
`reorg_projection_failed`, its error saying a time `cannot move backwards`, and
the network then credits and sends nothing until the halt is cleared. Once only
one of the two releases runs, clear it as
[halted-chain-recovery.md](halted-chain-recovery.md) describes; the next step
rewinds again.

Migration 112 (`112_a_write_to_many_addresses_holds_one_naming_lock_per_asset`)
changes, inside the database, the key a payment's write and an operator's
decision lock while the decision requests an asset at an address. Every image
reads the key from the database, so replicas of the release before it and of
this one lock alike and may overlap. The job first waits for the writes and the
unrequested-arrival and deposit-gap decisions in flight, which hold the old key,
and holds new ones until it commits: a scanner or a decision may wait a few
seconds. Should the job lose such a wait as a deadlock's victim (`deadlock
detected`, SQLSTATE 40P01), nothing of it applied: it runs in one transaction.
Only the stream is wrong, `112` and dirty: set it back to `111` as
[A refused rollback](#a-refused-rollback) shows (`force 111`) and run the job
again.

Upgrading from a release before migration 116
(`116_a_coinbase_coin_waits_until_it_matures`) in a rolling update, an old
`api` replica still running after the migration records every Bitcoin coin it
ingests as not paid by a coinbase. A consolidation or payout may then try such
a coin before the node spends it, and the node refuses that send until the coin
is 100 blocks deep. Once only the new release runs, an operator with database
access marks them; run again, it changes nothing:

```sql
UPDATE bitcoin_utxos AS coin SET coinbase = true
  FROM chain_transactions AS creator
 WHERE creator.id = coin.chain_transaction_id AND creator.fee IS NULL AND NOT coin.coinbase;
```

Upgrading from a release before migration 121
(`121_a_bitcoin_payout_another_transaction_paid_ends_confirmed`) with Bitcoin
payouts or consolidation on, stop every old `api` replica before the first new
one starts, and the same rolling back to such a release. An old replica sends
again a payout's send that outlived its worker's lease under that send's own
attempt (a release before migration 113 does so for a consolidation's send
too), so a slow worker's refusal can be recorded over bytes a node took, and a
consolidation whose every send then reads refused gives back coins a version of
it can still spend. The reference composition runs one `api`, which step 5
stops before it starts the new one; a rolling update of several replicas
overlaps them.

Migration 123 (`123_the_late_work_queue_checks_its_transaction_by_key`)
replaces the late work queue's foreign key, and dropping a foreign key locks
the table it references too. The job takes `chain_transactions` and
`late_work_transactions` exclusively, both at once or neither, retrying for up
to 30 seconds while the running `api` uses them, and holds them until it
commits, under half a second with 100,000 transactions queued: scanners,
confirmations and the console wait that long. A job that
found them in use for the whole 30 seconds exits 1 printing `error: migration
failed: chain_transactions or late_work_transactions stayed in use for 30 s`,
then the whole file (the job prints a refusal's message, never its SQLSTATE or
hint), and applied nothing: it runs in one transaction. Only the stream is
wrong, `123` and dirty:
stop the `api` (`docker compose --env-file /path/to/operator.env -f
compose.yml stop api`), set the stream back to `122` as
[A refused rollback](#a-refused-rollback) shows (`force 122`), run step 4
again, then step 5.

Migration 125 (`125_the_own_spend_verdict_is_stored_at_confirmation`) stores,
for every confirmed transaction, whether one of the install's own wallets sent
each asset it moves, and the worker stores it again each time it confirms a
transaction. The console's payment pages and the merchant API's transaction
reads look that answer up instead of reading the payment's transfers, and the
console's movement and balance views are replaced so each wallet's movements
are read by index. The job judges every confirmed transaction once from its
transfers: 100,021 transactions holding 1.2 million transfers took 12 to 17 s
on a test server. A replica of the release before keeps writing meanwhile;
only readers of the four views wait, from the job's last statements, which
replace them, until it commits. An `api` replica of an earlier release still
running after it stores nothing: a payment it confirms is listed correctly but
slowly (each row asks its transfers again), and a late transfer it confirms
leaves the payment's stored answer as it was. Once only the new release runs,
run the migration's `WITH judged AS` insert, the statement after its `GRANT`,
again as `fiatless_schema_owner`: it stores what the old replicas confirmed
and corrects what they left behind. Run again, it changes nothing.

Migration 126 (`126_each_ledger_account_keeps_its_posted_balance`) sums every
ledger account's postings and builds indexes on the events and the Bitcoin
coins, in one transaction. Until it commits, ledger postings wait from its
start, event writes from the events' index on, and every read or write of
Bitcoin coins from the coins' index on: about half a second per million rows
of each on a test host. Replicas of the release before it and of this one may
overlap. Should the job lose such a wait as a deadlock's victim (`deadlock
detected`, SQLSTATE 40P01), nothing of it applied: it runs in one transaction.
Only the stream is wrong, `126` and dirty: set it back to `125` as
[A refused rollback](#a-refused-rollback) shows (`force 125`) and run the job
again.

Migration 132 (`132_each_webhook_endpoint_claims_its_own_due_deliveries`)
builds an index on the webhook deliveries and then drops the one it replaces,
in one transaction. Until it commits, webhook delivery writes wait from its
start, and every read of the deliveries from the drop on. Replicas of the
release before it and of this one may overlap. A replay request (`POST
/api/v1/webhook-deliveries/{id}/replay`) or a delivery write in flight can
make the job a deadlock's victim (`deadlock detected`, SQLSTATE 40P01); then
nothing of it applied: it runs in one transaction. Only the stream is wrong,
`132` and dirty: set it back to `131` as
[A refused rollback](#a-refused-rollback) shows (`force 131`) and run the job
again.

Migrations 134 (`134_a_payout_keeps_its_last_attempt_while_a_recovery_is_open`)
and 135 (`135_a_tron_payout_over_its_fee_limit_spends_no_attempt`) each replace
one trigger function and lock nothing beyond reads, so replicas of the release
before them and of this one may overlap. In the overlap, while a recovery is
open, an older replica's exits that fail a payout on its spent attempts are
refused (SQLSTATE 55000, `keeps its last attempt while a point-in-time recovery
is open`): its recovery tasks fail each cycle until it is replaced, and no money
moves. An older replica's Tron lane signs the fixed
`TRON_OUTBOUND_FEE_LIMIT_SUN` for every TRC-20 payout: at an energy price above
what that covers, a payout to a new holder runs out of energy and burns its
whole fee limit. Where Tron TRC-20 payouts run, stop every old replica before
the first new one starts.

Migration 136
(`136_a_detected_payment_gives_way_to_its_outcome_and_a_stranded_delivery_dead_letters`)
adds the endpoints' `transaction_detected` column, swaps two checks on the
webhook deliveries, builds an index on them and dead-letters the deliveries an
older build left at their last attempt, in one transaction. Until it commits,
every read and write of the webhook endpoints waits from its first statement,
and every read and write of the deliveries from the check swap, which validates
both checks over every delivery under that lock: about 160 ms per million
deliveries on a test host, 974 ms in all at 6 million. It sets no
`lock_timeout`, so it first waits out every transaction that reads the
deliveries, and all webhook work queues behind it meanwhile. Stop the `api`
before step 4 (`docker compose --env-file /path/to/operator.env -f compose.yml
stop api`), then run steps 4 and 5; the console reads no webhook table. Beside a new
replica, an older one's webhook lane delivers `transaction.detected` to every
endpoint, the opted-out ones too, lets no outcome supersede it, and leaves a
delivery whose lease expired on its last attempt pending; the new lane
dead-letters that one.

Migration 137
(`137_final_webhook_deliveries_are_counted_as_they_end_and_expire_after_the_replay_window`)
creates `webhook_delivery_totals` and the trigger that counts a delivery as it
ends `failed` or `superseded`, seeds the totals with one count over the
deliveries, builds `idx_webhook_deliveries_ended` over every ended delivery and
`idx_webhook_deliveries_replayed_from` (plain builds, not `CONCURRENTLY`),
lets `protect_webhook_delivery()` admit a delete only of a delivery that ended
more than 30 days ago, and grants `fiatless_runtime` DELETE on the deliveries,
in one transaction. From its first statement until it commits it holds SHARE
ROW EXCLUSIVE on `webhook_deliveries`: every delivery write waits, reads do
not. It sets no `lock_timeout`, so it first waits out every transaction that
writes deliveries. On a test server it took 534 ms at 1,001,000 deliveries,
the ended index 280 ms of it, and 1.14 s at 5,000,000. Stop the `api` before
step 4 (`docker compose --env-file /path/to/operator.env -f compose.yml stop
api`), then run steps 4 and 5: step 4 runs the job beside a running `api`. From
the first run after it, each run of the webhook lane deletes up to 1,000
deliveries that ended more than 30 days ago, oldest first, and keeps one that a
replay still names: 70 to 321 ms a batch at a million on that server. An older
replica never deletes, and the totals still count what it ends, because the
trigger is in the database.

Migration 138 (`138_custody_and_the_treasury_count_keep_running_totals`) sums,
from the history, every address's custody, every treasury's ledger count and
the week's deposits no sweep has handled. It installs the triggers that keep
them from then on, all in one transaction. From its start until it commits,
every write to the chain transactions, events and effects, the postings, the
deposit gap incidents, the wallets' meta, the runtime identities, the deposit
wallets, the sweep policies and the sweep items and legs waits: the scanners,
confirmations, payouts, sweeps and the console's doors. Reads go on. On test
servers the sums took about 30 s per 1,000,000 postings, a few seconds per
1,000,000 effects, and 20 s to two minutes per 1,000,000 deposit credits of
the past week; the writes wait that long, about five minutes at 10,000,000
postings. Count those rows before the job. Stop the `api` before step 4
(`docker compose --env-file /path/to/operator.env -f compose.yml stop api`),
then run steps 4 and 5, so nothing queues behind it. A write in flight
can make the job a deadlock's victim (`deadlock detected`, SQLSTATE 40P01).
Then nothing of it applied: it runs in one transaction. Only the stream is
wrong, `138` and dirty: set it back to `137` as
[A refused rollback](#a-refused-rollback) shows (`force 137`) and run the job
again. After it, `docs/runbooks/lane-backlog-alerts.md` (**A custody evaluation
run cut by its deadline**, **DepositsNotSwept**) lists the checks that compare
the totals with the history, and their repairs.

Migration 139 (`139_a_payouts_broadcast_attempts_are_found_by_index`) builds
an index on the payouts' broadcast attempts without blocking their writes
(`CREATE INDEX CONCURRENTLY`, one statement outside any transaction). It
finishes only after every transaction older than it has ended, so a
long-running transaction holds the job. A job that fails or is stopped while
it builds leaves the stream at `139` and dirty: repair it as
[A stopped index build](#a-stopped-index-build) says, for
`idx_outbound_broadcast_attempts_withdrawal` and `force 138`.

Migration 140 (`140_the_shared_spend_rule_names_the_legacy_evm_networks`)
replaces `canonical_checkpoint_admits_spend` with the same rule, its EVM arm
moved into `evm_network_predates_identities`, and locks nothing beyond reads:
replicas of the release before it and of this one may overlap.

Migration 141 (`141_a_payouts_announcement_waits_in_the_late_work_queue`)
makes a payout's late `transaction.confirmed` late work: a payout's status
change and a role given to a transaction queue the transaction, and the
confirmation lanes stop reading every payout of their network on each idle
run. It adds the two triggers and queues, once, each confirmed payout
transaction the release before would still announce, in one transaction. From
its start until it commits, payout status changes and the writes that give a
transaction a role wait (the payout lanes, the scanners naming a payment to a
customer, confirmations, the console's payout doors); reads go on. On a test
server the queueing read 1,000,000 settled payouts of one network in 18 to 27 s
on statistics taken before them, 11 s on fresh ones. Replicas of the release
before it and of this one may overlap: an older replica still reads every
payout to announce one, and its writes queue like this one's.

Migration 142 (`142_a_payouts_signed_transaction_is_found_by_its_hash`)
builds an index of the payouts' signed transactions by hash without blocking
their writes (`CREATE INDEX CONCURRENTLY`, one statement outside any
transaction): the confirmation lanes find a transaction's payout by its hash
alone, where by network and hash, statistics from a young network read every
payout of the network for each transaction. It finishes only after every
transaction older than it has ended, so a long-running transaction holds the
job. A job that fails or is stopped while it builds leaves the stream at `142`
and dirty: repair it as [A stopped index build](#a-stopped-index-build) says,
for `idx_signed_transaction_intents_tx_hash` and `force 141`.

Migration 143 (`143_the_console_and_the_custody_evaluation_read_kept_rows_by_key`)
sums every wallet's movements per asset and transaction from the history into
`wallet_movements`, lists the payouts and consolidations that landed and are not
yet settled or linked, installs the triggers that keep both from then on, and
replaces the console's `wallet_transactions` and `customer_payments` views to
read them, all in one transaction. From its start until it commits, every write
to the chain transactions, events and effects, the postings, the payouts' and
consolidations' signed transactions and links, the wallets, their meta and the
runtime identities waits: the scanners, confirmations, payouts, sweeps and
allocations. Reads go on. It takes about as long as reading every effect at an
address of ours once: on a test server about 20 s per 1,000,000 of them
(measured at 230,000), and under a second per 1,000,000 signed payouts (0.7 s
measured at 1,000,002); the writes wait that long. Count the effects before the job:
`SELECT count(*) FROM chain_effects WHERE wallet_id IS NOT NULL;` is a lower
bound. Stop the `api` before step 4 (`docker compose --env-file
/path/to/operator.env -f compose.yml stop api`), then run steps 4 and 5. A write
in flight can make the job a deadlock's victim (`deadlock detected`, SQLSTATE
40P01); then nothing of it applied: only the stream is wrong, `143` and dirty:
set it back to `142` as [A refused rollback](#a-refused-rollback) shows
(`force 142`) and run the job again. Old binaries keep working on the new
schema, because they read the history. After it,
`docs/runbooks/lane-backlog-alerts.md` (**A custody evaluation run cut by its
deadline**) lists the checks that compare the kept rows with the history, and
their repair.

Migration 144
(`144_a_held_token_is_one_row_and_a_draining_session_lets_the_next_open`)
creates `outbound_fee_limit_holds`, where a Tron token whose payouts need a
fee limit above what may be signed waits as one row instead of a write to
each payout, rebuilds `uq_evm_sweep_sessions_active_asset` over queued and
planning sessions only, so a session still draining lets the next one of its
asset open, and adds `idx_evm_sweep_sessions_draining`, in one transaction.
The new table's foreign keys take SHARE ROW EXCLUSIVE on `blockchains` and
`chain_assets` (adding a network or listing a token waits), and from the index
rebuild until it commits it holds ACCESS EXCLUSIVE on `evm_sweep_sessions`:
every sweep stage and the console's sweep panel wait. That table holds one row
per sweep session, so this lasts milliseconds. Replicas of the release before
it and of this one may overlap: an older replica opens no sweep session while
one of its asset is open, plans a following session a newer one opened by
skipping as `address_lane_busy` each wallet an earlier session still drains,
and holds a Tron token over its fee limit by writing each payout, as before,
leaving the hold row to lapse 10 minutes after its last write.

Migrations 145
(`145_a_solana_send_is_absent_only_once_the_block_past_its_expiry_is_read`) and
146 (`146_a_solana_send_is_absent_only_below_the_deepest_rewind_the_scanner_follows`)
replace one function, `solana_signed_send_is_provably_absent`, and lock nothing
else: a Solana payout's send is proven absent once the scanner has read the
block one past its expiry, with 32 blocks above it, the deepest rewind the
Solana scanner follows, so a dropped payout is signed again or failed about 33
blocks (13 s on mainnet) later than before. The new image refuses a
`SOLANA_CANONICAL_MAX_REORG_DEPTH` above 32. Where Solana payouts or sweeps
run, stop every older `api` replica before the first new one starts: an older
replica signs under the blockhash and expiry its node names, which this release
no longer believes, and its scanner stores whatever block height the node gives.
A payout an older release signed keeps the expiry its node named, which equals
the one this release derives (the blockhash's block height plus 150) unless the
node lied; if you doubt the node, let every Solana payout in `signing` or
`broadcast` settle before you upgrade. Every earlier release refused Solana
payouts and sweeps on mainnet, so no mainnet payout carries an older expiry.

Migration 147 (`147_payout_sends_wait_while_an_operator_holds_them`) creates
`payout_send_holds`, the one row behind `hold-payout-sends`
([Holding payout sends](backup-restore-and-pitr.md#holding-payout-sends-for-a-planned-backup)).
Its foreign key takes SHARE ROW EXCLUSIVE on `audit_events` for the
milliseconds the job runs: audited writes wait that long. Replicas of the
release before it and of this one may overlap, but an older replica's payout
lanes do not read the hold: hold payout sends only once every replica runs
this release.

Migration 148 (`148_an_idempotency_key_is_unique_per_call`) rebuilds
`uq_idempotency_keys_key` over the key and its call, so `createWallet` and
`createWithdrawal` keep separate keys, in one statement. Until it commits,
wallet and payout creation wait: on a test server 1.2 s at 2,000,000 keys (on
disk) and 0.3 s at 400,000 (in memory); `SELECT count(*) FROM
idempotency_keys;` gives the count. It sets no `lock_timeout`, so it first
waits out every open transaction on the keys. A job stopped before it commits
applies nothing: only the stream is wrong, `148` and dirty: set it back to
`147` as [A refused rollback](#a-refused-rollback) shows (`force 147`) and run
the job again. Replicas of the release before it and of this one may overlap,
and an older image does the same after an image rollback: it can answer `409`
`idempotency_key_conflict`, or fail the call, when the other call holds the
same key text. Nothing is created twice: a claim commits with what it created.

Migration 149 (`149_a_payouts_status_change_and_a_customers_payments_read_by_key`)
replaces `queue_late_work_of_payout`, the trigger function migration 141 runs on
each payout status change, with one that finds the payout's transactions by
hash alone and checks the network after: by network and hash, statistics taken
while the transactions table held a row or two read the network's
transactions up to the payout's, all of them for one not yet landed. It also
replaces the `customer_payments` view with one whose settled payments read each
customer's request of the asset by key: joined, statistics on the movements,
the requests or the assets alone, as autovacuum's first analyze after a restore
leaves them, read every request of the asset once per movement, and the
console's payments search ran past its 60 s at 400,000 movements. It holds a
lock on the function and the view for milliseconds; a payout status change or
a console read in flight finishes first. Replicas of the release before it and
of this one may overlap: the trigger and the view are the database's, and both
releases read the same queue and the same columns.

It refuses a server older than PostgreSQL 18 before it changes anything:
`this migration needs PostgreSQL 18 or newer, got <version>` (SQLSTATE
`0A000`). Its trigger and migration 143's landing triggers find a transaction
or a sweep's signed transaction by hash alone through an index that leads with
the network, which only PostgreSQL 18 reads by the hash (a skip scan): on
PostgreSQL 17 each probe read the whole index, 7.1 s for a block of 300
transactions at 1,000,000 sweep transactions (2026-11-17). Only the stream is
wrong, `149` and dirty, and every replica's `/readyz` answers 503 until it is
set back: set it back to `148` as
[A refused rollback](#a-refused-rollback) shows (`force 148`), and the release
before this one runs on as it did. Upgrade the database server to PostgreSQL
18, then run the job again.

Migration 150 (`150_the_console_reads_a_held_tokens_hold`) grants the console's
role SELECT on `outbound_fee_limit_holds`, so the Payouts page says why a held
Tron token's other queued payouts wait. It changes no data and waits on no lane.
A console of this release on a database before it lists payouts as before,
without that line, and logs `held payout read failed`.

The same release prices a Tron sweep's token leg as a payout of the token is
priced (**PayoutsOverTheFeeLimit** in
[lane-backlog-alerts.md](lane-backlog-alerts.md)). For a token below the
chain's highest energy factor that is up to a 64th more than a plan of the
release before it holds. A token sweep whose gas top-up went out before the
update and whose token leg is not signed yet can then find its leg above its
plan's ceiling: it waits unsigned, as a token leg behind its top-up waits out a
fee above its ceiling (logged at `INFO` as "a sweep's token leg waits
unsigned"), until its 20 claims are spent, about 40 minutes, and ends as
`preparation_attempts_exhausted`; the next session plans the wallet again,
counting the TRX the top-up left. Replicas of both releases may overlap: each
checks a leg the other planned by its own figure, so the leg re-plans or waits
the same way. Nothing is signed above its plan's ceiling or sent twice.

While a point-in-time recovery is open, finish a rolling update before you fail
a restored payout or accept the recovery, and run `fail-payout` and every
`recovery-` command with the new image: their checks are the image's, not the
schema's. The console's Fail reaches whichever `api` replica answers. An `api` replica of a release before migration 137 fails a
restored payout without asking whether the recovery shows it unpaid, so one the
old database paid after the point is failed and its amount handed back. One of
the release before this one fails it while the EVM payout lane sees a treasury
transaction of the old database still pending (`TreasuryNonceDrift`), and its
`recovery-accept` passes while a network whose chain family is off holds a
payout its scanner has not read past
([Recovering after a restore](backup-restore-and-pitr.md#recovering-after-a-restore)).
One from before migration 147 accepts the recovery while that lane sees such a
transaction pending on a network where no restored payout waits, which may be
the old database's send of a payout requested after the point, on Solana
once 5 minutes of block time have passed, whatever the cluster's height, and
on Tron while a sweep leg the old database signed may still land.

A chain or network whose node could not answer at startup — DNS not ready yet
after a reboot, a node still starting, bitcoind's error -28 while it loads its
block index — is left out, and `/readyz` answers `degraded`: its `chains` check
names it, why, and the next composition attempt. The process composes it again
on a fresh copy that runs nothing and is closed after the attempt, 15 seconds
after it starts and then backing off to every 5 minutes, while the chains it did
compose keep running. Startup and every attempt give up on a node that accepts
and stops answering, and hold back no other chain or network: each node read a
network makes while it composes waits at most 30 seconds (Bitcoin's read of its
node's capabilities up to 2 minutes), so at boot such a node delays startup by
about that long for each read it holds, then its network is left out, naming
the read that timed out, and retried, while the other networks of its chain
compose without it. A network provisioned before, so that its scanner has a
checkpoint, is the exception: on every chain but Bitcoin its last block read is
of the block that scanner stopped at, so a node that stops answering only there
is composed after the 30 seconds, not left out. Tron then asks the node for its
`vm.supportConstant` too, so a silent Tron node delays it 30 seconds more and
its `chains` check names the flag unconfirmed. Its lanes then fail
every cycle until the node answers, as they would had it stopped while the
process ran: `LaneFailingEveryCycle` pages, and `ScannerStreamStalled` if it
stays silent. A whole chain's composition is bounded at 5 minutes. Once an
attempt composes what was left out, the log says
`Exiting for a restart: a chain left out at startup
composes now; restarting so startup composes it: <chain>`, the process exits
with code 75, and the restart composes it with the others. A node that answers
only now and then can cause one such restart per answer, each named in the log.
A cause that never clears by itself — a wrong URL, a node on another network, a
missing key — keeps the replica `degraded`, pages through `ReplicaNotReady` and
never restarts the process: fix it and recreate the `api` with `docker compose
--env-file /path/to/operator.env -f compose.yml up -d --force-recreate api`. A
fix to the api's own environment always needs a new container, since every
attempt reads the environment the process started with. Only
`--force-recreate` applies every kind of change: a `restart` keeps the old
environment file's values, and a plain `up -d` sees no change when only a
`NAME_FILE` secret file changed, answers `Running` and keeps the old value.

Read the `admin` start log too. Each start creates a missing seeded role
(`merchant`, `observer`, `operator`) with its seed grants and fills version 19's
untouched placeholders; nothing else. `Could not seed the <role> role: it was
created in the Roles editor` means somebody re-created that role in the console
carrying the placeholder description, the plant the console and the database now
refuse. It grants nothing and is reported on every start until you act: find its
`admin_console.admin_roles.create` row in the audit log and every account that
holds the role, deal with them, then open the role under Roles and save it. The
save retires the description and is audited. Deleting a seeded role under Roles
needs every grant the next start would give it back.

### A network nothing runs

`/readyz` answers `degraded` when the database holds a scanner checkpoint
(`chain_sync_checkpoints`) for a network of an active chain family, and this
process neither runs that network nor reports it as left out. The `chains`
check names each such network with its `blockchains.id`:

```
scanned before but not run here, so their deposits are not being watched -- Bitcoin SIGNET (3a6a1d9d-e8ec-4808-a296-d6be30c8fdd3); configure each and recreate the api with the new environment, or retire it -- see docs/runbooks/production-deploy-and-rollback.md#a-network-nothing-runs
```

A network that ran here once leaves a checkpoint. If its settings are later
lost, the process starts without that network and reports no error. Examples
are a restore without its secrets, or an environment file without the
network's mnemonic or node URL. Its deposit addresses are then not watched,
but customers can still send to them. Once the network runs again, the
scanner resumes from the checkpoint. Nothing is lost while the node still
serves those blocks.

Do one of the following for each named network.

1. **Configure it.** Restore the network's settings and recreate the `api`
   (`docker compose --env-file /path/to/operator.env -f compose.yml up -d
   --force-recreate api`; a `restart` or a plain `up -d` can keep the old
   value). The check
   clears once the process runs the network. If the network still cannot
   compose, the check instead names it as left out, with the reason.
2. **Retire it** if the deployment no longer runs this network on purpose, and
   never while a point-in-time recovery is open (`recovery-status`): a payout
   there not yet final keeps it open until the network's scanner catches up.
   First confirm that nothing still scans it: its checkpoint's
   `last_successful_scan_at` must have stopped advancing. Then an operator with
   database access takes the network's chain family out of service. This is
   the same switch the dynamic-EVM [Undo](adding-an-evm-chain-from-the-console.md#undo)
   uses:

   ```psql
   \set ON_ERROR_STOP on
   \set blockchain_id '<the id /readyz names>'
   BEGIN;
   UPDATE chains SET is_active = false, updated_at = CURRENT_TIMESTAMP
    WHERE is_active AND id = (SELECT chain_id FROM blockchains WHERE id = :'blockchain_id');
   ```

   Type `COMMIT;` only if psql printed `UPDATE 1`; otherwise type `ROLLBACK;`.
   `/readyz` stops naming the network on its next answer; no restart is
   needed. Record the change in your change ticket, because this step writes
   no `audit_events` row.

   Know what retiring does:
   - It switches off the whole family. A built-in family holds both its
     mainnet and its testnet network, although one deployment runs only one
     of them.
   - Payouts, sweeping, `/networks` and new deposit addresses skip an
     inactive family.
   - The checkpoint stays, and `ScannerStreamStalled` still reads every
     checkpoint, so silence that alert for the network's `network_id`.
   - A start that runs the family again sets it active again. A dynamic EVM
     network stays retired until you set `is_active` back to `true`.

### A stopped index build

Stopping a `migrate` job while it runs `CREATE INDEX CONCURRENTLY` (migrations
139 and 142) does not stop the build: the database goes on with it, waiting
for every transaction older than it, and can then finish it and leave the
index valid. A `DROP INDEX CONCURRENTLY` waits for those same transactions,
and for the build. So end them first, with a role that may signal other
sessions (`pg_signal_backend`, such as your database's administrator; the
schema owner may signal only its own):

1. List the transactions older than the job, the build itself among them. A
   dump in progress holds one for as long as it runs:

   ```sql
   SELECT pid, usename, state, now() - xact_start AS open_for, left(query, 60) AS query
     FROM pg_stat_activity
    WHERE datname = current_database() AND xact_start < now() - interval '10 seconds'
    ORDER BY xact_start;
   ```

2. End each one that should not be there with `SELECT
   pg_terminate_backend(<pid>)`, and the build, if it is still listed
   (`CREATE INDEX CONCURRENTLY ...`), with `SELECT pg_cancel_backend(<pid>)`.
3. As the schema owner, drop the index whether or not it ended valid:
   `DROP INDEX CONCURRENTLY IF EXISTS public.<index>;`.
4. Set the stream back to the version before (`force 138` for 139, `force 141`
   for 142) as [A refused rollback](#a-refused-rollback) shows, and run the
   deploy's step 4, the `migrate` job, again. Unlike
   [a migration that failed halfway](#if-a-migration-failed-halfway), forcing
   it back is safe here: the job's file holds that one statement, so with its
   index dropped it applied nothing.

## Rollback

Rollback has two independent halves, and they are reversed in the opposite
order from the deploy.

### Application rollback — always available

Re-render with the previous image digests and restart. Nothing else changes.
This is the rollback you want, and it is why digests are inputs.

```sh
FIATLESS_API_IMAGE=<previous digest> FIATLESS_ADMIN_IMAGE=<previous digest> \
  docker compose --env-file /path/to/operator.env -f compose.yml up -d api admin
```

Keep the previous digests written down before you deploy. A rollback that
starts with "which image were we running?" has already lost its window.

An image older than the schema keeps running but answers `/readyz` 503,
`database schema is at version <N>, ahead of the version <M> this binary
expects`, for as long as it runs. Start it without `--wait`, which would wait
for a health that never comes, and expect `ReplicaNotReady`; anything that
routes traffic on `/readyz` takes it out of rotation, which is why traffic
routes on `/livez` (see Deploy).

Rolling back to an image from before migration 101, stop every replica of the
newer release before an older one starts (see the migration-101 note under
Deploy); the command above does so for the reference composition's one `api`.

Do not roll back to an image from before migration 106 while a recovery is
open, or after the database's cluster changed (a restore, a failover, a move):
that image has no recovery commands, and migration 106's trigger refuses every
payout, sweep and deposit-address claim it makes (SQLSTATE 55000), which its
lanes count as failures. Roll forward, or run the recovery commands with this
release's image
([Recovering after a restore](backup-restore-and-pitr.md#recovering-after-a-restore)).

An image from before migration 112 reads the per-asset naming key from the
database, as this one does, but its confirmation lane locks each wallet a
payment pays: a payment to more than about 14,000 customer addresses then fills
PostgreSQL's lock table again
([out of shared memory](canonical-evm-runtime-provisioning.md#a-lane-failing-with-out-of-shared-memory)).

An image from before migration 134, while a recovery is open, has its exits
that fail a payout on its spent attempts refused (SQLSTATE 55000): its recovery
tasks fail every cycle until you roll forward. No money moves.

Do not roll back across migration 137, or this release, while a recovery is
open. An image from before migration 137 lets `fail-payout`, from the command
line or the console, fail a restored payout without asking whether the
recovery shows it unpaid. One from before this release lets it fail one while
an EVM treasury transaction of the old database is still pending, and its
`recovery-accept` leaves out the scanners of a chain family that is off. Roll
forward, or run the recovery's commands, `fail-payout` among them, with this
release's image, and until then fail no restored payout from the console
([Recovering after a restore](backup-restore-and-pitr.md#recovering-after-a-restore),
step 2).

An image from before migration 135 signs the fixed `TRON_OUTBOUND_FEE_LIMIT_SUN`
for every TRC-20 payout again: at an energy price above what that covers, a
payout to a new holder runs out of energy and burns its whole fee limit. Before
rolling back across 135 where Tron TRC-20 payouts run, either raise
`TRON_OUTBOUND_FEE_LIMIT_SUN` to what a new holder burns at today's price (the
`fee_limit_sun` the lane logged, or for mainnet USDT 132,499 energy times
`getEnergyFee`) and `TRON_OUTBOUND_MAX_FEE_SUN` to at least that plus 400000, or
keep Tron TRC-20 payouts off until you roll forward.

An image from before migration 136 writes no `transaction.detected`, delivers
any it finds to every endpoint, the opted-out ones too, lets no outcome
supersede one, and leaves a delivery whose lease expired on its last attempt
pending, where nothing claims it until a roll forward dead-letters it.

An image from before migration 137 never deletes a delivery, and its
`fiatless_webhook_deliveries` counts every delivery in the table again,
`delivered` included. The totals table keeps counting what any image ends.

An image from before migration 138 reads custody, the treasury count and the
unswept deposits from the history again: correct, as before, and as slow as
before at scale. The triggers keep the totals while it runs, for the roll
forward.

An image from before this release's `evm-untraceable-pass -blocks` reads only
the first block's pass of a run. After a rollback inside a passed run, the
scanner waits again at the run's next block: pass it with the older door, one
block at a time.

An image from before migration 141 announces a payout's late
`transaction.confirmed` by reading every payout of its network on each idle
run, as before and at that cost; its payout and role writes still queue late
work through the triggers, for the roll forward. One from before migration 143
reads the console's views, which keep their columns, and its custody
evaluation reads the history again: correct, and as slow as before at scale.
One from before migration 144 holds a Tron token over its fee limit by writing
each payout and opens no sweep session while one of its asset is open. One
from before migration 141 also reads the EVM untraceable passes with a query
that scans `chain_blocks` on every scanner cycle, and retries a Solana node's
429 without waiting out its `Retry-After`. One from before migration 147
claims payouts while payout sends are held: release the hold
(`release-payout-sends`) before you roll back, or expect the older replicas to
send.

One from before migration 145 proves a Solana send absent through the schema's
function, so it too signs a dropped payout again, or fails it, only once the
scanner has read 33 blocks past its expiry; but it signs under the blockhash
and expiry its node names and stores the node's block heights unchecked, so
where Solana payouts or sweeps run, roll every replica back together
(migrations 145 and 146 under Deploy). One from before migration 148 looks an
idempotency key up by its text alone: the same key text sent to `createWallet`
and `createWithdrawal` can answer `409` `idempotency_key_conflict` or fail the
call, and nothing is created twice. One from before migration 149 runs on the
new payout trigger and `customer_payments` view, which keep their columns and
their queue. A console from before migration 150 does not read the held
tokens' hold rows: it shows no waiting line for a held Tron token's other
queued payouts.

An `admin` image older than the role placeholder fence fills a planted role on
its next start. Before rolling the console back past it, resolve every role its
start log reports as created in the Roles editor (see Deploy).

### Schema rollback — a decision, never a reflex

```sh
FIATLESS_ROLLBACK_STEPS=1 \
  docker compose --env-file /path/to/operator.env --profile rollback \
  -f compose.yml run --rm migrate-down
```

Before running it:

- **Never run it on a database that holds data.** Every down migration from
  version 19 on opens with an evidence guard that refuses while any table but
  `schema_migrations` holds a row (in `admin_roles`, any row but the seeded
  `security_admin`), and a production database holds rows from its first
  start. The refusal, `error: migration failed: refusing to roll back the v1
  baseline: public.<table> still holds rows`, rolls the down's transaction
  back whole, so the schema stays exactly at version `<N>`, but golang-migrate
  has already recorded the stream as `<N-1>`, dirty. From then on `/readyz` answers 503
  `migration stream is dirty; an upgrade stopped part-way`, `ReplicaNotReady`
  pages, and every `migrate` job fails with `Dirty database version <N-1>.
  Fix and force version.`, so no deploy starts `api` or `admin`. Recover as
  [A refused rollback](#a-refused-rollback) says.
- **Ask the guard first, read-only.** Run the evidence block of the exact
  `.down.sql` you would reverse, as `fiatless_schema_owner` in a read-only
  transaction, with the libpq variables (`PGHOST`, `PGDATABASE` and the rest)
  naming the database:

  ```sh
  awk '/^DO \$evidence\$/,/^\$evidence\$;/' \
    /path/to/migrations/<N>_<name>.down.sql > guard.sql
  PGUSER=fiatless_schema_owner psql -X -q -v ON_ERROR_STOP=1 \
    -c 'BEGIN READ ONLY' -f guard.sql -c 'ROLLBACK'
  ```

  It prints nothing where the down may run. An `ERROR` is the refusal the
  down would raise: do not run it. An empty `guard.sql` means that down has
  no guard: read it in full first.
- **A down migration is not an undo.** A migration that repairs state forward
  cannot be reversed into the state it repaired: reversing it restores the shape
  of the old schema, not the data a defect destroyed.
- **Prefer an application rollback.** An older binary against a newer schema is
  usually safe; a newer binary against an older schema is not. If the previous
  image works against the current schema, stop there and do not reverse
  anything. Meanwhile it answers `/readyz` 503 with the schema ahead of it:
  start it without `--wait`
  ([Application rollback](#application-rollback--always-available)).
- **Never reverse a migration that has already admitted money state under its
  new constraints** without reading that migration's `.down.sql` in full and
  deciding what happens to the rows it drops.
- `FIATLESS_ROLLBACK_STEPS` has no default on purpose. Count the migrations you
  intend to reverse and pass that number.

After any schema rollback, compare the money state with the recovery point
step 3 noted, starting with `GET /api/v1/balances` for every ledger account. A
difference you cannot explain is a reason to recover to that point
([backup-restore-and-pitr.md](backup-restore-and-pitr.md#restoring-fiatless)).

### A refused rollback

A `migrate-down` its evidence guard refused changed nothing: the down runs in
one transaction, and the refusal rolled it back whole. Only the stream is
wrong, recorded as `<N-1>`, dirty, before the down ran, and this is the one
dirty flag to clear. Check that the job failed on the guard's `refusing to
roll back the v1 baseline: public.<table> still holds rows` (the `current
transaction is aborted` line after it is the same failure), then set the
stream back to `<N>`, the version it was at, as `fiatless_schema_owner`:

```sh
DSN=$(sed -n 's/^FIATLESS_MIGRATION_DATABASE_URL=//p' /path/to/operator.env)
docker compose --env-file /path/to/operator.env -f compose.yml run --rm migrate \
  -path=/migrations "-database=$DSN" force <N>
```

`/readyz`'s `schema` check is ok again, and the next `migrate` job reports `no
change`.

### If a migration failed halfway

`golang-migrate` marks the version dirty and refuses to continue. Do not clear
the dirty flag to "unblock" the deploy: it exists because the database is in a
state no version describes. Read the job output, decide whether the partial
change is safe, repair forward with a new migration, and keep the applications
on their previous digests until it is resolved. A down its guard refused is
the exception ([A refused rollback](#a-refused-rollback)), and so are migration
123 refusing because its tables stayed in use (`stayed in use for 30 s`, see
[Deploy](#deploy)) and migration 149 refusing a server older than PostgreSQL
18 (`needs PostgreSQL 18 or newer`): all three applied nothing.

## Verifying the contract

```sh
scripts/release/verify-production-contract.sh              # check
scripts/release/verify-production-contract.sh --self-test  # prove it can fail
```

Both run offline with no credentials. They need `jq` and docker compose
2.40.3 or later, and name either when it is missing or older. CI runs both.
