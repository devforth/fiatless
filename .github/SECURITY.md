# Security policy

Fiatless holds wallet seeds and moves money, so we treat a security report
before anything else.

## Reporting a vulnerability

Report privately: open this repository's **Security** tab and choose **Report a
vulnerability** (GitHub's private vulnerability reporting). That form is the
one channel for security reports. Do not open a public issue, pull request or
discussion for it, and do not test against an install you do not run.

Include what you can of:

- the version or commit, and the network (mainnet, testnet) it applies to;
- what an attacker needs: an API key and its scopes, a console role, a node or
  provider they control, a transaction they can send, or nothing;
- the steps, ideally a test or a script, and what you saw;
- what it costs: money lost, created or paid twice, a secret read, a network
  halted.

## What happens next

- We acknowledge a report as soon as we can, in the draft advisory GitHub
  opens for it, and tell you there whether we can reproduce it.
- We keep you informed there while we fix it, and agree a disclosure date
  with you.
- We publish a GitHub security advisory with the fix and credit you in it
  unless you ask us not to.

## Supported versions

Security fixes go to the `main` branch only; once releases exist, to the latest
release only.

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
  ([Nodes](../application/frontend/docs-site/operate/connect/nodes.md#trust-model)). A report
  showing that a node can make Fiatless credit or pay something is that trust,
  not a vulnerability; one where a node's answer escapes the defenses that
  page lists is.
- **The demo and testnet stack's published credentials**
  (`application/deploy/local`), which exist so the stack starts on a laptop.
- **Request rates.** Fiatless limits no request rate itself; the operator
  enforces one in front of it.
- **An operator's own host or configuration**, such as a seed on a shared
  disk. The operator docs' [hardening checklist](../application/frontend/docs-site/operate/security/index.md#hardening)
  says how to deploy it safely.

## Dependencies

- Every Go module is pinned by its `go.sum` hash; CI's actions by commit; the
  production Dockerfile's base images and CI's scanner images by digest.
  Dependabot proposes version updates for the modules, the npm packages, the
  actions and the base images, each at least 14 days after its release, and
  security updates at once; the scanner images are bumped by hand.
- A version taken by hand within those 14 days needs a security reason, and
  its merge records when it was published, whether it carries a provenance
  attestation, and a diff of the published package against its upstream tag.
- AdminForth installs the assistant's browser packages while the image builds,
  some at versions no lock names: the build takes none published in the last 7
  days (`NPM_CONFIG_MIN_RELEASE_AGE` in `application/deploy/Dockerfile`). A
  plugin taken sooner by hand can pin one, and the build then stops, naming it:
  lower the limit in the same change.
- Known advisories are checked apart from push CI, in
  `.github/workflows/security.yml`: npm audit of the console, the docs site,
  the release tooling and the SPA trees the admin image ships, Trivy on both
  images, and govulncheck. It runs daily, on a push to `main` that changes a
  dependency, and before a release. A red run on `main` means an advisory was
  published against something Fiatless ships, and is fixed by a dependency
  bump, not by a code change. GitHub mails a failed daily run only to the
  person who last changed the workflow's `cron` line, and a failed push run to
  whoever pushed: the maintainer who answers security reports keeps that line
  in their name.
- A pull request that adds a dependency with a high or critical advisory
  fails `.github/workflows/dependency-review.yml`.
- Dependabot security updates, CodeQL's default setup, secret scanning with
  push protection and private vulnerability reporting are on in this
  repository's settings.
- `github.com/tyler-smith/go-bip39`, which turns every seed phrase into keys,
  has no upstream repository any more (GitHub answered 404 on 2026-11-18); the
  module proxy and the checksum database still serve v1.1.0 under the hash
  `go.sum` records. `scripts/release/verify-production-contract.sh` (PC12)
  fails when that pin changes, and Dependabot is told to ignore the module: a
  new version under that path could come from whoever holds the name now, so
  it is adopted only after its source is read against v1.1.0 and its test
  vectors.
