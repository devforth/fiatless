---
title: "Deploy"
external: [NAME_FILE, FIATLESS_CONTAINER, FIATLESS_ENV_FILE, CAP_DAC_OVERRIDE, psql, pg_dump, pg_restore, pg_upgrade, pg_signal_backend, pg_stat_activity, pg_terminate_backend, pg_cancel_backend, host_network]
---

# Deploy

Deploy a release, read its first start, run a command, upgrade it and roll it back.

Fiatless ships as one image. It runs in either of two layouts:

- **The one image**: PostgreSQL {{ facts.postgres_floor }}, the api and the console in one container, on one volume.
  The quickest start, for testnet, for a trial, and for real money on a host nobody else uses.
- **The production composition**: the same image as three containers, a migrate job, the api and the console, beside
  your own PostgreSQL. Each part has a container of its own, so the console never shares a process space with the
  api's seeds. Run real money here.

## The one image {#one-image}

```sh
docker run -d --name fiatless --user 0 --restart unless-stopped --stop-timeout 60 \
  --log-driver local --log-opt max-size=20m --log-opt max-file=5 \
  -p 127.0.0.1:3500:3500 -p 127.0.0.1:8080:8080 \
  -v fiatless-data:/var/lib/fiatless --env-file fiatless.env <image>
```

`<image>` is the release's image, pinned by digest, or the one you built ([Build the images](build-images.md)).
`fiatless.env` holds your settings, one `NAME=value` a line, written bare ([Configuration](configuration.md)). On
testnet it needs only your seeds and node URLs. Each option is there for a reason:

| Option | Why |
|---|---|
| `--user 0` | The image starts PostgreSQL, the api and the console each as a user of its own, which only root can arrange; none of them runs as root, and the image refuses to start without it. |
| `--restart unless-stopped` | The container starts the console again itself, and the api when it exits to compose a network; any other exit of the api or PostgreSQL ends the container: Docker starts it again. |
| `--stop-timeout 60` | `docker stop` waits 10 seconds by default; the api drains for up to 27 and PostgreSQL then stops cleanly. Cut short, the data stays safe and the next start replays its log. |
| `--log-driver local --log-opt ...` | Docker keeps a container's log without bound by default, on the disk the database uses. These keep at most five files of 20 MB, compressed as they rotate; `docker logs` reads them all. |
| `-p 127.0.0.1:...` | Loopback only: the console on 3500, the API on 8080, both plain HTTP. Reach them through a TLS terminator ([TLS proxy](../connect/tls-proxy.md)). Never `-P` or `--network host`: each makes both ports reachable on every address of the host. A node on the same host listens on Docker's bridge address, `172.17.0.1` unless you changed it, and is named by that address ([Transport](../connect/nodes.md#transport)). |
| `-v fiatless-data:/var/lib/fiatless` | The database and the secrets the image generated. Without a volume it refuses to start; two containers on one volume are refused too. |
| `--env-file` | Your settings. Never pass a secret with `-e`: the host's process list and your shell history keep it. |

The first start creates the database cluster on the volume, its roles and schema, generates every secret you left
unset, and prints the first console password once ([First sign-in](../run/access.md#first-sign-in)):

```sh
docker logs fiatless
```

The console answers at `http://127.0.0.1:3500/admin/` and the API at `http://127.0.0.1:8080`. The image's health
check asks the api's `/livez` and the console: a container that serves is healthy. Ask `/readyz` after every start: it
is the acceptance signal ([Reading a start](#reading-a-start)).

A console that exits never takes the payments with it: the container starts it again after 1 second, and while it
keeps exiting the wait doubles up to a minute, as the log says (`fiatless-start: the console exited with code ...`).
The api and PostgreSQL keep running meanwhile; the health check fails while the console is down.

**Why the parts run as different users.** The api holds your seeds in its environment, and the console is a web
application. A process can read the environment and the memory of any other process of its own user, so a console
that shared the api's user would hand every seed to whoever broke into it. Here the console runs as a user of its own,
the api shuts out even its own user (it is not dumpable: it leaves no core dump, and a debugger needs root's ptrace
capability to attach to it), and each secret generated on the volume belongs to the one user that reads it. The
container's start script keeps root and every setting you pass, and whoever runs Docker on the host reaches all of
it: real money runs the production composition, each part in a container of its own with your own PostgreSQL, or the
one image on a host nobody else uses. What a host account of each part's uid reads: [The host's uids](#host-uids).

### Your own database {#external-database}

`DATABASE_URL` set means the one image starts no PostgreSQL. Give it each role's connection
([Database](../connect/database.md)): `DATABASE_URL`, the console's (`fiatless_admin`);
`FIATLESS_MIGRATION_DATABASE_URL`, the schema owner's (`fiatless_schema_owner`), which each start migrates with; and
`DATABASE_DSN`, or `DATABASE_HOST` and the rest, the api's (`fiatless_runtime`). Each is `sslmode=verify-full`. The
roles must exist first: [bootstrap-db-roles.sh](../../../../deploy/bootstrap-db-roles.sh) shows the exact role and
grant set. The volume is still required, for the secrets the image generates.

### Backups of the embedded database {#backups}

Fiatless ships no backup tooling. [The one image's database](../run/backups-and-recovery.md#the-one-images-database)
says how to copy the volume or dump the database while it runs, and how to restore either, declaring the restore
before the api serves.

### PostgreSQL versions {#postgresql-versions}

Fiatless needs PostgreSQL {{ facts.postgres_floor }} or later: `fiatless migrate` refuses an older server before it
changes anything, and the api refuses to start on one, both naming the version they found.

{{ facts.postgres_floor }}.0 is a first release of its major: follow its minor releases. In the one image a minor
comes with a new image: stop the container and run the new image on the same volume. A minor release keeps the data
files as they are.

A new major is a new data format. The one image refuses to start on a volume of another major, naming both: dump the
database with the image you run now, then restore the dump into a new volume with the new image, as
[The one image's database](../run/backups-and-recovery.md#the-one-images-database) says, and keep the old volume until
the new one is accepted. Your own database upgrades by its own tools, `pg_upgrade` or a dump and
restore, or by your provider's upgrade; read the new major's release notes for what it removes, and take a dump first.

## The production composition {#composition}

The same image as three services, beside your own PostgreSQL. [compose.yml](../../../../deploy/production/compose.yml) is a
reference: Compose, Kubernetes, Nomad or a set of systemd units are all fine, as long as the guarantees below survive
the translation.

### What it guarantees {#guarantees}

1. **Migration is a job, not a start step.** Two api replicas starting at once would otherwise race the migration, and
   a failed migration would show as a crash-looping api instead of a failed job with output. `api` and `admin` wait
   for the `migrate` job to complete. The job runs `/app/fiatless` itself, as the api does (6): no init, start script
   or health check holds its secrets directory, the schema owner's URL and passfile among them, where its uid reads
   them.
2. **No image is built at deploy time.** The image arrives as a digest-pinned input.
3. **No value has a default.** Every input is `${VAR:?...}`: a missing one fails `docker compose config --quiet`
   before anything starts. A default is how a test credential reaches production.
4. **Only your TLS terminator reaches 8080 and 3500.** Compose binds both to `127.0.0.1`. No service shares the
   host's network, process or IPC namespace: `network_mode: host` would listen on every interface and drop the
   binding without a word. On Kubernetes, give each a Service of type ClusterIP, no NodePort, LoadBalancer,
   `hostPort` or `hostNetwork`, and a NetworkPolicy that lets in only your ingress controller, the console's calls to
   the api and your monitoring. On Nomad, give each port a `host_network` on the loopback or a private interface: the
   default one is usually the host's public address.
5. **Each part runs read-only, in a container of its own,** with every capability dropped and no new privileges. The
   console keeps the image's health check; the api and the migrate job run none (1, 6). The api and the console both
   run as uid 1000; their containers keep them apart ([The host's uids](#host-uids)).
6. **The api is PID 1, not dumpable, and alone in its container.** Its container runs `/app/fiatless` itself, with
   `init: false`, so no init, the image's or one the Docker daemon adds by default, and no start script keeps a copy
   of its environment, and with `healthcheck: disable: true`: Docker runs a health check as a process in the
   container, as its uid and with every setting it holds. `/app/fiatless` is root's and execute-only, and the container
   holds no capability, so the kernel makes each process that runs it, the api and every command, not dumpable from
   its first instruction; a translation must drop every capability too, since a process that holds `CAP_DAC_OVERRIDE`
   when it starts the binary may read it, and stays dumpable. No other process of its uid on the host reads its
   seeds, nor its secret files while their directories sit inside one only root may enter
   ([What you supply](#what-you-supply)): only root and whoever runs Docker do. Ask its `/livez` from outside, from
   your TLS terminator or Prometheus; a translation probes it over HTTP (Kubernetes' `httpGet`), never with a command
   run in the container.
   Run a command there as `/app/fiatless` ([Run a command](#commands)): anything else, a shell or `wget`, holds every
   seed where that uid reads it while it runs. It stops on `SIGTERM` by its own handler.
7. **`api` is restarted when it exits.** A network left out at start is composed again once its node answers, and
   only a start composes, so the api then exits with code 75 for the restart policy. A stop drains requests for up to
   15 seconds, then waits up to 12 for running tasks, so `api` gets 30 seconds before it is killed; a translation must
   allow as long, or a payout a killed task held waits out its lease before anything retries it.
8. **No value is written into the composition.** Every environment value and `env_file` path is one
   `${VAR:?message}` input, but the migrate job's `FIATLESS_MIGRATION_DATABASE_URL_FILE`, the path of its URL in its
   secrets directory, and no URL in it carries a password. No file the release contract reads holds a seed
   phrase, comments included.

### Logs {#logs}

compose.yml names no log driver, so each container's log is kept as your Docker daemon says: by default without
bound. Set a limit in Docker's daemon settings, such as `"log-driver": "local"` in `/etc/docker/daemon.json`, which
keeps 100 MB a container and applies to containers created after Docker restarts, or ship the logs to your collector.
A run that goes well writes no line, so the api's volume is its failures, contention, pauses and slow database
statements: a few MiB to a few tens of MiB a day.

### The host's uids {#host-uids}

A container's uids are the host's own unless Docker remaps them, and a process reads the environment of any dumpable
process of its own uid, and through `/proc` its files too, past the host's directory permissions. The image runs
these:

| uid | The one image | The production composition |
|---|---|---|
| 1000, `fiatless` | the api and every `fiatless` command | the api, the migrate job, every `fiatless` command and the console |
| 1001, `fiatless-console` | the console | none |
| 70, `postgres` | PostgreSQL | none |

What a host process of each reads:

- **1000**: not the api, nor any `fiatless` command, the migration included: each starts a binary its uid may not
  read, with no capability (in the one image it drops them when it leaves root), so none is dumpable. Nothing else in
  the one image, whose health check runs as root. In the production composition, the console: its settings and secret
  files, `ADMINFORTH_SECRET` and its key to the api among them; and anything you run in the api's or the migrate job's
  container but `/app/fiatless`, which holds that container's settings and secret files, the api's seeds or the schema
  owner's URL and passfile, while it runs.
- **1001**: the one image's console, its database password and the session secret and API key on the volume.
- **70**: the one image's database, through its files.

Give none of these uids to an account or a service on the host, or turn on Docker's user namespace remapping
(`"userns-remap": "default"` in `/etc/docker/daemon.json`), which runs a container's uid as the start of the
`dockremap` range in `/etc/subuid` plus that uid, which no account holds. Under remapping, make the files in the
composition's secrets directories readable by the range's start plus 1000.

### What you supply {#what-you-supply}

Read [production.env.reference](../../../../deploy/production/production.env.reference) top to bottom; it is the whole list.

- **The image**: `FIATLESS_IMAGE`, `<registry>/<repository>:<version>@sha256:<digest>`, the image you built or the
  release's, verified ([Build the images](build-images.md)). The migrate job, the api and the console each run it.
- **Two settings files**, sections B and C of the reference, written by your secret store at deploy time, mode `0400`,
  owned by the deploy identity.
- **Three secrets directories**, `FIATLESS_API_SECRETS_DIR`, `FIATLESS_ADMIN_SECRETS_DIR` and
  `FIATLESS_MIGRATE_SECRETS_DIR`, mounted read-only at `/run/secrets/fiatless_api`, `fiatless_admin` and
  `fiatless_migrate`. The api's and the console's may be empty. Their files are readable by uid 1000, so render all
  three inside one directory only root may enter (mode `0700`, owned by root): Docker mounts them as root, and no host
  account reaches the api's or the migrate job's files. The console's stay readable to host uid 1000 while it runs
  ([The host's uids](#host-uids)).
- **A PostgreSQL {{ facts.postgres_floor }} database or later** with point-in-time recovery
  ([Database](../connect/database.md), [Backups and recovery](../run/backups-and-recovery.md)), and its three roles made
  before the first migration: `fiatless_schema_owner` migrates, `fiatless_runtime` runs the api, `fiatless_admin` runs
  the console; [bootstrap-db-roles.sh](../../../../deploy/bootstrap-db-roles.sh) shows the exact role and grant set.
  Give `fiatless_admin` its two settings, JIT off and a statement limit, as [the roles'
  SQL](../connect/database.md#roles) does. If a private CA signed the database's certificate, put the CA bundle in each
  secrets directory and name it: `DATABASE_SSLROOTCERT` for the api, `sslrootcert=` in the console's and the migrate
  job's URLs.
- **The schema owner's URL** for the migrate job, `sslmode=verify-full`, in a file `database-url` in the migrate secrets
  directory, its password in a `pgpass` file beside it: the job reads it through `FIATLESS_MIGRATION_DATABASE_URL_FILE`,
  since every account on the host reads a command line and `docker inspect` shows the environment. A file it cannot read
  stops the job with `FIATLESS_MIGRATION_DATABASE_URL_FILE names a file fiatless cannot read (no such file or
  directory): mount it into the container at that path, readable by the user fiatless runs as`.
- **A TLS terminator** in front of the two loopback ports, which sets `X-Forwarded-Proto` to `https` on every request
  ([TLS proxy](../connect/tls-proxy.md)).
- **A seed per network**, in the api's settings or a file its `NAME_FILE` setting names
  ([Seeds and keys](launch-checklist.md#seeds-and-keys)).

### Deploy steps {#deploy-steps}

```sh
cd application/deploy/production

# Run every step from a clean shell: compose takes a variable your shell
# exports before --env-file, so a leftover image or secrets-directory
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
#    other prints only the images: check they are the ones you mean to deploy.
docker compose --env-file /path/to/operator.env -f compose.yml config --quiet
docker compose --env-file /path/to/operator.env -f compose.yml config --images

# 2. Note the recovery point BEFORE the schema changes: the time now, inside
#    your point-in-time recovery window, or an on-demand snapshot or dump. It
#    is the state to go back to if step 3 goes wrong.

# 3. Apply the schema change as a job and read its output.
docker compose --env-file /path/to/operator.env -f compose.yml up migrate

# 4. Start the applications. They do not start if step 3 did not succeed.
docker compose --env-file /path/to/operator.env -f compose.yml up -d api admin
```

The migrate job runs `fiatless migrate up`: the image's binary holds the migrations and definitions it was built with,
so the image's digest pins them. A database already past them, after a rollback to an older image, is left as it is.

### Reading a start {#reading-a-start}

`/readyz` is the acceptance signal, not `/livez`: it answers for the schema, each network and each lane, not merely
for a listening socket. The one image's health check asks `/livez`, so a container that serves is healthy; the
composition's api has none, so `docker compose up --wait` returns once it runs. Either way `/readyz` may still answer
`degraded`: ask it after every start. Read its body with an API key that holds `admin:metrics`, sent from a file
only you may read, since every account on the host reads a command line: `curl -H @<file> .../readyz`, the file
holding the line `Authorization: Bearer <key>`. It names the check that failed and the next step. Without such a key
the body gives each check's name and status alone, since its detail can name a halted network's treasuries and a
recovery hold.

Page on `/readyz`, but route merchant traffic on `/livez`, never on `/readyz` or the container's health. One network
waiting on its node takes `/readyz` to 503 while the API still serves every merchant call: a proxy that routes on
readiness drops the whole API for it.

Read the console's start log too. Each start creates a missing seeded role (`merchant`, `observer`, `operator`) with
its seed permissions, and never changes one that exists, edited or emptied. So a seeded role you delete (only a role
no account holds can be) comes back at the next start with its seed permissions, `custom:withdrawals.create` among
them for `operator` and `merchant`: to retire one, empty it under Roles instead.
`Could not seed the <role> role: <reason>` means a start could not create a missing one: its permissions failed the
check, or its audit row or the role could not be written. The console runs without that role, and the next start
tries again.

## Run a command {#commands}

Operator commands, `fiatless <command>` ([CLI](../reference/cli.md)), run inside the api's container, with its
settings and its database role. [fiatless-cli](../../../../deploy/fiatless-cli) runs one there for you:

```sh
fiatless-cli history
```

It runs the command in the container named by `FIATLESS_CONTAINER`, `fiatless` unless set: under the production
composition, set it to the api's container (`docker compose ps api` names it). Without the script, the same command is
`docker exec -it <container> fiatless history` in the one image, and in the production composition

```sh
docker compose --env-file /path/to/operator.env -f compose.yml exec api /app/fiatless history
```

There the api runs `/app/fiatless` itself, and so must a command: the image's `fiatless` is a script, which adds the
one image's generated settings, and a script can be read, so while it starts it holds every seed where the api's uid
reads it ([What it guarantees](#guarantees)).

A command that needs the api stopped, such as `fiatless recovery-begin`, runs once you stop it: `fiatless-cli` then
runs the command in a new container of the same image, on the same volumes, with the same settings. In the one image
those are the settings file `FIATLESS_ENV_FILE` names, and the database starts for the command alone. Under the
production composition it runs `docker compose run --rm --no-deps api` from the files the deploy named, which the
api's container keeps in its labels, so the command reads the settings file as compose does and gets the api's
network and isolation: run it from the clean shell of the deploy steps, as any compose command. By hand that is
`docker compose --env-file /path/to/operator.env -f compose.yml run --rm --no-deps api recovery-begin ...` with the
api stopped. Each command that changes something takes `-operator` and `-reason` and records an `audit_events` row.

`FIATLESS_ARCHIVE_URL` and `FIATLESS_TRON_TRACE_NODE_URL` give a command its node URL in place of a flag, since the
URL can carry a provider key. Read one in with `read -rs <NAME> && export <NAME>`, and `unset <NAME>` after, or set
`<NAME>_FILE` to a file on this host that holds the URL: `fiatless-cli` hands it to the command by name either way, so
neither a command line nor the shell's history shows it.

## A network left out {#a-network-left-out}

A network whose node could not answer at start (DNS not ready after a reboot, a node still starting) is left out, and
`/readyz` answers `degraded`: its `chains` check names it, why, and the next attempt. The api composes it again on a
fresh copy that runs nothing, 15 seconds after it starts and then backing off to every 5 minutes, while the networks
it did compose keep running. Each node read a network makes while it composes waits at most 30 seconds (Bitcoin's read
of its node's capabilities up to 2 minutes), so a node that accepts and stops answering delays the start by about that
long for each read it holds, then its network is left out and retried. Once an attempt composes it, the log says
`Exiting for a restart: a chain left out at startup composes now; restarting so startup composes it: <chain>`, the api
exits with code 75, and the restart composes it with the others; the one image starts its api again itself. A node
that answers only now and then can cause one such restart per answer, each named in the log.

A cause that never clears by itself (a wrong URL, a node on another network, a missing key) keeps `/readyz`
`degraded`, pages through `ReplicaNotReady` and never restarts the api: fix it and recreate the api with the new
settings ([Applying a change](configuration.md#apply-a-change)).

## A network nothing runs {#a-network-nothing-runs}

`/readyz` answers `degraded` when the database holds a scanner checkpoint (`chain_sync_checkpoints`) for a network of
an active chain family that this api neither runs nor reports as left out. The `chains` check names each such network
with its `blockchains.id`:

```
scanned before but not run here, so their deposits are not being watched -- Bitcoin SIGNET (3a6a1d9d-e8ec-4808-a296-d6be30c8fdd3); configure each and recreate the api with the new environment, or retire it -- see https://fiatless.devforth.io/operate/install/deploy#a-network-nothing-runs
```

A network that ran here once leaves a checkpoint. If its settings are later lost, the api starts without that network
and reports no error: a restore without its secrets, or a settings file without the network's seed or node URL. Its
deposit addresses are then not watched, but customers can still send to them. Once the network runs again, the scanner
resumes from the checkpoint. Nothing is lost while the node still serves those blocks.

Do one of the following for each named network.

1. **Configure it.** Restore the network's settings and recreate the api
   ([Applying a change](configuration.md#apply-a-change)). The check clears once the api runs the network. If the
   network still cannot start, the check names it as left out instead, with the reason.
2. **Retire it** if the install no longer runs this network on purpose, and never while a point-in-time recovery is
   open (`fiatless-cli recovery-status`): a payout there not yet final keeps it open until the network's scanner
   catches up. First confirm that nothing still scans it: its checkpoint's `last_successful_scan_at` must have stopped
   advancing. Then, as the schema owner, take the network's chain family out of service:

   ```psql
   \set ON_ERROR_STOP on
   \set blockchain_id '<the id /readyz names>'
   BEGIN;
   UPDATE chains SET is_active = false, updated_at = CURRENT_TIMESTAMP
    WHERE is_active AND id = (SELECT chain_id FROM blockchains WHERE id = :'blockchain_id');
   ```

   Type `COMMIT;` only if psql printed `UPDATE 1`; otherwise type `ROLLBACK;`. `/readyz` stops naming the network on
   its next answer; no restart is needed. Record the change in your change ticket, because this step writes no
   `audit_events` row.

   Retiring switches off the whole family: a built-in family holds both its mainnet and its testnet network. Payouts,
   sweeping, `/networks` and new addresses skip an inactive family. The checkpoint stays, and `ScannerStreamStalled`
   still reads every checkpoint, so silence that alert for the network's `network_id`. A start that runs the family
   again sets it active again. A network added from the console stays retired until you set `is_active` back to
   `true`.

## A new database {#new-database}

An install moved to a new, empty database (another host, a new major, a fresh start of a test install) builds part of
its state again by itself and needs you for the rest.

**What it derives by itself** at its first start: the networks it runs, the coins and their price sources, each
network's treasury binding from its seed, the confirmation and fee policies at their defaults, the payout approval
defaults, and each network's native coin.

**What you set again:**

- **Tokens**: add and enable each one with its switches, as [Tokens](../run/tokens.md) says.
- **Sweep policies** you changed from the defaults ([Sweeps](../run/money-lanes.md#sweep-policies)), each network's
  Auto sweep and its pace, and the fee limits and confirmation counts you changed.
- **Webhooks**: the private-address setting first, on Webhooks, if any endpoint sits on a private host, then each
  endpoint. An endpoint's secret derives from the install's `WEBHOOK_SIGNING_KEY` and the endpoint's own id, so an
  endpoint registered again has a new id and a new secret: give each receiver its new secret
  ([Rotate the secret](../../webhooks/signatures.md#rotate-the-secret)).
- **The first Count** of each treasury asset whose funding reads `needs_count`
  ([The treasury](../run/money-lanes.md#treasury)).
- **Console accounts.** The first one comes back from `ADMINFORTH_BOOTSTRAP_EMAIL` and `ADMINFORTH_BOOTSTRAP_PASSWORD`
  if they are still set, with a password change required, or is printed as on a first start; the old two-factor
  enrollment does not carry over ([First sign-in](../run/access.md#first-sign-in)). Make the others again under Users.

**Raise the next deposit index** past every index the seed handed out before, or the new database hands those
addresses out again, to new customers. Find the highest index used (the old database's `wallet_meta.last_index`, the
api's `deposit address issued` log lines, or your merchants' records) and raise each network before the first new
address:

```sh
fiatless-cli raise-deposit-index -network <uuid> -index <n> -operator <you> -reason "<where n comes from>"
```

It only raises. Networks that derive from the same seed and path, such as EVM networks on one seed, hand out one
address at an index and keep one counter, so raising one raises each of them
([One seed on several networks](../connect/evm-nodes.md#one-seed)).

## Upgrades {#upgrades}

A v1 install starts at the v1 baseline. Each later release may add versioned migrations, which change tables, and
definitions, the functions, views and triggers the schema runs; `fiatless migrate` applies both, the migrations in
order, then each definition whose text changed. Read the release's notes first ([Releases](../run/releases.md)): they
name its migrations and anything to do before or after.

- **The one image:** stop the container, keep a copy of the volume
  ([The one image's database](../run/backups-and-recovery.md#the-one-images-database)), then run the new image on the
  same volume with the same line. Its start migrates before the api starts.
- **The production composition:** the deploy above, steps 0 to 4, with the release's own `compose.yml` and its image
  digest, and step 4 recreating the api as that file runs it:

  ```sh
  docker compose --env-file /path/to/operator.env -f compose.yml up -d --force-recreate api admin
  ```

  Never run a new image under an older `compose.yml`: it starts and serves, but as the older file runs it, which can
  take a guarantee back without a word, such as an init or a health check holding every seed where the api's uid
  reads it.

An image newer than the schema runs only after its migrate job. The previous release's binary keeps serving beside a
changed definition until the deploy ends, so replicas of two releases may overlap unless a release's notes say
otherwise.

## Rollback {#rollback}

A release rolls back by its image. The schema only moves forward: a defect in it is repaired by a new migration,
never reversed in production.

### Application rollback {#application-rollback}

Run the previous image. Its migrate job runs before its api and console start. Where the two releases share the
schema's version, it applies its own functions, views and triggers again, each file in one transaction, so no trigger
is missing in between; where the schema is newer than its migrations, it applies nothing
(`the schema is at version <N>, newer than this binary's <M>: nothing applied`).

Roll the composition back with the image: each release's `compose.yml` and release contract are written for its own
image and inputs, and a newer one can run or refuse an older image in a shape that image does not know. Check out
the previous release's tag, `application/deploy/production` and `scripts/release` together, and set
`FIATLESS_IMAGE` in `operator.env` to the previous digest; if the newer release's notes named an input change, go
back to the settings files and secrets directories you kept from the previous release too. Then run the deploy steps
0 to 4 from that checkout, step 4 recreating both:

```sh
docker compose --env-file /path/to/operator.env -f compose.yml up -d --force-recreate api admin
```

A `FIATLESS_IMAGE` set only in the shell lasts one command: the next recreate from `operator.env`, as
[Applying a change](configuration.md#apply-a-change) runs it, brings the newer image back to the api alone.

In the one image, remove the container and run the previous image on the same volume. Keep the previous digest
written down before you deploy, with that release's inputs: a rollback that starts with "which image were we
running?" has already lost its window.

That works while the releases between share the schema. An image older than the schema keeps running but answers
`/readyz` 503 for as long as it runs (`database schema is at version <N>, ahead of the version <M> this binary
expects`), while its `/livez` answers and the one image stays healthy. Rolling back past a release that added
migrations needs the pre-upgrade dump, or the pre-upgrade volume copy in the one image: restore it as
[The one image's database](../run/backups-and-recovery.md#the-one-images-database) says, declaring the restore, then
run the older image on it. The
same holds past a release that changed what the database keeps: an image from before block retention, for one, halts
a network whose node falls behind into heights a newer release pruned.

### Schema rollback {#schema-rollback}

None in production. `fiatless migrate down` exists for proofs and development, and the v1 baseline's down refuses a
database that holds any row but its seeded configuration. Never treat a downgrade as a way to undo a change: restore the pre-upgrade dump
instead, and follow [Backups and recovery](../run/backups-and-recovery.md).

### A refused rollback {#a-refused-rollback}

A migration job that stopped part way leaves the schema's version marked dirty: every later job refuses, naming the
version, and `/readyz` fails its `schema` check. Do not clear the flag to unblock a deploy: it exists because the
database is in a state no version describes. Read the job's output, decide whether the partial change is safe, and
keep the applications on their previous image until it is resolved. Where the job applied nothing, as its output or
the release notes say, set the version back as below. In the one image a migration that fails stops the container,
its log naming the migration: stop it from restarting with `docker stop fiatless`, and restore the volume copy you
kept before the upgrade.

#### Forcing the recorded version {#forcing-the-recorded-version}

A migrate job that applied nothing yet left the version one on and dirty is set back with `force`, as
`fiatless_schema_owner`, the job's own URL file naming the database; `<N>` is the version the schema was at before the
job:

```sh
docker compose --env-file /path/to/operator.env -f compose.yml run --rm migrate migrate force <N>
```

`/readyz`'s `schema` check is ok again, and the next migrate job runs the migration again.

#### A stopped index build {#a-stopped-index-build}

A migration whose notes say it builds an index without blocking writes (`CREATE INDEX CONCURRENTLY`, alone in its
file) does not stop when its job is stopped: the database goes on with the build, waiting for every transaction older
than it, and may finish it and leave the index valid. A `DROP INDEX CONCURRENTLY` waits for the same transactions, and
for the build. So end them first, with a role that may signal other sessions (`pg_signal_backend`, such as your
database's administrator):

1. List the transactions older than the job, the build among them. A dump in progress holds one for as long as it
   runs. The build's query can show its file's first comment rather than its statement, so the last column says which
   one it is:

   ```sql
   SELECT pid, usename, state, now() - xact_start AS open_for, left(query, 60) AS query,
          query ILIKE '%CREATE INDEX CONCURRENTLY%' AS the_build
     FROM pg_stat_activity
    WHERE datname = current_database() AND xact_start < now() - interval '10 seconds'
    ORDER BY xact_start;
   ```

2. End each one that should not be there with `SELECT pg_terminate_backend(<pid>)`, and the build, if it is still
   listed, with `SELECT pg_cancel_backend(<pid>)`.
3. As the schema owner, drop the index whether or not it ended valid: `DROP INDEX CONCURRENTLY IF EXISTS <index>;`.
4. Set the version back to the one before, as above, and run the migrate job again. Forcing it back is safe here: the
   file holds that one statement, so with its index dropped it applied nothing.
