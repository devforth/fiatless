---
title: "Deploy"
external: [FIATLESS_CONTAINER, FIATLESS_ENV_FILE, pg_upgrade, pg_signal_backend]
---

# Deploy

Fiatless ships as one image and runs in one of two layouts:

- **The one image**: PostgreSQL {{ facts.postgres_floor }}, the api and the console in one container, on one volume. For
  a test network, a trial, or real money on a host nobody else uses.
- **The production composition**: the same image as three containers, beside your own PostgreSQL. Run real money here.

## Build the image yourself {#build}

Until the project publishes its image, build it, from the repository's root at the release's commit:

```sh
docker build --target omnibus --file application/deploy/Dockerfile --tag fiatless:<version> .
```

For production, push it to your own registry and deploy it by digest: a tag can be moved, a digest cannot. The last
command prints the digest:

```sh
docker tag fiatless:<version> <registry>/fiatless:<version>
docker push <registry>/fiatless:<version>
docker buildx imagetools inspect <registry>/fiatless:<version>
```

Scan the image for known vulnerabilities before you deploy it:

```sh
docker run --rm -v /var/run/docker.sock:/var/run/docker.sock ghcr.io/aquasecurity/trivy:<version> \
  image --scanners vuln --severity HIGH,CRITICAL fiatless:<version>
```

## The one image {#one-image}

```sh
docker run -d --name fiatless --user 0 --restart unless-stopped --stop-timeout 60 \
  --log-driver local --log-opt max-size=20m --log-opt max-file=5 \
  -p 127.0.0.1:3500:3500 -p 127.0.0.1:8080:8080 \
  -v fiatless-data:/var/lib/fiatless --env-file fiatless.env <image>
```

`fiatless.env` holds your settings ([Configuration](configuration.md)). Keep every option of this line:

| Option | Why |
|---|---|
| `--user 0` | The image starts each part as a user of its own, which only root can do. No part runs as root |
| `--stop-timeout 60` | Lets the api finish its work and PostgreSQL stop cleanly |
| `--log-opt ...` | Bounds the log, which Docker otherwise keeps for ever |
| `-p 127.0.0.1:...` | Both ports are plain HTTP. Put a [TLS proxy](../connect/tls-proxy.md) in front. Never `-P` or `--network host` |
| `-v fiatless-data:/var/lib/fiatless` | The database and the generated secrets. One container per volume |

The first start creates the database, generates the secrets and prints the console's first password once:

```sh
docker logs fiatless
```

The console answers at `http://127.0.0.1:3500/admin/` and the API at `http://127.0.0.1:8080`. A node on the same host is
reached at Docker's bridge address, `172.17.0.1` by default.

To use your own database with the one image, set `DATABASE_URL`, `DATABASE_DSN` and `FIATLESS_MIGRATION_DATABASE_URL`
([Database](../connect/database.md#settings)).

### PostgreSQL versions {#postgresql-versions}

Fiatless needs PostgreSQL {{ facts.postgres_floor }} or later. Follow its minor releases: in the one image, a minor comes
with a new image on the same volume.

A new major needs a move. The one image refuses a volume of another major: dump the database with the old image and
restore it into a new volume with the new one, as [Backups and recovery](../run/backups-and-recovery.md) says. Your own
database upgrades with `pg_upgrade`, a dump and restore, or your provider's upgrade.

## The production composition {#composition}

[compose.yml](../../../../deploy/production/compose.yml) is a reference. Kubernetes, Nomad or systemd units work too, as long
as these guarantees hold.

### What it guarantees {#guarantees}

1. **The migration is a job.** The api and the console start only after it succeeds.
2. **No value has a default.** A missing one fails before anything starts.
3. **Only your TLS terminator reaches the two ports.** Both listen on `127.0.0.1`, and no container shares the host's
   network.
4. **Each part runs read-only in its own container,** with every capability dropped and no new privileges.
5. **The api is the container's first process:** no init, no start script and no health check inside its container, since
   each would hold the seeds where another process can read them. Ask its `/livez` from outside. A command there runs as
   `/app/fiatless`, never through a shell.
6. **The api is restarted when it exits,** and gets 30 seconds to stop.

compose.yml sets no log limit: set one in Docker's daemon settings, or ship the logs away.

### The host's uids {#host-uids}

A container's uids are the host's own unless Docker remaps them, and a host process with the same uid can read what the
part reads. The image uses 1000 (the api, and the composition's console), 1001 (the one image's console) and 70
(PostgreSQL). Give none of them to an account or a service on the host, or turn on Docker's user namespace remapping:
`"userns-remap": "default"` in `/etc/docker/daemon.json`.

### What you supply {#what-you-supply}

[production.env.reference](../../../../deploy/production/production.env.reference) lists every input and explains each one.
You prepare:

- the image, as `<registry>/<repository>:<version>@sha256:<digest>`;
- the operator file, and the api's and the console's settings files, mode `0400`
  ([Where settings live](configuration.md#where-settings-live));
- three secrets directories, inside one directory that only root may enter, their files readable by uid 1000;
- your own PostgreSQL with its three roles ([Database](../connect/database.md#roles)). The api's password goes in a file
  `pgpass` in the api's directory. The migrate job's directory holds `database-url`, the schema owner's URL, and its
  `pgpass`;
- a TLS terminator ([TLS and the proxy](../connect/tls-proxy.md));
- a seed for each network ([Seeds and keys](launch-checklist.md#seeds-and-keys)).

### Deploy steps {#deploy-steps}

Never print the whole render, `docker compose config` with no option: it holds the seeds.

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

# 1. Check the render with the real inputs, never printing it whole: a full
#    render inlines every env_file value, the seed phrases included. The first
#    command fails loudly on any missing value and prints nothing else; the
#    other prints only the images: check they are the ones you mean to deploy.
docker compose --env-file /path/to/operator.env -f compose.yml config --quiet
docker compose --env-file /path/to/operator.env -f compose.yml config --images

# 2. Stop the running release, on every host that runs one: an older release
#    must never write to a newer schema. The API and the console do not answer
#    until step 5; payments that arrive meanwhile are read then. A first
#    install has nothing to stop.
docker compose --env-file /path/to/operator.env -f compose.yml stop api admin

# 3. Note the recovery point BEFORE the schema changes: the time now, inside
#    your point-in-time recovery window, or an on-demand snapshot or dump. It
#    is the state to go back to if step 4 goes wrong.

# 4. Apply the schema change as a job and read its output.
docker compose --env-file /path/to/operator.env -f compose.yml up migrate

# 5. Start the applications. They do not start if step 4 did not succeed.
docker compose --env-file /path/to/operator.env -f compose.yml up -d api admin
```

A database already newer than the image, after a rollback, is left as it is.

## Reading a start {#reading-a-start}

Ask `/readyz` after every start, with an API key that holds `admin:metrics`. Send the key from a file only you may read,
which holds the line `Authorization: Bearer <key>`:

```sh
curl -H @<file> http://127.0.0.1:8080/readyz
```

`ready` means that the schema, each network and each lane work. `degraded` names the check that failed and the next step.
Without a key you see each check's name and status only. A container can be healthy while `/readyz` is degraded.

## Run a command {#commands}

Operator commands ([CLI](../reference/cli.md)) run inside the api's container. The script
[fiatless-cli](../../../../deploy/fiatless-cli) runs one there for you:

```sh
fiatless-cli history
```

It uses the container named `fiatless`, or the one `FIATLESS_CONTAINER` names: under the production composition, set it to
the api's container, which `docker compose ps api` shows. Without the script, use
`docker exec -it <container> fiatless history` on the one image, and on the production composition:

```sh
docker compose --env-file /path/to/operator.env -f compose.yml exec api /app/fiatless history
```

Some commands need the api stopped, such as `fiatless recovery-begin`. Stop it, and `fiatless-cli` runs the command in a
new container with the same settings; on the one image, `FIATLESS_ENV_FILE` names your settings file.

When a command needs a node URL that holds a key, write the URL in a file on this host and set
`FIATLESS_ARCHIVE_URL_FILE` or `FIATLESS_TRON_TRACE_NODE_URL_FILE` to its path, so no command line shows it.

## A network left out {#a-network-left-out}

A network whose node does not answer at start is left out. The others run, and `/readyz` answers `degraded` and names it.
The api tries it again within 5 minutes and restarts itself, with exit code 75, once the node answers.

A wrong URL, a node on another network or a missing key never clears by itself: correct it and apply the change
([Applying a change](configuration.md#apply-a-change)).

## A network nothing runs {#a-network-nothing-runs}

`/readyz` says `scanned before but not run here, so their deposits are not being watched` when the database knows a
network that this api has no settings for. Customers can still send to its addresses.

1. **You still want it:** restore its settings and apply the change. The scanner goes on from where it stopped.
2. **You stopped it on purpose:** retire it. Never do so while a recovery is open (`fiatless-cli recovery-status`), or
   while anything still scans it: its `last_successful_scan_at` in `chain_sync_checkpoints` must have stopped moving. As
   the schema owner:

   ```psql
   \set ON_ERROR_STOP on
   \set blockchain_id '<the id /readyz names>'
   BEGIN;
   UPDATE chains SET is_active = false, updated_at = CURRENT_TIMESTAMP
    WHERE is_active AND id = (SELECT chain_id FROM blockchains WHERE id = :'blockchain_id');
   ```

   Type `COMMIT;` only if psql printed `UPDATE 1`; otherwise type `ROLLBACK;`. This retires the whole chain family: a
   built-in chain's mainnet and testnet networks both. It writes no audit row. Silence the scanner alerts for its `network_id`. A start
   that runs the family again brings it back.

## A new database {#new-database}

An install moved to a new, empty database builds its networks, treasury bindings and default policies again by itself.
You set again:

- **The deposit index, before the first new address.** The new database would hand out the seed's old addresses again,
  to new customers. Find the highest index used, in the old database's `wallet_meta.last_index` or your own records, and
  raise each network past it:

  ```sh
  fiatless-cli raise-deposit-index -network <uuid> -index <n> -operator <you> -reason "<where n comes from>"
  ```

- **Tokens** ([Tokens](../run/tokens.md)).
- **Sweep policies, fee limits and confirmation counts** you changed from the defaults.
- **Webhook endpoints.** Each gets a new secret: give it to the receiver
  ([Rotate the secret](../../webhooks/signatures.md#rotate-the-secret)).
- **The first Count** of each treasury asset ([The treasury](../run/money-lanes.md#treasury)).
- **Console accounts**, with new authenticators.

## Upgrades {#upgrades}

Read the release's notes first ([Releases](../run/releases.md)).

- **The one image.** In this order:

  1. Stop the container: `docker stop fiatless`.
  2. Copy its volume as [The one image's database](../run/backups-and-recovery.md#the-one-images-database) says, but do
     not start the container again.
  3. Remove the container: `docker rm fiatless`. The volume stays.
  4. Run the new image on the same volume with [the same line](#one-image).

- **The production composition.** Follow the [deploy steps](#deploy-steps) with the release's own `compose.yml` and image
  digest, and in step 5 recreate both parts:

  ```sh
  docker compose --env-file /path/to/operator.env -f compose.yml up -d --force-recreate api admin
  ```

  Never run a new image under an older `compose.yml`.

## Rollback {#rollback}

The schema only moves forward. To go back past a release that changed it, restore the backup you took before the
upgrade ([Backups and recovery](../run/backups-and-recovery.md)), then run the older image on it.

### Application rollback {#application-rollback}

When the releases share the schema's version, run the previous image:

- **The one image.** Remove the container and run the previous image on the same volume.
- **The production composition.** Check out `application/deploy/production` at the previous release's tag, set
  `FIATLESS_IMAGE` in the operator file to the previous digest, and follow the deploy steps, step 5 as in
  [Upgrades](#upgrades).

An image older than the schema answers `/readyz` 503 with `ahead of the version`: that is the case above, which needs the
backup. Write the previous digest down before every deploy.

## Rare cases {#rare-cases}

### A migration that stopped part way {#a-refused-rollback}

The schema's version is then marked dirty: every later job refuses and names the version. Read the job's output. If it
changed something, restore the backup. If it applied nothing, set the version back to `<N>`, the one before the job, and
run the job again:

```sh
docker compose --env-file /path/to/operator.env -f compose.yml run --rm migrate migrate force <N>
```

### A stopped index build {#a-stopped-index-build}

A migration that runs `CREATE INDEX CONCURRENTLY` goes on in the database after its job is stopped. End it before you set
the version back, with a role that has `pg_signal_backend`:

1. List the transactions older than the job, the build among them:

   ```sql
   SELECT pid, usename, state, now() - xact_start AS open_for, left(query, 60) AS query,
          query ILIKE '%CREATE INDEX CONCURRENTLY%' AS the_build
     FROM pg_stat_activity
    WHERE datname = current_database() AND xact_start < now() - interval '10 seconds'
    ORDER BY xact_start;
   ```

2. End each one that should not be there with `SELECT pg_terminate_backend(<pid>)`, and the build with
   `SELECT pg_cancel_backend(<pid>)`.
3. As the schema owner, drop the index: `DROP INDEX CONCURRENTLY IF EXISTS <index>;`.
4. Set the version back as above, and run the migrate job again.
