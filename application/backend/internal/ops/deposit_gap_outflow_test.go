package ops

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	"fiatless/internal/depositrecon"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

type consoleOutflow struct {
	CreditID     *string    `gorm:"column:credit_id"`
	CreditTxHash *string    `gorm:"column:credit_tx_hash"`
	TxHash       *string    `gorm:"column:tx_hash"`
	Block        *string    `gorm:"column:block"`
	BlockTime    *time.Time `gorm:"column:block_time"`
}

// The console's outflow read (api/depositGaps.ts OUTFLOW_SQL), run as the console's own role.
func (f *gapFixture) consoleOutflow(t *testing.T, gap uuid.UUID) []consoleOutflow {
	t.Helper()
	source, err := os.ReadFile(filepath.Join("..", "..", "..", "frontend", "admin-app", "api", "depositGaps.ts"))
	if err != nil {
		t.Fatal(err)
	}
	found := regexp.MustCompile("(?s)export const OUTFLOW_SQL = `(.*?)`;").FindSubmatch(source)
	if found == nil {
		t.Fatal("api/depositGaps.ts holds no OUTFLOW_SQL")
	}
	var rows []consoleOutflow
	testutil.WithPostgresRole(t, f.db, testutil.PostgresAdminRole, func(console *gorm.DB) {
		if err := console.Raw(regexp.MustCompile(`\$1`).ReplaceAllString(string(found[1]), "?"), gap).
			Scan(&rows).Error; err != nil {
			t.Fatalf("the console's outflow read as fiatless_admin: %v", err)
		}
	})
	return rows
}

// The seeded gap closed, and an alarm read at block 5 where the ledger counts 4 and the chain holds 1.
func (f *gapFixture) alarmAbove(t *testing.T) uuid.UUID {
	t.Helper()
	testutil.MustExec(t, f.db, `UPDATE deposit_gap_incidents SET status = 'resolved', closed_at = clock_timestamp()
		WHERE id = ?`, f.incident)
	return f.openGap(t, "ledger_above_chain", "1", "4")
}

// A confirmed spend of amount at the customer's address in the block at position, its effect naming the wallet or no
// wallet, in the native asset or another; returns its hash.
func (f *gapFixture) spendAt(t *testing.T, position int64, amount string, named bool, asset uuid.UUID) string {
	t.Helper()
	f.confirmedDeposit(t, position, amount)
	var spend struct {
		Hash   string    `gorm:"column:tx_hash"`
		Effect uuid.UUID `gorm:"column:id"`
	}
	if err := f.db.Raw(`
		SELECT payment.tx_hash, effect.id FROM chain_effects AS effect
		  JOIN chain_events AS event ON event.id = effect.event_id
		  JOIN chain_transactions AS payment ON payment.id = event.chain_transaction_id
		 WHERE event.block_position = ? AND effect.amount = ?::numeric AND effect.chain_asset_id = ?
		 ORDER BY payment.created_at DESC, payment.id LIMIT 1`, position, amount, f.native).Scan(&spend).Error; err != nil ||
		spend.Hash == "" {
		t.Fatalf("find the spend at block %d: %v", position, err)
	}
	// The fixture's address requests no asset, so nothing names its effects unless this does.
	testutil.WithTriggersDisabled(t, f.db, "chain_effects", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `UPDATE chain_effects SET chain_asset_id = ?, wallet_id = CASE WHEN ? THEN ?::uuid END
			WHERE id = ?`, asset, named, f.deposit, spend.Effect)
	})
	return spend.Hash
}

// The credit door's own pick of a spend the ledger never debited, for the same alarm.
func (f *gapFixture) uncountedSpend(t *testing.T, alarm uuid.UUID) *string {
	t.Helper()
	var now struct {
		UncountedSpend *string `gorm:"column:uncounted_spend"`
	}
	if err := f.db.Raw(depositrecon.LedgerAtGapSQL, alarm).Scan(&now).Error; err != nil {
		t.Fatal(err)
	}
	return now.UncountedSpend
}

// Where the ledger counts more, the console names what moved the money as the runbook ranks it: the credit a decoder
// recorded again, else the newest spend at the address up to the alarm's block that no wallet names, as the credit
// door finds it; another asset's spend, a later one and a spend the ledger debited are not it. No address is read.
func TestTheConsoleNamesWhatMovedTheMoneyWhereTheLedgerCountsMore(t *testing.T) {
	t.Run("a credit a decoder recorded again", func(t *testing.T) {
		f := seedDepositGap(t)
		alarm := f.creditDecodedAgain(t)
		rows := f.consoleOutflow(t, alarm)
		if len(rows) != 1 || rows[0].CreditID == nil || *rows[0].CreditID != f.incident.String() ||
			rows[0].CreditTxHash != nil || rows[0].TxHash != nil {
			t.Fatalf("outflow = %+v, want the credit %s, which named no transaction", rows, f.incident)
		}
		// A credit of another amount is no double count.
		testutil.MustExec(t, f.db, `UPDATE deposit_gap_incidents SET chain_balance = 9, delta = -2 WHERE id = ?`, alarm)
		if rows := f.consoleOutflow(t, alarm); len(rows) != 1 || rows[0].CreditID != nil {
			t.Fatalf("outflow of a gap of 2 beside a credit of 3 = %+v, want no credit", rows)
		}
	})
	t.Run("a spend no wallet names", func(t *testing.T) {
		f := seedDepositGap(t)
		alarm := f.alarmAbove(t)
		hash := f.spendAt(t, 4, "-2", false, f.native)
		rows := f.consoleOutflow(t, alarm)
		door := f.uncountedSpend(t, alarm)
		if len(rows) != 1 || rows[0].TxHash == nil || *rows[0].TxHash != hash || rows[0].Block == nil ||
			*rows[0].Block != "4" || rows[0].BlockTime == nil || rows[0].CreditID != nil {
			t.Fatalf("outflow = %+v, want %s at block 4 with its time", rows, hash)
		}
		if door == nil || *door != hash {
			t.Fatalf("the credit door's uncounted spend = %v, the console's %s: they must agree", door, hash)
		}
	})
	t.Run("the newest of two such spends", func(t *testing.T) {
		f := seedDepositGap(t)
		alarm := f.alarmAbove(t)
		f.spendAt(t, 4, "-1", false, f.native)
		newest := f.spendAt(t, 5, "-2", false, f.native)
		if rows := f.consoleOutflow(t, alarm); len(rows) != 1 || rows[0].TxHash == nil || *rows[0].TxHash != newest {
			t.Fatalf("outflow = %+v, want the newest spend %s", rows, newest)
		}
	})
	for name, spend := range map[string]func(*testing.T, *gapFixture){
		"a spend the ledger debited": func(t *testing.T, f *gapFixture) { f.spendAt(t, 4, "-2", true, f.native) },
		"a sweep's spend": func(t *testing.T, f *gapFixture) {
			hash := f.spendAt(t, 4, "-2", false, f.native)
			// The writers' guards need a whole sweep; this asks only whether a visible linked leg is the ledger's.
			testutil.MustExec(t, f.db, `ALTER TABLE evm_sweep_transaction_links
				DROP CONSTRAINT fk_evm_sweep_transaction_links_execution,
				DROP CONSTRAINT fk_evm_sweep_transaction_links_intent,
				DISABLE TRIGGER evm_sweep_transaction_links_insert_guard`)
			testutil.MustExec(t, f.db, `
				INSERT INTO evm_sweep_transaction_links (id, evm_sweep_leg_execution_id, signed_transaction_intent_id,
					chain_transaction_id, blockchain_id, tx_hash, source_address, destination_address, linked_by, linked_at,
					created_at)
				SELECT gen_random_uuid(), gen_random_uuid(), gen_random_uuid(), id, blockchain_id, tx_hash,
				       lower('0x2D23690a2960674D90E421DC123ed6FF022d5102'),
				       lower('0xdb3D8F08b815FA39900935C33A337Ac6BfbbcAbA'), 'gap outflow test', now(), now()
				  FROM chain_transactions WHERE tx_hash = ?`, hash)
			testutil.MustExec(t, f.db, `
				INSERT INTO project_chain_transaction_roles (chain_transaction_id, blockchain_id, role, created_at)
				SELECT id, blockchain_id, 'sweep', now() FROM chain_transactions WHERE tx_hash = ?`, hash)
		},
		"another asset's spend": func(t *testing.T, f *gapFixture) {
			coin, token := uuid.New(), uuid.New()
			testutil.MustExec(t, f.db, `INSERT INTO coins (id, code, name, symbol, is_active)
				VALUES (?, ?, 'Gap Token', 'GTK', true)`, coin, "gtk-"+f.network.String()[:8])
			testutil.MustExec(t, f.db, `
				INSERT INTO chain_assets (
					id, blockchain_id, asset_key, standard, amount_model, decimals, identity, registered_revision, coin_id
				) VALUES (?, ?, 'evm_erc20:0xaa8e23fb1079ea71e0a56f48a2aa51851d8433d0', 'evm_erc20', 'atomic_integer', 6,
				          '{"contract_address":"0xaa8e23fb1079ea71e0a56f48a2aa51851d8433d0"}', 1, ?)`, token, f.network, coin)
			f.spendAt(t, 4, "-2", false, token)
		},
		"a spend after the alarm's block": func(t *testing.T, f *gapFixture) {
			testutil.MustExec(t, f.db, `
				INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status, finality)
				VALUES (?, ?, 6, ?, ?, now(), 'canonical', 'finalized')`, uuid.New(), f.network, gapBlockHash(6),
				gapBlockHash(5))
			f.spendAt(t, 6, "-2", false, f.native)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := seedDepositGap(t)
			alarm := f.alarmAbove(t)
			spend(t, f)
			if rows := f.consoleOutflow(t, alarm); len(rows) != 1 || rows[0].TxHash != nil || rows[0].CreditID != nil {
				t.Fatalf("outflow = %+v, want nothing named", rows)
			}
			if door := f.uncountedSpend(t, alarm); door != nil {
				t.Fatalf("the credit door names %s, the console nothing: they must agree", *door)
			}
		})
	}
	t.Run("a gap where the chain holds more", func(t *testing.T) {
		f := seedDepositGap(t)
		if rows := f.consoleOutflow(t, f.incident); len(rows) != 0 {
			t.Fatalf("outflow of a deposit gap = %+v, want no row", rows)
		}
	})
}
