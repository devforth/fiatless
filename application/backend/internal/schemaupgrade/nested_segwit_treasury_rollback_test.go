package schemaupgrade

import (
	"errors"
	"strconv"
	"strings"
	"testing"

	"fiatless/internal/testutil"

	"gorm.io/gorm"
)

const nestedSegwitSlug = "_a_nested_segwit_treasury_posts_its_outside_credits"

// The arm the version adds to the treasury branch, as the catalog prints it, and what it stood in for.
const (
	segwitOnly       = `meta.main_wallet::text ~ '^(bc|tb|bcrt)1[qp]'::text)`
	segwitOrNestedV0 = `(meta.main_wallet::text ~ '^(bc|tb|bcrt)1[qp]'::text OR (EXISTS ( SELECT 1
           FROM chain_signer_bindings nested
          WHERE nested.blockchain_id = meta.blockchain_id AND nested.derivation_scheme::text = 'bip49'::text AND nested.main_address::text = meta.main_wallet::text))))`
)

func treasuryBranchView(t *testing.T, tx *gorm.DB) string {
	t.Helper()
	var view string
	if err := tx.Raw(`SELECT pg_get_viewdef('public.treasury_funding_networks'::regclass, true)`).Row().
		Scan(&view); err != nil {
		t.Fatalf("read the view: %v", err)
	}
	return view
}

// prove-reversible cannot see this: its up-one re-applies the version before the dump. The rollback leaves the view as
// the catalog held it before: the head's own text with exactly the BIP49 arm taken out.
func TestTheNestedSegwitRollbackRestoresTheTreasuryBranch(t *testing.T) {
	t.Cleanup(startPostgres(t))
	up := migrationBySlug(t, nestedSegwitSlug, "up")
	version, err := strconv.ParseUint(up[:strings.Index(up, "_")], 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	db := testutil.NewPostgresDB(t)
	head := treasuryBranchView(t, db)
	if strings.Count(head, segwitOrNestedV0) != 1 {
		t.Fatalf("the head's treasury branch does not hold the BIP49 arm once:\n%s", head)
	}
	want := strings.Replace(head, segwitOrNestedV0, segwitOnly, 1)
	rolledBack := errors.New("rolled back")
	err = db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(testutil.ConcatenatedDownMigrationsFrom(t, version)).Error; err != nil {
			return err
		}
		if got := treasuryBranchView(t, tx); got != want {
			t.Errorf("the rollback leaves\n%s\nwant\n%s", got, want)
		}
		return rolledBack
	})
	if !errors.Is(err, rolledBack) {
		t.Fatalf("roll back to version %d: %v", version-1, err)
	}
}
