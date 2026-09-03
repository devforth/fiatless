package repositories_test

import (
	"strings"
	"testing"

	"fiatless/internal/testutil"

	"gorm.io/gorm"
)

// TestSignedIntentAllocationStaysMandatory pins the hazard that would defeat a
// commit-time barrier without any error.
//
// assert_evm_sweep_broadcast_state_consistency reaches the signed intent through
// an INNER JOIN on evm_sweep_nonce_allocation_id and then does
// `IF NOT FOUND THEN RETURN`. Make that column nullable and the barrier exits
// SUCCESSFULLY having enforced nothing: not exactly-one-signed-intent, not the
// mandatory initial broadcast attempt, not the settled/confirmed pairing. A leg
// could reach 'settled' with no proof it ever reached a chain.
func TestSignedIntentAllocationStaysMandatory(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	if migration35ColumnIsNullable(
		t, db, "evm_sweep_signed_transaction_intents", "evm_sweep_nonce_allocation_id",
	) {
		t.Fatal("the signed intent's nonce allocation became nullable, defeating the broadcast barrier")
	}
}

// TestNonceRequiredExactlyWhenTheProtocolHasOne asks the database to evaluate
// ck_evm_sweep_nonce_allocations_nonce_by_shape for the four combinations that
// matter: an EVM address must carry a nonce, which is its replay fence, and a
// non-EVM address must not. `nonce NUMERIC` merely being nullable would let an
// EVM allocation lose its fence silently.
//
// Evaluated rather than inserted because the allocator trigger assigns the
// nonce itself on the EVM path, so no INSERT can reach the constraint with the
// value this test needs to see refused.
func TestNonceRequiredExactlyWhenTheProtocolHasOne(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	var definition string
	if err := db.Raw(`
		SELECT pg_get_constraintdef(oid) FROM pg_constraint
		 WHERE conname = 'ck_evm_sweep_nonce_allocations_nonce_by_shape'
	`).Scan(&definition).Error; err != nil || definition == "" {
		t.Fatalf("read the nonce-by-shape constraint: %q err=%v", definition, err)
	}
	expression := strings.TrimPrefix(strings.TrimSpace(definition), "CHECK ")

	evm := "0x" + strings.Repeat("a", 40)
	const tron = "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"
	for _, probe := range []struct {
		name    string
		address string
		nonce   any
		want    bool
	}{
		{"an EVM address with a nonce", evm, int64(7), true},
		{"an EVM address with no nonce", evm, nil, false},
		{"a Tron address with no nonce", tron, nil, true},
		{"a Tron address with a nonce", tron, int64(7), false},
	} {
		query := "SELECT " + expression +
			" AS verdict FROM (SELECT ?::text AS address, ?::numeric AS nonce) AS candidate"
		var verdict *bool
		if err := db.Raw(query, probe.address, probe.nonce).Scan(&verdict).Error; err != nil {
			t.Fatalf("evaluate the constraint for %s: %v\n%s", probe.name, err, query)
		}
		// NULL satisfies a CHECK, so only an explicit false is a refusal.
		if got := verdict == nil || *verdict; got != probe.want {
			t.Errorf("%s: accepted = %v, want %v", probe.name, got, probe.want)
		}
	}
}

func migration35ColumnIsNullable(
	t *testing.T, db *gorm.DB, table, column string,
) bool {
	t.Helper()
	var nullable string
	if err := db.Raw(`
		SELECT is_nullable FROM information_schema.columns
		 WHERE table_schema = 'public' AND table_name = ? AND column_name = ?
	`, table, column).Scan(&nullable).Error; err != nil {
		t.Fatalf("inspect %s.%s nullability: %v", table, column, err)
	}
	if nullable == "" {
		t.Fatalf("%s.%s does not exist", table, column)
	}
	return nullable == "YES"
}
