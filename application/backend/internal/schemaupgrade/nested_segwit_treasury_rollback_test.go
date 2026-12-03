package schemaupgrade

import (
	"errors"
	"strconv"
	"strings"
	"testing"

	"fiatless/internal/testutil"

	"gorm.io/gorm"
)

const (
	nestedSegwitSlug = "_a_nested_segwit_treasury_posts_its_outside_credits"
	ownBitcoinSlug   = "_own_bitcoin_addresses_are_p2tr_or_p2wpkh"
)

// The arm version 155 added to the treasury branch and the version after takes out, as the catalog prints it, and what
// it stood in for.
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

// prove-reversible cannot see this: its up-one re-applies the version before the dump. The head holds no BIP49 arm;
// rolling back the version that took it out restores it exactly, and rolling back the one that added it leaves the
// head's text.
func TestTheBIP49ArmLeavesTheTreasuryBranchAndEachRollbackRestoresIt(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	// As the versions before the treasury's address left the custody root print it.
	_, fold := migrationFileBySlug(t, treasuryFoldSlug, "up")
	var head string
	if err := db.Transaction(func(tx *gorm.DB) error {
		mustExec(t, tx, testutil.ConcatenatedDownMigrationsFrom(t, uint64(fold)))
		head = treasuryBranchView(t, tx)
		return errRolledBack
	}); !errors.Is(err, errRolledBack) {
		t.Fatal(err)
	}
	if strings.Count(head, segwitOnly) != 1 || strings.Contains(head+treasuryBranchView(t, db), "bip49") {
		t.Fatalf("the head's treasury branch still holds the BIP49 arm:\n%s", head)
	}
	for _, step := range []struct{ slug, want string }{
		{ownBitcoinSlug, strings.Replace(head, segwitOnly, segwitOrNestedV0, 1)},
		{nestedSegwitSlug, head},
	} {
		up := migrationBySlug(t, step.slug, "up")
		version, err := strconv.ParseUint(up[:strings.Index(up, "_")], 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		rolledBack := errors.New("rolled back")
		err = db.Transaction(func(tx *gorm.DB) error {
			if err := tx.Exec(testutil.ConcatenatedDownMigrationsFrom(t, version)).Error; err != nil {
				return err
			}
			if got := treasuryBranchView(t, tx); got != step.want {
				t.Errorf("rolling back version %d leaves\n%s\nwant\n%s", version, got, step.want)
			}
			return rolledBack
		})
		if !errors.Is(err, rolledBack) {
			t.Fatalf("roll back to version %d: %v", version-1, err)
		}
	}
}
