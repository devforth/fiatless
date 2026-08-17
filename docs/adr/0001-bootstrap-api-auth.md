# ADR 0001: Fail-closed bootstrap API authentication

- Status: accepted for v1 bootstrap; must be replaced or re-approved before mainnet
- Date: 2026-07-11

## Context

Fiatless exposes wallet allocation, withdrawals, sweeping, and dynamic EVM
configuration over HTTP. These operations cannot safely be reachable without
an authenticated caller boundary while the durable API-client and intent model
is being built.

## Decision

All registered `/api/v1` method/path-template pairs require a Bearer key and an
explicit scope. Each key is also bound to a non-zero project UUID that becomes
part of the authenticated principal; a request cannot choose another project.
An unclassified API route fails closed. Static assets remain
public. The service configuration contains only SHA-256 key digests, key IDs,
and explicit scopes; plaintext keys remain in caller secret stores and are
never accepted through query parameters or custom headers.

The bootstrap scopes are the `Scope` constants declared in
`application/backend/internal/apiauth/auth.go`, and `knownScopes` in the same
file is what a configured credential is validated against. They are not
restated here: a hand-maintained copy drifts from the constants silently, and
this one had.

There is no wildcard, scope implication, disabled mode, default credential, or
automatic mainnet credential generation. Local/testnet deployment automation
may generate a credential, but its default scope set must omit
`withdrawals:write`. AdminForth injects its plaintext key only from its
server-side process environment.

## Rotation and failure behavior

Rotation temporarily configures both old and new digests, restarts the service,
moves callers, then removes the old digest. Missing or invalid credentials
return the same `401` response and Bearer challenge. An authenticated key that
lacks a required scope returns `403`. Missing server configuration prevents
startup; a missing AdminForth proxy key returns `503`.

## Mainnet gate

Before mainnet, operators must write and approve a follow-up ADR choosing the
durable client identity and secret lifecycle (database-backed keys or signed
requests), revocation and audit retention, rate limits, withdrawal idempotency,
and privileged-action approval controls. Mainnet deployment must supply its own
explicit digest/key pair and must never use a locally generated test credential.

## Consequences

Existing direct API clients must add the Authorization header. Key changes
currently require a process restart. This boundary limits who can invoke money
handlers, but it does not make the existing synchronous withdrawal or sweeping
handlers idempotent; those remain gated from mainnet until durable intents are
implemented.
