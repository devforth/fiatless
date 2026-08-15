# Independent verification of G0, G1 and G2 — 2026-08-14

**Evidence HEAD:** `b9cc529`, branch `refactor`, worktree clean.
**Verdict: all three units REFUTED. G0, G1 and G2 remain `[~]`.**

Section 7 requires an independent verifier to inspect the integrated production path and rerun
the evidence before a unit is accepted. None had ever run — that absence was the *only* stated
reason these three units sat at `[~]`. Three verifiers ran, one per unit, in parallel and
without shared context.

Each received exactly three things: its unit's `Done when` clause verbatim, the evidence HEAD,
and the repository. Each was **forbidden from reading `docs/V1-DEFINITION-OF-DONE.md` or
anything under `.superpowers/`**, because both now contain the claims under review — this
document's own G1 section asserts "All seven items are addressed," and a verifier that reads
the argument it is checking is not independent. Three rules were common to all three:

- **Default to REFUTED.** "I found no evidence against it" is not confirmation; confirmation
  requires evidence *for* the clause, personally observed.
- Where a clause term is jargon the code does not define, **say so and state the interpretation
  verified against.** An acceptance criterion that cannot be resolved from the repository is
  itself a finding.
- A REFUTED verdict reopens its unit and is a valuable outcome, not a failure.

## The headline

**Every test in the tree passes.** The full `-p=1` suite is 75 packages green; the 14-package
`-race` matrix is clean with zero data races; all 18 section-6 gate commands ran and passed. The
thirteen dedicated G2 tests pass, and G1's ten named evidence tests pass.

The refutations are not about failing tests. **They are about what the passing tests do not
establish.** That gap is precisely what section 7 exists to find, and no quantity of green tests
could have surfaced it.

| Unit | Clauses | Confirmed | Refuted |
|---|---|---|---|
| G0 | 6 | 1, 3, 4, 6 | **2, 5** |
| G1 | 4 | 1, 2 | **3, 4** |
| G2 | 5 | 1, 2, 4 | **3, 5** |

---

## G0 — REFUTED

**Confirmed:** 9 contiguous migration versions, each up paired with a down, applying and fully
reversing (89 tables / 140 functions → 0 / 0). The compact-vs-audited equivalence fixture passes
across all 16 catalog probes against the real `a86cc93` replay, with a demonstrated non-vacuity
guard. Full and down-one cycles pass through the real `migrate/migrate:v4.18.3` CLI contract —
4/4 phases, plus 4/4 on the evidence guard. The checksum manifest is complete and enforced;
the verifier mutation-tested the guard three ways against an isolated copy (edit / add / delete),
and all three fail correctly.

**Clause 2 — local environments rebuild from zero — REFUTED, proven live.**
The verifier ran the documented local stack from a deleted volume. The database half works: role
bootstrap succeeds, migrations apply 1..9, `dirty=false`, 90 tables. Then, as the runtime role:

```
ERROR:  permission denied for table schema_migrations
```

That is verbatim the query `readiness.checkSchema` runs. The `pg_catalog` probe gating it returns
1, so the branch is entered, and the error routes to `logAndFail` → `checkFailed` →
`readinessDegraded` → **503**. The service healthcheck is `/readyz`. **A stack provisioned by this
repository's own scripts can never become healthy.**

This is the defect already recorded as G8 item 13, now independently reproduced by a third agent
from a third starting point. Two facts this verifier added:

1. It checked **all 81 up-migrations in the audited stream** — no such grant exists there either.
   The defect long predates G0 and is not a G0 regression.
2. **G0's own evidence document is false at HEAD.** `docs/G0-BASELINE-EQUIVALENCE.md:543-553`
   states readiness is "unaffected by construction… neither mentions a version number, so a squash
   cannot break it." Readiness mentions a version now. That document's step 10 was *argued* — the
   volume did not exist — rather than observed. This verifier observed it.

**Clause 5 — number-coupled tests/docs corrected — REFUTED.** Five stale statements survive, one
actively hazardous:

1. `migrations/CHECKSUMS.txt:26` — *"Every later repair starts at version 9."* **Version 9 is
   taken.** An author following this instruction collides. That file was edited to say NINE
   versions and this line was left behind.
2. `docs/G0-BASELINE-EQUIVALENCE.md:563` — the same claim.
3. `docs/G0-BASELINE-EQUIVALENCE.md:543-553` — the false readiness claim above.
4. `internal/schemaupgrade/checksums_test.go:89` — the failure message tells a developer to
   *"Add a forward migration instead (see 64, 65 and 66)"*, pointing at three migrations that no
   longer exist. This is actionable guidance, not history.
5. `CHECKSUMS.txt` describes a **nine**-version baseline; `compact_baseline_test.go:19,48`
   describes an **eight**-version baseline. The latter is what the equivalence test enforces.

**Separate finding:** neither `scripts/migrations/prove-reversible.sh` nor `prove-evidence-guard.sh`
runs in CI. Clause 4 passes today, but nothing re-proves it when the next migration lands.

---

## G1 — REFUTED

**Confirmed:** every family publishes capabilities from composed pointers rather than config
switches, with composition-time guards that abort provisioning on an unpoliced sweep asset, a
missing history lane, or a network whose policy fails validation. Honestly-withheld capabilities
(Solana SPL deposit, Token-2022, XRPL issued deposit) are asserted alongside positive controls, so
the tests cannot pass on a chain that published nothing. Hot admission is revision-pinned by a
two-read bracket on all five families; the store refuses a capability with a non-positive revision
or a sweep-enabled asset with no keys, and both money commands refuse on revision drift.

**Clause 3 — every historical activation has a provable bounded floor and ceiling, or a durable
incomplete result — REFUTED by counterexample.**

`internal/historybackfill/solana/adapter.go:387`:

```go
func (a *Adapter) requireTrustworthyFloor(job historybackfill.Job) error {
    if job.HistoryFloorPosition != nil { return nil }
    if a.config.AddressIndexRetentionAttested { return nil }   // escape hatch
```

`history_floor_position` is written only on the allocation path, so **every wallet enrolled by
`EnqueueExistingWallets` carries NULL** — and enrollment is live on all five families via
`DrainWithEnrollment`. With the attestation flag set, such a wallet skips the floor requirement
and is certified by `verifyLedgerFloor` alone, whose own doc comment states it *"does not prove
that `getSignaturesForAddress` enumerated the whole range… The residual risk is a wallet marked
'completed' whose oldest deposits were never indexed."* The adapter returns `Done: true` →
`Complete()` → `history_sync_status='completed'`.

That activation has an **attested** floor rather than a provable one, and a **completed** result
rather than a durable incomplete one. The clause asks for one or the other; it gets neither.

**There is no mainnet refusal**, unlike the mainnet gates that do exist for Tron confirmations,
EVM's terminal verifier, and outbound/sweep. This is a money-path defect, not a documentation one:
`completed` is the status six sweep queries require, so a wallet wrongly marked complete becomes
sweepable while carrying deposits the system never enumerated.

Smallest fix: gate the flag to testnet, or land the attested case in a distinct terminal state so
`completed` keeps meaning *proved*.

**Clause 4 — the adversarial matrix passes through real production composition — REFUTED, and its
subject does not exist.** The verifier searched all Go source, CI, `docs/adr`, `docs/runbooks`,
`docs/security` and `scripts/`: **"the adversarial matrix" appears nowhere outside
`docs/V1-DEFINITION-OF-DONE.md` itself.** The only matrix in CI is the race matrix. A criterion
whose subject cannot be identified from the repository cannot be confirmed from it — this is a
finding about the specification, not the code.

Under the best available reading it fails anyway. The only matrix-shaped artefact is
`internal/app/chains/public_asset_admission_test.go`, and **its own scope comment says it uses
"STRUCT LITERALS with injected pointers… It proves nothing about whether a startup ever produces
those pointers."** Still true at this HEAD. Real composed fixtures exist per family but assert
only the published capability — they never drive `CreateQueuedDepositWallet` or
`CreateQueuedWithdrawal` through the store. **XRPL is the sole exception.** The matrix and real
composition are each proved, and joined nowhere else.

The fix is unusually cheap: re-point `admissionChains()` at the real `provisionTronChain` /
`provisionSolanaChain` / `provisionedXRPLChain` / Bitcoin fixtures **that already exist in the same
package.**

**Caveat spanning both G1 clauses:** every real `envconfig → Init → Provision` fixture in
`internal/app/chains` runs `config.ModeTestnet`. There is no mainnet composition fixture anywhere.
Mainnet's shape is inferred, never composed.

---

## G2 — REFUTED

**Confirmed:** the shared chain-neutral scanner proves reorg recovery for EVM, Tron, Solana and
XRPL through runtimes composed as production composes them, driving the scheduled lane and
asserting orphan projection → reappearance → re-confirmation. A fresh production-composed Bitcoin
runtime allocates all four address forms and consolidates them, with the broadcast bytes
script-executed per input via `txscript.NewEngine(...).Execute()` under `StandardVerifyFlags` —
validation, not byte-counting.

**Clause 3 — recovers — REFUTED, and the term is undefined.** "Recovers" is not defined anywhere
in the tree. The verifier checked all four plausible readings — allocation crash-recovery, reorg
recovery, crashed-consolidation adoption, coin-set convergence — and none is established on a
production-composed Bitcoin runtime. The allocation crash-recovery test uses a stub returning
`"worker-<uuid>-N"` strings on a synthetic blockchain; `grep -i bitcoin` across that package
returns nothing, so `recoverReservedWallet` is never reached with the Bitcoin manager. The
consolidation recovery test hand-builds its worker — precisely the composition the forms test's own
header calls insufficient: *"proves the transaction builder, not the deployment."*

**Clause 5 — all four forms under BOTH restart AND concurrency — REFUTED.** The two dimensions are
proved in disjoint tests and never intersect:

| | p2pkh | p2sh | p2wpkh | p2tr | restart | concurrency |
|---|---|---|---|---|---|---|
| forms test (allocate + consolidate) | ✓ | ✓ | ✓ | ✓ | ✗ | ✗ |
| signer-binding scheme/address/path | ✓ | ✓ | ✓ | ✓ | ✗ | ✗ |
| treasury one-owner test | ✗ | ✗ | ✓ | ✗ | ✓ | ✓ |

`TestTheBitcoinTreasuryHasOneOwnerUnderReplicasAndRestarts` is the only restart+concurrency
evidence and **hardcodes `p2wpkh` at both call sites** — no loop, no parameter. It also never
imports `bitcoinruntime`, so that evidence is one form deep *and* one layer short of the composed
runtime. Of 13 test files touching the Bitcoin runtime, none combines a four-form loop with restart
or concurrency.

**Finding worth keeping regardless:** Bitcoin is the one family where shared reorg recovery is
deliberately **not** recovery but a halt — `MaxReorgDepth < RequiredConfirmations` by design. If
clause 1 intended Bitcoin recovery, the clause is wrong, not the code.

---

## What this changes

Nothing is marked `[x]`. Section 7 reserves acceptance for the coordinator, and every unit here
has at least one refuted clause.

The refutations divide into three kinds, and they need different owners:

1. **One production-blocking defect, already recorded** — the `schema_migrations` grant (G8 item
   13). It blocks G0 clause 2 and is not fixable without deciding where the grant runs relative to
   migrations. Deferred deliberately: `ALTER DEFAULT PRIVILEGES … GRANT SELECT ON TABLES` would
   also expose `admin_users` and the five `evm_sweep_*` tables that are deliberately unreadable,
   and a plain `GRANT` in `bootstrap-db-roles.sh` cannot work because that script runs before
   golang-migrate creates the table.
2. **One newly-found money-path defect** — the Solana attested-floor escape hatch (G1 clause 3).
   New, unrecorded before today, and the most serious thing this verification produced.
3. **Documentation and test-composition gaps** — G0 clause 5's five stale statements, G1 clause
   4's undefined matrix and literal-struct fixtures, G2 clauses 3 and 5. All precisely located,
   all small, none impugning the underlying implementation.

Two clauses turned out to be unverifiable as written rather than unmet: **"the adversarial matrix"**
names nothing in the repository, and **"recovers"** has no definition. Those are defects in the
specification. A criterion that cannot be resolved from the artifact cannot be accepted from it,
and rewording them to match whatever the code happens to do would be the exact weakening this
project forbids.

---

## G1 clause 1, settled by reading the composition path (2026-08-15, controller)

Five verifiers refuted "every public capability is executable for its exact live
configuration" and all five reached it the same way: composing
`production.env.reference` section B yields **chains composed = 0**. Five agents
agreeing is weaker evidence than it looks if they share an assumption, so I
checked the mechanism directly rather than accepting the chain of reports.

**The hypothesis I tested and disproved.** The admission matrix has a
`deposit-only` arm, which suggested a chain might compose without signing
material — in which case a mainnet deployment with no mnemonics would still
serve deposits, and the clause would be TRUE under a reading nobody had tried.

It does not. `Init` returns `(false, nil)` on an empty mnemonic in every family:

- `internal/app/chains/bitcoin.go` `Init`
- `internal/app/chains/tron.go` `Init`
- `internal/app/chains/solana.go` `Init`
- `internal/app/chains/xrpl.go` `Init`
- EVM gates on `hasConfiguredBuiltins` at `internal/app/chains/evm.go` `Init`

`deposit-only` means a chain that IS initialised but is missing a later lane —
not a chain without keys. The five refutations were right, and the reason is
inherent rather than incidental: deposit address derivation needs the key
material, so a deployment that cannot sign cannot honestly hand out an address
it may never be able to spend from.

`production.env.reference` requires all six mnemonics empty on mainnet, and says
why: "an in-process mnemonic is the custody model this deployment does not
accept." The approved signer, its key ceremony and its runbook are human-owned
mainnet release gates. **So the clause is unsatisfiable by repository code under
the documented mainnet configuration, by design.** It is not a testing gap and
no further verification round can change it.

### What that leaves, and what it does not

`internal/app/app.go` `New` logs `Info "chain not configured, skipping"` and
continues. With six empty mnemonics the loop skips six times, `a.Chains` is
empty, and startup succeeds. Readiness then reports **ready**:
`internal/server/readiness.go` `checkMoneyLanes` sets the detail to "no chain is enabled" and
returns `checkOK` regardless, and with no chains there are no scanner tasks for
`checkTasks` to find. A mainnet deployment built exactly as the reference
documents comes up, passes its probe, and publishes no capability.

Fail-closed on money — it cannot publish a capability it cannot serve, which is
the property that matters. But nothing distinguishes it from a working
deployment except six Info lines.

**A defect I nearly reported and withdrew.** `checkMoneyLanes` returns `checkOK`
unconditionally, appending halted-checkpoint counts to a detail string, while
the file header promises "`degraded` is a process whose lanes stopped". That
reads as a check that can never fail. It is not: `scanner.go` `claim` `claim`
separates "nothing to do" from "halted" on purpose — its own comment says the
reasons "are not equally benign and the predicate above cannot tell them apart"
— and returns `ErrHalted` on **every** subsequent cycle, so the task keeps
failing and `checkTasks` reports un-ready at `consecutiveFailureBudget = 3`.
The halt surfaces; money_lanes is informational and the header's promise is kept
by a different check. Checked before reporting, which is the only reason this
is a paragraph rather than a false finding.

### Owner decision

Two ways to close, and only the owner can pick:

1. **Build and deploy the external signer.** Its *deployment* and key ceremony
   are already human gates in section 9, so repository code alone still cannot
   close the clause — this moves it, it does not remove it.
2. **Restate the clause's subject as a custody-enabled configuration**, and make
   a zero-chain mainnet process report un-ready rather than ready. That is not
   the weakening section 3 forbids: it removes no capability and lowers no
   assertion. It adds one — that a process which can serve nothing must say so —
   and makes the remaining claim true in the sense that matters.

I recommend 2, with the readiness change as the price of it, and 1 tracked where
it already lives: a human-owned mainnet release gate.
