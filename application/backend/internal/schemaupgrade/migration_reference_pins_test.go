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
// does X" -- and that is the class that actually rots here. G0 squashed the
// long pre-v1 stream into a short one and RE-USED the numbering from the start,
// so roughly 170 comments naming a pre-v1 migration kept their numbers while
// the files under those numbers became something else entirely.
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
// The guard has since been holed six times, on six different axes, each
// found by a blind verifier AFTER the previous hole was closed:
//
//  1. A PATH the walk missed. The walk keyed on filepath.Ext against an
//     allowlist, and Ext(".env.example") is ".example", so an operator-facing
//     config file with a wrong "Migration 10" was never opened.
//  2. A SPELLING the pattern missed. The separator was `\s+`, so `migration-N`
//     was invisible -- and ~20 in-range references, eight of them in the same
//     operator runbook, hid behind it.
//  3. A SPELLING THE PATTERN EXCLUDED ON PURPOSE. golang-migrate calls a
//     migration a "version", and the table below pinned `version N` at nil
//     with the rationale that such spellings "are unambiguous on their own, so
//     leaving them unmatched keeps them the cheap way to write a reference
//     that cannot rot". admin-app/index.ts disproved it: "a clean drop needs a
//     version-10 migration" was TRUE when written on the morning of
//     2026-08-14, when 9 was the head, and false by that evening when
//     migration 10 landed. Unambiguous does not mean stable. What made the
//     other spellings look safe was that nothing was reading them.
//  4. A SPELLING THE FIX FOR 3 STOPPED ONE WORD SHORT. Axis 3 admitted
//     `version-N` when the word "migration" followed it IMMEDIATELY. English
//     writes it as a compound adjective -- compact_baseline_test.go, in this
//     very package, says "a version-9-and-above migration" -- so the rationale
//     covered the sentence and the pattern did not.
//  5. A NUMBER INSIDE A PARENTHETICAL. Bare `version N` opened a run on
//     whitespace and then demanded a digit, so "at the next unused
//     compact-stream version (9 or later)" -- an instruction in
//     docs/V1-DEFINITION-OF-DONE.md telling an author to collide with two
//     shipped migrations -- was invisible for the width of one bracket.
//  6. A NUMBER AFTER AN ESCAPE SEQUENCE. `\b` needs a non-word character
//     before the word, and the `n` of `\n` is a word character, so a reference
//     opening a continuation line inside a string literal never matched. See
//     wordStart below. A t.Fatalf is the shape that makes this class
//     expensive: a pin reads green while the same file holds a reference in a
//     failure message that nothing is looking at.
//
// All six were coverage, not logic, and a guard's own coverage is the part
// nothing else guards: an unsearched file and a clean one produce the same
// green. The walk reads every text file and names its exclusions; the pattern
// accepts every separator, both words, and
// TestMigrationReferencePatternMatchesEverySpelling fails when one stops
// matching. The pin list absorbs the false positives that buys, because a pin
// costs one line and a reason, and a missed reference is a live defect in an
// operator runbook.
//
// This paragraph used to end "so no axis is enumerated any more", and a SEVENTH
// hole was found after it: a Go identifier, where the letter before `Migration`
// leaves no word boundary. The claim of completeness was itself the defect --
// it is the sentence that stops the next person looking. So the limits are
// named here instead of asserted away, and both are demonstrated by cases in
// the spelling table rather than argued:
//
//   - CLOSED: the identifier arm now reads `TestMigration25Foo`.
//   - OPEN: a SPELLED-OUT numeral. `TestMigrationThreeStandardValues` attributed
//     the asset-standard set to migration 3 while its own t.Fatalf twenty lines
//     below said "migration-1-compatible", and no arm here can see the word
//     "Three". Closing it means matching English numerals, which collides with
//     ordinary prose ("three migrations", "two versions") -- measure the false
//     positives before attempting it. The instance was removed by renaming the
//     test to carry no number at all, which is the cheaper fix and the one to
//     reach for first.
//   - OPEN: an unhyphenated lowercase prefix, e.g. "remigration 4". No such word
//     occurs here; see the spelling table.
//
// One caveat axis 3 taught, which the pin list cannot enforce: a pin's Why is
// prose, and prose that is TRUE but answers a different question than its
// sentence asks reads as green forever. The fix for a rotting number is not
// always a better pin -- where the sentence does not need the number at all,
// DELETE the number. admin-app/index.ts now says "the next free version" and
// has no pin, which is the strongest outcome available: nothing to check.
//
// THAT CAVEAT IS THE LAST OPEN CLASS, AND IT CANNOT BE AUTOMATED. Every check
// this guard performs is on the NUMBERS. Nothing reads the Why -- deliberately,
// because "read by a human, not matched by anything" is what makes adding a pin
// an act of research. The cost is that a Why which answers the wrong question
// is invisible by construction: the guard cannot compare a reason to a sentence
// without understanding both, and if it could, the reason would not need
// writing down.
//
// So the only instrument is a human reading every Why against the sentence it
// claims to justify and asking one question: DOES THIS REASON ANSWER THE
// QUESTION THAT SENTENCE ASKS? Every pin in this map was read that way on
// 2026-08-15, and ten failed it, in four shapes:
//
// (That sentence used to open "All 71 pins were read". It was true when
// written and false one commit later, when a pin was removed because its file
// stopped naming a migration -- a stale count in the very paragraph attesting
// that stale claims had been audited. The total is gone rather than corrected,
// for the same reason redundant_index_test.go's count was deleted rather than
// guarded: a number nothing derives is a number that rots. "Ten failed" stays
// because it is dated -- a fact about that audit, not about this map.)
//
//   - FALSE NOW (2). prove-evidence-guard.sh and baseline_teardown_test.go both
//     justified their number by "version 8's down is the first statement of any
//     rollback". It was, when 8 was the head. A live stack at head 10 reports
//     version=9, dirty=t with the schema wholly at 10, and 9 and 10 each carry
//     their own copy of the guard because an applied migration cannot be edited.
//   - MIS-FILED (2). V1-DEFINITION-OF-DONE's "frozen at version 9" was filed as
//     a baseline-boundary statement "true of the live files" -- the boundary is
//     8 and the head is 10, so it was neither. checksums_test.go's 9 was filed
//     as the boundary when its sentence is a verbatim QUOTE of a stale lower
//     bound, cited AS a defect; renumbering it would have destroyed the record.
//   - RIGHT NUMBER, WRONG OBJECT (4). README.md, broadcast.go, store_test.go
//     and withdrawal_reaper_test.go each name a real migration 1, 4 or 8 object,
//     and each Why justified a DIFFERENT object in the same migration --
//     chain_signer_bindings' CREATE for a sentence claiming the binding is
//     immutable (the fence is a migration 8 trigger, and this is the third
//     instance of that exact conflation after .env.example and consoleAudit.ts);
//     `withdrawals` for a CHECK that lives on outbound_broadcast_attempts; the
//     withdrawal transition trigger for the intent insert guard. The number is
//     right, so nothing fires. Move the real object and the Why still reads true
//     while the sentence goes wrong. This is the shape that will recur, because
//     a Why is easiest to write about the object one already has in mind.
//   - SILENT ON THE SENTENCE THAT ROTTED (2). partition.py's and
//     G0-BASELINE-EQUIVALENCE.md's Whys each cover the file's other references
//     correctly and say nothing about its "version 8's down runs first" claim.
//     A Why that is right about four sentences and silent on the fifth reads
//     exactly as green as one that is right about all five.
//
// Only the four RIGHT-NUMBER-WRONG-OBJECT sentences and the two FALSE ones were
// prose defects; they are fixed in the prose, mostly by deleting the number and
// naming the head relatively. The other four were pin defects and the Why is
// rewritten. Re-run this audit whenever the head moves. Nothing else will.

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
// Four kinds of entry appear here, and the distinction is load-bearing:
//
//   - LIVE: the number names the migration in this directory that really owns
//     the object. Verified against the .sql, not against another comment.
//   - PRE-V1: the sentence is about the audited stream at tag
//     `legacy-migration-baseline-v0`, where that number meant a different file.
//     The prose says so in words, so a reader is not misdirected.
//   - META: the number is being discussed AS a number -- a boundary, a range,
//     an example -- rather than used to attribute behaviour.
//   - NOT A MIGRATION: the sentence says "version N" about something that is
//     not a migration at all -- a confirmation-policy row, a sweep policy
//     digest, an accepted-profile revision, a third-party licence. This kind
//     arrived with the `version N` spelling on 2026-08-14 and is the price of
//     it: "migration" is a domain word, "version" is a common noun, and the
//     pattern cannot tell which noun a sentence meant. Each entry states what
//     the number IS instead, which is the only way a reader can tell a
//     deliberate non-reference from one nobody checked.
var pinnedMigrationReferences = map[string]migrationReferencePin{
	// --- LIVE: migration 1 owns the networks/assets/projects/wallets tables ---
	"README.md": {Numbers: []int{1},
		Why: "LIVE. chain_signer_bindings is CREATE TABLE'd in 1_networks_assets_projects_wallets, " +
			"and the sentence now attributes only the CREATE to a number. It read 'Migration 1 binds " +
			"each dynamic blockchain UUID IMMUTABLY to its signer profile' until 2026-08-15, while " +
			"this Why said only that the table is created in 1 -- true, and an answer to 'which " +
			"migration creates the table?' rather than to 'which migration makes it immutable?', " +
			"which the sentence asked. The fence is trigger chain_signer_bindings_immutable over " +
			"reject_chain_signer_binding_mutation(), migration 8 line 10734. Third instance of that " +
			"conflation after .env.example and consoleAudit.ts, and the first found by reading Whys " +
			"rather than numbers -- the number was right in all three."},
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
		Why: "LIVE. idx_blockchains_chain_id is declared in 1_networks_assets_projects_wallets. " +
			"This Why is also the worked example of what this guard CANNOT see: it was true the whole " +
			"time the file's own comment said 'the two cases that CANNOT be fixed ... Both live in " +
			"migration 1' over a map holding ONE entry. The number was right, so nothing here fired; " +
			"the COUNT beside it was stale, and a Why that answers 'is 1 the right migration?' reads " +
			"green forever while the sentence asks 'how many?'. Fixed on 2026-08-15 by deleting the " +
			"count, not by adding a guard for it."},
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
			"allowlist' reads 3_ledger_confirmations_reorg_outbox, which holds no allowlist at all. " +
			"The chain_signer_bindings reference is the CREATE at 1_networks_assets_projects_wallets.up.sql:43 " +
			"and nothing more: this Why said only 'same migration 1' while the sentence read 'Migration 1 " +
			"persists an IMMUTABLE ... namespace', the fourth instance of the CREATE-vs-fence conflation " +
			"after .env.example, consoleAudit.ts and README.md, and the one nothing caught because a Why " +
			"silent on a sentence reads exactly as green as a Why that covers it. The fence is trigger " +
			"chain_signer_bindings_immutable over reject_chain_signer_binding_mutation, migration 8 line " +
			"10734. The prose now splits the two and names no version for the trigger, matching the three " +
			"earlier fixes -- an unnumbered fence is the one spelling that cannot rot."},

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
			"evidence guarantee is documented in. Three companion '107' citations were deleted rather " +
			"than renumbered -- the namespace fence and the clock_timestamp() stamp are both trigger " +
			"enforce_console_audit_namespace, which the prose now names, so no number is left to rot."},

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
		Why: "LIVE. The object the sentence names is ck_outbound_broadcast_attempt_result on " +
			"outbound_broadcast_attempts, migration 4 line 260 -- it is what requires a non-blank " +
			"provider_reference on an `accepted` attempt. The single-owner `signing` guard is " +
			"migration 8. This Why said 'withdrawals is migration 4' until 2026-08-15: right number, " +
			"wrong table. The sentence is about the ATTEMPT row, so move that CHECK and this Why " +
			"would still have read true."},
	"application/backend/internal/bitcoinoutbound/store_test.go": {Numbers: []int{4, 8},
		Why: "LIVE. Same object as broadcast.go above -- 'an accepted attempt without one is refused " +
			"by migration 4' is ck_outbound_broadcast_attempt_result, migration 4 line 260, on " +
			"outbound_broadcast_attempts and not on withdrawals. The lease-expiry fence is migration " +
			"8. Corrected from 'withdrawals and its column CHECKs are migration 4' on 2026-08-15."},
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
	"application/backend/internal/repositories/withdrawal_reaper_test.go": {Numbers: []int{8},
		Why: "LIVE. The sentence is 'an intent may only be written by a worker holding a live signing " +
			"lease (migration 8)', which is trigger signed_transaction_intents_insert_guard over " +
			"validate_signed_transaction_intent(), migration 8 line 11412 -- it raises 'signed " +
			"transaction intent was created by a stale, expired, or non-signing worker'. This Why " +
			"named the withdrawal state machine's transition trigger until 2026-08-15: also migration " +
			"8, also true, and not the object under discussion."},
	"docs/adr/0009-tron-outbound-execution.md": {Numbers: []int{8},
		Why: "LIVE. The immutable-lease-while-signing fence is a migration 8 trigger."},

	// --- LIVE: the default project seed, and migration 8 is its ONLY home ---
	//
	// This is the cluster this guard was built for. The seed is a single INSERT
	// at 8_functions_triggers_views_constraints_grants.up.sql:16891, carrying the
	// marker `migration:8_functions_triggers_views_constraints_grants`. It is the
	// only INSERT in any migration that is not inside a function body, and
	// migration 6 contains zero DML of any kind. The seed sites below said
	// "migration 6" until 2026-08-14, because the audited stream's
	// 6_external_api_foundation really did carry that INSERT.
	//
	// This sentence used to open "Ten of these", over a cluster of nine pins,
	// one of which was already correct. Whether it meant these pins or all
	// seed-related references repo-wide, it was a tally nothing derives — so it
	// is gone rather than corrected, like the others.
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
	"application/backend/internal/server/readiness_test.go": {Numbers: []int{10, 10},
		Why: "LIVE. 10_runtime_reads_the_migration_version grants fiatless_runtime SELECT on " +
			"schema_migrations. Named twice: once as 'migration 10' and once as 'Version 10', the " +
			"latter unseen until 2026-08-15."},
	"docs/adr/0004-durable-deposit-wallet-allocation.md": {Numbers: []int{1, 8},
		Why: "LIVE. deposit_wallets and its job columns are migration 1; deposit_wallets_wallet_id_key " +
			"is a migration 8 constraint."},

	// --- PRE-V1: about the audited stream at tag legacy-migration-baseline-v0 ---
	//
	// These numbers meant a different file when the sentence was written. Each
	// says so in words -- "pre-v1", "the audited stream", "G0 moved" -- so a
	// reader is not misdirected, and renumbering them would destroy the fact
	// they exist to record.
	"application/backend/internal/repositories/external_api_test.go": {Numbers: []int{6, 8},
		Why: "PRE-V1 + LIVE, in one sentence. 'G0 moved the seed from migration 6 to baseline version 8' " +
			"is the record OF the move, and names both sides: 6 is the audited file it left, 8 is where " +
			"it lives now (line 16891). This sentence is why the cluster was fixable. The 8 was invisible " +
			"until 2026-08-15 because it is spelled 'baseline version 8'."},
	"application/backend/internal/schemaupgrade/checksums_test.go": {Numbers: []int{4, 9},
		Why: "PRE-V1 + QUOTED DEFECT. 'pre-v1 migrations 4, 14 and 44' is explicitly scoped by the " +
			"words 'pre-v1', and its companions 14 and 44 dangle above the boundary, which places the " +
			"frame beyond doubt. The 9 is NOT a claim this file makes: it is inside a verbatim quote " +
			"of CHECKSUMS.txt's own stale text -- \"'add a new forward migration at version 9 or " +
			"above' with 9 and 10 already taken\" -- cited AS the stale-lower-bound defect a verifier " +
			"found. Renumbering it would destroy the evidence. This Why called it 'the baseline " +
			"boundary' until 2026-08-15, which answers 'is 9 a boundary somewhere in this repository?' " +
			"while the sentence asks 'what did CHECKSUMS.txt wrongly say?'. The three 'version 11' " +
			"mentions beside it are the next free number and dangle by design."},
	"docs/adr/0006-evm-outbound-execution-and-reconciliation.md": {Numbers: []int{8},
		Why: "PRE-V1. 'until the guard is restored or migration 8 removes the ledger schema' is pre-v1 " +
			"numbering: the AUDITED migration 8's down really does DROP TABLE project_asset_accounts, " +
			"while the LIVE migration 8 creates and removes no ledger table -- migration 3 owns the " +
			"ledger. Recorded as historical rather than renumbered, because an ADR is an accepted " +
			"record of what was decided, not a description of today's tree.\n" +
			"This Why previously rested on two supporting claims and BOTH became false without " +
			"anything firing: 'a paragraph whose other references are migration 17' (398d87b rewrote " +
			"those sentences away, and 17 is OUT OF RANGE, so the multiset never moved) and " +
			"'V1-AGENT-GOAL.md logs this passage as an unresolved owner decision' (c4e1afb removed " +
			"that passage, and it recorded an unresolved CLASSIFICATION, not an owner decision). The " +
			"file was then left carrying a bare in-range 8 with nothing in its own prose marking it " +
			"pre-v1 -- the exact misdirection this map's PRE-V1 rule exists to prevent, since that " +
			"rule reads 'the prose says so in words, so a reader is not misdirected'. The ADR now " +
			"carries the same explicit banner as 0007, which adds no in-range number."},
	"docs/adr/0007-durable-evm-sweeping.md": {Numbers: []int{8},
		Why: "PRE-V1. 'extracting the original bodies verbatim from migrations 8 and 26' is paired with " +
			"26, which has no live file, so the whole phrase is in pre-v1 numbering. Same recording " +
			"decision as 0006 above."},

	// --- META: the number is discussed AS a number, not used to attribute ---
	"application/backend/internal/schemaupgrade/catalog.go": {Numbers: []int{1, 8, 9},
		Why: "META. 'migrations 1-8' names the frozen baseline range this catalog compares, and " +
			"'Version 9 onward is forward evolution' names the first version outside it -- the same " +
			"boundary CHECKSUMS.txt states."},
	"application/backend/internal/schemaupgrade/compact_baseline_test.go": {Numbers: []int{1, 8, 9, 9, 9, 10},
		Why: "META. The 1-8 comparison range, migration 9 as the first excluded forward repair (three " +
			"times: 'repairs at version 9 and above', and 'a version-9-and-above migration' which was " +
			"invisible until the trailing-word arm learned to step over a compound adjective on " +
			"2026-08-15), and 10 from 'versions 10, 11 and 12 change nothing here' -- an example of " +
			"the range that is excluded, not an attribution."},
	"application/backend/internal/schemaupgrade/repaired_runtime_behaviour_test.go": {Numbers: []int{1, 9, 10, 10, 10, 10, 10, 10, 10},
		Why: "META/LIVE. Migration 10 is the subject under test and is named seven times -- five of them " +
			"as 'version 10', invisible until 2026-08-15. The 9 is 'carries the emptiness guard forward " +
			"from version 9', which 10's down really does. The 1 here is ORDINAL -- 'before " +
			"applying migration 1' -- and not an attribution: no migration creates " +
			"schema_migrations, golang-migrate does, as the line above already says."},
	"application/backend/internal/schemaupgrade/view_definition_probe_test.go": {Numbers: []int{1, 10},
		Why: "META. 'migrations 1-10 are frozen' states the boundary. This file does NOT derive " +
			"it from disk -- it performs no disk read at all -- so these words are the only thing " +
			"holding the boundary here, which is exactly what pinning them is for."},
	"docs/G0-BASELINE-EQUIVALENCE.md": {
		Numbers: []int{1, 1, 1, 1, 1, 6, 7, 8, 8, 8, 8, 8, 8, 8, 8, 8, 8, 8, 9, 9, 9, 9, 9, 9,
			10, 10, 10, 10, 10, 10, 10, 10},
		Why: "META/LIVE. Migration 9 as the first post-baseline repair, and migration 10's " +
			"schema_migrations grant. The two 'migration 6' seed attributions here were corrected " +
			"to name the audited file 6_external_api_foundation on 2026-08-14. The remainder " +
			"arrived on 2026-08-15 with the 'version N' spelling and are this document's SUBJECT: it " +
			"is the record of which responsibility went to which version of the compact baseline, so " +
			"'version 1's extensions responsibility', 'versions 1-7 by the plan's responsibilities' " +
			"and 'the plan's version 6 names idempotency explicitly' " +
			"(6_external_api_idempotency_webhooks) each name the live file that really owns the " +
			"thing. The rollback sentence used to be listed here too, which contradicted this Why's " +
			"OWN second paragraph below: it is retracted in the document, not a live attribution. A large multiset here is expected and correct; it moves " +
			"whenever the document gains or loses a sentence about a version, which is the deliberate " +
			"act this guard exists to make visible.\n" +
			"Two sentences here need their frame stated, because this Why was silent on both. " +
			"\"version 8's down is the first statement of ANY rollback\" is followed, in the next " +
			"paragraph, by the document's own bolded 'That is no longer true' and the correction that 9 " +
			"and 10 each carry their own copy -- so it is a record of what was believed, retracted in " +
			"place, and must not be renumbered. The Step 11 paragraph on what a refused rollback " +
			"leaves in schema_migrations was NOT retracted anywhere: it stated 'version 7, dirty ... " +
			"wholly at 8' in the present tense, inside a section headed 'Proven non-vacuous', which " +
			"is the same sentence and the same defect as scripts/migrations/prove-evidence-guard.sh " +
			"carried. Observed against a live stack at head 10: version=9, dirty=t, schema wholly at " +
			"10. Rewritten on 2026-08-15 to name the head relatively, which is why this multiset lost " +
			"one 7 and one 8."},
	"docs/V1-AGENT-GOAL.md": {Numbers: []int{1, 4, 6, 10},
		Why: "META. States the collision rule itself, quoting 'migration 4' as the example of a " +
			"number that still resolves, and '6_external_api_foundation' as the example of a " +
			"low number that is CORRECT because it describes the audited stream. " +
			"The 1 and the 10 are a separate sentence in a separate section -- 'Migrations 1-10 are " +
			"frozen. migrations/CHECKSUMS.txt covers both directions of each' -- true today " +
			"(the manifest lists an up and a down for each of the ten) and named here because this " +
			"Why was silent on it. Note what the guard cannot do for that sentence: when a new " +
			"migration lands the multiset stays [1 4 6 10] and stays green while the claim silently " +
			"understates the frozen range, so this one is held by the words, not by the pin. " +
			"Do not edit this file to satisfy this guard; update the pin."},
	"docs/V1-DEFINITION-OF-DONE.md": {
		Numbers: []int{1, 8, 8, 8, 9, 9, 9, 9, 9, 9, 9, 10, 10, 10, 10, 10},
		Why: "META. The 1-8 baseline range, migration 9 and 10 as forward repairs, and migration 8's " +
			"GRANT inventory. The THIRD 8 is 'Emptiness guards on version 8's down and on every " +
			"later down replace them', which is true -- 8, 9 and 10's downs each carry the guard, " +
			"and at head the reachable one is 10's. It is named here because this Why was silent on " +
			"it, and because that sentence's earlier form ('ONE emptiness guard on version 8's down') " +
			"was the same defect corrected in four other files; a Why silent on it leaves no record " +
			"that the class was swept here at all. " +
			"The seven remaining 9s are each a DIFFERENT kind of statement, and " +
			"lumping them together is what hid a defect here:\n" +
			"  - the PLAN AS WRITTEN ('with the proposed eight-version layout, all later repairs " +
			"    start at version 9', and item 12's 'if eight versions are used'). True of the plan, " +
			"    and it came out true: 9 was the first repair. Not renumbered.\n" +
			"  - a QUOTE OF A STALE CLAIM, cited as a defect: CHECKSUMS.txt's 'Every later repair " +
			"    starts at version 9' reported 'when version 9 is already taken'. Changing the number " +
			"    would destroy the finding.\n" +
			"  - the BASELINE BOUNDARY proper ('forward evolution at version 9 and above').\n" +
			"  - OBSERVED EVIDENCE ('fails with permission denied at version 9').\n" +
			"An eighth 9 was none of these. 'Migrations are frozen at version 9 ... the expected head " +
			"is 9 plus any later forward repair' was a claim about the HEAD, and this Why filed it " +
			"with the rest as 'the same baseline-boundary statement in other words, and all true of " +
			"the live files'. That answered 'is 9 a boundary this repository states?' -- yes, several " +
			"do -- while the sentence asked 'what is the head?', where the boundary is 8 and the head " +
			"is 10, so it was wrong twice over. No keyword precedes 'the expected head is 9', so no " +
			"guard could ever have seen it. Corrected on 2026-08-15 to name no version at all: the " +
			"expected head is whatever the shipped migration source's highest version is, which is " +
			"what readiness actually derives. Do not edit this file to satisfy this guard; update the " +
			"pin -- except where a number is simply wrong, as this one was."},

	// --- LIVE, surfaced by the `version N` spelling on 2026-08-15 ---
	//
	// golang-migrate's word for a migration is "version", so these sentences
	// were always references; nothing was looking at them. Each was checked
	// against the .sql, and each was already CORRECT -- which is the expected
	// result and not a reason to relax. The two hand-sweeps found 3 and 22
	// wrong `migration N` sites; that these `version N` sites are clean says
	// the spelling was used mostly by people writing about the baseline
	// itself, not that the spelling is safe. admin-app/index.ts was the one
	// that rotted, and it is fixed rather than pinned: it now names no number.
	"application/backend/internal/evmsweep/fee_ceiling_message_test.go": {Numbers: []int{8},
		Why: "LIVE. 'last textually in version 8' -- the fee-reservation guard functions are all in " +
			"8_functions_triggers_views_constraints_grants, and the point of the sentence is that the " +
			"v1 baseline declares them all at once, so textual order within migration 8 is meaningless."},
	"application/backend/internal/repositories/baseline_teardown_test.go": {Numbers: []int{8, 8},
		Why: "LIVE/META. 'It names version 8 because 8 is the frozen head of the v1 baseline' matches " +
			"CHECKSUMS.txt ('Versions 1-8 are the compact baseline'), and it is the argument for " +
			"ConcatenatedDownMigrationsFrom(t, 8) on the next line -- the helper collects every down " +
			"at or above the baseline head, so the number is a floor, not an attribution. The second " +
			"is 'written onto version 8 when 8 was the head', which states its own frame.\n" +
			"This Why said '...and migration 8's down really is the first statement of every rollback, " +
			"because golang-migrate runs downs descending' until 2026-08-15. That answers 'is 8 the " +
			"frozen head?' -- true -- while the sentence asserted what a rollback reaches FIRST, which " +
			"stopped being 8 the moment a repair landed above it. Two sentences here and one operator- " +
			"facing t.Fatalf said so; all three now name the head relatively. An applied migration " +
			"cannot be edited, so 9 and 10 each carry their own copy of the lock and the guard, which " +
			"is why the mechanism was never broken -- only the prose describing it."},
	"application/backend/internal/testutil/migrations.go": {Numbers: []int{10},
		Why: "LIVE. 'version 10 GRANTs on that relation' -- 10_runtime_reads_the_migration_version is " +
			"the only migration that names public.schema_migrations, which is why a harness that execs " +
			"the files directly must create that table first."},
	"application/deploy/bootstrap-db-roles.sh": {Numbers: []int{8},
		Why: "LIVE. 'baseline version 8; migration 24 in the pre-v1 stream' names BOTH sides of the " +
			"squash in one clause, which is the form that cannot mislead. Migration 8 carries 1710 " +
			"fiatless_runtime/fiatless_schema_owner mentions; the role boundary really is established " +
			"there. The companion 24 dangles above the boundary, as history."},
	"docs/runbooks/postgresql-role-cutover.md": {Numbers: []int{8, 8},
		Why: "LIVE. 'establishes the role boundary as part of version 8' and 'so there is nothing to " +
			"apply here' -- both correct against migration 8's grants. This is the second operator " +
			"runbook this guard has had to reach, and it was reachable only after `version N` was " +
			"matched: its 'migration version 24' dangles and its two live references are both spelled " +
			"with the word version."},
	"scripts/migrations/partition.py": {Numbers: []int{1, 1, 7, 7, 8, 8, 8, 8, 8, 8, 8, 8, 8},
		Why: "LIVE/META. This is the script that GENERATED the compact baseline, so its 'Tables go to " +
			"versions 1-7 by responsibility' and 'everything else goes to version 8' are the plan the " +
			"files on disk were built from -- 1-7 are tables, 8 is functions/triggers/views/" +
			"constraints/grants. 'replaced versions 1-112' contributes the second 1; 112 dangles.\n" +
			"NOT RENUMBERED, and the frame matters: several 8s here say \"version 8's down is the " +
			"first statement of ANY rollback\". Read as a claim about the live directory that is " +
			"false today -- version 10 is the head and its down runs first. Read as what it is, a " +
			"statement about the eight-version stream this generator emits, in which 8 IS the last " +
			"version and therefore the first down, it is true by construction and would be true again " +
			"on any re-run. The number belongs to the generated artefact, not to migrations/. This " +
			"paragraph was added on 2026-08-15: the Why covered the routing sentences correctly and " +
			"was silent on these, and a Why that is right about four sentences and silent on the " +
			"fifth reads exactly as green as one that is right about all five."},
	"scripts/migrations/prove-evidence-guard.sh": {Numbers: []int{8},
		Why: "LIVE + the worked example of a Why that answers the WRONG QUESTION. The one 8 left is " +
			"'G0 wrote the guard onto version 8 when 8 was the head', which states its own frame and " +
			"cannot rot. Until 2026-08-15 there were four: this pin also covered two sentences giving " +
			"the schema_migrations ROW values a refused rollback leaves behind, as 'version 7, dirty' " +
			"and 'the schema IS at version 8'. This Why justified them with 'both numbers name the " +
			"live files: 8 is the baseline head whose down is guarded, 7 is 8 minus one' -- TRUE, and " +
			"an answer to 'do 7 and 8 name live files?'. The sentences asked 'what does " +
			"schema_migrations read after a refused rollback of THIS stream?', whose answer moved when " +
			"the head moved. A verifier ran the real scenario against a live stack and read version=9, " +
			"dirty=t with the schema fully at 10. The second sentence sat one line above " +
			"`UPDATE schema_migrations SET version = $(head_version)`, so the comment said 8 while the " +
			"code wrote 10. Both are now spelled 'the head' and 'the head minus one' and carry no " +
			"number at all -- the admin-app/index.ts outcome, and the only one that cannot rot again."},

	// --- PRE-V1, surfaced by the `version N` spelling ---
	"application/backend/internal/chainsync/evm/runtimeconfig/runtime_identity_test.go": {Numbers: []int{9},
		Why: "PRE-V1. 'This used to seed a binding, roll version 9 down and up ... The version boundary " +
			"is gone' describes a test that no longer exists, against pre-v1 9_chain_runtime_identity at " +
			"legacy-migration-baseline-v0. Live migration 9 only ALTERs deposit_wallets for the history " +
			"floor and touches no binding. NOT renumbered: the sentence is past-tense and states in " +
			"words that the boundary was removed, so it records history rather than misdirecting, and " +
			"no live number could replace it without inventing a claim.",
	},

	// --- NOT A MIGRATION: "version N" naming something that is not a file in
	//     migrations/. See the fourth kind above. Each of these is the price of
	//     matching a common noun, and each states what the number actually is.
	"application/backend/internal/chainsync/provisioning/seed.go": {Numbers: []int{1},
		Why: "NOT A MIGRATION. 'Count-based confirmation policy version 1' is a VALUE in the " +
			"confirmation_policies.version column (migration 1 line 227, " +
			"confirmation_policies_version_check CHECK (version > 0)) -- a policy revision, not a file."},
	"application/backend/internal/repositories/confirmation_persistence_test.go": {Numbers: []int{2},
		Why: "NOT A MIGRATION. 'move mutable policy head to version 2' is the same " +
			"confirmation_policies.version column, one revision later."},
	"application/backend/internal/evmsweep/policy.go": {Numbers: []int{3},
		Why: "NOT A MIGRATION. 'Version 3 adds the protocol namespace' documents the Go constant " +
			"sweepPolicySchemaVersion = 3, the sweep policy DIGEST schema. Live migration 3 is the " +
			"ledger and reorg outbox and has no policy digest in it."},
	"application/backend/internal/evmsweep/store.go": {Numbers: []int{3},
		Why: "NOT A MIGRATION. 'including the namespace since schema version 3' is the same " +
			"sweepPolicySchemaVersion constant, read from the other side."},
	"docs/adr/0010-chain-neutral-sweep-lane.md": {Numbers: []int{3},
		Why: "NOT A MIGRATION. 'The policy digest moved to schema version 3' is the ADR that decided " +
			"sweepPolicySchemaVersion = 3. No schema change is implied and none was made."},
	"docs/adr/0012-token-2022-accepted-profile-v1.md": {Numbers: []int{1, 1},
		Why: "NOT A MIGRATION. 'the Token-2022 profile Fiatless v1 accepts, version 1' and 'in profile " +
			"version 1' are revisions of the ACCEPTED PROFILE this ADR defines."},
	"application/backend/proto/googleapis/google/api/http.proto": {Numbers: []int{2},
		Why: "NOT A MIGRATION. 'Apache License, Version 2.0' in a vendored upstream googleapis header. " +
			"Third-party text nobody here may edit, and licence versions do not move."},
	"application/backend/proto/googleapis/google/api/annotations.proto": {Numbers: []int{2},
		Why: "NOT A MIGRATION. 'Apache License, Version 2.0', same vendored upstream header."},
	"application/backend/proto/tron/core/contract/account_contract.proto": {Numbers: []int{3},
		Why: "NOT A MIGRATION. 'either version 3 of the License' -- the GNU GPL header java-tron " +
			"ships on its .proto files."},
	"application/backend/pkg/proto/tron/core/account_contract.pb.go": {Numbers: []int{3},
		Why: "NOT A MIGRATION. protoc copied the same GPL version 3 header into the generated Go. " +
			"Regenerating the file reproduces it verbatim, so this pin is stable."},
	"application/backend/proto/tron/LICENSE": {Numbers: []int{3, 3, 3, 3},
		Why: "NOT A MIGRATION. The GNU LGPL text itself, which says 'version 3' four times. Frozen " +
			"third-party licence text: the count cannot drift."},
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
// It also matches the OTHER word this repository uses for a migration:
// golang-migrate calls one a "version", so "migration version 10", "a
// version-10 migration" and a bare "version 8" all name a file in
// migrations/. That spelling was the THIRD hole, and it is the interesting
// one, because it was excluded ON PURPOSE and the table below pinned the
// exclusion as intentional. The stated reason was that such spellings "are
// unambiguous on their own, so leaving them unmatched keeps them the cheap way
// to write a reference that cannot rot".
//
// That rationale is disproved. admin-app/index.ts said "a clean drop needs a
// version-10 migration" -- an instruction to a future author, correct at
// a3ad0dd (06:32, when 9 was the head and 10 was the next free number) and
// false by 357183b the SAME DAY (17:08), when migration 10 landed. A spelling
// nothing checks is not a spelling that cannot rot; it is a spelling whose rot
// is invisible.
//
// The separator rule differs between the two words, and the difference is
// measured, not aesthetic. "migration" is a domain word: every spelling of it
// is prose. "version" is not -- a repository-wide scan of a bare
// `versions?[\s_#-]*\d+` found 40 files, and a third of them were not
// references to anything: `KeyVersion: "version-1"` KMS fixtures in six
// evmsweep and repositories tests (fourteen `"version-7"` literals in
// signing_boundary_test.go alone), `version1 := []json.RawMessage` in
// xrpl/source_test.go, `Version-1` constant arithmetic in schemahead_test.go,
// and `engines-version-7.9.0` in package-lock.json. Pinning those would make
// an unrelated package's test fixtures -- and every npm install -- fail a
// schemaupgrade guard, which is how a guard gets deleted rather than fixed.
//
// The line that separates them is the one a language uses anyway: hyphen- and
// underscore-joined `version-N` is a TOKEN (an identifier, a key version, a
// package name); whitespace-separated `version N` is PROSE. So "version" opens
// a run on whitespace only -- except when the word "migration" follows it,
// which resolves the ambiguity outright and is exactly how the defect above was
// spelled.
//
// "Follows it" first meant IMMEDIATELY follows, and that was the FOURTH hole.
// It was found in this guard's own package, which is where the rationale for
// excluding a spelling should be hardest to get wrong:
// compact_baseline_test.go writes "a version-9-and-above migration" -- prose by
// any reading, hyphen-joined, with a compound adjective between the number and
// the trailing word. The stated rule covered it; the pattern did not. The
// trailing-word arm now steps over up to three joining words. Measured over the
// whole repository before and after: exactly one number changed, that one. A
// bounded run rather than `.*` because the trailing word earns its keep by
// disambiguating a token from prose, and a "migration" arriving a paragraph
// later disambiguates nothing.
//
// It still deliberately does NOT match a path like
// `migrations/1_networks_assets_projects_wallets.up.sql` (`/` does not open a
// run), because a path is not a number-to-file claim that can rot: it names
// the file.
//
// TestMigrationReferencePatternMatchesEverySpelling pins this list. Widening
// the walk without widening the pattern is what produced round two; a table
// that fails when a spelling stops matching is what stops round three.
var migrationReferenceRun = regexp.MustCompile(
	`(?i)(?:` +
		// "migration 8", "migration-10", "migrations 1-8", "migration version 10".
		wordStart + `migrations?[\s_#-]*(?:versions?[\s_#-]*)?` + migrationRunBody +
		// "a version-10 migration", "a version-9-and-above migration": any
		// separator, because the trailing word removes every other reading, and
		// up to three joining words before it, because a compound adjective is
		// how English writes this.
		`|` + wordStart + `versions?[\s_#-]*` + migrationRunBody + `(?:[\s_#-]*[a-z]+){0,3}[\s_#-]*migrations?\b` +
		// A bare "version 8", "versions 1-8", "version (9 or later)".
		// Whitespace only: see above. The optional open paren is the FIFTH hole,
		// and it is the one that hid a live wrong instruction in
		// docs/V1-DEFINITION-OF-DONE.md -- "at the next unused compact-stream
		// version (9 or later)" told an author to collide with two shipped
		// migrations, and the number sat inside a parenthetical the walk read
		// straight past. Measured over the whole repository: allowing it changed
		// nothing else, so it costs no pin and closes a spelling any author
		// might reach for.
		`|` + wordStart + `versions?\s+\(?` + migrationRunBody +
		// A Go identifier: `TestMigration25Foo`, `assertMigration11Shape`. This is
		// the SEVENTH hole and the one that mattered most, because it is the
		// commonest way a Go codebase writes a migration number and every arm
		// above is blind to it -- the character before `Migration` is a letter, so
		// there is no word boundary. The leading letter is CONSUMED rather than
		// looked behind, because RE2 has no lookbehind; it holds no digit, so it
		// cannot disturb the numbers read out of the match. `(?-i:...)` restores
		// case sensitivity inside the enclosing `(?i)` so this arm requires the
		// CamelCase capital and does not simply re-match the first arm.
		`|` + `[a-z](?-i:Migration)s?[\s_#-]*` + migrationRunBody +
		`)`)

// wordStart opens a run at a word boundary, or immediately after a C-style
// escape sequence.
//
// `\b` alone was the SIXTH hole, and it is the smallest one yet: a boundary
// needs a non-word character before the word, and the `n` of `\n` is a word
// character. So a reference written at the start of a continuation line inside
// a string literal is invisible. No live example is quoted here, deliberately:
// the message this comment used to quote has since been rewritten to name no
// version at all, so the quote outlived the text it claimed to be reading --
// which is the same rot the pin list exists to stop, one level up.
//
// The place this hides is the place it matters most. A `t.Fatalf` is where a
// migration number gets attributed to behaviour and then read by whoever is
// staring at a red build, and `\n` before a capitalised sentence is simply how
// a multi-line failure message is written.
//
// Shared by all three arms rather than only the two `version` ones, because
// `\nMigration 8 refuses...` hides identically and the measurement showed the
// uniform fix costs exactly the same: one number, repository-wide, the one
// above. Same reason migrationRunBody is shared -- a spelling fixed in one arm
// and forgotten in another is how the fourth hole shipped.
const wordStart = `(?:\b|\\[a-z])`

// migrationRunBody is one run of numbers: "8", "1-8", "1, 2 and 3", "9/10".
// Shared by the three arms above so a continuation spelling cannot be fixed in
// one arm and forgotten in another.
const migrationRunBody = `\d+(?:\s*(?:[-\x{2013}/]|to|and|,)\s*#?\d+)*`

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
// Every hole found in this file so far was a coverage hole, not a logic one:
// a file the walk never opened, then five spellings the pattern never matched.
// None could fail, because a guard that finds nothing looks exactly like a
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

		// A Go identifier. The SEVENTH hole, found by a blind verifier: the
		// character before `Migration` is a letter, so no arm above sees a word
		// boundary and every one of them is blind to the commonest spelling in a
		// Go codebase. It hid `TestMigrationThreeStandardValues`, whose own
		// t.Fatalf twenty lines below already said "migration-1-compatible" --
		// the sweep corrected the string and left the identifier.
		{"func TestMigration3StandardValues(t *testing.T)", []int{3}},
		{"assertMigration11Shape", []int{11}},
		{"newMigration25NativeFixture", []int{25}},
		// A KNOWN LIMIT, recorded rather than claimed closed: an unhyphenated
		// lowercase prefix still hides a reference. No word boundary before
		// `migration`, and no capital for the identifier arm. Left open because
		// no such word occurs in this repository and widening to bare `[a-z]`
		// would match the interior of ordinary words; measure before closing it.
		{"remigration 4", nil},

		// golang-migrate's own word for a migration. These four were the third
		// hole: "migration version 1" and "schema version 10" were pinned at nil
		// here, as deliberate escape hatches that "cannot rot". The first line
		// below is the sentence that disproved it -- admin-app/index.ts told a
		// future author to write "a version-10 migration" ten hours before
		// migration 10 was written by somebody else.
		{"a clean drop needs a version-10 migration", []int{10}},
		{"migration version 1", []int{1}},
		{"schema version 10", []int{10}},
		{"version 8's down is the first statement", []int{8}},
		{"the baseline is frozen at versions 1-8", []int{1, 8}},
		{"repairs land at version 9 and above", []int{9}},
		{"a version-9-and-above migration is forward evolution", []int{9}},
		{"version-1 keys are unrelated to any migration in this tree", nil},
		{"at the next unused compact-stream version (9 or later)", []int{9}},

		// "version" is only prose when whitespace-separated. Joined by a hyphen
		// or nothing it is a token -- a KMS key version, a Go identifier, an npm
		// package -- and matching those would pin fixtures that churn for
		// reasons that have nothing to do with migrations. The trailing-word
		// case above is the exception, and it is why THAT arm accepts a hyphen.
		{`KeyVersion:   "version-1",`, nil},
		{`version1 := []json.RawMessage{`, nil},
		{"Version, Version-1, Version+1", nil},
		{"engines-version-7.9.0.tgz", nil},

		// The sixth hole. `\n` before a capitalised sentence is how a multi-line
		// t.Fatalf is written, and the `n` kills the word boundary. The first
		// line is baseline_teardown_test.go's own message, verbatim.
		{`refusing: %v\nVersion 8's down must take public.evm_sweep_sessions`, []int{8}},
		{`want the refusal\nMigration 8 refuses it`, []int{8}},
		{`\tversion 9 and above is forward evolution`, []int{9}},

		// ...and the boundary it must still enforce. `subversion 8` has no
		// escape and no boundary, so widening `\b` must not reach it.
		{"subversion 8 of the document", nil},
		{"conversion 8 failed", nil},

		// The remaining escape hatch: a path names its file outright, so there
		// is no number-to-file claim in it that could ever resolve wrong.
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
// coverage holes: filepath.Ext(".env.example") is ".example", so an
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
	// finding here could not be corrected even if it were wrong -- that is the
	// reason, and it is sufficient on its own.
	//
	// This comment also used to claim "each file's role guard names only
	// ITSELF", which is false: 9_….down.sql names version 8 five times and
	// 10_….down.sql names 8, 9 and 10. Every one of those was read and every
	// one is correct and states its own frame, so nothing here is wrong -- but
	// a skip justified by a false premise is a skip nobody can re-check, which
	// is how three earlier holes in this guard survived.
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

// walkedHiddenDirectories are dotted directories the walk enters anyway.
//
// The default for a dotted directory is to skip it, and that default is right
// for what this repository actually keeps in them: .git is an object store,
// .gitnexus is a generated index, .serena/.claude/.codex/.agents/.agent-tmp/
// .vscode are tooling state, and .superpowers holds dated survey snapshots --
// the same class as docs/superpowers/plans, and for the same reason. Measured:
// .superpowers/phase1-survey/g6-g7.md asserts "No migration 10 exists", which
// was true on its date and is false today. Pinning that would fail every new
// survey document on arrival, which is how a guard gets deleted.
//
// .github is not that. Its dot is GitHub's naming convention for where to put
// checked-in config, not a statement that the contents are machine state:
// .github/workflows/ci.yml is reviewed, executable, operator-facing surface,
// and "operator-facing" is the exact criterion this file uses everywhere else
// to decide the asymmetry. Grouping it with .git because both begin with a dot
// is the same category error as filing .env.example under ".example" -- which
// is how axis one happened, in this guard, for months.
//
// It costs nothing to be right about: ci.yml names migrations only by role
// ("Run full tests and migration smoke", "Migration upgrade and restore
// contract suites") and carries no number at all, so including it adds zero
// pins today and closes the hole before somebody pins a version in a CI step.
// A carve-out rather than walking every dotted directory, because the default
// is load-bearing for the other eight and a future .cursor or .idea should
// inherit the skip, not the churn.
var walkedHiddenDirectories = map[string]bool{
	".github": true,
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
			if relative != "." && strings.HasPrefix(entry.Name(), ".") &&
				!walkedHiddenDirectories[entry.Name()] {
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
