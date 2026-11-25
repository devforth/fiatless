package repositories_test

import (
	"strings"
	"testing"

	"fiatless/internal/testutil"
)

// Evaluated, not inserted: on the EVM path the allocator trigger assigns the nonce before the CHECK sees it.
func TestNonceRequiredExactlyWhenTheProtocolHasOne(t *testing.T) {
	t.Parallel()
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
