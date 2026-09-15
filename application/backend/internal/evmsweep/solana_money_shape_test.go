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

// TestASolanaTransactionIdentityIsAHundredAndTwentyEightHex covers the shape a
// Solana sweep's own identity has to fit through.
//
// Every hash CHECK on this lane read `^0x[0-9a-f]{64}$`, which is 32 bytes: an
// EVM transaction hash, a Tron transaction id, a block hash on any of the three.
// A Solana transaction is identified by its FIRST SIGNATURE, which is 64 bytes,
// so its 0x-hex spelling here is 128 characters.
func TestASolanaTransactionIdentityIsAHundredAndTwentyEightHex(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	signature := "0x" + strings.Repeat("ab", 64)
	evmHash := "0x" + strings.Repeat("cd", 32)
	tronHash := strings.Repeat("ef", 32)

	// THE ANCHOR. Version 20 moved the per-family format rule off the tables
	// four families share and left it where it names one family, so this is the
	// constraint that actually decides a Solana signature's shape now.
	solanaExpression := constraintExpression(t, db,
		"solana_sweep_transaction_intents",
		"solana_sweep_transaction_intents_transaction_hash_check")
	for name, probe := range map[string]struct {
		value string
		want  bool
	}{
		"a Solana signature":      {value: signature, want: true},
		"an EVM transaction hash": {value: evmHash, want: false},
		"a Tron transaction id":   {value: tronHash, want: false},
		"a bare-hex signature": {
			value: strings.TrimPrefix(signature, "0x"), want: false,
		},
		"a truncated signature":  {value: signature[:100], want: false},
		"an uppercase signature": {value: "0x" + strings.Repeat("AB", 64), want: false},
		"the zero signature":     {value: "0x" + strings.Repeat("0", 128), want: false},
	} {
		query := "SELECT " + solanaExpression +
			" AS verdict FROM (SELECT ?::text AS transaction_hash) AS candidate"
		var verdict *bool
		if err := db.Raw(query, probe.value).Scan(&verdict).Error; err != nil {
			t.Fatalf("evaluate the Solana anchor: %v", err)
		}
		if got := verdict == nil || *verdict; got != probe.want {
			t.Errorf("the Solana anchor: %s returned %v, want %v", name, got, probe.want)
		}
	}
}

// TestTheSharedSweepHashChecksFollowTheFamily is the other half of version 20,
// and the reason the test above had to move.
//
// Every hash CHECK on this lane used to read `^0x[0-9a-f]{64}$` or the 128-hex
// Solana variant -- on tables that hold four families' rows. Version 18 gave
// Tron bare lowercase hex, so those CHECKs refused a Tron sweep at its first
// write and the lane could not broadcast at all.
//
// What replaces them is not "no format anywhere". It is format where the table
// names one family, and, on the one shared table that carries a `protocol`
// discriminator, an arm that still pins EVM -- because EVM has no per-family
// intent table of its own, so that arm IS its anchor.
func TestTheSharedSweepHashChecksFollowTheFamily(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	signature := "0x" + strings.Repeat("ab", 64)
	evmHash := "0x" + strings.Repeat("cd", 32)
	tronHash := strings.Repeat("ef", 32)

	// The shared intent table, per protocol. The EVM arm is the strict one.
	expression := constraintExpression(t, db,
		"evm_sweep_signed_transaction_intents",
		"evm_sweep_signed_transaction_intents_tx_hash_check")
	for name, probe := range map[string]struct {
		protocol string
		value    string
		want     bool
	}{
		"evm admits an EVM hash":          {protocol: "evm", value: evmHash, want: true},
		"evm refuses a Tron id":           {protocol: "evm", value: tronHash, want: false},
		"evm refuses a Solana signature":  {protocol: "evm", value: signature, want: false},
		"evm refuses an uppercase hash":   {protocol: "evm", value: "0x" + strings.Repeat("CD", 32), want: false},
		"evm refuses the empty string":    {protocol: "evm", value: "", want: false},
		"tron admits its own spelling":    {protocol: "tron", value: tronHash, want: true},
		"solana admits its signature":     {protocol: "solana", value: signature, want: true},
		"xrpl admits its own spelling":    {protocol: "xrpl", value: evmHash, want: true},
		"no family admits the empty hash": {protocol: "tron", value: "   ", want: false},
	} {
		query := "SELECT " + expression + " AS verdict FROM " +
			"(SELECT ?::text AS tx_hash, ?::text AS protocol) AS candidate"
		var verdict *bool
		if err := db.Raw(query, probe.value, probe.protocol).Scan(&verdict).Error; err != nil {
			t.Fatalf("evaluate the shared intent CHECK: %v", err)
		}
		if got := verdict == nil || *verdict; got != probe.want {
			t.Errorf("shared intent CHECK: %s returned %v, want %v", name, got, probe.want)
		}
	}

	// The link and reorg tables carry no discriminator, so they hold whatever
	// the equality triggers copied down from the intent. Non-empty is the whole
	// constraint, and that is deliberate: a format rule here could only be one
	// family's, and it would be wrong for the other three.
	for _, target := range []struct{ table, name string }{
		{"evm_sweep_transaction_links", "evm_sweep_transaction_links_tx_hash_check"},
		{"evm_sweep_canonical_reorg_cases", "evm_sweep_canonical_reorg_cases_tx_hash_check"},
	} {
		shared := constraintExpression(t, db, target.table, target.name)
		for name, probe := range map[string]struct {
			value string
			want  bool
		}{
			"a Tron id":        {value: tronHash, want: true},
			"an EVM hash":      {value: evmHash, want: true},
			"a Solana sig":     {value: signature, want: true},
			"the empty string": {value: "", want: false},
			"only whitespace":  {value: "  ", want: false},
		} {
			query := "SELECT " + shared +
				" AS verdict FROM (SELECT ?::text AS tx_hash) AS candidate"
			var verdict *bool
			if err := db.Raw(query, probe.value).Scan(&verdict).Error; err != nil {
				t.Fatalf("evaluate %s: %v", target.name, err)
			}
			if got := verdict == nil || *verdict; got != probe.want {
				t.Errorf("%s: %s returned %v, want %v", target.name, name, got, probe.want)
			}
		}
	}

	// And the broadcast attempt's result arms, which were the fourth CHECK to
	// pin the EVM spelling: the pairing of status, completion and error code is
	// what that constraint is for, and it survives intact.
	attempts := constraintExpression(t, db,
		"evm_sweep_broadcast_attempts", "ck_evm_sweep_broadcast_attempts_result")
	for name, probe := range map[string]struct {
		status, reference, errorCode string
		completed                    bool
		want                         bool
	}{
		"accepted with a Tron reference":  {status: "accepted", reference: tronHash, completed: true, want: true},
		"accepted with an EVM reference":  {status: "accepted", reference: evmHash, completed: true, want: true},
		"accepted with no reference":      {status: "accepted", completed: true, want: false},
		"accepted carrying an error code": {status: "accepted", reference: tronHash, errorCode: "nope", completed: true, want: false},
		"started carrying a reference":    {status: "started", reference: tronHash, want: false},
		"started, clean":                  {status: "started", want: true},
		"ambiguous with an error code":    {status: "ambiguous", errorCode: "send_failed", completed: true, want: true},
		"ambiguous carrying a reference":  {status: "ambiguous", reference: tronHash, errorCode: "send_failed", completed: true, want: false},
		"ambiguous with no error code":    {status: "ambiguous", completed: true, want: false},
	} {
		query := "SELECT " + attempts + ` AS verdict FROM (SELECT ?::text AS status,
			NULLIF(?::text, '') AS provider_reference,
			NULLIF(?::text, '') AS safe_error_code,
			CASE WHEN ? THEN now() ELSE NULL END AS completed_at) AS candidate`
		var verdict *bool
		if err := db.Raw(query, probe.status, probe.reference, probe.errorCode, probe.completed).
			Scan(&verdict).Error; err != nil {
			t.Fatalf("evaluate the broadcast attempt CHECK (%s): %v", name, err)
		}
		if got := verdict == nil || *verdict; got != probe.want {
			t.Errorf("broadcast attempt CHECK: %s returned %v, want %v", name, got, probe.want)
		}
	}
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
