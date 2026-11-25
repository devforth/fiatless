package repositories_test

import (
	"context"
	"errors"
	"math/big"
	"reflect"
	"strings"
	"testing"
	"time"

	chainevm "fiatless/internal/chainsync/evm"
	"fiatless/internal/confirmationworker"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	parityDepositAtomic     = "2000000000000000000" // 2
	parityStrangerFeeAtomic = "17000000000000"      // 0.000017
	parityWithdrawalAtomic  = "250000000000000000"  // 0.25
	parityWithdrawalAmount  = "0.25"
)

// Fees are added back from the ledger's own postings: if amounts ever counted one, it would count twice.
func TestExternalAPITransactionPageAmountsReconcileWithProjectBalances(t *testing.T) {
	t.Parallel()
	fixture, prepared := seedBroadcastSweep(t)
	db := fixture.db
	networkID := fixture.asset.BlockchainID
	assetID := fixture.asset.NativeAssetID
	store := newExternalStore(t, db, networkID)

	// The fixture funds the account outside any transaction, so reconcile the change, not the balance.
	before := parityConfirmedBalance(t, store, networkID, assetID)

	// Withdrawal first: its gates need the current revision and checkpoint, which the sweep evidence moves.
	withdrawal := createOutboundWithdrawal(
		t, db, fixture.asset, assetID, parityWithdrawalAmount)
	withdrawalHold := holdParityWithdrawalPrincipal(t, db, fixture.account, withdrawal)

	depositBlock := finishNativeSweepRound(t, fixture, prepared)

	depositHash := "0x" + strings.Repeat("d1", 32)
	writeSweepCanonicalNativeTransfer(t, sweepCanonicalTransfer{
		db: db, asset: fixture.asset, block: depositBlock, txHash: depositHash,
		sender:          "0x" + strings.Repeat("ee", 20),
		recipient:       strings.ToLower(*fixture.wallet.Address),
		principalAtomic: parityDepositAtomic, feeAtomic: parityStrangerFeeAtomic,
	})

	withdrawalBlock := advanceNativeFreshnessReference(t, fixture.nativeObservationFixture, 2)
	withdrawalHash := "0x" + strings.Repeat("d2", 32)
	writeSweepCanonicalNativeTransfer(t, sweepCanonicalTransfer{
		db: db, asset: fixture.asset, block: withdrawalBlock, txHash: withdrawalHash,
		sender:          sweepTreasuryAddress,
		recipient:       strings.ToLower(withdrawal.DestinationAddress),
		principalAtomic: parityWithdrawalAtomic, feeAtomic: parityStrangerFeeAtomic,
	})

	advanceNativeFreshnessReference(t, fixture.nativeObservationFixture, 3)
	drainConfirmations(t, db, networkID, "amounts-parity-confirmations")

	withdrawalTx := parityTransactionID(t, db, networkID, withdrawalHash)
	seedTransactionRole(t, db, networkID, withdrawalTx, "withdrawal")
	settleParityWithdrawal(
		t, db, fixture.account, withdrawal, withdrawalHold, withdrawalTx, withdrawalHash)

	page, err := store.ListTransactions(
		t.Context(), repositories.TransactionListQuery{Limit: 50},
	)
	if err != nil {
		t.Fatalf("list the reconciliation page: %v", err)
	}
	if len(page) != 3 {
		t.Fatalf("the page holds %d transactions, want the deposit, the sweep and "+
			"the withdrawal", len(page))
	}
	perTransaction := make(map[uuid.UUID]string, len(page))
	pageTotal := new(big.Rat)
	for _, record := range page {
		for _, amount := range record.Amounts {
			if amount.ChainAssetID != assetID {
				t.Fatalf("transaction %s reported asset %s, want the native %s",
					record.ID, amount.ChainAssetID, assetID)
			}
			perTransaction[record.ID] = amount.Amount.String()
			pageTotal.Add(pageTotal, parityRat(t, amount.Amount.String()))
		}
	}

	after := parityConfirmedBalance(t, store, networkID, assetID)
	movement := new(big.Rat).Sub(after, before)
	want := new(big.Rat).Add(movement, parityNetworkFeePostings(t, db, assetID))
	if pageTotal.Cmp(want) != 0 {
		t.Fatalf(
			"page total = %s, but the balance moved %s and the ledger posted "+
				"network fees the column excludes, so the page must total %s",
			pageTotal.RatString(), movement.RatString(), want.RatString(),
		)
	}

	sweepTx := parityTransactionID(t, db, networkID, prepared.TxHash)
	depositTx := parityTransactionID(t, db, networkID, depositHash)
	if got := perTransaction[sweepTx]; got != "0" {
		t.Fatalf("the sweep reported %q, want exactly \"0\" — "+
			"the treasury credit and the excluded fee are what make it zero", got)
	}
	if got := perTransaction[depositTx]; got != "2" {
		t.Fatalf("the deposit reported %q, want \"2\"", got)
	}
	if got := perTransaction[withdrawalTx]; got != "-0.25" {
		t.Fatalf("the withdrawal reported %q, want \"-0.25\"", got)
	}

	// The sweep empties the customer address but pays no customer.
	customer := customerWallet(t, db, *fixture.wallet.WalletID, assetID, "2")
	for transactionID, want := range map[uuid.UUID][]namedWallet{depositTx: {customer}, sweepTx: nil} {
		assertTransactionWallets(t, db, transactionID, want...)
		if events := transactionEventWallets(t, db, transactionID, "transaction.confirmed"); len(events) != 1 ||
			!reflect.DeepEqual(events[0], want) {
			t.Fatalf("transaction.confirmed wallets = %+v, want %+v", events, want)
		}
	}
	assertTransactionWallets(t, db, withdrawalTx)
}

// The treasury's gas top-up pays the customer address but no customer, whichever side of confirmation the sweep
// links it.
func TestAGasTopUpNamesNoCustomer(t *testing.T) {
	t.Parallel()
	for name, linkFirst := range map[string]bool{"linked after confirmation": false, "linked before": true} {
		t.Run(name, func(t *testing.T) {
			fixture := newTwoLegSigningFixture(t)
			contract := erc20SweepTokenContract(t, fixture)
			revision := publishSweepERC20AllowlistRevision(t, fixture, contract)
			legs := erc20SweepPlanLegs(t, fixture)
			customerAddress := strings.ToLower(*fixture.wallet.Address)
			createOutboundAccount(t, fixture.db, fixture.asset, fixture.asset.TokenAssetID)

			topUp := broadcastNextSweepLeg(t, fixture, "gas_top_up")
			writeSweepCanonicalEVMTransaction(t, fixture, fixture.block, revision, contract, chainevm.Observation{
				TxHash: topUp.TxHash, BlockHash: *fixture.block.BlockHash,
				BlockNumber: uint64(fixture.block.Position), TransactionIndex: 0,
				From: sweepTreasuryAddress, To: &customerAddress,
				ValueAtomic: legs[0].ValueAtomic.Coefficient().String(),
				FeeAtomic:   erc20SweepTopUpFeeAtomic, Input: "0x", Succeeded: true,
			})
			if linkFirst {
				linked, err := fixture.store.SettleNextCanonicalSweep(
					t.Context(), "top-up-link", []uuid.UUID{fixture.asset.BlockchainID})
				if err != nil || !linked.Linked {
					t.Fatalf("link the detected top-up: %+v (err %v)", linked, err)
				}
			}
			settleSweepLeg(t, fixture, "gas top-up", fixture.block.Position)
			transactionID := parityTransactionID(t, fixture.db, fixture.asset.BlockchainID, topUp.TxHash)

			var received bool
			if err := fixture.db.Raw(`
				SELECT COALESCE(sum(effect.amount), 0) > 0 FROM chain_effects AS effect
				  JOIN chain_events AS event ON event.id = effect.event_id
				 WHERE event.chain_transaction_id = ? AND effect.wallet_id = ? AND effect.kind <> 'fee'`,
				transactionID, *fixture.wallet.WalletID).Scan(&received).Error; err != nil || !received {
				t.Fatalf("the top-up credited the customer address: %t (err %v), want a positive amount", received, err)
			}
			if events := transactionEventWallets(t, fixture.db, transactionID, "transaction.confirmed"); len(events) != 1 ||
				events[0] != nil {
				t.Fatalf("transaction.confirmed wallets = %+v, want one event naming no customer", events)
			}
			assertTransactionWallets(t, fixture.db, transactionID)
		})
	}
}

// The filter is <> 'fee', not = 'balance_delta': Bitcoin has other kinds an allowlist would drop.
func TestExternalAPIFeeEffectOnADepositWalletIsNotMovement(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	store := newExternalStore(t, db, fixture.BlockchainID)
	policyID, policyVersion := seedAmountsConfirmationPolicy(t, db, fixture.BlockchainID)
	walletID := seedActiveDepositWallet(
		t, db, fixture.BlockchainID, "0x2222222222222222222222222222222222222222")

	transactionID := seedAmountsTransaction(
		t, db, fixture.BlockchainID, policyID, policyVersion, "0xfeekind")
	seedTransactionRole(t, db, fixture.BlockchainID, transactionID, "deposit")
	seedAmountsEffect(t, db, fixture.BlockchainID, transactionID, walletID,
		fixture.TokenAssetID, "fee-transfer", "40")
	seedAmountsEffectOfKind(t, db, fixture.BlockchainID, transactionID, walletID,
		fixture.TokenAssetID, "fee-charge", "-3", models.ChainEffectKindFee)

	record, err := store.GetTransaction(t.Context(), transactionID)
	if err != nil {
		t.Fatalf("get transaction: %v", err)
	}
	if len(record.Amounts) != 1 || record.Amounts[0].Amount.String() != "40" {
		t.Fatalf("amounts = %#v, want a single 40 credit — the fee effect on the "+
			"project's own wallet is reported as `fee`, never as movement",
			record.Amounts)
	}
}

// Tests run as the schema owner, so only this catches a table the runtime role cannot SELECT.
func TestExternalAPIAmountsTablesAreReadableByTheRuntimeRole(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	for _, table := range []string{
		"chain_effects", "chain_events", "deposit_wallets", "withdrawals",
		"chain_transactions",
		"evm_sweep_transaction_links", "bitcoin_sweep_transaction_links",
	} {
		var readable bool
		if err := db.Raw(
			`SELECT has_table_privilege('fiatless_runtime', ?, 'SELECT')`, table,
		).Scan(&readable).Error; err != nil {
			t.Fatalf("ask the catalog about %s: %v", table, err)
		}
		if !readable {
			t.Errorf("fiatless_runtime cannot SELECT %s, which the transaction "+
				"amounts query joins", table)
		}
	}
}

func drainConfirmations(t *testing.T, db *gorm.DB, networkID uuid.UUID, worker string) {
	t.Helper()
	processor, err := confirmationworker.NewProcessor(db, worker)
	if err != nil {
		t.Fatalf("construct confirmation processor: %v", err)
	}
	for range 8 {
		err := processor.ProcessNext(context.Background(), networkID, confirmationTestStream)
		if errors.Is(err, confirmationworker.ErrNoTransaction) {
			return
		}
		if err != nil {
			t.Fatalf("confirm the reconciliation page: %v", err)
		}
	}
	t.Fatal("confirmation worker never ran out of work")
}

func holdParityWithdrawalPrincipal(
	t *testing.T,
	db *gorm.DB,
	account models.ProjectAssetAccount,
	withdrawal models.Withdrawal,
) WithdrawalReservation {
	t.Helper()
	fence := claimOutboundWithdrawal(t, db, withdrawal.ID, "amounts-parity-fixture")
	reservation := newOutboundReservation(
		account, withdrawal, models.WithdrawalReservationPurposePrincipal,
		withdrawal.Amount.String(), fence, "amounts-parity-fixture",
	)
	if err := db.Omit(clause.Associations).Create(&reservation).Error; err != nil {
		t.Fatalf("hold the parity withdrawal principal: %v", err)
	}
	return reservation
}

// Hand-written settlement with no network-fee reservation; drive evmoutbound's lane if one is needed.
func settleParityWithdrawal(
	t *testing.T,
	db *gorm.DB,
	account models.ProjectAssetAccount,
	withdrawal models.Withdrawal,
	reservation WithdrawalReservation,
	transactionID uuid.UUID,
	txHash string,
) {
	t.Helper()
	now := time.Now().UTC()
	if err := db.Exec(`
		UPDATE withdrawals
		   SET status = 'broadcast', tx_hash = ?, broadcast_at = ?,
		       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
		       updated_at = ?
		 WHERE id = ?
	`, txHash, now, now, withdrawal.ID).Error; err != nil {
		t.Fatalf("broadcast the parity withdrawal: %v", err)
	}
	if err := db.Exec(`
		UPDATE withdrawals
		   SET status = 'confirmed', chain_transaction_id = ?, completed_at = ?,
		       updated_at = ?
		 WHERE id = ?
	`, transactionID, now, now, withdrawal.ID).Error; err != nil {
		t.Fatalf("bind the parity withdrawal to its chain transaction: %v", err)
	}
	if err := db.Transaction(func(tx *gorm.DB) error {
		posting := newOutboundSettlementPosting(
			withdrawal, account,
			models.ProjectAssetPostingRolePrincipal, withdrawal.Amount,
		)
		if err := tx.Omit(clause.Associations).Create(&posting).Error; err != nil {
			return err
		}
		return tx.Model(&WithdrawalReservation{}).
			Where("id = ?", reservation.ID).Updates(map[string]any{
			"status":                models.WithdrawalReservationStatusConsumed,
			"settlement_posting_id": posting.ID, "terminal_at": now, "updated_at": now,
		}).Error
	}); err != nil {
		t.Fatalf("post the parity withdrawal settlement debit: %v", err)
	}
}

func parityConfirmedBalance(
	t *testing.T,
	store *repositories.SQLExternalAPIStore,
	networkID, assetID uuid.UUID,
) *big.Rat {
	t.Helper()
	balances, err := store.GetProjectBalances(t.Context(), networkID)
	if err != nil {
		t.Fatalf("read project balances: %v", err)
	}
	for _, balance := range balances {
		if balance.ChainAssetID == assetID {
			return parityRat(t, balance.Confirmed.String())
		}
	}
	t.Fatalf("asset %s has no balance row in %#v", assetID, balances)
	return nil
}

func parityNetworkFeePostings(
	t *testing.T,
	db *gorm.DB,
	assetID uuid.UUID,
) *big.Rat {
	t.Helper()
	var total string
	if err := db.Raw(`
		SELECT COALESCE(SUM(
			CASE WHEN direction = 'credit' THEN amount ELSE -amount END
		), 0)::text
		  FROM project_asset_postings
		 WHERE chain_asset_id = ? AND role = 'network_fee'
	`, assetID).Scan(&total).Error; err != nil {
		t.Fatalf("sum the ledger's network fee postings: %v", err)
	}
	// Fee postings are debits (negative); negate so they can be added back.
	return new(big.Rat).Neg(parityRat(t, total))
}

func parityTransactionID(
	t *testing.T,
	db *gorm.DB,
	networkID uuid.UUID,
	txHash string,
) uuid.UUID {
	t.Helper()
	var row struct {
		ID uuid.UUID `gorm:"column:id"`
	}
	if err := db.Raw(
		`SELECT id FROM chain_transactions WHERE blockchain_id = ? AND tx_hash = ?`,
		networkID, txHash,
	).Scan(&row).Error; err != nil || row.ID == uuid.Nil {
		t.Fatalf("resolve canonical transaction %s: id=%s err=%v", txHash, row.ID, err)
	}
	return row.ID
}

func parityRat(t *testing.T, decimal string) *big.Rat {
	t.Helper()
	value, ok := new(big.Rat).SetString(decimal)
	if !ok {
		t.Fatalf("unparsable exact amount %q", decimal)
	}
	return value
}
