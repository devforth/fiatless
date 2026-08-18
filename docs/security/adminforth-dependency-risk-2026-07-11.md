# AdminForth dependency risk — reviewed 2026-07-25

## Current state

> **RE-MEASURED 2026-08-18, and this review is STALE.** `npm audit --omit=dev`
> now reports **8 high and 2 moderate**, against the "seven high … zero critical,
> moderate, low, or informational" recorded below. Both the count and the
> "zero moderate" claim have moved. The paragraphs that follow are the
> 2026-07-25 review and are kept as the dated record they are; they are not the
> current exposure. Re-run the audit and re-triage before any release decision
> that cites this file.
>
> **Upgrading does NOT clear them.** On 2026-08-18 the graph was moved to the
> latest published releases — `adminforth` 3.12.0 → **3.16.4**,
> `@adminforth/connector-postgres` 1.0.5 → 1.0.6,
> `@adminforth/foreign-inline-list` 1.11.3 → 1.11.4, `@dotenvx/dotenvx` 2.18.0 →
> 2.21.0 — and `npm audit --omit=dev` reports **the same 8 high and 2 moderate,
> in the same packages**. `private-ip` and `sanitize-html` still arrive through
> AdminForth's own graph; `fast-uri`, `nanoid`, `postcss` and `undici` are
> independent of it. So this is an upstream exposure to accept or mitigate, not
> something a version bump resolves.
>
> **Do not run `npm audit fix --force` here.** npm's own suggested remedy is
> `@adminforth/foreign-inline-list@1.10.4`, which is a DOWNGRADE from the
> installed 1.11.4 and is flagged as a major change. Taking it would move the
> console backwards to satisfy a resolver heuristic.
>
> This document sits in `docs/security/`, which fell into no slice of the Phase 1
> prose sweep — a coverage gap that sweep's own completeness critic named. It was
> never audited, and the first look at it found the numbers had drifted.


The AdminForth application has been upgraded to the current registry releases:

- `adminforth` 3.12.0
- `@adminforth/connector-postgres` 1.0.5
- `@adminforth/foreign-inline-list` 1.11.3
- Express 5.2.1

`npm audit --omit=dev` reports seven high findings, with zero critical,
moderate, low, or informational findings. The production graph includes:

- `private-ip` 3.0.2 through AdminForth
  ([GHSA-9h3q-32c7-r533](https://github.com/advisories/GHSA-9h3q-32c7-r533));
- `fast-uri` through the AdminForth dependency graph
  ([GHSA-v2hh-gcrm-f6hx](https://github.com/advisories/GHSA-v2hh-gcrm-f6hx)
  and
  [GHSA-4c8g-83qw-93j6](https://github.com/advisories/GHSA-4c8g-83qw-93j6));
- `postcss` through the AdminForth dependency graph
  ([GHSA-r28c-9q8g-f849](https://github.com/advisories/GHSA-r28c-9q8g-f849)).

The remaining package-level findings include AdminForth and its connector/plugin
wrappers because they depend on those vulnerable packages. No current stable
AdminForth release removes the complete chain. npm's suggested forced plugin
downgrade is not an acceptable fix.

The project owner explicitly deferred back-office package vulnerability
remediation. Do not silence the audit, add unreviewed overrides, or force
dependency downgrades; keep this accepted exception visible until it is
remediated.

The installed AdminForth source currently calls `private-ip` while classifying
the client IP used by its authentication layer. Fiatless does not treat that
classification as authorization for the Go API, but a classification bypass
can still weaken any AdminForth IP-derived logging or future IP-based policy.

## Required compensating controls

- Do not expose AdminForth directly to the public internet on mainnet.
- Put it behind an authenticated VPN/identity-aware proxy and a trusted reverse
  proxy; restrict inbound network ranges independently of application logic.
- Configure and trust exactly one proxy-provided client-IP header after the
  deployment topology is approved; strip client-supplied forwarding headers at
  the edge.
- Continue to require AdminForth login/RBAC and the separate scoped Go Bearer
  credential. Never use source-IP classification as a money-operation grant.
- Keep the admin container on a restricted network and allow only PostgreSQL
  plus the Fiatless API destinations it needs.
- Monitor the advisory and AdminForth releases. Re-run clean install, bundle,
  smoke, and audit checks when a patched dependency is available.

## Mainnet gate

This risk requires explicit security sign-off before mainnet. A critical
finding, evidence that the vulnerable path controls authorization, or loss of
the network controls above blocks release. Do not silence the audit or add an
unreviewed package override merely to produce a zero count.
