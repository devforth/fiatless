package schemaupgrade

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"fiatless/internal/testutil"
)

// This file guards a class the two CHECKSUMS.txt guards do not touch.
//
// TestNextFreeMigrationVersionMatchesDisk and
// TestChecksumsSecondaryVersionClaimsMatchDisk police sentences about the NEXT
// FREE version, in two files. Nothing checked prose of the form "migration N
// does X" -- and that is the class that actually rots here. G0 squashed an
// 81-version stream into ten files and RE-USED the numbering, so roughly 170
// comments naming a pre-v1 migration kept their numbers while the files under
// those numbers became something else entirely.
//
// The damage is asymmetric, and that asymmetry is the whole design:
//
//   - A number AT OR ABOVE the next free version dangles. It is a dead link,
//     it is honest about being history, and renumbering it would turn one dead
//     reference into another. Left alone, deliberately.
//   - A number AT OR BELOW the highest live version RESOLVES -- to a live file
//     that is almost never the one the sentence means. It sends a reader
//     confidently to the wrong migration, which is worse than a dead link.
//     That is a live defect.
//
// Two hand-sweeps of this class had already landed before this guard existed.
// The first corrected 3 sites, the second 22, and a blind re-audit then found
// 13 more. Sweeping by hand does not converge, because nothing fails when the
// next one is written. So the set is pinned instead: every in-range reference
// in the repository is listed below with the reason it is correct, and both
// directions fail. A new one fails until somebody adds it deliberately; a
// removed one fails so the list cannot rot into a description of the past.
//
// This mirrors TestEveryRequiredCatalogProbeIsStillPresent, which pins a set
// for the same reason.
//
// The guard has since been holed twice, on two different axes, each found by a
// blind verifier AFTER the previous hole was closed:
//
//  1. A PATH the walk missed. The walk keyed on filepath.Ext against an
//     allowlist, and Ext(".env.example") is ".example", so an operator-facing
//     config file with a wrong "Migration 10" was never opened.
//  2. A SPELLING the pattern missed. The separator was `\s+`, so `migration-N`
//     was invisible -- and ~20 in-range references, eight of them in the same
//     operator runbook, hid behind it.
//
// Both were coverage, not logic, and a guard's own coverage is the part
// nothing else guards: an unsearched file and a clean one produce the same
// green. So neither axis is enumerated any more. The walk reads every text
// file and names its exclusions; the pattern accepts every separator and
// TestMigrationReferencePatternMatchesEverySpelling fails when one stops
// matching. The pin list absorbs the false positives that buys, because a pin
// costs one line and a reason, and a missed reference is a live defect in an
// operator runbook.

// migrationReferencePin records one file's in-range migration references and
// why each is correct.
//
// The key is the file, and the value is the sorted multiset of in-range numbers
// it names -- NOT a line number and NOT the sentence text. That choice is what
// keeps this guard from crying wolf:
//
//   - Line numbers shift when anything above them is edited, so a pin on
//     (file, line) would fire on every unrelated insertion.
//   - Sentence text changes whenever prose is improved, so a pin on the
//     sentence would fire on exactly the harmless rewording this guard must
//     tolerate. "migration 8 refuses a signing lease" may become "a signing
//     lease is refused by migration 8" freely.
//
// What CANNOT change silently is which migrations a file claims, and how many
// times. Counts are kept rather than a plain set because the recurrence this
// guard exists to stop was twice a SECOND wrong reference added to a file that
// already had a correct one -- scripts/migrations/partition.py and
// internal/ops/assets_test.go each held two, and both hand-sweeps found only
// the first. A set would have stayed green for the second.
//
// The cost of keeping counts is that merging two references into one sentence,
// or splitting one into two, fails until the count is updated. That is a real
// but rare edit, and it is the same deliberate act as adding a reference.
type migrationReferencePin struct {
	// Numbers is the sorted multiset of in-range migration numbers the file
	// names.
	Numbers []int
	// Why records what makes those numbers correct. Required, and read by a
	// human, not matched by anything -- its job is to make an addition to this
	// list an act of research rather than a way to get back to green.
	Why string
}

// pinnedMigrationReferences is the checked-in set. Paths are repository-relative
// with forward slashes.
//
// Three kinds of entry appear here, and the distinction is load-bearing:
//
//   - LIVE: the number names the migration in this directory that really owns
//     the object. Verified against the .sql, not against another comment.
//   - PRE-V1: the sentence is about the audited stream at tag
//     `legacy-migration-baseline-v0`, where that number meant a different file.
//     The prose says so in words, so a reader is not misdirected.
//   - META: the number is being discussed AS a number -- a boundary, a range,
//     an example -- rather than used to attribute behaviour.
var pinnedMigrationReferences = map[string]migrationReferencePin{
	// --- LIVE: migration 1 owns the networks/assets/projects/wallets tables ---
	"README.md": {Numbers: []int{1},
		Why: "LIVE. chain_signer_bindings is CREATE TABLE'd in 1_networks_assets_projects_wallets."},
	".env.example": {Numbers: []int{1},
		Why: "LIVE. chain_signer_bindings is CREATE TABLE'd in 1_networks_assets_projects_wallets; " +
			"the update/delete-refusing trigger that makes it immutable is a migration 8 function, so " +
			"the prose now attributes only the CREATE to a number, same as 0005's 'Migration 1 creates " +
			"chain_signer_bindings ... A database trigger rejects update and delete' (no number on the " +
			"trigger sentence). This said 'Migration 10' until 2026-08-14, true only of the pre-squash " +
			"audited stream (10_chain_signer_binding.up.sql at legacy-migration-baseline-v0); live " +
			"migration 10 grants schema_migrations SELECT and names no blockchain object at all. This " +
			"file was invisible to this guard until 2026-08-14: filepath.Ext(\".env.example\") is " +
			"\".example\", outside the extension allowlist the walk keyed on at the time."},
	"application/backend/internal/assets/doc.go": {Numbers: []int{1},
		Why: "LIVE. chain_assets is CREATE TABLE'd in 1_networks_assets_projects_wallets."},
	"application/backend/internal/assets/identity.go": {Numbers: []int{1},
		Why: "LIVE. The chain_assets.standard column (migration 1 line 147) and the " +
			"chain_assets_standard_check that fixes its value set (line 159) are both migration 1. " +
			"This said 'migration-3-compatible' until 2026-08-14 -- pre-v1 3_chain_event_foundation, " +
			"where chain_assets lived. It is NON-TEST source, and live migration 3 is the ledger and " +
			"reorg outbox, which names no asset standard."},
	"application/backend/internal/assets/identity_test.go": {Numbers: []int{1},
		Why: "LIVE. Mirrors identity.go: the standard set under test is chain_assets_standard_check, " +
			"migration 1 line 159. Said 'migration-3-compatible' until 2026-08-14."},
	"application/backend/internal/models/external_api_foundation.go": {Numbers: []int{1},
		Why: "LIVE. chain_assets and its coin_id column are both in migration 1 (coin_id at line 154). " +
			"This said 'migration 6's logical CoinID' until 2026-08-14; migration 6 creates no asset table at all."},
	"application/backend/internal/repositories/redundant_index_test.go": {Numbers: []int{1, 1, 1},
		Why: "LIVE. idx_blockchains_chain_id is declared in 1_networks_assets_projects_wallets."},
	"docs/adr/0005-canonical-evm-runtime-admission-and-handoff.md": {
		Numbers: []int{1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1},
		Why: "LIVE. chain_runtime_identities (line 23), chain_signer_bindings (43) and " +
			"asset_allowlist_revisions (67) are all CREATE TABLE'd in migration 1. Eight of these " +
			"eleven said migration-3, -9 or -10 until 2026-08-14 and were invisible to this guard: " +
			"the pattern's separator was `\\s+`, so only the three whitespace-spelled sentences were " +
			"seen. This ADR therefore asserted BOTH 1 and 10 for chain_signer_bindings, in the same " +
			"document, while the pin read green. The old numbers are the pre-squash audited stream " +
			"(3_chain_event_foundation, 9_chain_runtime_identity, 10_chain_signer_binding at " +
			"legacy-migration-baseline-v0); nothing in the prose says pre-v1, so they misdirected."},
	"docs/runbooks/canonical-evm-runtime-provisioning.md": {
		Numbers: []int{1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1},
		Why: "LIVE. Same three tables as ADR 0005, same migration 1. Nine of these eleven said " +
			"migration-3, -9, -10 or -9/10 until 2026-08-14, hidden behind the same `\\s+` separator. " +
			"This is the operator-facing file: an operator following 'inspect the migration-3 " +
			"allowlist' reads 3_ledger_confirmations_reorg_outbox, which holds no allowlist at all."},

	// --- LIVE: migration 4 owns withdrawals and outbound signing state ---
	"application/backend/internal/repositories/nonce_state_tron_shape_test.go": {Numbers: []int{4},
		Why: "LIVE. evm_account_nonce_states and ck_evm_account_nonce_states_address are in " +
			"4_withdrawals_signing_outbound_state, and that CHECK still carries the ^0x[0-9a-f]{40}$ arm " +
			"the sentence quotes (now beside the base58 arms that fixed it).",
	},

	// --- LIVE: migration 7 owns the operator audit tables ---
	"application/backend/internal/ops/audit.go": {Numbers: []int{7},
		Why: "LIVE. audit_events is CREATE TABLE'd in 7_operator_audit_task_health_security."},
	"application/frontend/admin-app/consoleAudit.ts": {Numbers: []int{7, 8},
		Why: "LIVE. audit_events is CREATE TABLE'd in migration 7 line 40; the append-only fence is " +
			"trigger audit_events_append_only over reject_audit_event_mutation, migration 8 line 10620. " +
			"This read 'append-only in the database (migration 7)' until 2026-08-14 -- the same " +
			"CREATE-vs-trigger conflation the .env.example fix drew, in the file the console's own " +
			"evidence guarantee is documented in. The companion '107' dangles above the boundary and " +
			"is left as history."},

	// --- LIVE: migration 8 owns every function, trigger, view, constraint and grant ---
	"application/backend/internal/app/chains/history_existing_wallet_test.go": {Numbers: []int{8},
		Why: "LIVE. The history-job state trigger is in 8_functions_triggers_views_constraints_grants."},
	"application/backend/internal/bitcoinoutbound/adoption_test.go": {Numbers: []int{8},
		Why: "LIVE. The signing-lease immutability fence is a migration 8 trigger."},
	"application/backend/internal/bitcoinoutbound/attention.go": {Numbers: []int{8},
		Why: "LIVE. The constraint trigger requiring an audit event on resolution is in migration 8."},
	"application/backend/internal/bitcoinoutbound/store.go": {Numbers: []int{8},
		Why: "LIVE. The single-owner guard on a `signing` row is a migration 8 trigger."},
	"application/backend/internal/evmoutbound/builder_test.go": {Numbers: []int{8},
		Why: "LIVE. The protocol-identity key contract the assertion names -- 'from_address' and not " +
			"'from' -- is read by migration 8 at lines 6191 and 8221 " +
			"(NEW.protocol_identity ->> 'from_address'). Correct as written; it was simply spelled " +
			"'migration-8' and so invisible until the separator widened on 2026-08-14."},
	"application/backend/internal/bitcoinoutbound/broadcast.go": {Numbers: []int{4, 8},
		Why: "LIVE. withdrawals is migration 4; the single-owner `signing` guard is migration 8."},
	"application/backend/internal/bitcoinoutbound/store_test.go": {Numbers: []int{4, 8},
		Why: "LIVE. withdrawals and its column CHECKs are migration 4; the lease-expiry fence is migration 8."},
	"application/backend/internal/ops/resolvecase.go": {Numbers: []int{8, 8},
		Why: "LIVE. The case identity guard and its allowed-transition set are migration 8 triggers."},
	"application/backend/internal/ops/resolvecase_test.go": {Numbers: []int{8},
		Why: "LIVE. The pending -> operator_attention transition is permitted by a migration 8 trigger."},
	"application/backend/internal/repositories/api_key_authority_migration_test.go": {Numbers: []int{8},
		Why: "LIVE. api_keys_key_prefix_key UNIQUE is added in migration 8 line 9104 (the TABLE is " +
			"migration 6; the partition sends every constraint to 8)."},
	"application/backend/internal/repositories/canonical_spend_gate_migration_test.go": {Numbers: []int{8},
		Why: "LIVE. The signing-lease guard function is defined in migration 8."},
	"application/backend/internal/repositories/durable_job_foundation_test.go": {Numbers: []int{4, 4, 8},
		Why: "LIVE + PRE-V1. The newly-inserted-row restriction is a migration 8 trigger. The two 4s " +
			"are the pre-v1 4_durable_job_foundation this test file is named after -- the protocol-0 " +
			"shape live migration 2 still permits by CHECK and migration 8 refuses on INSERT. The " +
			"number is historically CORRECT and was NOT renumbered: live migration 2 does not define " +
			"a prototype, so any live number here would be a new falsehood. The words 'pre-v1' and " +
			"the file name were added on 2026-08-14 so the frame is stated rather than inferred; " +
			"until then the hyphen spelling hid it from this guard entirely."},
	"application/backend/internal/repositories/outbound_safety_test.go": {Numbers: []int{8, 8},
		Why: "LIVE. Both are failure messages for a deliberate migration 8 reapply."},
	"application/backend/internal/repositories/withdrawal_reaper_test.go": {Numbers: []int{8},
		Why: "LIVE. The withdrawal state machine's transition trigger is migration 8."},
	"docs/adr/0009-tron-outbound-execution.md": {Numbers: []int{8},
		Why: "LIVE. The immutable-lease-while-signing fence is a migration 8 trigger."},

	// --- LIVE: the default project seed, and migration 8 is its ONLY home ---
	//
	// This is the cluster this guard was built for. The seed is a single INSERT
	// at 8_functions_triggers_views_constraints_grants.up.sql:16891, carrying the
	// marker `migration:8_functions_triggers_views_constraints_grants`. It is the
	// only INSERT in any migration that is not inside a function body, and
	// migration 6 contains zero DML of any kind. Ten of these said "migration 6"
	// until 2026-08-14.
	"application/backend/internal/app/chains/public_asset_admission_test.go": {Numbers: []int{8},
		Why: "LIVE. The default project 00000000-...-0001 is seeded by migration 8 line 16891."},
	"application/backend/internal/app/public_api_store_test.go": {Numbers: []int{8},
		Why: "LIVE. The default project 00000000-...-0001 is seeded by migration 8 line 16891."},
	"application/backend/internal/bitcoinoutbound/sweep_test.go": {Numbers: []int{8},
		Why: "LIVE. Migration 8 line 16891 seeds the default project and nothing else."},
	"application/backend/internal/confirmationworker/export_test.go": {Numbers: []int{8},
		Why: "LIVE. The default project is seeded by migration 8. This site was already correct " +
			"while its own package's outbound_reorg_test.go said 6."},
	"application/backend/internal/confirmationworker/outbound_reorg_test.go": {Numbers: []int{8},
		Why: "LIVE. The default project is seeded by migration 8 line 16891."},
	"application/backend/internal/historybackfill/bitcoin/reachability_test.go": {Numbers: []int{8},
		Why: "LIVE. The default project is seeded by migration 8 line 16891."},
	"application/backend/internal/historybackfill/solana/reachability_test.go": {Numbers: []int{8},
		Why: "LIVE. The default project is seeded by migration 8 line 16891."},
	"application/backend/internal/historybackfill/tron/convergence_test.go": {Numbers: []int{8},
		Why: "LIVE. The default project is seeded by migration 8 line 16891."},
	"application/backend/internal/historybackfill/xrpl/reachability_test.go": {Numbers: []int{8},
		Why: "LIVE. The default project is seeded by migration 8 line 16891."},

	// --- LIVE: mixed ---
	"application/backend/internal/ops/history.go": {Numbers: []int{1, 8},
		Why: "LIVE. ck_deposit_wallets_error (migration 1 line 312) ties the failure columns together; " +
			"the terminal-job UPDATE refusal is a migration 8 trigger."},
	"application/backend/internal/ops/history_test.go": {Numbers: []int{1, 8},
		Why: "LIVE. Same two objects the code under test names: ck_deposit_wallets_error in migration 1, " +
			"the deferred constraint trigger in migration 8."},
	"application/backend/internal/repositories/external_api.go": {Numbers: []int{2, 3, 6},
		Why: "LIVE. project_chain_transactions and _roles are migration 2; the ledger and reorg tables " +
			"are migration 3; api_keys and idempotency_keys are migration 6. This read 'migrations 3-6' " +
			"until 2026-08-14, which named neither end correctly."},
	"application/backend/internal/server/readiness_test.go": {Numbers: []int{10},
		Why: "LIVE. 10_runtime_reads_the_migration_version grants fiatless_runtime SELECT on schema_migrations."},
	"docs/adr/0004-durable-deposit-wallet-allocation.md": {Numbers: []int{1, 8},
		Why: "LIVE. deposit_wallets and its job columns are migration 1; deposit_wallets_wallet_id_key " +
			"is a migration 8 constraint."},

	// --- PRE-V1: about the audited stream at tag legacy-migration-baseline-v0 ---
	//
	// These numbers meant a different file when the sentence was written. Each
	// says so in words -- "pre-v1", "the audited stream", "G0 moved" -- so a
	// reader is not misdirected, and renumbering them would destroy the fact
	// they exist to record.
	"application/backend/internal/repositories/external_api_test.go": {Numbers: []int{6},
		Why: "PRE-V1. 'G0 moved the seed from migration 6 to baseline version 8' is the record OF the " +
			"move, and names both sides. This sentence is why the cluster was fixable."},
	"application/backend/internal/schemaupgrade/checksums_test.go": {Numbers: []int{4},
		Why: "PRE-V1. 'pre-v1 migrations 4, 14 and 44' is explicitly scoped by the words 'pre-v1', and " +
			"its companions 14 and 44 dangle above the boundary, which places the frame beyond doubt."},
	"docs/adr/0006-evm-outbound-execution-and-reconciliation.md": {Numbers: []int{8},
		Why: "PRE-V1. 'until the guard is restored or migration 8 removes the ledger schema' sits in a " +
			"paragraph whose other references are migration 17, which has no live file; the live " +
			"migration 8 creates no ledger schema (that is migration 3). Recorded as historical rather " +
			"than renumbered: V1-AGENT-GOAL.md logs this passage as an unresolved owner decision, and " +
			"an ADR is an accepted record of what was decided, not a description of today's tree."},
	"docs/adr/0007-durable-evm-sweeping.md": {Numbers: []int{8},
		Why: "PRE-V1. 'extracting the original bodies verbatim from migrations 8 and 26' is paired with " +
			"26, which has no live file, so the whole phrase is in pre-v1 numbering. Same recording " +
			"decision as 0006 above."},

	// --- META: the number is discussed AS a number, not used to attribute ---
	"application/backend/internal/schemaupgrade/catalog.go": {Numbers: []int{1, 8},
		Why: "META. 'migrations 1-8' names the frozen baseline range this catalog compares."},
	"application/backend/internal/schemaupgrade/compact_baseline_test.go": {Numbers: []int{1, 8, 9},
		Why: "META. The 1-8 comparison range, and migration 9 as the first excluded forward repair."},
	"application/backend/internal/schemaupgrade/repaired_runtime_behaviour_test.go": {Numbers: []int{1, 10, 10},
		Why: "META/LIVE. Migration 10 is the subject under test; migration 1 supplies the row the " +
			"branch always finds."},
	"application/backend/internal/schemaupgrade/view_definition_probe_test.go": {Numbers: []int{1, 10},
		Why: "META. 'migrations 1-10 are frozen' states the boundary this guard derives from disk."},
	"docs/G0-BASELINE-EQUIVALENCE.md": {Numbers: []int{9, 10},
		Why: "META/LIVE. Migration 9 as the first post-baseline repair, and migration 10's " +
			"schema_migrations grant. The two 'migration 6' seed attributions here were corrected " +
			"to name the audited file 6_external_api_foundation on 2026-08-14."},
	"docs/V1-AGENT-GOAL.md": {Numbers: []int{1, 4, 6, 10},
		Why: "META. States the collision rule itself, quoting 'migration 4' as the example of a " +
			"number that still resolves, and '6_external_api_foundation' as the example of a " +
			"low number that is CORRECT because it describes the audited stream. Do not edit " +
			"this file to satisfy this guard; update the pin."},
	"docs/V1-DEFINITION-OF-DONE.md": {Numbers: []int{1, 8, 8, 9, 10, 10},
		Why: "META. The 1-8 baseline range, migration 9 and 10 as forward repairs, and migration 8's " +
			"GRANT inventory. Do not edit this file to satisfy this guard; update the pin."},
}

// migrationReferenceRun matches a run of migration numbers introduced by the
// word "migration"/"migrations", in every separator spelling: "migration 8",
// "migration-10", "migration_4", "migration #1", "migrations 1-8",
// "migration-9/10", "pre-v1 migrations 4, 14 and 44".
//
// The separator class is the second hole this guard shipped with. It was
// `\s+`, which requires whitespace, so `migration-10` -- the spelling the EVM
// runbook and ADR 0005 use throughout -- was invisible, and ~20 in-range
// references hid behind it while the guard reported green. The class is now
// permissive by construction: whitespace, hyphen, underscore, `#`, or any
// combination, and `/` additionally joins a continuation ("migration-9/10").
// A false positive costs one pinned line; a missed reference is a live defect
// in an operator runbook, so the asymmetry decides the design.
//
// It still deliberately does NOT match "migration version N" or a bare
// "version N" (no digit follows the separator), nor a path like
// `migrations/1_networks_assets_projects_wallets.up.sql` (`/` does not open a
// run). Both spellings are unambiguous on their own, so leaving them unmatched
// keeps them the cheap way to write a reference that cannot rot.
//
// TestMigrationReferencePatternMatchesEverySpelling pins this list. Widening
// the walk without widening the pattern is what produced round two; a table
// that fails when a spelling stops matching is what stops round three.
var migrationReferenceRun = regexp.MustCompile(
	`(?i)\bmigrations?[\s_#-]*\d+(?:\s*(?:[-\x{2013}/]|to|and|,)\s*#?\d+)*`)

var migrationReferenceNumber = regexp.MustCompile(`\d+`)

// migrationNumbersIn returns every migration number body names, in order and
// unfiltered by range. Shared by the walk and by the spelling table, so the
// table proves the extraction the walk actually uses.
func migrationNumbersIn(body []byte) []int {
	var numbers []int
	for _, run := range migrationReferenceRun.FindAll(body, -1) {
		for _, raw := range migrationReferenceNumber.FindAll(run, -1) {
			number, convErr := strconv.Atoi(string(raw))
			if convErr != nil {
				continue
			}
			numbers = append(numbers, number)
		}
	}
	return numbers
}

// TestMigrationReferencePatternMatchesEverySpelling guards the guard.
//
// Both holes found in this file so far were coverage holes, not logic ones:
// a file the walk never opened, then a spelling the pattern never matched.
// Neither could fail, because a guard that finds nothing looks exactly like a
// guard with nothing to find. This table is the part that fails.
//
// The spellings are the ones the repository actually writes plus the ones a
// future author would reach for. `migration-N` is here because its absence was
// the second hole. `migration_N` and `migration #N` are here because they are
// the next two an author would write and neither is used today -- which is
// exactly why nothing else would notice if they stopped matching.
func TestMigrationReferencePatternMatchesEverySpelling(t *testing.T) {
	cases := []struct {
		text string
		want []int
	}{
		{"migration 1", []int{1}},
		{"migration-1", []int{1}},
		{"migration_1", []int{1}},
		{"migration #1", []int{1}},
		{"migration#1", []int{1}},
		{"Migration 1", []int{1}},
		{"MIGRATION-1", []int{1}},
		{"migrations 1-10", []int{1, 10}},
		{"migrations 1 to 10", []int{1, 10}},
		{"migrations 1, 2 and 3", []int{1, 2, 3}},
		{"migration-9/10 zero-seed checks", []int{9, 10}},
		{"the migration-9 and migration-10 objects", []int{9, 10}},
		{"pre-migration-71 lane", []int{71}},
		{"the migration-3-compatible chain asset standard", []int{3}},

		// The deliberate escape hatches. Each is unambiguous without a
		// number-to-file mapping, so matching them would be noise.
		{"migration version 1", nil},
		{"schema version 10", nil},
		{"migrations/1_networks_assets_projects_wallets.up.sql", nil},
		{"migration_reference_pins_test.go", nil},
		{"10_runtime_reads_the_migration_version.up.sql", nil},
	}

	for _, testCase := range cases {
		got := migrationNumbersIn([]byte(testCase.text))
		if !sameNumbers(got, testCase.want) {
			t.Errorf("migrationReferenceRun on %q found %s, want %s.\n"+
				"A spelling this guard must see stopped matching, or one it must "+
				"ignore started. Fix the pattern, not this table -- the table is "+
				"the record of which spellings were decided.",
				testCase.text, formatNumbers(got), formatNumbers(testCase.want))
		}
	}
}

// repositoryRoot is this package directory's distance to the repository root.
// Same relative-path idiom as g0EquivalenceDocPath above.
const repositoryRoot = "../../../.."

// looksBinary reports whether body is not text a reader could be misled by.
//
// This replaces an extension allowlist (".go", ".md", ".py", ".sh", ".ts",
// ".tsx", ".js", ".sql", ".yml", ".yaml"), which was the FIRST of this guard's
// two coverage holes: filepath.Ext(".env.example") is ".example", so an
// operator-facing config file carrying a wrong "Migration 10" was never
// walked. Patching that one extension left the same shape of hole open for
// .txt, .toml, .json, Dockerfile, Makefile and every other format nobody had
// thought of yet -- an allowlist can only ever enumerate the formats already
// remembered.
//
// So the walk is permissive and the exclusions are explicit: everything is
// read unless it is binary. A NUL byte in the first 8 KiB is the same
// heuristic git and grep use to make that call, and it costs one pass over
// bytes already in memory.
func looksBinary(body []byte) bool {
	head := body
	if len(head) > 8000 {
		head = head[:8000]
	}
	return bytes.IndexByte(head, 0) >= 0
}

// skippedDirectories are excluded from the walk, each for a reason that would
// otherwise make this guard fire on something nobody can act on.
var skippedDirectories = map[string]bool{
	// Frozen and checksummed. A migration may not be edited once applied, so a
	// finding here could not be corrected even if it were wrong -- and it is
	// not: each file's role guard names only ITSELF ("migration 7 must run as
	// fiatless_schema_owner"), which is true by construction.
	"application/backend/migrations": true,

	// Dated plan snapshots. Each records what was believed on its date --
	// "Migrations 1-9 are frozen" was true when written and is now a fact
	// about that day, not a claim about today. Rewriting one would falsify a
	// record, and pinning them would fail every new plan document on arrival,
	// which is how a guard gets deleted.
	"docs/superpowers/plans": true,

	"node_modules": true,
	"vendor":       true,
}

// skippedFiles are individual files excluded from the walk. Every entry needs
// a reason a reader can check, because each one is a place a wrong attribution
// could hide -- the same shape of hole that let .env.example carry a stale
// "Migration 10" for months.
var skippedFiles = map[string]bool{
	// This file. It explains the rule by quoting the numbers ("migration 7
	// must run as fiatless_schema_owner") and now also carries a table of
	// every spelling, so pinning it would make every improvement to the
	// explanation fail the guard it explains -- the precise brittleness this
	// design otherwise avoids. Nothing here attributes behaviour to a
	// migration; it only describes the class.
	"application/backend/internal/schemaupgrade/migration_reference_pins_test.go": true,

	// Checked-in dependency manifests. Module paths and package versions are
	// machine-written, no human reads them for an attribution, and a package
	// whose name ends in a digit after "migration" would fire forever with no
	// prose to correct.
	"application/backend/go.sum": true,
	"application/backend/go.mod": true,
}

// TestInRangeMigrationReferencesArePinned fails when the repository gains or
// loses a reference to a migration number that resolves to a live file.
func TestInRangeMigrationReferencesArePinned(t *testing.T) {
	highest := highestOnDiskMigrationVersion(t, testutil.MigrationsDir(t))

	found := scanForMigrationReferences(t, highest)

	// Guard the guard. If the walk stops finding anything -- a moved package,
	// a broken relative path, an extension list that no longer matches -- an
	// empty result would agree with an empty pin list and pass vacuously.
	if len(found) == 0 {
		t.Fatalf("scanned the repository from %s and found no in-range migration "+
			"reference at all. This repository has many; the walk is broken, not the tree.",
			repositoryRoot)
	}

	for path, numbers := range found {
		pin, pinned := pinnedMigrationReferences[path]
		if !pinned {
			t.Errorf("%s references migration(s) %s, which resolve to live files "+
				"(the highest version on disk is %d), and it is not pinned.\n"+
				"Establish what is ACTUALLY true by reading the .sql -- not by trusting "+
				"a neighbouring comment -- then either correct the prose or add:\n\n%s\n",
				path, formatNumbers(numbers), highest, pinEntryLiteral(path, numbers))
			continue
		}
		if !sameNumbers(pin.Numbers, numbers) {
			t.Errorf("%s now references migration(s) %s but is pinned at %s.\n"+
				"A number changed, or one was added or removed. Confirm the new set "+
				"against the .sql and update the pin:\n\n%s\n",
				path, formatNumbers(numbers), formatNumbers(pin.Numbers),
				pinEntryLiteral(path, numbers))
		}
		if strings.TrimSpace(pin.Why) == "" {
			t.Errorf("%s is pinned with an empty Why. State what makes %s correct, "+
				"or this list records only that somebody wanted the build green.",
				path, formatNumbers(numbers))
		}
	}

	for path, pin := range pinnedMigrationReferences {
		if _, present := found[path]; !present {
			t.Errorf("%s is pinned at migration(s) %s but no longer references any "+
				"in-range migration. Remove the pin, in the same commit as the edit "+
				"that removed the reference -- a pin nobody can reach is how this "+
				"list stops describing the tree.", path, formatNumbers(pin.Numbers))
		}
	}
}

// scanForMigrationReferences walks the repository and returns, per file, the
// sorted multiset of migration numbers at or below highest.
func scanForMigrationReferences(t *testing.T, highest int) map[string][]int {
	t.Helper()

	root, err := filepath.Abs(repositoryRoot)
	if err != nil {
		t.Fatalf("resolve repository root %s: %v", repositoryRoot, err)
	}

	found := make(map[string][]int)
	walkErr := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		relative, relErr := filepath.Rel(root, path)
		if relErr != nil {
			return relErr
		}
		relative = filepath.ToSlash(relative)

		if entry.IsDir() {
			// Hidden directories are tooling state (.git, .serena, .claude),
			// not prose anybody reads to understand a migration.
			if relative != "." && strings.HasPrefix(entry.Name(), ".") {
				return filepath.SkipDir
			}
			if skippedDirectories[relative] || skippedDirectories[entry.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		if skippedFiles[relative] {
			return nil
		}
		if !entry.Type().IsRegular() {
			// A symlink resolves to a file the walk visits on its own, so
			// following one would double-count it under a second path.
			return nil
		}

		body, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		if looksBinary(body) {
			return nil
		}
		var numbers []int
		for _, number := range migrationNumbersIn(body) {
			if number < 1 || number > highest {
				continue
			}
			numbers = append(numbers, number)
		}
		if len(numbers) > 0 {
			sort.Ints(numbers)
			found[relative] = numbers
		}
		return nil
	})
	if walkErr != nil {
		t.Fatalf("walk repository from %s: %v", root, walkErr)
	}
	return found
}

func sameNumbers(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func formatNumbers(numbers []int) string {
	parts := make([]string, len(numbers))
	for i, number := range numbers {
		parts[i] = strconv.Itoa(number)
	}
	return "[" + strings.Join(parts, " ") + "]"
}

// pinEntryLiteral renders a paste-ready map entry. The failure message carries
// the fix because the alternative -- a human re-deriving the multiset by hand
// -- is how a guard acquires the reputation that gets it deleted.
func pinEntryLiteral(path string, numbers []int) string {
	parts := make([]string, len(numbers))
	for i, number := range numbers {
		parts[i] = strconv.Itoa(number)
	}
	return fmt.Sprintf("\t%q: {Numbers: []int{%s}, Why: \"...\"},",
		path, strings.Join(parts, ", "))
}
