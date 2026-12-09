package schemaupgrade

import (
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// Every payout names the merchant's reference, as the schema enforces it; a sweep and a gas top-up name none.
func TestEveryPayoutCarriesItsReference(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	var definition string
	if err := db.Raw(`SELECT pg_get_constraintdef(oid) FROM pg_constraint
		WHERE conrelid = 'public.withdrawals'::regclass AND conname = 'ck_withdrawals_payout_external_id'`).
		Scan(&definition).Error; err != nil || !strings.HasPrefix(definition, "CHECK ") {
		t.Fatalf("ck_withdrawals_payout_external_id = %q, %v; want a CHECK", definition, err)
	}
	for _, row := range []struct {
		kind      string
		reference any
		admitted  bool
	}{
		{"payout", nil, false}, {"payout", "order-1", true}, {"sweep", nil, true}, {"gas_top_up", nil, true},
	} {
		// NULL admits a row, so only a definite FALSE is a refusal.
		var refused bool
		if err := db.Raw(`SELECT COALESCE(NOT `+strings.TrimPrefix(definition, "CHECK ")+`, FALSE)
			  FROM (SELECT ?::varchar AS kind, ?::varchar AS external_id) AS row`, row.kind, row.reference).
			Scan(&refused).Error; err != nil {
			t.Fatal(err)
		}
		if refused == row.admitted {
			t.Errorf("a %s with reference %v: refused %v, want %v", row.kind, row.reference, refused, !row.admitted)
		}
	}
}
