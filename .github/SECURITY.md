# Security policy

Fiatless holds wallet seeds and moves money, so we treat a security report
before anything else.

## Reporting a vulnerability

Report privately: open this repository's **Security** tab and choose **Report a
vulnerability** (GitHub's private vulnerability reporting). Do not open a
public issue, pull request or discussion for it, and do not test against an
install you do not run.

If you cannot use GitHub's form, write to:

> TODO(owner): add the security contact address before the repository goes public.

Include what you can of:

- the version or commit, and the network (mainnet, testnet) it applies to;
- what an attacker needs: an API key and its scopes, a console role, a node or
  provider they control, a transaction they can send, or nothing;
- the steps, ideally a test or a script, and what you saw;
- what it costs: money lost, created or paid twice, a secret read, a network
  halted.

## What happens next

- We aim to acknowledge a report within 3 working days, and to confirm or
  refute it within 10.
- We keep you informed while we fix it and agree a disclosure date with you,
  by default no later than 90 days after the report.
- We publish a GitHub security advisory with the fix and credit you in it
  unless you ask us not to.

## Supported versions

Fiatless is in public beta and has no releases yet. Security fixes go to the
`main` branch only; once releases exist, to the latest release only.

## What counts

In scope is this repository: the API and its CLI, the console, the database
schema, the deploy files and CI. Anything in it that lets someone:

- steal, redirect or freeze funds, or make Fiatless sign or send a transaction
  it should not: a payout paid twice, a nonce or sequence used twice, a
  deposit credited that is not in custody;
- read a wallet seed, passphrase or key, an API key, the webhook signing key,
  a database password or a provider key, from a response, a log, an error or
  the console;
- act beyond what their API key's scopes or their console role allow, or act
  as someone else;
- forge a webhook a merchant would accept;
- make Fiatless reach a host it should not (webhook endpoints, node URLs);
- halt a network's scanner or a money lane, or crash the process, cheaply:
  with a transaction anyone can send, or an answer from a node that crashes
  Fiatless, grows its memory without bound or leaks a credential.

## What does not

- **A node you configured lying.** Fiatless believes its nodes and documents
  what a lying node can do
  ([node-trust-model.md](../docs/runbooks/node-trust-model.md)). A report
  showing that a node can make Fiatless credit or pay something is that trust,
  not a vulnerability; one where a node's answer escapes the defenses that
  page lists is.
- **The demo and testnet stack's published credentials**
  (`application/deploy/local`), which exist so the stack starts on a laptop.
- **Request rates.** Fiatless limits no request rate itself; the operator
  enforces one in front of it.
- **An operator's own host or configuration**, such as a seed on a shared
  disk. The runbooks under `docs/runbooks` say how to deploy it safely.

## Dependencies

- Every Go module is pinned by its `go.sum` hash; CI's actions by commit; the
  production Dockerfile's base images and CI's scanner images by digest.
  Dependabot proposes updates for the modules, the npm packages, the actions
  and the base images, each at least 14 days after its release; the scanner
  images are bumped by hand.
- `github.com/tyler-smith/go-bip39`, which turns every seed phrase into keys,
  has no upstream repository any more (GitHub answered 404 on 2026-11-18); the
  module proxy and the checksum database still serve v1.1.0 under the hash
  `go.sum` records. `scripts/release/verify-production-contract.sh` (PC12)
  fails when that pin changes, and Dependabot is told to ignore the module: a
  new version under that path could come from whoever holds the name now, so
  it is adopted only after its source is read against v1.1.0 and its test
  vectors.
