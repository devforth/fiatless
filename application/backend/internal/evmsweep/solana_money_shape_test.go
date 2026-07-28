package evmsweep

import (
	"fmt"
	"strings"
	"testing"

	"fiatless/internal/testutil"

	"gorm.io/gorm"
)

// TestASolanaNativePlanDoesNotPayItsFeeFromTheBalanceItSweeps is the money half
// of the "no funding leg" design, asserted against the live constraint.
//
// A Solana transaction names its FEE PAYER separately from the accounts it acts
// on, so the treasury pays for a transfer the deposit wallet authorises. That
// makes `balance_ceiling = retain + maximum_fee + amount` -- an identity on EVM
// and Tron, where the signer pays -- false here.
//
// The consequence of getting this wrong is not an error. It is silent, permanent
// dust: every Solana plan would have to leave exactly `maximum_fee` lamports
// behind in the deposit address, and no later sweep could ever collect them,
// because collecting them would again have to leave the same amount behind.
func TestASolanaNativePlanDoesNotPayItsFeeFromTheBalanceItSweeps(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	expression := constraintExpression(
		t, db, "evm_sweep_native_plans", "ck_evm_sweep_native_plans_outcome")

	// Ten lamports on the deposit address, all ten swept, and a five-lamport fee
	// the treasury pays out of its own balance.
	if !evaluateNativeOutcome(t, db, expression, nativeOutcomeRow{
		Outcome: "native_transfer", FeeMode: "solana_lamports",
		BalanceCeiling: 10, Retain: 0, MaximumFee: 5, Amount: 10,
	}) {
		t.Error("a Solana plan that sweeps its whole balance and lets the treasury " +
			"pay the fee is refused; every deposit address would keep permanent dust")
	}

	// The same row shaped the EVM way -- amount reduced by the fee -- must be
	// refused, or both spellings would be legal and the schema would have stopped
	// saying anything about where the money went.
	if evaluateNativeOutcome(t, db, expression, nativeOutcomeRow{
		Outcome: "native_transfer", FeeMode: "solana_lamports",
		BalanceCeiling: 10, Retain: 0, MaximumFee: 5, Amount: 5,
	}) {
		t.Error("a Solana plan that subtracts its fee from the swept amount is " +
			"still accepted; two spellings of one plan are now legal")
	}

	// A fee is still REQUIRED to be quoted. Zero would mean nothing priced the
	// transaction at all.
	if evaluateNativeOutcome(t, db, expression, nativeOutcomeRow{
		Outcome: "native_transfer", FeeMode: "solana_lamports",
		BalanceCeiling: 10, Retain: 0, MaximumFee: 0, Amount: 10,
	}) && !feeShapeRefusesZeroLamports(t, db) {
		t.Error("a Solana plan with no quoted fee is accepted by both the outcome " +
			"and the fee shape")
	}

	// And the arithmetic the other families depend on is untouched. This is the
	// arm a careless rewrite drops, and dropping it would let an EVM plan sweep
	// money it also has to spend on gas.
	if evaluateNativeOutcome(t, db, expression, nativeOutcomeRow{
		Outcome: "native_transfer", FeeMode: "eip1559",
		BalanceCeiling: 10, Retain: 0, MaximumFee: 5, Amount: 10,
	}) {
		t.Error("an EIP-1559 plan no longer has to account for its own fee")
	}
	if !evaluateNativeOutcome(t, db, expression, nativeOutcomeRow{
		Outcome: "native_transfer", FeeMode: "eip1559",
		BalanceCeiling: 10, Retain: 0, MaximumFee: 5, Amount: 5,
	}) {
		t.Error("a correct EIP-1559 plan is refused; the widening ate an existing arm")
	}
	if !evaluateNativeOutcome(t, db, expression, nativeOutcomeRow{
		Outcome: "native_transfer", FeeMode: "tron_resource",
		BalanceCeiling: 10, Retain: 2, MaximumFee: 3, Amount: 5,
	}) {
		t.Error("a correct Tron plan is refused; the widening ate an existing arm")
	}
	if !evaluateNativeOutcome(t, db, expression, nativeOutcomeRow{
		Outcome: "zero_balance", FeeMode: "none",
		BalanceCeiling: 0, Retain: 0, MaximumFee: 0, Amount: 0,
	}) {
		t.Error("a zero-balance plan is refused; the widening ate an existing arm")
	}
}

// TestAnSPLTransferLegCarriesTenBytesOfInstructionData covers the other money
// shape, and the one that decides whether an SPL sweep can be planned at all.
//
// 68 is the ERC-20/TRC-20 `transfer(address,uint256)` ABI encoding: a 4-byte
// selector and two 32-byte words. An SPL TransferChecked instruction is a 1-byte
// discriminator, a little-endian u64 amount and a 1-byte decimals field.
func TestAnSPLTransferLegCarriesTenBytesOfInstructionData(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	expression := constraintExpression(
		t, db, "evm_sweep_erc20_plan_legs", "ck_evm_sweep_erc20_plan_legs_kind_shape")

	for name, probe := range map[string]struct {
		calldataBytes int
		want          bool
	}{
		"an SPL TransferChecked leg":  {calldataBytes: 10, want: true},
		"an ERC-20 transfer leg":      {calldataBytes: 68, want: true},
		"a leg with no instruction":   {calldataBytes: 0, want: false},
		"a leg with a truncated call": {calldataBytes: 9, want: false},
		"a leg with a padded call":    {calldataBytes: 11, want: false},
	} {
		got := evaluateLegKindShape(t, db, expression, probe.calldataBytes)
		if got != probe.want {
			t.Errorf("%s: the kind shape returned %v, want %v", name, got, probe.want)
		}
	}
}

// TestASolanaSweepLegNeedsNoGasTopUp states the structural consequence of the
// fee payer being separate: a Solana plan is always SINGLE-leg.
//
// Migration 39's trigger already refuses a gas top-up against a plan that has
// only one leg, so nothing has to be added for this -- but the property has to
// be asserted somewhere, because it is what makes the token leg reachable
// without a settled funding transfer first.
func TestASolanaSweepLegNeedsNoGasTopUp(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	var body string
	if err := db.Raw(
		`SELECT COALESCE(prosrc, '') FROM pg_proc
		  WHERE proname = 'validate_new_evm_sweep_leg_execution' LIMIT 1`,
	).Scan(&body).Error; err != nil {
		t.Fatalf("read the leg execution validator: %v", err)
	}
	if body == "" {
		t.Fatal("validate_new_evm_sweep_leg_execution is missing")
	}
	if !strings.Contains(body, "leg_namespace = 'solana'") {
		t.Fatal("the leg-execution validator fails closed on the Solana namespace, so " +
			"every SPL sweep leg would be refused with 55000 at INSERT")
	}
	// Case folding is what binds a token leg to the deposit key. Folding base58
	// makes two different accounts compare equal.
	if !strings.Contains(body, "folds_case AND lower") &&
		!strings.Contains(body, "CASE WHEN folds_case") {
		t.Fatalf("the leg-execution validator no longer branches its address "+
			"comparison on the family:\n%s", body)
	}
	if !strings.Contains(body, "gas top-up requires a two-leg plan") {
		t.Fatal("the single-leg guard is gone; a Solana plan could carry a funding " +
			"leg that funds nobody's shortfall")
	}
}

// TestASolanaTransactionIdentityIsAHundredAndTwentyEightHex covers the shape a
// Solana sweep's own identity has to fit through.
//
// Every hash CHECK on this lane read `^0x[0-9a-f]{64}$`, which is 32 bytes: an
// EVM transaction hash, a Tron transaction id, a block hash on any of the three.
// A Solana transaction is identified by its FIRST SIGNATURE, which is 64 bytes,
// so its 0x-hex spelling here is 128 characters.
//
// The two arms must stay SEPARATE regexes rather than one alternation inside the
// repetition count. They mean the same thing, and internal/repositories'
// TestSweepHashesStayOnOneSpelling reads these definitions looking for the
// literal `^0x[0-9a-f]{64}` to prove no bare-hex alternative crept in beside the
// prefixed one -- an alternation deletes that literal and takes a real guard
// against two spellings of one identity with it. The first attempt at this lane
// wrote the alternation and broke exactly that.
func TestASolanaTransactionIdentityIsAHundredAndTwentyEightHex(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	signature := "0x" + strings.Repeat("ab", 64)
	evmHash := "0x" + strings.Repeat("cd", 32)
	for _, target := range []struct{ table, name string }{
		{"evm_sweep_signed_transaction_intents",
			"evm_sweep_signed_transaction_intents_tx_hash_check"},
		{"evm_sweep_transaction_links", "evm_sweep_transaction_links_tx_hash_check"},
		{"evm_sweep_canonical_reorg_cases",
			"evm_sweep_canonical_reorg_cases_tx_hash_check"},
	} {
		expression := constraintExpression(t, db, target.table, target.name)
		if !strings.Contains(expression, "^0x[0-9a-f]{64}$") {
			t.Errorf("%s no longer carries the 32-byte arm as its own literal: %s",
				target.name, expression)
		}
		for name, probe := range map[string]struct {
			value string
			want  bool
		}{
			"a Solana signature":      {value: signature, want: true},
			"an EVM transaction hash": {value: evmHash, want: true},
			"a bare-hex signature": {
				value: strings.TrimPrefix(signature, "0x"), want: false,
			},
			"a truncated signature": {value: signature[:100], want: false},
			"an uppercase signature": {
				value: "0x" + strings.Repeat("AB", 64), want: false,
			},
		} {
			query := "SELECT " + expression +
				" AS verdict FROM (SELECT ?::text AS tx_hash) AS candidate"
			var verdict *bool
			if err := db.Raw(query, probe.value).Scan(&verdict).Error; err != nil {
				t.Fatalf("evaluate %s: %v", target.name, err)
			}
			got := verdict == nil || *verdict
			if got != probe.want {
				t.Errorf("%s: %s returned %v, want %v",
					target.name, name, got, probe.want)
			}
		}
	}
}

// TestMigration86RoundTrips proves the rollback restores what it claims to.
//
// A down migration is only ever run in an emergency, which is the worst moment
// to discover it does not parse. Running it here, against a real schema, is the
// only place that gets checked.
func TestMigration86RoundTrips(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	testutil.ApplyDownMigrationsFrom(t, db, 86)
	if solanaIsAdmitted(t, db) {
		t.Fatal("Solana survived the migration 86 rollback")
	}
	// The rollback must RESTORE the other families, not merely drop Solana.
	body := laneLockBody(t, db)
	for _, required := range []string{
		"^0x[0-9a-f]{40}$", "^T[1-9A-HJ-NP-Za-km-z]{33}$",
		"'evm-outbound-lane:' || checked_blockchain_id::text || ':' || checked_address",
	} {
		if !strings.Contains(body, required) {
			t.Fatalf("the rollback lost %q from the address lane lock:\n%s", required, body)
		}
	}

	testutil.ApplyUpMigrationsFrom(t, db, 86)
	if !solanaIsAdmitted(t, db) {
		t.Fatal("Solana is missing after reapplying migration 86")
	}
	if !strings.Contains(laneLockBody(t, db), "'evm-outbound-lane:' || checked_blockchain_id::text || ':' || checked_address") {
		t.Fatal("the advisory lock key changed across the round trip; a rolling deploy " +
			"would run two replicas taking different locks on the same address")
	}
}

func solanaIsAdmitted(t *testing.T, db *gorm.DB) bool {
	t.Helper()
	return strings.Contains(laneLockBody(t, db), "'solana'")
}

func laneLockBody(t *testing.T, db *gorm.DB) string {
	t.Helper()
	var body string
	if err := db.Raw(
		`SELECT COALESCE(prosrc, '') FROM pg_proc
		  WHERE proname = 'acquire_evm_address_lane_lock' LIMIT 1`,
	).Scan(&body).Error; err != nil {
		t.Fatalf("read the address lane lock: %v", err)
	}
	if body == "" {
		t.Fatal("the address lane lock is missing")
	}
	return body
}

type nativeOutcomeRow struct {
	Outcome        string
	FeeMode        string
	BalanceCeiling int64
	Retain         int64
	MaximumFee     int64
	Amount         int64
}

func evaluateNativeOutcome(
	t *testing.T, db *gorm.DB, expression string, row nativeOutcomeRow,
) bool {
	t.Helper()
	query := fmt.Sprintf(`
		SELECT %s AS verdict FROM (SELECT
			?::varchar AS outcome, ?::varchar AS fee_mode,
			?::numeric AS balance_ceiling_atomic, ?::numeric AS retain_amount_atomic,
			?::numeric AS maximum_fee_atomic, ?::numeric AS amount_atomic
		) AS candidate`, expression)
	var verdict *bool
	if err := db.Raw(query,
		row.Outcome, row.FeeMode, row.BalanceCeiling, row.Retain,
		row.MaximumFee, row.Amount,
	).Scan(&verdict).Error; err != nil {
		t.Fatalf("evaluate the native outcome for %+v: %v\n%s", row, err, query)
	}
	return verdict == nil || *verdict
}

func evaluateLegKindShape(
	t *testing.T, db *gorm.DB, expression string, calldataBytes int,
) bool {
	t.Helper()
	query := fmt.Sprintf(`
		SELECT %s AS verdict FROM (SELECT
			'token_transfer'::varchar AS kind, 0::integer AS ordinal,
			NULL::uuid AS depends_on_leg_id, 0::numeric AS value_atomic,
			repeat('a', ?)::bytea AS calldata
		) AS candidate`, expression)
	var verdict *bool
	if err := db.Raw(query, calldataBytes).Scan(&verdict).Error; err != nil {
		t.Fatalf("evaluate the leg kind shape for %d bytes: %v\n%s",
			calldataBytes, err, query)
	}
	return verdict == nil || *verdict
}

// feeShapeRefusesZeroLamports reports whether the fee shape already refuses a
// zero lamport cap, so the outcome test does not double-assert a rule that lives
// somewhere else.
func feeShapeRefusesZeroLamports(t *testing.T, db *gorm.DB) bool {
	t.Helper()
	definition := constraintExpression(
		t, db, "evm_sweep_native_plans", "ck_evm_sweep_native_plans_fee_shape")
	return strings.Contains(definition, "solana_lamports") &&
		strings.Contains(definition, "maximum_fee_atomic > (0)::numeric")
}

// constraintExpression returns the live CHECK body, so every assertion in this
// file is made against what the database actually enforces rather than against
// the migration text that was supposed to produce it.
func constraintExpression(t *testing.T, db *gorm.DB, table, name string) string {
	t.Helper()
	var definition string
	if err := db.Raw(`
		SELECT pg_get_constraintdef(constraint_row.oid)
		  FROM pg_constraint AS constraint_row
		  JOIN pg_class AS relation ON relation.oid = constraint_row.conrelid
		  JOIN pg_namespace AS schema_row ON schema_row.oid = relation.relnamespace
		 WHERE schema_row.nspname = 'public'
		   AND relation.relname = ?
		   AND constraint_row.conname = ?
	`, table, name).Scan(&definition).Error; err != nil {
		t.Fatalf("read %s.%s: %v", table, name, err)
	}
	if definition == "" {
		t.Fatalf("%s.%s does not exist", table, name)
	}
	return strings.TrimSpace(strings.TrimPrefix(definition, "CHECK "))
}
