package evmsweep

import (
	"fmt"
	"strings"
	"testing"

	"fiatless/internal/testutil"

	"gorm.io/gorm"
)

// The treasury pays the fee, so ceiling = retain + fee + amount would strand maximum_fee lamports per address.
func TestASolanaNativePlanDoesNotPayItsFeeFromTheBalanceItSweeps(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	expression := constraintExpression(
		t, db, "evm_sweep_native_plans", "ck_evm_sweep_native_plans_outcome")

	if !evaluateNativeOutcome(t, db, expression, nativeOutcomeRow{
		Outcome: "native_transfer", FeeMode: "solana_lamports",
		BalanceCeiling: 10, Retain: 0, MaximumFee: 5, Amount: 10,
	}) {
		t.Error("a Solana plan that sweeps its whole balance and lets the treasury " +
			"pay the fee is refused; every deposit address would keep permanent dust")
	}

	if evaluateNativeOutcome(t, db, expression, nativeOutcomeRow{
		Outcome: "native_transfer", FeeMode: "solana_lamports",
		BalanceCeiling: 10, Retain: 0, MaximumFee: 5, Amount: 5,
	}) {
		t.Error("a Solana plan that subtracts its fee from the swept amount is " +
			"still accepted; two spellings of one plan are now legal")
	}

	if evaluateNativeOutcome(t, db, expression, nativeOutcomeRow{
		Outcome: "native_transfer", FeeMode: "solana_lamports",
		BalanceCeiling: 10, Retain: 0, MaximumFee: 0, Amount: 10,
	}) && !feeShapeRefusesZeroLamports(t, db) {
		t.Error("a Solana plan with no quoted fee is accepted by both the outcome " +
			"and the fee shape")
	}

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

// SPL TransferChecked is a 1-byte discriminator, a u64 amount and a decimals byte; 68 is the ERC-20 ABI size.
func TestAnSPLTransferLegCarriesTenBytesOfInstructionData(t *testing.T) {
	t.Parallel()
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

// A Solana transaction is identified by its first signature: 64 bytes, 128 hex characters.
func TestASolanaTransactionIdentityIsAHundredAndTwentyEightHex(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)

	signature := "0x" + strings.Repeat("ab", 64)
	evmHash := "0x" + strings.Repeat("cd", 32)
	tronHash := strings.Repeat("ef", 32)

	// The per-family intent table is the constraint that decides a Solana signature's shape.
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

// Hash formats live on single-family tables; the shared intent table pins only EVM, which has none of its own.
func TestTheSharedSweepHashChecksFollowTheFamily(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)

	signature := "0x" + strings.Repeat("ab", 64)
	evmHash := "0x" + strings.Repeat("cd", 32)
	tronHash := strings.Repeat("ef", 32)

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

	// No discriminator here, so non-empty is the whole rule: any format would be one family's.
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

func feeShapeRefusesZeroLamports(t *testing.T, db *gorm.DB) bool {
	t.Helper()
	definition := constraintExpression(
		t, db, "evm_sweep_native_plans", "ck_evm_sweep_native_plans_fee_shape")
	return strings.Contains(definition, "solana_lamports") &&
		strings.Contains(definition, "maximum_fee_atomic > (0)::numeric")
}

// constraintExpression reads the live CHECK body, not the migration text.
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
