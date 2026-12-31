package treasurycustody

import (
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"gorm.io/gorm"
)

// A session that made its plans while the install held a few wallets still reads a new address by its key once other
// sessions have issued thousands: the recount joined from the wallets of the network, and read them all for each
// address until wallets was analyzed.
func TestAnOldSessionReadsOneWalletForAnAddressIssuedOnAGrownInstall(t *testing.T) {
	n := seedTotalsNetwork(t, "tron", "TGrownSessionTreasury00000000001", []string{"TGrownSessionDeposit000000000001"},
		"TGrownSessionStranger00000000001", 1456)
	const issued = `
		INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path)
		SELECT gen_random_uuid(), 'TGrownSession' || i, ?, i, 'm/0/' || i FROM generate_series(?::int, ?::int) AS i`
	testutil.MustExec(t, n.db, `ANALYZE`)
	if err := n.db.Connection(func(old *gorm.DB) error {
		// A statement's plan is kept from its sixth run on.
		for index := range 7 {
			testutil.MustExec(t, old, issued, n.meta, 100+index, 100+index)
		}
		testutil.WithPostgresRole(t, n.db, testutil.PostgresRuntimeRole, func(other *gorm.DB) {
			testutil.MustExec(t, other, issued, n.meta, 1000, 2999)
		})
		// As an ANALYZE of any table the recount reads does: the plan is made again, on the wallets' old statistics.
		testutil.MustExec(t, old, `DISCARD PLANS`)
		return old.Transaction(func(tx *gorm.DB) error {
			before := testutil.RowsRead(t, tx, "wallets")
			testutil.MustExec(t, tx, issued, n.meta, 107, 107)
			if read := testutil.RowsRead(t, tx, "wallets") - before; read > 20 {
				t.Errorf("one address issued among 2,000 read %d wallets and index entries, want its own alone", read)
			}
			return nil
		})
	}); err != nil {
		t.Fatal(err)
	}
}
