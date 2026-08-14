# ADR 0011 — The release contract is repository-owned and platform-neutral

Status: accepted (contract and verification), open (every platform decision it
defers)

## Context

Fiatless has no selected cloud, registry, identity provider, secret manager,
KMS/HSM, backup service or production topology. It also has, per the 2026-07-28
re-audit, no production deployment artifact, no migration job, no rollback
path, no backup/PITR interface and no supply-chain gates in CI.

Those two facts pull in opposite directions. Writing a deployment normally
means choosing a platform; choosing one here would be inventing a decision
nobody made. Writing nothing leaves the repository unable to state what a
correct deployment even looks like — and leaves "no test credential reaches
production" as an assertion rather than a property.

There was a third temptation worth naming, because it is the one that does real
damage: producing artifacts that *look* like a deployed system. A runbook that
describes a restore drill nobody ran, or a signing job that skips silently, is
worse than an empty file. It converts an open gate into a closed-looking one,
and the next person to read it stops asking.

## Decision

**The repository owns the contract. The operator owns the platform. Neither
pretends to own the other.**

Concretely:

### 1. The production composition is a reference with no defaults

`application/deploy/production/compose.yml` declares the topology, the
migration job, the rollback job and the ordering between them. Every input uses
`${VAR:?...}`; there is no `${VAR:-default}` anywhere in it, because a default
is precisely how a test credential reaches production. It has no `db` service:
backup, PITR, failover and encryption are platform decisions.

Images arrive as digest-pinning **inputs**, never as digests this repository
invented. Both services publish on `127.0.0.1` only, which is what turns
"mainnet ingress is TLS" from a sentence into a property — the services are
unreachable without an operator-supplied terminator.

### 2. Secrets are an interface, and the interface is empty here

`production.env.reference` enumerates every value an operator must supply.
Every secret-shaped key in it is empty. Every endpoint-shaped key carries the
scheme the deployment must use, with a placeholder host: replace the host,
never the scheme. A plaintext hop is possible but must declare itself inline
with `# fiatless:private-transport`, where a reviewer sees it.

### 3. The contract is executable

`scripts/release/verify-production-contract.sh` checks, in `run_checks`: the
migration manifest is frozen and complete, the production images are non-root
with health checks, no demo credential reaches a production artifact, every
secret is an interface, mainnet transport admission is declared for ingress and
every provider, migration and rollback are jobs with required digest inputs, the
restore contract exists and is reachable, and the rollback job renders an argv
golang-migrate's down subcommand can parse. `run_checks` is the list; this
paragraph carries no count, for the reason recorded below.

It reads files. No network, no credential, no container, no cluster.

`--self-test` rebuilds the contract in a sandbox and breaks one property at a
time, requiring the check that owns that property to be the one that fires.
Each mutation must be caught by the check that owns it, and `--self-test` prints
the tally it ran. A verifier nobody has watched fail is a verifier that passes an
empty repository.

### 4. Restore correctness is evidence, not exit codes

`application/deploy/restore/restore-contract.sql` reduces a database to the
applied schema version, the relation inventory, and a row count *and content
digest* per money-state table. Capture before, capture after, diff.

The content digest is the point. A restore that brings back the right number of
rows with the wrong contents — a mid-write snapshot, a partially replayed WAL —
is invisible to any count. `internal/release` proves the query distinguishes a
deleted row, an edited row under an unchanged count, and a missing table.

### 5. Supply-chain gates are hooks, and a disabled hook says so

CI gains non-EVM money-path race tests, migration-upgrade and restore-contract
suites, secret scanning scoped to the production surface, Go vulnerability
scanning, container scanning and SBOM generation. Signing and provenance are a
job that is **skipped** until an operator enables it — and that, when enabled
without its inputs, fails loudly rather than signing nothing quietly.

## Consequences

- Adding a chain, a service or a secret means adding a line to the reference,
  because PC6 fails when the composition needs an input the interface never
  declared.
- The checks are cheap to run and cheap to extend; each new property costs one
  check plus one self-test mutation. A check without a mutation is not
  finished. The count is deliberately absent: this sentence said "the seven
  checks" while `run_checks` had grown to PC8, so the number rotted inside the
  clause promising the set would grow. `run_checks` in
  `scripts/release/verify-production-contract.sh` is the list.
- The verifier can only see this repository. It cannot detect a credential
  injected by a deployment pipeline, an image whose digest was swapped after
  scanning, or a database restored from an unencrypted backup. It does not
  claim to.
- Nothing here is release evidence. Deployment of the selected platform,
  external credentials, image signature and provenance verification, the
  measured restore drill, independent security review, the capped mainnet
  canary and two-person approval remain human-owned mainnet release gates in
  `docs/V1-DEFINITION-OF-DONE.md`. A green verifier means the contract is
  intact, not that a production system exists.

## Alternatives rejected

**Ship Kubernetes manifests.** Picks an orchestrator, an ingress controller and
a secret backend on the operator's behalf, and none of those decisions is
ours to make. Compose renders offline, which keeps the contract checkable in
CI; the runbook states plainly that translating it is expected.

**Enforce the contract in Go instead of shell.** The properties are file-shaped:
a Dockerfile stage, a compose key, a manifest line. Reading files is what shell
is for, and it keeps the verifier runnable from a clean worktree with no build.

**Skip the fixture environment and check the composition by grep alone.**
Grep cannot tell you the composition still renders. `fixture.env` costs twenty
lines, makes `docker compose config` an offline CI gate, and is itself checked:
every credential-, endpoint- and image-shaped value in it must contain
"fixture" so it can never be mistaken for something real.
