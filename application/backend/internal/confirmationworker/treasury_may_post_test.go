package confirmationworker

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Every confirmation asks whether its transaction touches an open treasury. The answer reads that transaction alone,
// however long the network's history and whatever the statistics say of it.
func TestAskingWhetherATransactionTouchesTheTreasuryReadsThatTransactionAlone(t *testing.T) {
	const earlier = 500
	for name, prepare := range map[string]func(*testing.T, *gorm.DB){
		"never analyzed":           func(*testing.T, *gorm.DB) {},
		"analyzed before the dust": keepStatistics,
	} {
		t.Run(name, func(t *testing.T) {
			f := seedEVMCustomers(t)
			f.liveBlock(t, "0x"+strings.Repeat("0b", 32), "canonical")
			prepare(t, f.db)
			earlierDust(t, f, f.treasury, earlier)
			var paid uuid.UUID
			if err := f.db.Raw(`SELECT id FROM chain_transactions WHERE tx_hash LIKE '0xfeed%' ORDER BY id LIMIT 1`).
				Row().Scan(&paid); err != nil {
				t.Fatal(err)
			}
			ask := func(paid uuid.UUID, want bool) {
				t.Helper()
				read := rowsRead(t, f.db, func(tx *gorm.DB) error {
					touched, err := treasuryMayPost(tx, paid)
					if err == nil && touched != want {
						t.Errorf("touches an open treasury = %t, want %t", touched, want)
					}
					return err
				}, "chain_events", "chain_effects")
				// Two events and three effects at most, each an index entry and a row.
				if read > 10 {
					t.Errorf("one of %d transactions read %d event and effect rows, want its own 10 at most", earlier, read)
				}
			}
			ask(paid, false)
			mustExec(t, f.db, `INSERT INTO treasury_funding_gates (blockchain_id, chain_asset_id, opened_position)
				VALUES (?, ?, 1)`, f.blockchainID, f.native)
			ask(paid, true)
			ask(writeAsScanner(t, f.db, f.blockchainID, f.transferAt(t, "d3", 101, "0x"+strings.Repeat("e1", 32),
				f.stranger, f.customerA, "21000000000000"), f.addressMode()), false)
		})
	}
}
