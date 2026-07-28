package repositories_test

import (
	"context"
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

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

// TestExternalAPITransactionPageAmountsReconcileWithProjectBalances is the
// reconciliation the whole `amounts` column exists for: a merchant adds up a
// page of /transactions and expects the answer /balances gives.
//
// The page is the realistic one — a deposit, a SWEEP of that deposit, and an
// ordinary treasury withdrawal — because the sweep is what used to break it. A
// sweep moves the project's money from its own deposit wallet into its own
// treasury: the deposit arm sees the debit, and the treasury owns no deposit
// wallet, so nothing saw the credit. The column reported a sweep as a total
// loss of its own principal while /balances (correctly) did not, and the two
// endpoints disagreed by the whole swept amount.
//
// Network fees are the one and only difference between the two numbers, by
// design: `amounts` excludes them and reports them per transaction as `fee`,
// while the ledger posts them. So they are added back explicitly, from the
// ledger's own fee postings rather than from a constant — if the column ever
// starts counting a fee effect as movement, this adds it a second time and the
// equality breaks.
//
// Everything on the chain side is real: canonical evidence through the
// production writer, the sweep's own settlement link, and the shared
// confirmation worker materialising the postings /balances reads.
func TestExternalAPITransactionPageAmountsReconcileWithProjectBalances(t *testing.T) {
	fixture, prepared := seedBroadcastSweep(t)
	db := fixture.db
	networkID := fixture.asset.BlockchainID
	assetID := fixture.asset.NativeAssetID
	projectID := outboundDefaultProjectID
	store := newExternalStore(t, db, networkID)

	// The account is funded by the fixture with an operator adjustment that
	// belongs to no transaction, so the reconciliation is against the CHANGE in
	// the balance, not its absolute value.
	before := parityConfirmedBalance(t, store, projectID, networkID, assetID)

	// 1. An ordinary treasury withdrawal. The intent is raised and its principal
	//    held first, because both are gated on the network's newest allowlist
	//    revision and on a healthy canonical checkpoint — and the sweep's
	//    evidence below publishes the next revision and moves the checkpoint.
	withdrawal := createOutboundWithdrawal(
		t, db, fixture.asset, assetID, parityWithdrawalAmount)
	withdrawalHold := holdParityWithdrawalPrincipal(t, db, fixture.account, withdrawal)

	// 2. The sweep. The deposit wallet pays the treasury and pays the gas, so
	//    this transaction carries a fee effect keyed on a wallet the project
	//    owns — the exact effect the column must not treat as movement.
	depositBlock := finishNativeSweepRound(t, fixture, prepared)

	// 3. A deposit into that same wallet. The stranger sending it pays the gas,
	//    so this transaction's fee belongs to nobody the project owns.
	depositHash := "0x" + strings.Repeat("d1", 32)
	writeSweepCanonicalNativeTransfer(t, sweepCanonicalTransfer{
		db: db, asset: fixture.asset, block: depositBlock, txHash: depositHash,
		sender:          "0x" + strings.Repeat("ee", 20),
		recipient:       strings.ToLower(*fixture.wallet.Address),
		principalAtomic: parityDepositAtomic, feeAtomic: parityStrangerFeeAtomic,
	})

	// The withdrawal's own evidence: the bound signer pays the destination. It
	// is the shape the settlement guard demands, so the ledger debit below is
	// admitted for the same reason production's is.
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

	// The page, exactly as a merchant reads it.
	page, err := store.ListTransactions(
		t.Context(), projectID, repositories.TransactionListQuery{Limit: 50},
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

	// The headline claim, asserted first: the page reconciles.
	after := parityConfirmedBalance(t, store, projectID, networkID, assetID)
	movement := new(big.Rat).Sub(after, before)
	want := new(big.Rat).Add(movement, parityNetworkFeePostings(t, db, projectID, assetID))
	if pageTotal.Cmp(want) != 0 {
		t.Fatalf(
			"page total = %s, but the balance moved %s and the ledger posted "+
				"network fees the column excludes, so the page must total %s",
			pageTotal.RatString(), movement.RatString(), want.RatString(),
		)
	}

	// And it reconciles for the right reasons, per transaction. The sweep reads
	// exactly zero, not minus its gas: an internal transfer between the
	// project's own addresses moved nothing for the project, and the fee effect
	// on the wallet that paid it is not movement.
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
}

// TestExternalAPIFeeEffectOnADepositWalletIsNotMovement isolates the second
// half of that rule with nothing else in the fixture. `chain_effects.kind`
// admits 'fee', the decoders key the fee effect on the payer's address, and
// canonical ingestion attaches wallet_id to it exactly as it does to a
// transfer — so a deposit wallet that pays gas has a fee effect the deposit arm
// would happily sum. The filter is `<> 'fee'` rather than `= 'balance_delta'`
// on purpose: Bitcoin carries kinds beyond balance_delta and an allowlist would
// drop them silently.
func TestExternalAPIFeeEffectOnADepositWalletIsNotMovement(t *testing.T) {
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

	record, err := store.GetTransaction(t.Context(), defaultExternalProjectID, transactionID)
	if err != nil {
		t.Fatalf("get transaction: %v", err)
	}
	if len(record.Amounts) != 1 || record.Amounts[0].Amount.String() != "40" {
		t.Fatalf("amounts = %#v, want a single 40 credit — the fee effect on the "+
			"project's own wallet is reported as `fee`, never as movement",
			record.Amounts)
	}
}

// TestExternalAPIAmountsTablesAreReadableByTheRuntimeRole guards the one way
// the new sweep arms fail in production and in no test: the migrations run as
// the schema owner, so every test reads these tables whatever the grants say.
// The API runs as fiatless_runtime, and a table it cannot SELECT turns the
// whole amounts query into a 500 on the first page a merchant loads.
func TestExternalAPIAmountsTablesAreReadableByTheRuntimeRole(t *testing.T) {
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

// holdParityWithdrawalPrincipal claims the withdrawal and places the durable
// principal hold, which is what the spend gate admits while the network's
// canonical checkpoint is healthy and on the newest allowlist revision.
func holdParityWithdrawalPrincipal(
	t *testing.T,
	db *gorm.DB,
	account models.ProjectAssetAccount,
	withdrawal models.Withdrawal,
) models.WithdrawalReservation {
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

// settleParityWithdrawal finishes that withdrawal the way production does:
// broadcast, bind the confirmed canonical transaction, then post the principal
// debit against the hold it consumes.
//
// None of it is free-form. The settlement guard refuses a posting whose amount,
// direction, project visibility, signer-bound sender or consumed reservation do
// not match, so this debit carries the same number the amounts column derives
// independently from the durable intent.
//
// ponytail: the alternative is driving evmoutbound's signing lane from a
// repositories test for one posting. Upgrade path if this fixture ever needs the
// network-fee reservation too.
func settleParityWithdrawal(
	t *testing.T,
	db *gorm.DB,
	account models.ProjectAssetAccount,
	withdrawal models.Withdrawal,
	reservation models.WithdrawalReservation,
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
		return tx.Model(&models.WithdrawalReservation{}).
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
	projectID, networkID, assetID uuid.UUID,
) *big.Rat {
	t.Helper()
	balances, err := store.GetProjectBalances(t.Context(), projectID, networkID)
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
	projectID, assetID uuid.UUID,
) *big.Rat {
	t.Helper()
	var total string
	if err := db.Raw(`
		SELECT COALESCE(SUM(
			CASE WHEN direction = 'credit' THEN amount ELSE -amount END
		), 0)::text
		  FROM project_asset_postings
		 WHERE project_id = ? AND chain_asset_id = ? AND role = 'network_fee'
	`, projectID, assetID).Scan(&total).Error; err != nil {
		t.Fatalf("sum the ledger's network fee postings: %v", err)
	}
	// Fees debit, so the sum is negative; the column excludes them, so adding
	// them back means SUBTRACTING that negative from the movement.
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
