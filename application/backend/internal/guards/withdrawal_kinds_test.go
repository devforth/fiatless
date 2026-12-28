package guards

import (
	"regexp"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// A payout, a sweep and a gas top-up share the withdrawals table, and only a payout is a merchant's: the schema's own
// outbox writers, each with what keeps an internal move's event out.
var schemaOutboxWriters = map[string]*regexp.Regexp{
	"append_withdrawal_lifecycle_event": regexp.MustCompile(`NEW\.kind\s*<>\s*'payout'`),
	// It tells of the customer's payment, never of the row that moved it.
	"append_held_payment_event": regexp.MustCompile(`'chain_transaction',\s*NEW\.chain_transaction_id::text`),
}

func TestEverySchemaOutboxWriterDecidesItsKind(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	var writers []struct {
		Name   string `gorm:"column:name"`
		Source string `gorm:"column:source"`
	}
	if err := db.Raw(`
		SELECT p.proname AS name, p.prosrc AS source
		  FROM pg_proc AS p JOIN pg_namespace AS n ON n.oid = p.pronamespace
		 WHERE n.nspname = 'public' AND p.prosrc ~* 'insert\s+into\s+(public\.)?outbox_events'`).
		Scan(&writers).Error; err != nil {
		t.Fatalf("read the functions: %v", err)
	}
	found := map[string]bool{}
	for _, writer := range writers {
		found[writer.Name] = true
		fence, pinned := schemaOutboxWriters[writer.Name]
		switch {
		case !pinned:
			t.Errorf("%s writes outbox rows: pin it in schemaOutboxWriters with what keeps an internal move's out",
				writer.Name)
		case !fence.MatchString(writer.Source):
			t.Errorf("%s writes outbox rows and no longer keeps an internal move's out (%s)", writer.Name, fence)
		}
	}
	for name := range schemaOutboxWriters {
		if !found[name] {
			t.Errorf("%s writes no outbox rows: drop its pin", name)
		}
	}
}
