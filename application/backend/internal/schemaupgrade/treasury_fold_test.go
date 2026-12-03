package schemaupgrade

import (
	"errors"
	"slices"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/testutil"
)

const treasuryFoldSlug = "_a_treasury_is_the_address_its_binding_names."

// A rollback gives each custody root its treasury's address back, one whose node never answered (so no binding) too, and
// an upgrade after it keeps both.
func TestTheTreasuryFoldKeepsEveryRootBothWays(t *testing.T) {
	t.Parallel()
	const bound, unbound = "TTreasuryFoldBound000000000000001", "TTreasuryFoldUnbound0000000000001"
	f := seedBalanceFixture(t, "tron", "2b6653dc", bound)
	network, meta := uuid.New(), uuid.New()
	mustExec(t, f.db, `INSERT INTO blockchains (id, chain_id, name, symbol, network)
		SELECT ?, chain_id, name, symbol, ? FROM blockchains WHERE id = ?`, network, network.String()[:8], f.blockchainID)
	mustExec(t, f.db, `INSERT INTO wallet_meta (id, blockchain_id) VALUES (?, ?)`, meta, network)
	mustExec(t, f.db, `INSERT INTO wallets (id, address, meta_id, "index", derivation_path)
		VALUES (gen_random_uuid(), ?, ?, 0, 'm/0')`, unbound, meta)
	require := func(tx *gorm.DB, step, query string) {
		t.Helper()
		var treasuries []string
		if err := tx.Raw(query).Scan(&treasuries).Error; err != nil || !slices.Equal(treasuries, []string{bound, unbound}) {
			t.Errorf("%s the roots hold %q (%v)", step, treasuries, err)
		}
	}
	up, version := migrationFileBySlug(t, treasuryFoldSlug, "up")
	err := f.db.Transaction(func(tx *gorm.DB) error {
		mustExec(t, tx, evidenceGuard.ReplaceAllString(testutil.ConcatenatedDownMigrationsFrom(t, uint64(version)), ""))
		require(tx, "rolled back", `SELECT main_wallet FROM wallet_meta ORDER BY 1`)
		mustExec(t, tx, migrationBody(t, up))
		require(tx, "upgraded again", `SELECT main.address FROM wallet_meta AS root
			  JOIN wallets AS main ON main.meta_id = root.id AND main."index" = 0 ORDER BY 1`)
		return errRolledBack
	})
	if !errors.Is(err, errRolledBack) {
		t.Fatalf("the round trip: %v", err)
	}
}
