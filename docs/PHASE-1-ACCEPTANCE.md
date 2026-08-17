# Phase 1 — acceptance record

**Scope of this document.** Phase 1 was to determine what Fiatless v1 requires and
to verify the units claimed complete. That determination lives in
`docs/V1-DEFINITION-OF-DONE.md`. This record states what was *verified*, what was
*fixed*, what remains *open*, and what needs an *owner decision* — at one exact
clean committed HEAD.

**No gate is marked `[x]` in this record that has known-open work.** Where a unit
satisfies its `Done when` clause but its work list carries open items, both facts
are stated. A `[x]` that swallows open work is the false release gate section 3
forbids, and it is the specific failure this record exists to avoid.

---

## 1. The gate, at one exact clean committed HEAD

This record is committed at the HEAD its gate was verified against, on branch
`refactor`, with a clean working tree. The run below is reproduced in that
commit's message.

| check | result |
|---|---|
| `go test -p=1 -count=1 ./...` (application/backend) | **75 packages ok, 0 FAIL, exit 0** |
| `sha256sum -c migrations/CHECKSUMS.txt` | **20/20 OK, exit 0** |
| `scripts/release/verify-production-contract.sh --self-test` | **24/24 mutations produced their expected failure, exit 0** |
| `scripts/release/verify-production-contract.sh` | **PC1–PC8 ok, exit 0** |
| `go vet ./...` | exit 0 |
| `go build ./...` | exit 0 |

---

## 2. G0 — compact migration baseline

**Status: ACCEPTED, with clause 5 scoped and a residual risk recorded below.**

Six clauses. Five were confirmed repeatedly by independent blind verifiers, most
recently by **two verifiers working from isolated worktrees who shared no
findings** — each confirming clauses 1, 2, 3, 4 and 6 by execution and mutation
rather than by reading:

| clause | verdict | how |
|---|---|---|
| 5–10 coherent migration versions | CONFIRMED | ten versions applied, rolled back to zero objects, and re-applied to a byte-identical dump |
| local environments rebuild from zero | CONFIRMED | real compose boot on a fresh volume → `migrate` applied 1..10 → `/readyz` **HTTP 200** |
| old and compact schemas equivalent, no unexplained exception | CONFIRMED | 81 audited migrations replayed against the frozen baseline over 16 catalog probes; proven non-vacuous by mutation |
| full/down-one cycles via the real deployment command | CONFIRMED | `migrate/migrate:v4.18.3` with production's own `-path`/`-database` contract, all four phases |
| **all number-coupled tests/docs corrected** | **see below** | |
| checksum manifest immutable | CONFIRMED | mutated both directions — an in-place edit and an unrecorded file — each firing its own named guard |

### Clause 5 — scope, set by the owner

Clause 5 is scoped to the **migration-number class**: prose, comments, test
names, failure messages and configuration that attribute behaviour to a numbered
migration. That is the unit's own vocabulary — step 9 of this gate is titled *the
test triage* and opens on "migration-number-coupled tests", which the `Done when`
sentence abbreviates.

**The scope was narrowed by the owner, not by the implementer, and this record
says so deliberately.** An implementer narrowing a criterion to achieve a green
is weakening by redefinition, which section 3 forbids. The narrower reading was
available and better grounded throughout, and was still not taken until the owner
took it.

### What discharges the scoped clause — a gate, not an audit

`TestInRangeMigrationReferencesArePinned` walks every text file, extracts every
migration reference under each spelling the pattern knows, and requires each
file's sorted multiset of in-range numbers to match a pinned entry carrying a
written reason. A new reference fails until someone adds it deliberately; a
removed one fails too. `TestMigrationReferencePatternMatchesEverySpelling` pins
the pattern itself, so a spelling that stops matching fails loudly rather than
narrowing coverage in silence.

### The guard's limits are named, not asserted away

Its header used to end *"so no axis is enumerated any more"* — and a seventh hole
was found underneath that sentence. **A claim of completeness is what stops the
next person looking.** The header now states what it does not cover, and each
limit has a case in the spelling table:

- **CLOSED — a number inside a Go identifier.** `TestMigration25Foo` has no word
  boundary before `Migration`, so every arm was blind to the commonest spelling
  in a Go codebase. Closed by an arm that consumes the leading letter; measured
  at ~180 identifier sites, all carrying out-of-range numbers, so it cost no pin.
- **OPEN — a spelled-out numeral.** No arm can see "Three". This hid a test
  attributing the asset-standard set to the wrong migration while its own failure
  message twenty lines below named the right one. Closing it means matching
  English numerals, which collides with ordinary prose ("three migrations"), so
  it stays open until someone measures the false positives.
- **OPEN — an unhyphenated lowercase prefix**, e.g. "remigration 4". No such word
  occurs here.

### A guard's coverage is not the class's coverage

The guard enforces only **in-range** references and deliberately permits
out-of-range ones, because most are legitimate history. A sweep that delegated
this class to the guard therefore reported zero — while an operator runbook was
telling someone mid-rollback to go read migrations that do not exist.

The remainder is handled by a written convention rather than a gate: **a file
whose migration numbers are pre-v1 must declare itself historical.**
`docs/runbooks/postgresql-role-cutover.md` models it; ADRs 0007, 0008 and 0010
now carry the same blockquote. A dangling reference in a scoped file is waived;
in an unscoped, present-tense file it is a defect.

### The residual risk, accepted

Outside the scoped class sits every other number in the repository's prose —
counts of checks, mutations, probes, files, tests and objects. **That remainder
is maintained by audit, not by a gate, and it is not asserted to be complete.**

The evidence for stating that plainly rather than claiming closure:

| round | independent verifiers | defects found | overlap between them |
|---|---|---|---|
| 7–12 | 1 each | 1 each | — |
| 13 | 2 | 5 | **none** |
| 14 | 2 | 7 | **none** |
| partitioned sweep | 6 finders + 6 adversarial verifiers | **52 confirmed of 57 raised** | disjoint by construction |

Findings per verifier rose from ~1.0 to 3.5 across rounds 13–14 — **after** two
class sweeps had run and after a systematic guard blind spot had been closed.
Zero overlap between independent verifiers, twice running, meant each was
sampling a different slice with a different method and none was exhausting it.
Partitioning the corpus explicitly and verifying adversarially then raised the
yield roughly sevenfold in a single pass, which is what confirmed the diagnosis:
the earlier rounds were not converging on an empty set, they were sampling a
populated one.

Two shapes recur and no guard catches either by construction:

- **Right number, wrong object.** The pointer resolves — to a JOIN predicate, a
  blank line, a variable four lines off, a table created in one migration whose
  immutability trigger lives in another. It reads as correct.
- **A justification silent on what it covers.** A pin's `Why` can be true and say
  nothing about one of the sentences it pins. Silence is indistinguishable from
  coverage. Measured error rate on those justifications: **10 of 71**.

Every defect found in rounds 11–14 and in the partitioned sweep has been fixed.
What cannot be asserted is that none remains. That is the accepted risk. It is
**unbounded in extent and bounded in consequence** — these are wrong numbers in
prose, not wrong numbers in money paths, which are guarded by database
constraints and by section 6's gate.

---

## 3. G1 — truthful capability and historical-completeness claims

**Status: `[~]`. Clauses 2, 3 and 4 confirmed. Clause 1 is an OWNER DECISION.**

### Clause 1 — not a testing gap

*"Every public capability is executable for its exact live configuration"* was
refuted five times by five independent verifiers, then verified a sixth time at
the composition path rather than by accepting the chain of reports — because five
agents agreeing is weak evidence if they share an assumption.

**The mechanism.** `application/deploy/production/production.env.reference`
requires **all six wallet mnemonics empty on mainnet**, and says why: *"an
in-process mnemonic is the custody model this deployment does not accept."* Every
family's `Init` then returns `(false, nil)` on an empty mnemonic. Zero chains
compose, so no public capability is executable. The clause is false under the
documented mainnet configuration **by design**.

**The reading that would have saved it, tested and disproved.** The adversarial
admission matrix has a `deposit-only` arm, which looked like a chain composing
without signing material. It is not: `deposit-only` means a chain that
*initialised* but is missing a later lane. A chain without keys never initialises
at all, and the reason is inherent — deposit address derivation needs the key
material, so a deployment that cannot sign cannot honestly issue an address it
may never be able to spend from.

**What that leaves, which nothing currently catches.** With zero chains, startup
succeeds, no scanner tasks exist for the readiness `checkTasks` to find, and
`checkMoneyLanes` returns `checkOK` with the detail "no chain is enabled". **The
documented mainnet deployment comes up, passes `/readyz`, and publishes nothing.**
Fail-closed on money — it cannot publish a capability it cannot serve — but
indistinguishable from a working deployment to an orchestrator.

**Two paths. Only the owner can choose.**

1. **Build and deploy the approved external signer.** Its deployment and key
   ceremony are already human-owned release gates in section 9, so repository
   code alone still cannot close this clause. This **moves** it to section 9; it
   does not close it.
2. **Restate the clause's subject as a custody-enabled configuration, and make a
   zero-chain mainnet process report un-ready rather than ready.** This is not
   the weakening section 3 forbids: it removes no capability and lowers no
   assertion. It **adds** one — that a process which can serve nothing must say
   so — and makes the remaining claim true in the sense that protects money.

Recommended: **2**, with the readiness change as its price, and 1 tracked where
it already lives.

**A finding withdrawn before it was reported, recorded because the withdrawal is
the point.** `checkMoneyLanes` returns `checkOK` unconditionally while
`readiness.go`'s header promises `degraded` for "a process whose lanes stopped",
which reads as a check that can never fail. It is not one: the scanner's `claim`
deliberately separates "nothing to do" from "halted" — its own comment says the
reasons *"are not equally benign and the predicate above cannot tell them
apart"* — and returns `ErrHalted` every cycle, so `checkTasks` reports un-ready
after three consecutive failures. The halt surfaces through a different check
than the one it appears to be missing from.

---

## 4. G2 — shared reorg evidence and Bitcoin acceptance

**Status: `[~]`. Its `Done when` clause is CONFIRMED ×4. Three work-list items
are carried forward, and one of them needs an owner decision.**

The `Done when` clause — *"the real recurring scanner proves shared reorg
recovery, and a fresh production-composed Bitcoin runtime safely allocates,
recovers, and consolidates all four address forms under restart and
concurrency"* — was confirmed four times, with mutations isolating p2sh, p2tr and
p2pkh individually.

**That clause does not cover items 3, 6 and 7 of the unit's own work list.**
Marking the heading `[x]` would assert them, so it is not marked.

### Item 6 — CLOSED during this phase

Bitcoin's duplicate-page coverage was **inert**. Its convergence test called the
import twice more to prove re-delivery, but every claim is gated on
`history_sync_status IN ('pending','running')` and completion sets `'completed'`
— and the test never reset it, so both extra calls processed **zero deliveries**.
The comment asserting the opposite was factually wrong, and Bitcoin was the only
chain of four with no `duplicate_page_test.go`.

Now closed: a duplicate-page test on the reachable shape (one *block* named by
rows on both sides of a page edge — the same *page* twice is unreachable, because
the cursor's `FloorTxIDs` drops a re-served txid before the node is asked), with
the delivery-count guard that distinguishes "correctly deduplicated" from "never
delivered". A non-vacuity guard was added to the restart test too: with the reset
silently broken it had passed on a lane that ran exactly once, every pre-existing
assertion holding trivially. **This gap was on the deposit path, which the
mainnet fence deliberately leaves reachable.**

### Item 3 — OWNER DECISION: closed by refusal, not by the remedy asked for

Neither remedy in the item exists. There is no per-wallet scheme column and no
resolver; `bitcoinKeyScheme` is a hardcoded literal switch on the recovery path
taking **one** address type per process, and the persisted `derivation_path` is a
*tripwire* — read only to compare against a re-derivation, never used as an input.

What was built instead is a **startup refusal**: changing
`BITCOIN_WALLET_ADDRESS_TYPE` once a custody root exists fails startup, tested,
including the cross-form race. That is real and it makes the hazard unreachable.
But it closes the item by making its premise impossible rather than by doing what
it asks: **a deployment is permanently locked to one address form and can never
recover a mixed-form history.**

That is a substitution, and accepting or rejecting it is the owner's call.

*Flagged, unresolved:* it sits in tension with item 4, which requires
consolidating **mixed** P2PKH / P2SH-P2WPKH / P2WPKH / P2TR inputs in one valid
transaction. If a deployment can only ever issue one form, where the mixed inputs
come from is an open question.

### Item 7 — OPEN: three of six cases reach terminal accounting

| case | status |
|---|---|
| crash (withdrawal) | terminal |
| ambiguous broadcast | terminal |
| exact-byte rebroadcast | terminal (withdrawal path) |
| crash (consolidation) | partial — ledger asserted in one test, run status in another; the halves never meet |
| confirmed conflict | **deliberately** ends at operator attention, holds retained |
| exhaustion | **deliberately** ends at an open reconciliation case |
| **reorg** | **no coverage** — Bitcoin is absent from `reorgLanes` |

The reorg gap is the real one: a broadcast-but-unconfirmed withdrawal or
consolidation orphaned by a shallow reorg has no test asserting what happens to
its coins, reservations or holds. For a *settled* withdrawal the design argument
holds (max reorg depth is below required confirmations), and the single existing
test proves invariance rather than terminal accounting.

**Fencing.** Bitcoin outbound and sweep are refused on mainnet by
`refuseMainnetBitcoinOutbound`, whose own text names precisely these defects. The
fence is what makes them currently harmless, and item 7 is the precondition for
lifting it. The item 6 gap, now closed, was on the **unfenced** deposit path.

---

## 5. Defects found and fixed during Phase 1

The partitioned sweep raised 57 candidates across six disjoint slices; **52
survived independent adversarial verification and all 52 were applied**, in six
commits plus one follow-up. Verified after: `go build` 0, `go vet` 0,
`go test -p 4 -count=1 ./internal/...` 0 with zero FAIL, admin-app `typecheck` 0
and `npm test` 42 passing. A residual grep for every token removed returns empty.

**Two corrections came back the other way, and both matter more than the fixes.**
The brief misidentified a token in one console file — the dead citation was a
different migration number than stated, dead either way. And the brief told the
implementer explicitly *not* to touch `internal/ops/history.go`, which carried
the identical wrong count that the sweep was correcting one file over; the
implementer flagged it rather than silently obeying or silently fixing it. That
site is now corrected. **An instruction not to look is the most expensive kind of
wrong instruction, because nothing downstream can recover from it.**

The recurring classes:

- **Stale counts** in prose asserting a total the tree derives elsewhere — a
  trigger count wrong under every counting method, a pin total wrong by more than
  double on the day it was written, "seventeen mutations" against a self-test
  that prints its own tally.
- **Locators that resolve to the wrong thing** — five identical citations
  pointing at a JOIN predicate, one at a blank line, one four lines off.
- **Dead locators** — eleven `section 10` citations into a nine-section document,
  three of them in the runbooks an operator reads while holding a release; a
  closure note naming a test that had been renamed out of existence; four dead
  test names at the head of doc comments, which `go vet` cannot see.
- **Findings recorded as open that had been closed**, in the brief an implementing
  agent works from — one of which would have had them build a redundant lane.
- **Conclusions whose reason expired** — a table kept because "three families
  write it" after the writers were deleted.

---

## 6. Open, and owner-owned

1. **G1 clause 1** — build the external signer, or restate the clause and make a
   zero-chain mainnet process report un-ready. Section 3 above.
2. **G2 item 3** — accept or reject single-address-form-forever, closed by
   refusal rather than by a resolver. Section 4 above.
3. **G2 item 7** — the Bitcoin reorg lane, and the consolidation-crash halves that
   never meet. Real work, fenced on mainnet.
4. **`blockchain_parses` has no writer.** Phase 0 deleted the legacy ingestion
   fork; the create/update/read functions have zero callers outside their own
   definition and tests. The compact baseline creates a table with no writer, no
   reader and no non-Go consumer. G0's equivalence claim is unaffected — the
   baseline reproduces the audited schema, which is what it asserts — but
   dropping the table needs a new migration and its own decision.
5. **A false scope claim on a fail-closed money fence — and it cannot be fixed
   without breaking G0 clause 1.** The catalog comment on
   `outbound_canonical_reorg_cases` reads *"Durable fail-closed overlay for an
   exact signed **EVM** withdrawal orphaned by a canonical reorg."* The table is
   chain-neutral: `evm_nonce_allocation_id` is the **only** identity column in it
   without `NOT NULL` — every sibling has one — its hash CHECK admits a 128-hex
   Solana signature, five families write the intents that feed it, and the lane's
   own source calls EVM-only a *fixed* defect that once "refused every Tron,
   Solana, XRPL and Bitcoin withdrawal as incomplete".

   Its sibling `evm_sweep_canonical_reorg_cases` carries the same overstatement
   and is harmless, because `evm_sweep` is in the table name. **This table's name
   carries no chain marker, so the catalog comment is the sole source of the
   wrong belief.** The incident shape: a reorg orphans a Bitcoin or Solana
   settlement, an operator finds a frozen project asset account, runs `\d+`, is
   told the table is for EVM withdrawals, and concludes the freeze is
   mislabelled. Unfreezing releases money the reversal machinery is holding.

   **The conflict, which is the actual decision.** `COMMENT ON` is catalog-only —
   no data change, no rewrite, no meaningful lock, trivially reversible — so the
   remedy is cheap. But it requires a new migration, the next free version is
   eleven, and **G0 clause 1 requires "5–10 coherent migration versions"**. The
   directory sits exactly at that ceiling. Correcting this comment through the
   migration stream makes clause 1 false as written. The two cannot both hold,
   and choosing between them is not mine to do.

6. **ADR 0003 gate item 11** — "implement the deferred project-scoped webhook
   routes" is stale by the same evidence that retired the deferral prose: six
   webhook operations ship, with handlers, scope policy and contract tests. It
   sits in a mainnet-gate checklist whose closure turns on delivery-worker
   composition and polling parity, which was not established. Owner call.
7. **G3–G9 are untouched by this phase.** All gates stand at `[~]` except G9 at
   `[ ]`.

---

## 7. What Phase 1 established about method

Recorded because it changed the outcome more than any single fix:

- **A claim of completeness is itself a defect.** Twice, a sentence asserting
  full coverage was the thing that stopped the next person looking, and a hole
  was found directly underneath it.
- **Validate a counting method on a control before calling a number stale.** One
  figure looked wrong to three separate auditors and was exactly right.
- **Count PASS lines, never the absence of FAIL.** A mutation lies five ways: it
  fails to compile, it silently fails to apply, it is served from cache, it
  applies to a file that does not exist, or it is killed by the schema before
  reaching the assertion under test.
- **Independent verifiers sharing a working tree read each other's mutations as
  defects.** The stronger the verification method, the worse the interference.
- **A guard's exclusions were designed against the guard's purpose, not against a
  sweep's.** "Delegated to the guard, green" is indistinguishable from "not
  examined".

---

## 8. Coverage — including the region that was skipped twice

A completeness critic ran against the partitioned sweep with one question: what
was never searched? Its largest answer was **`application/backend/migrations/`**,
skipped twice over — the guard lists it in `skippedDirectories` (frozen and
checksummed, so a finding could not be corrected anyway), and the sweep then used
it as *ground truth* in all six slices and audited it in none, inheriting the
guard's exclusion without restating it. That is the same "a guard's coverage is
not the class's coverage" failure that produced the runbook defect, one level
deeper.

**That region has now been audited, and it changes one thing materially.**

For the clause that was scoped, the result is clean: **all 100 migration/version
number references in the region verified correct**, along with 12 cross-file
locators and the counts. Priorities 1, 3 and 4 came back with nothing.

Priority 2 did not. The `COMMENT ON` surface — 63 statements shipped into the
live PostgreSQL catalog, read through `\d+` during incidents, covered by no
guard at all — carried **one operator-dangerous defect and five harmless-but-wrong
ones**. The auditor's first pass concluded nothing there justified a new
migration; it then reversed that judgement on evidence. The reversal is recorded
because a verdict that changes under its own checking is worth more than one that
never moved.

**Still unexamined, and named rather than implied:**
`docs/openapi/fiatless-v1.yaml` (2,577 lines — two ADRs were verified *against*
it, it was never verified itself); `docs/security/`;
`.claude/skills/gitnexus/*/SKILL.md`; `application/backend/proto/**` beyond the
four pinned files; shell scripts outside `scripts/`; and config/env outside
`application/deploy/`.

Nothing untracked is relevant: `git ls-files --others --exclude-standard` is
empty.
