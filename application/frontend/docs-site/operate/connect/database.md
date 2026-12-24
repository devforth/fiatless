---
title: "Database"
---

# Database

Fiatless keeps every payment, payout, balance and audit row in one PostgreSQL database. The image runs one for you on
its volume. For real money, connect your own, with point-in-time recovery.

## What it must provide {#requirements}

| Requirement | Why |
|---|---|
| PostgreSQL {{ facts.postgres_floor }} or later | `fiatless migrate` and the api refuse an older server, naming the version found |
| The [three roles](#roles), by these names | Each part reaches only what it needs |
| TLS with `sslmode=verify-full`, or a unix socket | Every part refuses to start on anything weaker |
| Point-in-time recovery, its WAL archived off the database's host | Without it a restore loses what came after the last backup ([Backups](../run/backups-and-recovery.md#requirements)) |
| Reachable only from the hosts of the api, the console and `fiatless migrate` | Whoever has a role's password writes what that role writes. Some managed services accept connections from anywhere until you restrict them |
| Room for 25 connections for each api process, 10 for the console and 25 for each running `fiatless` command | PostgreSQL allows 100 by default. Behind a pooler, pool by session, never by transaction |
| Encryption at rest, for the database and its backups | A backup holds everything the database does |

## Your options {#options}

| Option | Fits when | Know this |
|---|---|---|
| [The image's own database](#embedded) | A trial, a test network | Nothing to set up. A restore loses what came after the last dump |
| Managed PostgreSQL, such as Amazon RDS, Google Cloud SQL, Azure, DigitalOcean, Supabase or Neon | Real money, without running a database yourself | Check that it offers PostgreSQL {{ facts.postgres_floor }}, that point-in-time recovery is on, and whether a private CA signs its certificate ([TLS](#tls)) |
| Your own PostgreSQL with pgBackRest, WAL-G or Barman | Real money, where you run databases already | Archive the WAL off the host, encrypted, and alert on its lag |

## The image's own database {#embedded}

Without `DATABASE_URL`, the image runs PostgreSQL {{ facts.postgres_floor }} in its own container, with its data on the
volume. It listens on a unix socket only, so nothing outside the container reaches it. The first start creates the
roles, the database and their passwords.

It archives no WAL. Copy or dump it as [Backups and recovery](../run/backups-and-recovery.md) says. A move to your own
database is a restore: follow the same page.

## Your own database {#own-database}

### Roles {#roles}

| Role | Who signs in | What it may do |
|---|---|---|
| `fiatless_schema_owner` | `fiatless migrate` | Owns the database and everything in it |
| `fiatless_runtime` | The api and every `fiatless` command | Reads and writes the tables the api runs on. It creates nothing |
| `fiatless_admin` | The console | Reads what its pages show, and writes its own accounts, roles, sessions and audit rows. It asks the api for almost every other change |

Create them before the first start, with `psql -f`, as your database's admin:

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

Generate each password with `openssl rand -hex 32`. `fiatless migrate` then grants the other two roles what they need.

Fiatless checks each role's name, never its rights, and a role made in a provider's web console can have too many. Check
them once, as the admin:

```sql
SELECT role.rolname, role.rolsuper, role.rolcreatedb, role.rolcreaterole, role.rolinherit, role.rolreplication,
       role.rolbypassrls,
       ARRAY(SELECT granted.rolname FROM pg_auth_members AS membership
               JOIN pg_roles AS granted ON granted.oid = membership.roleid
              WHERE membership.member = role.oid) AS member_of
  FROM pg_roles AS role
 WHERE role.rolname IN ('fiatless_schema_owner', 'fiatless_runtime', 'fiatless_admin')
 ORDER BY role.rolname;
```

It must answer three rows, with every flag `f` and the last column empty (`{}`).

### Settings {#settings}

| Part | Setting |
|---|---|
| The api | `DATABASE_DSN`: `postgres://fiatless_runtime@<host>:5432/fiatless?sslmode=verify-full&passfile=<path>` |
| The console | `DATABASE_URL`: `postgres://fiatless_admin:<password>@<host>:5432/fiatless?sslmode=verify-full` |
| `fiatless migrate` | `FIATLESS_MIGRATION_DATABASE_URL`: `postgres://fiatless_schema_owner@<host>:5432/fiatless?sslmode=verify-full&passfile=<path>` |

A passfile holds one line, `*:*:*:<role>:<password>`. In the one image, `DATABASE_URL` turns its own database off, and
the other two are then required. Each whole URL can come from a file instead
([Secrets](secrets.md#where-they-go)).

### TLS {#tls}

`verify-full` checks that a CA you trust signed the server's certificate, and that the certificate names the host you
connect to. Many managed services sign with a private CA: give its bundle, a PEM file, where each part can read it,
and add `&sslrootcert=<path>` to each part's URL.

### Check it {#verify}

`/readyz` answers its `database` and `schema` checks `ok`. From a host outside your network, the database must not
answer:

```sh
nc -z -w 5 <database address> 5432    # fails
```

A running api that loses its database keeps answering `/livez` and answers `/readyz` 503. Its lanes go on by themselves
once the database is back.

## What it keeps of each chain {#blocks-it-keeps}

The scanner stores every block it reads. A task per network deletes old blocks every 10 minutes and keeps:

- the newest blocks: twice the deepest rewind the scanner follows, plus the confirmations it waits for, and at least 256;
- every block from the safe and finalized tags up;
- the oldest block;
- each older block that a stored payment, payout or balance reading names.

Nothing is deleted while a recovery hold is open. PostgreSQL reuses the freed space; `VACUUM (FULL) chain_blocks` in a
maintenance window gives it back to the disk, and locks the table while it runs.
