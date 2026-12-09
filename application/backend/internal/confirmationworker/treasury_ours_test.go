package confirmationworker

import (
	"context"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/tronoutbound"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

// A payout's treasury movement is the withdrawal's to post; the branch posting it too would debit it twice.
func TestAPayoutIsNeverPostedByTheTreasuryBranch(t *testing.T) {
	t.Parallel()
	t.Run("before settlement, by its signed intent", func(t *testing.T) {
		fixture := broadcastTronWithdrawal(t)
		openTreasuryOnPayoutNetwork(t, fixture)
		assertThePayoutIsNotTheBranchs(t, fixture)
	})

	t.Run("after settlement with its hash spelled differently, by the withdrawal's link", func(t *testing.T) {
		fixture := seedSettledTronWithdrawal(t)
		testutil.WithTriggersDisabled(t, fixture.db, "chain_transactions", func(tx *gorm.DB) {
			if err := tx.Exec(`UPDATE chain_transactions SET tx_hash = upper(tx_hash) WHERE id = ?`,
				fixture.transactionID).Error; err != nil {
				t.Fatalf("respell the payout's hash: %v", err)
			}
		})
		openTreasuryOnPayoutNetwork(t, fixture)
		assertThePayoutIsNotTheBranchs(t, fixture)
	})
}

// seedSettledTronWithdrawal without the settlement: the chain has it, the withdrawal has no link yet.
func broadcastTronWithdrawal(t *testing.T) tronReorgFixture {
	t.Helper()
	fixture := seedTronNetwork(t)
	execution, err := fixture.store.Claim(context.Background(), "tron-worker",
		[]uuid.UUID{fixture.blockchainID}, time.Minute)
	if err != nil || execution == nil {
		t.Fatalf("claim the Tron withdrawal: %v", err)
	}
	prepared, err := fixture.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, fixture.signer, tronSigningRequest(time.Minute))
	if err != nil {
		t.Fatalf("sign the Tron withdrawal: %v", err)
	}
	if _, err := fixture.store.Broadcast(context.Background(), prepared,
		func(context.Context, []byte) (tronoutbound.SendOutcome, string, error) {
			return tronoutbound.SendAccepted, "node-1", nil
		}); err != nil {
		t.Fatalf("broadcast the Tron withdrawal: %v", err)
	}
	fixture.txHash = prepared.TxHash
	fixture.transactionID = observeTronInclusion(t, fixture, prepared.TxHash, 420_000)
	return fixture
}

// The signer's address is the treasury, walked and complete; the payout's principal lands beside its fee.
func openTreasuryOnPayoutNetwork(t *testing.T, fixture tronReorgFixture) {
	t.Helper()
	metaID, walletID := uuid.New(), uuid.New()
	testutil.SeedCustodyRoot(t, fixture.db, metaID, fixture.blockchainID, fixture.signer.Address())
	mustExec(t, fixture.db, `
		INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path, created_at, updated_at)
		VALUES (?, ?, ?, 0, 'm/44h/195h/0h/0/0', now(), now())`, walletID, fixture.signer.Address(), metaID)
	var payout struct {
		BlockID     uuid.UUID `gorm:"column:inclusion_block_id"`
		BlockHash   string    `gorm:"column:inclusion_block_hash"`
		Destination string    `gorm:"column:destination_address"`
	}
	if err := fixture.db.Raw(`
		SELECT transaction.inclusion_block_id, transaction.inclusion_block_hash, withdrawal.destination_address
		  FROM chain_transactions transaction, withdrawals withdrawal
		 WHERE transaction.id = ? AND withdrawal.id = ?`, fixture.transactionID, fixture.withdrawalID).
		Scan(&payout).Error; err != nil {
		t.Fatal(err)
	}
	eventID := uuid.New()
	mustExec(t, fixture.db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id,
			event_key, tx_id, event_kind, source, status, finality, allowlist_revision, event_time
		) VALUES (?, ?, ?, 42, ?, ?, ?, ?, 'tron_native_transfer', 'node', 'canonical', 'finalized', 1, now())`,
		eventID, fixture.blockchainID, payout.BlockID, payout.BlockHash, fixture.transactionID,
		"tron:"+fixture.txHash+":transfer", fixture.txHash)
	mustExec(t, fixture.db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address, amount, raw_amount, kind
		) VALUES (?, ?, ?, 'from', 0, ?, ?, -2.5, '-2500000', 'balance_delta'),
		         (?, ?, ?, 'to', 1, ?, ?, 2.5, '2500000', 'balance_delta')`,
		uuid.New(), fixture.blockchainID, eventID, fixture.assetID, fixture.signer.Address(),
		uuid.New(), fixture.blockchainID, eventID, fixture.assetID, payout.Destination)
	completeTreasuryWalk(t, fixture.db, metaID, walletID, fixture.blockchainID, 1, 1, fixture.assetID)
}

func assertThePayoutIsNotTheBranchs(t *testing.T, fixture tronReorgFixture) {
	t.Helper()
	processor, err := NewProcessor(fixture.db, "treasury-payout-test")
	if err != nil {
		t.Fatal(err)
	}
	result, err := Drain(t.Context(), processor, fixture.blockchainID, "live:tron:canonical:v1", 20)
	if err != nil || result.Disposition != DrainCaughtUp {
		t.Fatalf("drain = %+v, %v", result, err)
	}
	var opened int64
	if err := fixture.db.Raw(`SELECT count(*) FROM treasury_funding_gates WHERE blockchain_id = ?`,
		fixture.blockchainID).Scan(&opened).Error; err != nil {
		t.Fatal(err)
	}
	if opened != 1 {
		t.Fatalf("gates = %d, want the native gate open", opened)
	}
	// Confirmed after the gate opened, as on a live network: the branch's own read and incident insert.
	if err := fixture.db.Transaction(func(tx *gorm.DB) error {
		touched, err := treasuryMayPost(tx, fixture.transactionID)
		if err != nil {
			return err
		}
		if !touched {
			t.Fatal("the guard skipped the payout, so nothing below tests the exclusion")
		}
		outside, err := treasuryEffects(tx, fixture.transactionID)
		if err != nil {
			return err
		}
		if len(outside) != 0 {
			t.Errorf("the branch selected %d of the payout's effects, want none", len(outside))
		}
		return raiseTreasuryIncidents(tx, fixture.transactionID)
	}); err != nil {
		t.Fatalf("read the payout through the branch: %v", err)
	}

	var branchPostings, incidents int64
	if err := fixture.db.Raw(`
		SELECT count(*) FROM ledger_postings posting
		  JOIN chain_effects effect ON effect.id = posting.chain_effect_id
		  JOIN chain_events event ON event.id = effect.event_id
		 WHERE event.chain_transaction_id = ?`, fixture.transactionID).Scan(&branchPostings).Error; err != nil {
		t.Fatal(err)
	}
	if err := fixture.db.Raw(`SELECT count(*) FROM treasury_incidents`).Scan(&incidents).Error; err != nil {
		t.Fatal(err)
	}
	if branchPostings != 0 || incidents != 0 {
		t.Fatalf("the payout's chain effects posted %d times and raised %d incidents, want neither", branchPostings,
			incidents)
	}
	var balance decimal.Decimal
	if err := fixture.db.Raw(`
		SELECT sum(CASE direction WHEN 'credit' THEN amount ELSE -amount END)
		  FROM ledger_postings WHERE chain_asset_id = ?`, fixture.assetID).Row().Scan(&balance); err != nil {
		t.Fatal(err)
	}
	var settled int64
	if err := fixture.db.Raw(`
		SELECT count(*) FROM ledger_postings WHERE withdrawal_id = ?`, fixture.withdrawalID).
		Scan(&settled).Error; err != nil {
		t.Fatal(err)
	}
	// 1000 seeded, less the payout's 2.5 and 0.42 fee once settled.
	want := decimal.RequireFromString("1000")
	if settled > 0 {
		want = decimal.RequireFromString("997.08")
	}
	if !balance.Equal(want) {
		t.Fatalf("balance = %s, want %s", balance, want)
	}
}
