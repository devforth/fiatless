package repositories_test

import (
	"strings"
	"testing"

	"fiatless/internal/testutil"

	"gorm.io/gorm"
)

// TestSweepExpiredUnsentMigration36RoundTrip proves the surface applies and
// removes cleanly while only EVM signing evidence exists.
func TestSweepExpiredUnsentMigration36RoundTrip(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	testutil.ApplyDownMigrationsFrom(t, db, 36)
	if migration36TableExists(t, db, "tron_sweep_transaction_intents") {
		t.Fatal("the Tron sweep intent sidecar survived the migration 36 downgrade")
	}
	if migration36ExecutionStatusAccepted(t, db, "expired_unsent") {
		t.Fatal("the expired_unsent execution status survived the downgrade")
	}

	testutil.ApplyUpMigrationsFrom(t, db, 36)
	if !migration36TableExists(t, db, "tron_sweep_transaction_intents") {
		t.Fatal("the Tron sweep intent sidecar is missing after migration 36")
	}
	if !migration36ExecutionStatusAccepted(t, db, "expired_unsent") {
		t.Fatal("the expired_unsent execution status is missing after migration 36")
	}
	// Every status the lane already had must still be accepted. A DROP/ADD of a
	// status CHECK is where a domain silently loses a member.
	for _, status := range []string{
		"queued", "signing", "broadcast", "reconciliation_required",
		"failed", "operator_attention", "cancelled", "settled", "reorg_pending",
	} {
		if !migration36ExecutionStatusAccepted(t, db, status) {
			t.Fatalf("execution status %q lost by migration 36", status)
		}
	}
}

// TestAnEVMLegCanNeverExpireUnsent is the money guard, and it runs against a
// real prepared EVM execution rather than reading the trigger's text.
//
// expired_unsent releases the fee hold and lets the address be re-planned. That
// is only safe when the signed bytes provably cannot be included, which on Tron
// is guaranteed by the expiration field inside those bytes. A signed EVM
// transaction never expires: it stays minable until its nonce is used. Allowing
// an EVM leg to take this exit would release the hold and re-plan the address
// while the original transaction is still in some node's mempool -- so the
// sweep would run twice and the second one would be paid for by a hold that had
// already been returned to the project.
func TestAnEVMLegCanNeverExpireUnsent(t *testing.T) {
	fixture := newPreparedNativeFixture(t)

	// Before any allocation exists there is nothing signed, so the exit is
	// refused for lack of evidence rather than on the nonce.
	err := migration36ExpireUnsent(fixture.db, fixture.lease.ExecutionID)
	if err == nil {
		t.Fatal("an execution with no allocation was allowed to expire unsent")
	}
	if !strings.Contains(err.Error(), "no allocation") {
		t.Fatalf("unexpected refusal before allocation: %v", err)
	}

	if _, err := fixture.store.PrepareSignedAttempt(
		t.Context(), fixture.lease,
		nativeNonceObservation(t, fixture.db, fixture.lease, 0),
	); err != nil {
		t.Fatalf("PrepareSignedAttempt() error = %v", err)
	}

	// And now, with a real nonce burned and real signed bytes on record, the
	// refusal must name the nonce.
	err = migration36ExpireUnsent(fixture.db, fixture.lease.ExecutionID)
	if err == nil {
		t.Fatal("a nonce-bearing EVM execution was allowed to expire unsent")
	}
	if !strings.Contains(err.Error(), "nonce-bearing") {
		t.Fatalf("unexpected refusal after signing: %v", err)
	}
}

// TestExpiredUnsentKeepsItsFourProofClauses pins the guard's shape. Each clause
// is independently load-bearing and each is individually deletable without any
// test failing elsewhere, because none of them fires on the EVM path.
func TestExpiredUnsentKeepsItsFourProofClauses(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	body := migration36FunctionBody(t, db, "protect_evm_sweep_leg_execution")
	if body == "" {
		t.Fatal("the leg execution lifecycle guard is missing")
	}
	for name, required := range map[string]string{
		"the nonce test that excludes every EVM leg": "allocated_nonce IS NOT NULL",
		"the expiration test":                        "intent_expiration > clock_timestamp()",
		"the in-flight-send test":                    "attempt.status = 'started'",
		"the already-on-chain test":                  "chain_transaction.tx_hash = expired_intent_hash",
		"the typed sidecar lookup":                   "tron_sweep_transaction_intents",
	} {
		if !strings.Contains(body, required) {
			t.Fatalf("the no-send proof lost %s (%q)", name, required)
		}
	}
	// The already-on-chain test must exclude reverted transactions, or a
	// reverted send would block the exit forever.
	if !strings.Contains(body, "chain_transaction.state <> 'reverted'") {
		t.Fatal("the on-chain test does not exclude reverted transactions")
	}
}

// TestReclaimIsBlockedByASignedIntentNotOnlyByANonce is the regression on the
// change this migration made to an existing guard.
//
// The guard read `has_nonce_allocation`, computed as "an allocation row
// exists". That was the same question as "a replay slot was burned" only while
// every allocation carried a nonce. Migration 35 made the nonce nullable by
// protocol, so a Tron allocation exists purely to hold the address lane and
// commits to nothing -- which means the old predicate would have let a
// replacement worker RECLAIM a Tron execution whose bytes were already signed
// and possibly broadcast, and sign a second transaction for the same money.
func TestReclaimIsBlockedByASignedIntentNotOnlyByANonce(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	body := migration36FunctionBody(t, db, "protect_evm_sweep_leg_execution")
	if !strings.Contains(body, "has_signed_intent") {
		t.Fatal("the lifecycle guard does not consider a signed intent at all")
	}
	// Both the terminal-exit guard and the reclaim arm must consult it.
	if !strings.Contains(body, "(has_nonce_allocation OR has_signed_intent)") {
		t.Fatal("the fail/cancel guard still keys on the allocation alone")
	}
	if !strings.Contains(body, "NOT has_nonce_allocation AND NOT has_signed_intent") {
		t.Fatal("the pre-signing reclaim arm still keys on the allocation alone")
	}
	// And the allocation test must now be the narrower one, or EVM's own
	// protection would be unchanged in name only.
	if !strings.Contains(body, "allocation.nonce IS NOT NULL") {
		t.Fatal("the allocation test was not narrowed to nonce-bearing allocations")
	}
}

// TestBothHoldReleaseReasonsCarryTheSameEvidence proves the second release
// reason is not a bare enum widening.
//
// A released hold is money handed back to the project. The lifecycle CHECK is a
// disjunction over the whole tuple, so admitting a new reason code by adding it
// to an IN list -- without carrying released_by, terminal_at, and the
// settlement_posting_id exclusion into that arm -- would let a hold be released
// with no named releaser AND keep a settlement posting, which is a fee both
// refunded and charged.
func TestBothHoldReleaseReasonsCarryTheSameEvidence(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	definition := migration36ConstraintDef(
		t, db, "evm_sweep_fee_reservations",
		"ck_evm_sweep_fee_reservations_lifecycle")
	if definition == "" {
		t.Fatal("the fee reservation lifecycle constraint is missing")
	}
	for _, required := range []string{
		"session_cancelled",
		"expired_without_inclusion",
		"released_by",
		"terminal_at",
		"settlement_posting_id",
	} {
		if !strings.Contains(definition, required) {
			t.Fatalf("the hold lifecycle lost %q: %s", required, definition)
		}
	}
	// The consumed arm from migration 28 must have survived the restatement.
	if !strings.Contains(definition, "consumed") {
		t.Fatalf("the hold lifecycle lost the consumed arm: %s", definition)
	}
}

// TestSessionHoldBarrierStillPinsCancellationExactly is the regression on the
// barrier that would otherwise have defeated the whole exit.
//
// assert_evm_sweep_reservation_consistency said "a released hold in this
// session means a cancelled session and a cancelled item", which was true while
// cancellation was the only way a hold could be released. Splitting it per
// reason is what lets an expiry release coexist with a planned session -- but
// the cancellation arm has to keep every clause it had, including that the
// releaser and the timestamp agree with the session's own cancellation record.
func TestSessionHoldBarrierStillPinsCancellationExactly(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	body := migration36FunctionBody(t, db, "assert_evm_sweep_reservation_consistency")
	if body == "" {
		t.Fatal("the session reservation barrier is missing")
	}
	for _, required := range []string{
		"session_cancelled_by",        // the releaser must be the canceller
		"session_cancelled_at",        // and not have preceded the cancellation
		"'expired_without_inclusion'", // the new arm exists
		"'skipped'",                   // and pins the item out of the active lane
	} {
		if !strings.Contains(body, required) {
			t.Fatalf("the session hold barrier lost %q", required)
		}
	}
}

// TestExpiredUnsentPairsItsParentsExplicitly proves the commit-time barrier
// gained an arm rather than an exemption.
//
// The barrier's last arm is a catch-all: any execution status not named above it
// must pair with a planned session, a reserved item, and an ACTIVE hold. Adding
// expired_unsent to that exclusion list without also adding a positive arm
// would leave the new terminal with no parent rule at all -- so an
// expired_unsent leg could sit next to a still-active hold, which is the exact
// wedged-money state this migration exists to prevent.
func TestExpiredUnsentPairsItsParentsExplicitly(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	body := migration36FunctionBody(
		t, db, "assert_evm_sweep_execution_parent_consistency")
	if body == "" {
		t.Fatal("the execution parent barrier is missing")
	}
	if !strings.Contains(body, "execution.status = 'expired_unsent' AND NOT (") {
		t.Fatal("the parent barrier has no positive arm for expired_unsent")
	}
	for _, required := range []string{
		"item.status = 'skipped'",
		"reservation.status = 'released'",
		"reservation.release_reason_code = 'expired_without_inclusion'",
	} {
		if !strings.Contains(body, required) {
			t.Fatalf("the expired_unsent parent arm does not pin %q", required)
		}
	}
	// The nonce arms must have been re-keyed too. Leaving them on bare
	// existence would make every Tron leg look nonce-bearing and refuse the
	// released hold the new arm just permitted.
	if strings.Count(body, "allocation.nonce IS NOT NULL") < 2 {
		t.Fatalf("the parent barrier's nonce arms were not re-keyed: %s", body)
	}
	// And the fee-hold completeness rule from migration 33 must have survived.
	if !strings.Contains(body, "evm_sweep_fee_settlements") {
		t.Fatal("the parent barrier lost migration 33's fee-settlement counting")
	}
}

// TestSweepHashesStayOnOneSpelling is the inverted form of a test I first wrote
// backwards, and the inversion is the point.
//
// Tron's RPC returns bare 64-hex block and transaction ids, so a shape union
// looks obviously required and migration 36 originally added one. It was wrong:
// internal/chainsync/tron/rpc_source.go prefixes every hash with 0x before it
// reaches the database, and internal/tronoutbound/builder.go has shipped Tron
// withdrawals against 0x-only CHECKs since migration 32.
//
// A bare-hex alternative would therefore be actively harmful rather than merely
// redundant: it admits a SECOND SPELLING of one identity, and a row stored in the
// bare form could never be joined to chain_blocks or chain_transactions, which
// hold only the prefixed form. A settlement that cannot find its own transaction
// is exactly the silent failure the sweep lane's evidence chain exists to
// prevent, so this test refuses the union rather than requiring it.
func TestSweepHashesStayOnOneSpelling(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	for _, target := range []struct{ table, column string }{
		{"evm_sweep_signed_transaction_intents", "tx_hash"},
		{"evm_sweep_transaction_links", "tx_hash"},
		{"evm_sweep_canonical_reorg_cases", "tx_hash"},
		{"evm_sweep_balance_observations", "block_hash"},
		{"evm_sweep_erc20_balance_observations", "block_hash"},
		{"tron_sweep_transaction_intents", "transaction_hash"},
	} {
		definition := migration36ColumnCheckDef(t, db, target.table, target.column)
		if definition == "" {
			t.Fatalf("%s.%s has no shape CHECK at all", target.table, target.column)
		}
		if !strings.Contains(definition, "^0x[0-9a-f]{64}") {
			t.Fatalf("%s.%s does not require the 0x-prefixed form: %s",
				target.table, target.column, definition)
		}
		// The bare-hex arm must be absent. Detected by looking for the anchor
		// immediately followed by a hex class -- `~ '^[0-9a-f]` -- which cannot
		// occur in the prefixed pattern.
		if strings.Contains(definition, "'^[0-9a-f]{64}") {
			t.Fatalf("%s.%s admits a second, bare-hex spelling of the same hash: %s",
				target.table, target.column, definition)
		}
	}
}

// TestTheSidecarHashAgreesWithItsOwnTrigger is the regression for the fatal
// version of the bug above.
//
// tron_sweep_transaction_intents.transaction_hash is CHECKed for shape AND
// compared by validate_new_tron_sweep_transaction_intent against the signed
// intent's tx_hash. The first draft required bare hex while the intent's own
// CHECK requires 0x-prefixed, so the two rules were MUTUALLY UNSATISFIABLE: no
// sidecar row could ever be inserted, and since the no-send proof reads that row,
// the expired_unsent exit would have been permanently unreachable -- which is the
// wedged-fee-hold state migration 36 exists to prevent.
func TestTheSidecarHashAgreesWithItsOwnTrigger(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	sidecar := migration36ColumnCheckDef(
		t, db, "tron_sweep_transaction_intents", "transaction_hash")
	intent := migration36ColumnCheckDef(
		t, db, "evm_sweep_signed_transaction_intents", "tx_hash")
	if sidecar == "" || intent == "" {
		t.Fatal("one of the two hash CHECKs is missing")
	}
	// Both must demand the same spelling, since the trigger asserts equality.
	sidecarPrefixed := strings.Contains(sidecar, "^0x[0-9a-f]{64}")
	intentPrefixed := strings.Contains(intent, "^0x[0-9a-f]{64}")
	if sidecarPrefixed != intentPrefixed {
		t.Fatalf("the sidecar and the intent disagree about hash spelling:\n  sidecar: %s\n  intent:  %s",
			sidecar, intent)
	}
	// And the trigger must still be the thing that binds them.
	body := migration36FunctionBody(t, db, "validate_new_tron_sweep_transaction_intent")
	if !strings.Contains(body, "must carry its signed intent hash") {
		t.Fatal("the sidecar no longer checks its hash against the intent")
	}
}

// TestSweepExecutionAddressesAcceptTron is the same coverage for addresses, and
// specifically for the clause a regex widening eats.
func TestSweepExecutionAddressesAcceptTron(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	for _, table := range []string{
		"evm_sweep_leg_executions",
		"evm_sweep_transaction_links",
		"evm_sweep_canonical_reorg_cases",
	} {
		definition := migration36ConstraintDef(
			t, db, table, "ck_"+table+"_destination_address_shape")
		if definition == "" {
			t.Fatalf("%s destination address shape is missing", table)
		}
		for _, required := range []string{
			"0x[0-9a-f]{40}",
			"T[1-9A-HJ-NP-Za-km-z]{33}",
			// The clause that stops a sweep paying a fee to move money to
			// itself. It lives in the same expression as the regex, which is
			// why widening the regex is how it gets lost.
			"source_address",
		} {
			if !strings.Contains(definition, required) {
				t.Fatalf("%s destination shape lost %q: %s", table, required, definition)
			}
		}
	}
}

// TestTronSweepIntentSidecarBindsItsIntent proves the sidecar cannot describe a
// transaction other than the one that was signed.
//
// The no-send proof reads the hash from the sidecar and asks the chain whether
// it landed. A sidecar carrying any other hash would report "not on the chain"
// for a transaction that IS on the chain, which is exactly the false negative
// that would release a hold for money already spent.
func TestTronSweepIntentSidecarBindsItsIntent(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	body := migration36FunctionBody(
		t, db, "validate_new_tron_sweep_transaction_intent")
	if body == "" {
		t.Fatal("the Tron sweep intent insert guard is missing")
	}
	for _, required := range []string{
		"must carry its signed intent hash",
		"cannot describe a",
		"FOR SHARE",
	} {
		if !strings.Contains(body, required) {
			t.Fatalf("the sidecar insert guard lost %q", required)
		}
	}
	// The window CHECK is what keeps the no-send proof reachable: an
	// expiration further out than Tron's own ceiling would leave signed bytes
	// spendable for longer than the protocol permits.
	definition := migration36ConstraintDef(
		t, db, "tron_sweep_transaction_intents",
		"ck_tron_sweep_transaction_intents_window")
	if !strings.Contains(definition, "24:00:00") &&
		!strings.Contains(definition, "24 hours") {
		t.Fatalf("the sidecar does not bound its expiration window: %s", definition)
	}
}

// TestExpiredUnsentAllocationDoesNotWeakenReplaced pins the reason a new
// allocation status was added instead of reusing 'replaced'.
//
// 'replaced' requires broadcast_at IS NOT NULL -- it means a replacement
// transaction superseded one that was actually sent. A Tron intent can expire
// from 'signed', never having been sent at all. Reusing 'replaced' would have
// meant dropping that clause, and an EVM allocation could then claim to have
// been replaced without ever having been broadcast.
func TestExpiredUnsentAllocationDoesNotWeakenReplaced(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	definition := migration36ConstraintDef(
		t, db, "evm_sweep_nonce_allocations",
		"ck_evm_sweep_nonce_allocations_lifecycle")
	if definition == "" {
		t.Fatal("the allocation lifecycle constraint is missing")
	}
	if !strings.Contains(definition, "expired_unsent") {
		t.Fatalf("the allocation lifecycle has no expired_unsent arm: %s", definition)
	}
	// 'replaced' must still demand a broadcast. The two statuses appear in
	// different arms, so this is a real assertion and not a tautology.
	if !strings.Contains(definition, "replaced") ||
		!strings.Contains(definition, "broadcast_at IS NOT NULL") {
		t.Fatalf("the replaced arm lost its broadcast requirement: %s", definition)
	}
}

func migration36ExpireUnsent(db *gorm.DB, executionID any) error {
	return db.Exec(`
		UPDATE evm_sweep_leg_executions
		   SET status = 'expired_unsent', updated_at = clock_timestamp()
		 WHERE id = ?
	`, executionID).Error
}

func migration36TableExists(t *testing.T, db *gorm.DB, table string) bool {
	t.Helper()
	var exists bool
	if err := db.Raw(`
		SELECT EXISTS (
			SELECT 1 FROM information_schema.tables
			 WHERE table_schema = 'public' AND table_name = ?
		)
	`, table).Scan(&exists).Error; err != nil {
		t.Fatalf("inspect table %s: %v", table, err)
	}
	return exists
}

func migration36ExecutionStatusAccepted(
	t *testing.T, db *gorm.DB, status string,
) bool {
	t.Helper()
	var accepted bool
	if err := db.Raw(`
		SELECT EXISTS (
			SELECT 1
			  FROM pg_constraint AS constraint_row
			  JOIN pg_class AS relation ON relation.oid = constraint_row.conrelid
			 WHERE relation.relname = 'evm_sweep_leg_executions'
			   AND constraint_row.contype = 'c'
			   AND pg_get_constraintdef(constraint_row.oid) LIKE '%status%'
			   AND pg_get_constraintdef(constraint_row.oid) LIKE ?
		)
	`, "%'"+status+"'%").Scan(&accepted).Error; err != nil {
		t.Fatalf("inspect execution status domain: %v", err)
	}
	return accepted
}

func migration36FunctionBody(t *testing.T, db *gorm.DB, name string) string {
	t.Helper()
	var body string
	if err := db.Raw(
		`SELECT COALESCE(prosrc, '') FROM pg_proc WHERE proname = ? LIMIT 1`, name,
	).Scan(&body).Error; err != nil {
		t.Fatalf("read function %s: %v", name, err)
	}
	return body
}

func migration36ConstraintDef(
	t *testing.T, db *gorm.DB, table, constraint string,
) string {
	t.Helper()
	var definition string
	if err := db.Raw(`
		SELECT COALESCE(pg_get_constraintdef(constraint_row.oid), '')
		  FROM pg_constraint AS constraint_row
		  JOIN pg_class AS relation ON relation.oid = constraint_row.conrelid
		 WHERE relation.relname = ? AND constraint_row.conname = ?
	`, table, constraint).Scan(&definition).Error; err != nil {
		t.Fatalf("inspect %s.%s: %v", table, constraint, err)
	}
	return definition
}

// migration36ColumnCheckDef returns the one CHECK on a table that mentions the
// given column's shape. It asserts uniqueness rather than returning the first
// match: two shape CHECKs on one column is itself the drift these tests hunt.
func migration36ColumnCheckDef(
	t *testing.T, db *gorm.DB, table, column string,
) string {
	t.Helper()
	var definitions []string
	if err := db.Raw(`
		SELECT pg_get_constraintdef(constraint_row.oid)
		  FROM pg_constraint AS constraint_row
		  JOIN pg_class AS relation ON relation.oid = constraint_row.conrelid
		  JOIN pg_namespace AS schema_row ON schema_row.oid = relation.relnamespace
		 WHERE schema_row.nspname = 'public'
		   AND relation.relname = ?
		   AND constraint_row.contype = 'c'
		   AND pg_get_constraintdef(constraint_row.oid) LIKE ?
		 ORDER BY constraint_row.conname
	`, table, "%"+column+" ~%").Scan(&definitions).Error; err != nil {
		t.Fatalf("inspect %s.%s shape checks: %v", table, column, err)
	}
	if len(definitions) != 1 {
		t.Fatalf("%s.%s has %d shape CHECKs, want exactly 1: %v",
			table, column, len(definitions), definitions)
	}
	return definitions[0]
}
