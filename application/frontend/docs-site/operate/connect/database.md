---
title: "Database"
external: [pg_stat_archiver, FIATLESS_ALLOW_LOCAL_ROLE_BOOTSTRAP]
---

# Database

Fiatless keeps every payment, payout, balance and audit row in one PostgreSQL database. The image runs one for you on
its volume; for real money, connect your own, with point-in-time recovery.

It must be PostgreSQL {{ facts.postgres_floor }} or later. `fiatless migrate` refuses an older server before it changes
anything, and the api refuses to start on one; both name the release they found:
`needs PostgreSQL {{ facts.postgres_floor }} or newer, got <version>` (SQLSTATE `0A000`). Minor releases and a move
to a new major are in [PostgreSQL versions](../install/deploy.md#postgresql-versions).

## What it must provide {#requirements}

| Requirement | Why | Without it |
|---|---|---|
| PostgreSQL {{ facts.postgres_floor }} or later | Fiatless is built and tested on {{ facts.postgres_floor }}: the image runs it, and so does CI | The refusal above. |
| The [three roles](#roles), by these names | Each part reaches only what it needs: the api cannot change the schema, and the console changes no money record itself, but asks the api | The api refuses any other user (`DATABASE_USER/DSN user must be "fiatless_runtime"`), the console any but `fiatless_admin`, and the schema is built by `fiatless_schema_owner` alone. |
| Reachable only from the hosts of the api, the console and `fiatless migrate` | With a role's password, whoever reaches the database writes what that role writes: the api's writes payout rows | A leaked password works from anywhere. Some managed services, Supabase and Neon among them, accept connections from anywhere until you restrict them to your hosts' addresses or a private network. |
| TLS with `sslmode=verify-full`, except over a unix socket | The database holds every money record, and the console's password hashes and authenticator secrets | The api and the console refuse to start, and `fiatless migrate` to run: `the database connection must use sslmode=verify-full, or a unix socket` ([TLS](#tls)). |
| Point-in-time recovery, its WAL archived off the database's host | A payout sent or an address handed out after the last backup is gone from the database, though not from the chain | Fiatless runs; a restore loses what came after your last backup ([Backups and recovery](../run/backups-and-recovery.md#requirements) sets the targets). |
| Room for its [connections](#connections) | Each part keeps a pool of its own | The server refuses new connections (SQLSTATE `53300`) and the parts fail where they connect. |
| Encryption at rest, for the database and every backup of it | A backup holds everything the database does | |

## Your options {#options}

| Option | Fits when | Trade-offs |
|---|---|---|
| [The image's own database](#embedded) | Trying Fiatless, test networks, an install on a host nobody else uses | Nothing to set up. It archives no WAL, so it is backed up by dumps, and a restore loses what came after the last one. It lives on one volume on one host. |
| Managed PostgreSQL with point-in-time recovery: Amazon RDS or Aurora, Google Cloud SQL, Azure Database for PostgreSQL, DigitalOcean, Supabase with its PITR add-on, Neon | Real money, without running a database yourself | Check that it offers PostgreSQL {{ facts.postgres_floor }} where you deploy, that point-in-time recovery is on with the retention you need (some plans keep a few days, some have it off), and whether a private CA signs its certificate ([TLS](#tls)). A restore comes back as a new instance at a new address. |
| Your own PostgreSQL with pgBackRest, WAL-G or Barman | Real money, where you run databases already | Base backups and a continuous WAL archive to storage off the host. Encrypt the archive, and alert on its lag (`pg_stat_archiver`). |

What each option must give for real money, and how to check it, is in [Recommended options](../run/backups-and-recovery.md#options).

## The image's own database {#embedded}

Without `DATABASE_URL`, the image runs PostgreSQL {{ facts.postgres_floor }} in its own container, as the user `postgres`, with its data in
`/var/lib/fiatless/postgres` on the volume you mount at `/var/lib/fiatless`.

- **No network.** It listens on a unix socket in `/run/fiatless` alone, with no TCP port inside the container or out.
  Nothing outside the container reaches it, and its connections need no TLS: there is no certificate or CA on the
  volume.
- **Its own passwords.** The first start creates the three roles and the `fiatless` database, and gives each role a
  password it generates on the volume ([Secrets](secrets.md#generated)). Every start sets the three passwords from
  those files again ([Change a secret](secrets.md#rotate)).
- **One container per volume.** A second container on the same volume refuses to start, since two servers on one data
  directory would corrupt it.
- **One major version.** A volume made by another major version is refused: `the volume holds a PostgreSQL 18 database
  and this image runs 19: upgrade it (pg_dump from the old image, pg_restore into this one) before starting`
  ([PostgreSQL versions](../install/deploy.md#postgresql-versions)).
- **Copies, not point-in-time recovery.** It archives no WAL, so a restore loses what came after the last copy. Back it
  up and restore it as [The one image's database](../run/backups-and-recovery.md#the-one-images-database) shows.

Moving it to your own database is a restore, and is handled as one
([Backups and recovery](../run/backups-and-recovery.md)): stop the container, so the dump holds every write, then dump
it, restore the dump into your database once the roles exist, and start with the settings below.

## Your own database {#own-database}

### Roles and grants {#roles}

| Role | Who signs in as it | What it may do |
|---|---|---|
| `fiatless_schema_owner` | `fiatless migrate`: at each start of the image, or the production composition's `migrate` job | Owns the `fiatless` database, its `public` schema and every table, view and function in it. Nothing else signs in as it: the api and the console refuse it. |
| `fiatless_runtime` | The api, and every `fiatless` command | Reads and writes the tables the api runs on, with the privileges the schema grants it table by table; some, such as the audit trail and treasury incidents, it may only add to. It creates nothing. |
| `fiatless_admin` | The console | Reads what its pages show. Writes its own accounts, roles, sessions and assistant conversations, adds audit rows, and changes three things elsewhere: a treasury incident's acknowledgement, a node read mode's check request, and a set-aside item it returns to its lane. Every other change it asks of the api, with its key. On the role, JIT is off and no statement runs longer than 60 seconds. |
| `postgres` | The image's start, on the image's own database only | That cluster's superuser: it creates the three roles and the database. No part of Fiatless runs as it. |

The three are `NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT NOREPLICATION NOBYPASSRLS`. Only they may connect to the
database, and only the schema owner creates in it. Create them before the first start, as a superuser with
[bootstrap-db-roles.sh](../../../../deploy/bootstrap-db-roles.sh) (set `FIATLESS_ALLOW_LOCAL_ROLE_BOOTSTRAP=true`, the
three passwords in `FIATLESS_SCHEMA_OWNER_PASSWORD`, `FIATLESS_RUNTIME_PASSWORD` and `FIATLESS_ADMIN_PASSWORD`, and
the connection in the usual `PG` variables), or by hand. A managed service's admin is usually no superuser, and the
script stops at its first `ALTER ROLE` there (`permission denied to alter role`); run this instead, as that admin,
with `psql -f`:

```sql
CREATE ROLE fiatless_schema_owner LOGIN NOINHERIT;
CREATE ROLE fiatless_runtime LOGIN NOINHERIT;
CREATE ROLE fiatless_admin LOGIN NOINHERIT;
-- Each asks for the role's password and sends it hashed, so no history or server log keeps it.
\password fiatless_schema_owner
\password fiatless_runtime
\password fiatless_admin
ALTER ROLE fiatless_admin SET jit = off;
ALTER ROLE fiatless_admin SET statement_timeout = '60s';
-- So the admin may make the schema owner the database's owner.
GRANT fiatless_schema_owner TO <your admin role>;
CREATE DATABASE fiatless OWNER fiatless_schema_owner;
REVOKE ALL ON DATABASE fiatless FROM PUBLIC;
GRANT CONNECT ON DATABASE fiatless TO fiatless_schema_owner, fiatless_runtime, fiatless_admin;
\connect fiatless
ALTER SCHEMA public OWNER TO fiatless_schema_owner;
REVOKE CREATE ON SCHEMA public FROM PUBLIC;
```

This was run on PostgreSQL 19 as an admin with `CREATEROLE` and `CREATEDB` and no superuser; `fiatless migrate` then
built the schema on it, and the runtime and console roles signed in and read. `fiatless migrate` grants the two other
roles what they need, table by table, as it builds the schema. Generate each password with `openssl rand -hex 32`:
letters and digits, which no URL or quoting changes.

Fiatless checks each role's name, never its attributes. A role made in a provider's web console can come with more,
and one later made a superuser or a member of another role keeps working; either breaks the separation between the
three. Check them once, as the admin:

```sql
SELECT role.rolname, role.rolsuper, role.rolcreatedb, role.rolcreaterole, role.rolinherit, role.rolreplication,
       role.rolbypassrls,
       ARRAY(SELECT granted.rolname FROM pg_auth_members AS membership
               JOIN pg_roles AS granted ON granted.oid = membership.roleid
              WHERE membership.member = role.oid) AS member_of,
       ARRAY(SELECT member.rolname FROM pg_auth_members AS membership
               JOIN pg_roles AS member ON member.oid = membership.member
              WHERE membership.roleid = role.oid) AS members
  FROM pg_roles AS role
 WHERE role.rolname IN ('fiatless_schema_owner', 'fiatless_runtime', 'fiatless_admin')
 ORDER BY role.rolname;
```

Three rows, every flag `f`, and each one a member of nothing (`{}`). The last column is `{}` too, or names only your
admin where it created the roles by hand: PostgreSQL makes a role's creator a member of it.

### Connections {#connections}

| Who | Connections |
|---|---|
| Each api process, and each `fiatless` command while it runs | Up to 25 |
| The console | Up to 10, one of them held open for live updates |
| `fiatless migrate` | One, holding a lock while it runs, so a second run waits for the first |

The merchant API's reads use at most ten of an api's 25, so a slow one never keeps payments and payouts from the
database; a read that waits or runs past 15 seconds answers `503`.

PostgreSQL allows 100 by default. Connect directly: no pooler is needed at these numbers. Behind one, pool by
session: the console's live updates and the migrate job's lock live in a session, which transaction pooling does not
keep. The console asks for JIT off when it connects, and the role carries it too, since a pooler can drop that request
without a word.

The 60 seconds on `fiatless_admin` end a read that outlived the page that asked for it, which gives its connection back.
Where you made the roles before that line was here, run it once as the admin and restart the console: a connection
already open keeps its old settings.

### Settings {#settings}

| Part | Settings | Role |
|---|---|---|
| The api | `DATABASE_HOST`, `DATABASE_PORT`, `DATABASE_NAME`, `DATABASE_USER`, `DATABASE_PASSWORD`, `DATABASE_SSLMODE` (`verify-full`, the default) and `DATABASE_SSLROOTCERT`; or all of them as one `DATABASE_DSN` | `fiatless_runtime` |
| The console | `DATABASE_URL`: `postgres://fiatless_admin:<password>@<host>:5432/fiatless?sslmode=verify-full` | `fiatless_admin` |
| `fiatless migrate` | `FIATLESS_MIGRATION_DATABASE_URL`: `postgres://fiatless_schema_owner@<host>:5432/fiatless?sslmode=verify-full&passfile=<path>` | `fiatless_schema_owner` |

In the image, `DATABASE_URL` turns its own database off, and the start then refuses to go on without the other two,
naming what is missing: `DATABASE_URL names your own database: set FIATLESS_MIGRATION_DATABASE_URL too` or `set the
api's connection too, DATABASE_DSN or DATABASE_HOST and the rest`. It still needs its volume, for the secrets it
generates. On the production composition each part has its own settings file, and the migrate job reads its URL from
the file `database-url` in its secrets directory
([production.env.reference](../../../../deploy/production/production.env.reference) lists every line). Each password,
and each whole URL, can come from a file instead ([Secrets](secrets.md#where-they-go)).

### TLS {#tls}

`verify-full` checks that a CA you trust signed the server's certificate and that the certificate names the host you
connect to. The api, the console and `fiatless migrate` refuse anything weaker, on every network and for every
fallback host a DSN lists, before they connect; a URL with no `sslmode` is refused too, since its client would try TLS
without checking the certificate and fall back to none. Only a unix socket takes none, since it never leaves the host
(`DATABASE_HOST=/path/to/socket/directory` for the api, `host=/path/to/socket/directory` in the console's and the
migrate job's URLs).

Without a CA of yours, each part trusts the public CAs its image carries. Many managed services sign with a private CA
(RDS, Cloud SQL, DigitalOcean, Supabase): give its bundle, a PEM file, which is no secret, where each part can read it,
and name it, as `DATABASE_SSLROOTCERT` for the api (as `sslrootcert=<path>` inside `DATABASE_DSN` when you use one),
and as `&sslrootcert=<path>` in the console's and the migrate job's URLs. Without it, the api stops with `a CA the api
does not trust signed the database's certificate`, and the console with `a CA the console does not trust signed the
database's certificate`; each names the setting that takes the bundle.

## Verify {#verify}

`/readyz` answers its `database` and `schema` checks `ok` ([Monitoring](monitoring.md#endpoints)). On your own
database, ask as its admin which sessions Fiatless holds and whether each one uses TLS:

```sql
SELECT activity.usename, ssl.ssl, ssl.version
  FROM pg_stat_activity AS activity
  JOIN pg_stat_ssl AS ssl USING (pid)
 WHERE activity.usename LIKE 'fiatless%';
```

Every row says `t`, with a TLS version.

From a host outside your network, the database answers nothing:

```sh
nc -z -w 5 <database address> 5432    # fails
```

## When it fails {#when-it-fails}

- **At start.** The api stops on a database it cannot use and names the setting to correct, never the driver's text,
  which can quote a password: the refusals above, `the database refused the password: correct DATABASE_PASSWORD (or
  its file, or DATABASE_DSN's)`, `DATABASE_HOST is not a name the database's certificate carries`. A cause that may
  pass, such as a database still starting, it tries 10 times, 2 seconds apart.
- **While it runs.** An api that loses its database keeps answering `/livez`, so nothing restarts it in the middle of
  a payout, and answers `/readyz` 503 with its `database` check failed, which a load balancer reads to take it out of
  rotation. Its lanes fail until the database is back. The scrape reads the database too, so it fails whole:
  [FiatlessTargetDown](../alerts/readiness.md#fiatlesstargetdown) and
  [FiatlessScrapeFailing](../alerts/readiness.md#fiatlessscrapefailing) fire.
- **After an upgrade or a restore.** The `schema` check fails while the database's schema is not the image's:
  `database schema is at version <N>, behind the version <M> this binary expects` until this release's `fiatless
  migrate` runs ([Upgrades](../install/deploy.md#upgrades)).

## What it keeps of each chain {#blocks-it-keeps}

The scanner stores every block it reads, and keeps it only while something may need it. Each network keeps:

- its newest blocks: twice the deepest rewind its scanner follows plus the confirmations it waits for, never fewer
  than 256 (`EVM_MAX_REORG_DEPTH`, `TRON_CANONICAL_MAX_REORG_DEPTH`, `BITCOIN_CANONICAL_MAX_REORG_DEPTH` and
  `SOLANA_CANONICAL_MAX_REORG_DEPTH` set the rewinds);
- every block from its safe and finalized tags up;
- its oldest block;
- each older block a stored transaction, event, coin, payout proof or balance reading names.

A task per network deletes the other blocks every 10 minutes, 5,000 a statement with a pause between, so the first
run on a database that kept every block holds no long lock. Each run goes on from where the last one stopped and reads
again 100,000 of the blocks it kept, so one that nothing names any more goes within about 1 h 40 min per million kept
blocks. Nothing is deleted while a recovery hold is open.
`fiatless_chain_blocks`, `fiatless_chain_blocks_referenced` and `fiatless_chain_blocks_window` show what each network
holds. PostgreSQL reuses the space the deleted blocks leave; `VACUUM (FULL) chain_blocks` in a maintenance window gives
it back to the disk, and locks the table while it runs.
