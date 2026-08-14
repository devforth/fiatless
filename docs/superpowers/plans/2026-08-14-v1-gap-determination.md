# Fiatless v1 — measured gap determination

**Date:** 2026-08-14 · **Evidence HEAD:** `f9f6486` (branch `refactor`, never pushed)
**Spec:** `docs/V1-DEFINITION-OF-DONE.md`
**Method:** five independent surveys, one per unit pair, each classifying every numbered
item against the tree by reading code and running commands — not by reading the spec's own
status prose. Reports in `.superpowers/phase1-survey/` (session-scoped).

---

## Why this document exists

The spec is the authority on **what v1 requires**. Its *status* claims are not: it is dated
2026-07-30 against baseline `a86cc937`, and 28 commits have landed since. Its release
counters ("5/20 accepted lanes") are explicitly carried forward from a 2026-07-29 audit at
`854ec7b` and are labelled conservative by the document itself.

Two prior audits of this repository proved wrong in **opposite** directions, and a plan
estimate was off by a factor of eight. So nothing below is inherited. Every DONE has a
file:line or a command output behind it; every size is order-of-magnitude and says so.

---

## Headline

**32 of 86 items done. 49 open. 5 changed premise.**

| Unit | Items | DONE | OPEN | CHANGED | State |
|---|---:|---:|---:|---:|---|
| **G0** migration baseline | 12 | **11** | 1 | 0 | essentially complete |
| **G1** truthful capability/history | 7 | **7** | 0 | 0 | **complete** |
| **G2** shared reorg + Bitcoin | 7 | **7** | 0 | 0 | **complete** |
| **G3** EVM consolidation | 9 | 1 | 7 | 1 | P0 live |
| **G4** Tron consolidation | 7 | 3 | 3 | 1 | partial |
| **G5** Solana + Token-2022 | 8 | 0 | 7 | 1 | ADR-blocked |
| **G6** XRPL | 9 | 1 | 8 | 0 | P0 live |
| **G7** API + AdminForth | 9 | 2 | 7 | 0 | gated on G2–G6 |
| **G8** custody/security/release | 12 | 0 | 10 | 2 | signer is the long pole |
| **G9** final acceptance | 6 | 0 | 6 | 0 | gated on everything |

**The distribution matters more than the total.** G0, G1 and G2 account for **25 of the 32
done items**. Everything from G3 onward is 7 done against 48 open. This is not a project
that is 37% finished; it is a project whose first three units are finished and whose
remaining seven are largely not started.

---

## Three units are done and blocked on nothing but a verifier

G0 (11/12), G1 (7/7) and G2 (7/7) are complete or near it. They sit at `[~]` for exactly
one reason, stated in spec section 7: **an independent verifier must inspect the integrated
production path and rerun the evidence before the coordinator accepts `[x]`.** None has run.

This is now available — a fresh agent with no session context, given only the unit's
`Done when` clause and the evidence HEAD, is precisely that role. The 2026-07-29 checkpoint
records why it matters: an earlier note claimed three units complete, "that was the
implementer accepting its own work, which the goal's section 8 does not permit, and a
separate verifier then overturned all three."

**Accepting three units is the single highest-leverage move available**, and it costs
verification time rather than implementation time.

### The one thing standing in G0's way

`TestCompactBaselineMatchesTheAuditedStream`
(`internal/schemaupgrade/compact_baseline_test.go:41-104`) is the equivalence fixture item 9
requires. It is real, it compiles, and its anti-vacuity guard was demonstrated — run against
the audited stream itself it correctly refuses. But **line 71 carries an unconditional
`t.Skip`** — not gated on `testing.Short()`, which is a separate earlier skip at line 43 —
so the comparison body never executes in any invocation. Confirmed by running it fresh:
7 of the package's 8 tests pass, this one skips.

The equivalence property *is* proven — by `scripts/migrations/build-schema.sh` and the
`pg_dump` diff in `docs/G0-BASELINE-EQUIVALENCE.md` step 7 — but as a one-time offline shell
run, not something `go test` or CI re-checks. `TestMigrationChecksumsAreFrozen` covers
edits to already-shipped files 1–8; what nothing covers is **a new migration (version 9+)
reintroducing a divergence from the audited shape**, which is exactly what this fixture is
for.

Blocked on a text-canonicalisation edge case, documented precisely in the skip message:
`pg_get_constraintdef` renders `(ARRAY['a'::varchar, ...])::text[]` while `pg_get_viewdef`
renders `ARRAY['a'::varchar, ...]::text[]`, and three prior attempts each collapsed one
family while breaking another. **Hours, not days** — the harness is fully built.

---

## Two P0s, both confirmed live at code level

**G3 item 1 — EVM signs a dependent ERC-20 leg against an unchecked fee ceiling.**
`validateDependentTokenLegEvidence` (`internal/evmsweep/execution_prepare.go:481`) checks
balance sufficiency against the leg's *frozen* ceiling and never fetches a current base fee.
`evm_sweep_erc20_balance_observations` has no base-fee column in either the Go model or the
raw SQL. The word "replan" appears nowhere in the codebase. No test targets the scenario.

**The fix is smaller than previously believed.** `TerminaliseExhaustedPreparation`
(migration 112's forward repair) already handles the pre-sign exit correctly — **only the
trigger is missing.** And the consequence was previously mis-recorded: the real path runs
reconciliation → `operator_attention` and never auto-releases, which is safe. What is wrong
is the docstring at `execution_prepare.go:465-469` (echoed at `lane.go:136-137`), which
describes exactly the Tron-style expiry reaper G3 item 3 forbids documenting.

**G6 item 1 — XRPL persists and broadcasts signed bytes it has never decoded.**
Both the sweep and withdrawal paths build a well-formed intent, call an opaque
`signer.Sign(payment)`, and verify only that the returned bytes hash to the returned hash
(`xrploutbound.RequireBlobHash`). Nothing decodes the wire to compare transaction type,
source, destination, amount, currency, issuer, fee, sequence or `LastLedgerSequence` against
the intent. **The persisted struct `XRPLSignedSweep` does not even carry those fields.**
A field-level decoder exists — but only inside a test helper
(`xrpl_consolidation_test.go:1536`).

---

## The long pole: no external signer exists, for any family

G8 items 5–7 demand a provider-neutral executable signer. Measured: **zero, for all five
families, on both the sweep and withdrawal paths.**

- Bitcoin, Tron, Solana and XRPL signers hold raw private-key material in process, by their
  own doc comments ("held in process memory").
- EVM's `validSignerKeyReference` (`evmsweep/signing_boundary.go:303-321`) accepts `local`,
  `kms` or `hsm` — as **string syntax only**. Its sole production resolver
  (`app/chains/evm_sweep_source_signer.go:92-158`) derives the key in-process and hardcodes
  the literal `"local://…"`. There is no `kms`/`hsm` branch anywhere.
- `kms://` and `hsm://` appear nowhere in non-test Go code repo-wide — only in the spec's own
  description of the gap, and in test fixtures.

No shared signer package exists. Item 7 explicitly forbids the deterministic test provider
being the only registered implementation, so this needs a real transport adapter too.
**Order of magnitude: several thousand lines across ~15–20 files, multiple days.** It is the
largest single item in the whole v1 gap, and G9 cannot complete without it.

---

## Cross-unit dependencies the spec does not state

**1. G9 cannot lift EVM mainnet containment without first building the verifier G1 item 3
declined to build.** G1 item 3 was satisfied by fencing rather than implementing:
`provider_boundary_block` resolves to `NewUnprovableTerminalVerifier` on mainnet, which
refuses permanently. The item's own text sanctions this ("activation remains durably
incomplete… it never becomes complete"), and it is safe *today* only because mainnet
consolidation is separately contained. But history completion gates sweeping — six sweep
queries require `history_sync_status = 'completed'`. **The moment G9 item 2 removes EVM's
containment, mainnet EVM can never sweep.** Nothing in the spec connects these.

**2. G5 is almost entirely gated on a document that does not exist.** Item 1 requires a
versioned ADR superseding ADR 0012 *before any Token-2022 code*. ADR 0012 currently states
accepted-profile Token-2022 "is not consolidated by the sweep lane in profile version 1" —
which the spec itself flags as contradicting the locked v1 scope. `docs/adr/` stops at 0012;
no draft exists. **Writing that ADR is cheap and unblocks ~6 of G5's 8 items.**

---

## Four items need a migration; they should be one or two, not four

Migrations are frozen at 9 versions / 18 files (`sha256sum -c CHECKSUMS.txt` → 18/18 OK).
The next unused version is **10**. Four separate open items each require schema work:

| Item | Needs |
|---|---|
| G3 item 1 | a base-fee column on `evm_sweep_erc20_balance_observations` |
| G5 item 6 | Solana sweep expiry / proven-absence state |
| G6 item 3 | reverted-hash states made exhaustive and consistent |
| **(not in the spec)** | the XRPL above-reserve rule, currently enforced **only in Go** |

That last one is a Phase 0 finding worth restating: `enforce_xrpl_sweep_native_plan_reserve`
raises only on `retain < required_drops`. **There is no above-reserve check anywhere in the
schema** — `validXRPLNativePlan` owns that invariant alone, in a project whose stated rule is
that PostgreSQL owns money invariants. It belongs in the same migration G6 item 3 already
requires.

Each new migration carries four standing obligations in this repo (a `CHECKSUMS.txt` entry,
sessions-first lock ordering, wide `pg_catalog` dumps in its test, more than one guard).
Consolidating four into one or two is a material saving and reduces the number of times a
frozen baseline is extended.

---

## The acceptance gate is partly false, and that outranks most feature work

Phase 0 ran all 18 of spec section 6's commands: **15 pass, 3 fail**, none caused by that
phase. Re-confirmed at current HEAD:

| Failure | Cause | Kind of fix |
|---|---|---|
| `docker build --target admin-runtime` | `application/deploy/Dockerfile:34-39` copies admin-app by explicit file list, omitting `roles.ts` and `consoleAudit.ts` which three copied files import — 5 × `TS2307`. Broken since 2026-07-29. | **Code**, one line |
| Redocly | exits **0** while emitting exactly `WebhookEvent is never used` — the component section 6 forbids by name (`fiatless-v1.yaml:2443:5`) | Owner decision, then one line |
| clean worktree | the mandated `npx gitnexus analyze` rewrites banners in `AGENTS.md`/`CLAUDE.md` **non-deterministically** | **Spec/process**, no code fix exists |

And two more false signals, both predating everything:

**The section 6 serialization regex names 8 tests; 7 exist.** Verified by running
`go test -list` with the exact regex: `TestCanonicalityGenerationDownSerializesConcurrentTransition`
returns nothing and exists nowhere (deleted at `1536ded`). `go test -run` silently ignores
unmatched alternatives. The spec requires this regex stay byte-identical to
`.github/workflows/ci.yml:77` — and it does. **Both are wrong together, and CI has been green
while exercising 7 of its 8 declared concurrency boundaries.** No successor test covering
that boundary was found under any other name.

**`gitnexus_detect_changes` is blind to deletions** at file, symbol and type-model level, yet
`CLAUDE.md` mandates it before every commit and section 6 lists it as acceptance evidence.
Combined with the banner rewrite, section 6's `detect_changes` item and its clean-worktree
item **cannot both be satisfied**.

A false gate hides everything behind it. The spec already knows this — it orders G8's
verifier fixes first *because* "the current production verifier has false-positive gaps."
The measurement says there are more gaps than it knew.

---

## Six errors found in the spec itself

Recorded because the spec is the authority and will be read as such:

1. **G0's header** says "eight versions / 16 files"; the tree has **9 and 18** — which is
   compliant with G0 item 12's own design ("later repairs begin at version 9"), just never
   updated.
2. **`migrations/CHECKSUMS.txt`'s own section header** likewise says "eight versions" above a
   list of nine.
3. **"G0 Steps 1–12 are done"** glosses over step 9's evidence doc, which states outright
   that one part is honestly incomplete — the skipped test above.
4. **G2's body lists all seven items under "Remaining work"** while a 2026-07-30 checkpoint
   records them addressed. Re-verified: all seven are genuinely done, all 13 of their tests
   re-run green at current HEAD. G2 needs the `>` amendment G0 and G1 already carry.
5. **Section 1 line 101 claims EVM "has no equivalent of Tron's `expired_unsent` terminal
   path"** — false, and contradicted by the spec's own G3 section thirty lines later, which
   lists migration 112's exhausted-preparation path as an existing foundation. Both written
   in the same audit.
6. **G8 item 3's "Version 112 is only the pre-squash audited head"** is stale prose; G0
   landed and migrations are frozen at 9. The requirement is unaffected.

---

## One gap broader than the spec states

G8 item 10 names Solana and XRPL as the TLS/private-transport loopholes. A third exists:
**`EVM_DYNAMIC_ALLOW_PRIVATE_RPC` is plumbed end to end — `config.go:52` → `app.go:84,128`
→ `chains/chain.go:54` — and read by nothing.** The production verifier's PC5 check requires
it equal `false` in the reference file, but the running binary behaves identically either
way, because nothing branches on it. A config with no reader, the mirror of the
writerless-column pattern.

---

## Recommended sequence

The spec's own ordering is `G0 → G1 → (G2 ‖ G3 ‖ G4 ‖ G5 ‖ G6) → G7 → G8 → G9`, with G8
allowed to start after G0. The measurement suggests one change: **pull the gate repairs and
the two cheap unblockers to the front**, because they are small, they unblock disproportionately,
and three of them make the acceptance signal itself trustworthy.

| Plan | Contents | Why here | Rough size |
|---|---|---|---|
| **1a — True gates and acceptance** | G0 item 9; G8 items 1–4; the three failing gate commands; the 8-vs-7 regex; the six spec corrections; then the independent verifier on G0/G1/G2 | Makes the gate tell the truth and converts three finished units to `[x]` | 1–2 days |
| **1b — Cheap unblockers** | The Token-2022 superseding ADR (G5 item 1); consolidate the four migration needs into one version-10 migration | A document and one migration unblock ~6 G5 items and 3 others | 1 day |
| **1c — The two P0s** | G3 item 1 (trigger only — the terminal exit exists); G6 item 1 (decode-and-compare before persist) | Money-path defects, both now precisely scoped | 2–3 days |
| **1d — External signer** | G8 items 5–7 | The long pole; start it early and in parallel, it gates G9 | multi-day |
| **1e–1h — Chain units** | G3 rest, G4, G5 rest, G6 rest — parallelizable per the spec | Each is a family lane; one plan each, written when it starts | per unit |
| **1i — G7** | API + AdminForth | Item 4 explicitly gated on G2–G6 | after chains |
| **1j — G9** | Final integrated acceptance | Last by construction | after all |

**Write one plan per tranche, when that tranche starts.** Phase 0's evidence on this is
direct: its decomposed sections accumulated roughly fifteen defects; its task-level sections
that pointed at the spec and deferred detail accumulated none. A 49-item plan written today
would be wrong in the same proportion.

---

## What could not be measured here

- **The 20-lane matrix and the accepted-unit counters.** Re-deriving them needs the full
  suite and real production composition per family. The spec's 5/20 is from 2026-07-29 and
  is self-described as conservative; treat it as unverified rather than current.
- **Anything requiring a live chain** — which is Phase 2's entire subject, and the reason
  nothing here can claim funded-soak readiness.
- **Obsidian vault synchronisation** (G9 item 5).
- **Whether AdminForth v3.12.0's hook API can share a database transaction** with a resource
  mutation — a framework-capability question that gates sizing G8 item 8.
