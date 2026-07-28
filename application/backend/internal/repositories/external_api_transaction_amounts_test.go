package repositories_test

import (
	"testing"
	"time"

	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// TestExternalAPITransactionAmountsSignCreditsAndDebits.
//
// A merchant reconciles from the transaction resource. It used to join
// `deposit_wallets` alone, which sees deposit custody only — but an ordinary
// withdrawal spends the TREASURY, a signer address that is never a deposit
// wallet. Every ordinary withdrawal therefore reported an empty amount list:
// the transaction that moved the merchant's money said nothing moved.
//
// The contract this pins: `amounts` is what the transaction moved for this
// project, signed. A deposit credits and reads positive, a withdrawal debits
// and reads negative, and a payout from the project's own treasury into its own
// deposit wallet nets to exactly zero because across the project's custody
// nothing moved. The three cases are asserted together because a fixture with
// only one of them cannot tell a correct sign from a coincidence.
func TestExternalAPITransactionAmountsSignCreditsAndDebits(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	store := newExternalStore(t, db, fixture.BlockchainID)
	policyID, policyVersion := seedAmountsConfirmationPolicy(t, db, fixture.BlockchainID)

	walletID := seedActiveDepositWallet(
		t, db, fixture.BlockchainID, "0x1111111111111111111111111111111111111111")

	// 1. A deposit into the project's own wallet: a credit.
	depositTx := seedAmountsTransaction(t, db, fixture.BlockchainID, policyID, policyVersion, "0xdeposit")
	seedAmountsEffect(t, db, fixture.BlockchainID, depositTx, walletID,
		fixture.TokenAssetID, "deposit", "100.5")
	seedTransactionRole(t, db, fixture.BlockchainID, depositTx, "deposit")

	// 2. An ordinary treasury withdrawal: a debit, with no deposit-wallet
	//    effect anywhere on the transaction.
	withdrawalTx := seedAmountsTransaction(t, db, fixture.BlockchainID, policyID, policyVersion, "0xwithdrawal")
	seedTransactionRole(t, db, fixture.BlockchainID, withdrawalTx, "withdrawal")
	seedConfirmedWithdrawal(t, db, fixture, fixture.TokenAssetID, "25.25", withdrawalTx, "0xwithdrawal")

	// 3. A payout from the project's treasury into the project's own deposit
	//    wallet: a debit and a credit of the same size on one transaction.
	selfTx := seedAmountsTransaction(t, db, fixture.BlockchainID, policyID, policyVersion, "0xself")
	seedTransactionRole(t, db, fixture.BlockchainID, selfTx, "withdrawal")
	seedConfirmedWithdrawal(t, db, fixture, fixture.TokenAssetID, "7", selfTx, "0xself")
	seedAmountsEffect(t, db, fixture.BlockchainID, selfTx, walletID,
		fixture.TokenAssetID, "self", "7")

	for _, want := range []struct {
		name          string
		transactionID uuid.UUID
		amount        string
	}{
		{"deposit credits", depositTx, "100.5"},
		{"withdrawal debits", withdrawalTx, "-25.25"},
		{"treasury to own wallet nets to zero", selfTx, "0"},
	} {
		t.Run(want.name, func(t *testing.T) {
			record, err := store.GetTransaction(t.Context(), defaultExternalProjectID, want.transactionID)
			if err != nil {
				t.Fatalf("get transaction: %v", err)
			}
			if len(record.Amounts) != 1 {
				t.Fatalf("amounts = %#v, want exactly one asset row worth %s",
					record.Amounts, want.amount)
			}
			if record.Amounts[0].ChainAssetID != fixture.TokenAssetID {
				t.Fatalf("amount asset = %s, want %s",
					record.Amounts[0].ChainAssetID, fixture.TokenAssetID)
			}
			if got := record.Amounts[0].Amount.String(); got != want.amount {
				t.Fatalf("amount = %s, want %s", got, want.amount)
			}
		})
	}

	// The list projection must agree with the detail projection; they share the
	// loader, and a merchant paging the ledger must not see a different number.
	records, err := store.ListTransactions(t.Context(), defaultExternalProjectID,
		repositories.TransactionListQuery{Limit: 10})
	if err != nil {
		t.Fatalf("list transactions: %v", err)
	}
	listed := make(map[uuid.UUID]string, len(records))
	for _, record := range records {
		if len(record.Amounts) != 1 {
			t.Fatalf("listed transaction %s amounts = %#v", record.ID, record.Amounts)
		}
		listed[record.ID] = record.Amounts[0].Amount.String()
	}
	if listed[depositTx] != "100.5" || listed[withdrawalTx] != "-25.25" || listed[selfTx] != "0" {
		t.Fatalf("listed amounts = %#v", listed)
	}

	// Another project on the same rows sees nothing: the withdrawal arm is
	// project scoped exactly like the deposit arm.
	otherProject := seedDurableProject(t, db, "external-amounts-isolation")
	if _, err := store.GetTransaction(t.Context(), otherProject.ID, withdrawalTx); err == nil {
		t.Fatal("another project could read this project's withdrawal transaction")
	}
}

// TestExternalAPIRevertedWithdrawalMovesNothing pins the other half of the
// rule: the deposit arm already drops orphaned events because a reorg unmakes
// the movement, and the treasury arm must drop a reverted transaction for the
// same reason. Without it a merchant would keep reconciling against a payment
// the chain no longer contains.
func TestExternalAPIRevertedWithdrawalMovesNothing(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	store := newExternalStore(t, db, fixture.BlockchainID)
	policyID, policyVersion := seedAmountsConfirmationPolicy(t, db, fixture.BlockchainID)

	transactionID := seedAmountsTransaction(t, db, fixture.BlockchainID, policyID, policyVersion, "0xreverted")
	seedTransactionRole(t, db, fixture.BlockchainID, transactionID, "withdrawal")
	seedConfirmedWithdrawal(t, db, fixture, fixture.TokenAssetID, "9", transactionID, "0xreverted")

	before, err := store.GetTransaction(t.Context(), defaultExternalProjectID, transactionID)
	if err != nil {
		t.Fatalf("get transaction: %v", err)
	}
	if len(before.Amounts) != 1 || before.Amounts[0].Amount.String() != "-9" {
		t.Fatalf("amounts before the reorg = %#v, want a single -9 debit", before.Amounts)
	}

	revertedAt := time.Now().UTC()
	if err := db.Exec(`
		UPDATE chain_transactions
		   SET state = 'reverted', reverted_at = ?, updated_at = ?,
		       confirmed_at = NULL, current_confirmation_count = 0,
		       remaining_confirmation_count = required_confirmation_count,
		       progress_percent = 0, inclusion_block_id = NULL,
		       inclusion_position = NULL, inclusion_block_hash = NULL
		 WHERE id = ?
	`, revertedAt, revertedAt, transactionID).Error; err != nil {
		t.Fatalf("revert chain transaction: %v", err)
	}

	after, err := store.GetTransaction(t.Context(), defaultExternalProjectID, transactionID)
	if err != nil {
		t.Fatalf("get reverted transaction: %v", err)
	}
	if len(after.Amounts) != 0 {
		t.Fatalf("a reverted transaction still reports %#v", after.Amounts)
	}
}

func seedAmountsConfirmationPolicy(t *testing.T, db *gorm.DB, blockchainID uuid.UUID) (uuid.UUID, int64) {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Microsecond)
	policyID := uuid.New()
	required := int64(1)
	if err := db.Omit(clause.Associations).Create(&models.ConfirmationPolicy{
		ID: policyID, BlockchainID: blockchainID, Version: 1,
		Mode: models.ConfirmationPolicyModeCount, RequiredConfirmationCount: &required,
		CreatedBy: "external-amounts-test", ChangeReason: "amount projection fixture",
		ActivatedAt: now, CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed confirmation policy: %v", err)
	}
	return policyID, 1
}

func seedAmountsTransaction(
	t *testing.T,
	db *gorm.DB,
	blockchainID, policyID uuid.UUID,
	policyVersion int64,
	txHash string,
) uuid.UUID {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Microsecond)
	required, current, remaining := int64(1), int64(1), int64(0)
	progress := int16(100)
	inclusion := int64(1)
	succeeded := true
	transactionID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.ChainTransaction{
		ID: transactionID, BlockchainID: blockchainID, TxHash: txHash,
		InclusionPosition:          &inclusion,
		Succeeded:                  &succeeded,
		State:                      models.ChainTransactionStateConfirmed,
		EffectivePolicyID:          policyID,
		EffectivePolicyVersion:     policyVersion,
		ConfirmationMode:           models.ConfirmationPolicyModeCount,
		RequiredConfirmationCount:  &required,
		CurrentConfirmationCount:   &current,
		RemainingConfirmationCount: &remaining,
		ProgressPercent:            &progress,
		ConfirmationCalculatedAt:   now,
		ScannerStale:               false,
		ConfirmedAt:                &now,
		Metadata:                   datatypes.JSON([]byte(`{}`)),
		CreatedAt:                  now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed chain transaction: %v", err)
	}
	return transactionID
}

func seedAmountsEffect(
	t *testing.T,
	db *gorm.DB,
	blockchainID, transactionID, walletID, assetID uuid.UUID,
	key string,
	amount string,
) {
	t.Helper()
	seedAmountsEffectOfKind(t, db, blockchainID, transactionID, walletID, assetID,
		key, amount, models.ChainEffectKindBalanceDelta)
}

// seedAmountsEffectOfKind is the same seeding at a caller-chosen effect kind. A
// deposit wallet that pays gas carries a 'fee' effect attributed to it exactly
// like a transfer, and a helper that could only write balance_delta cannot show
// what the projection does with it.
func seedAmountsEffectOfKind(
	t *testing.T,
	db *gorm.DB,
	blockchainID, transactionID, walletID, assetID uuid.UUID,
	key string,
	amount string,
	kind models.ChainEffectKind,
) {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Microsecond)
	var address string
	if err := db.Raw(`SELECT address FROM wallets WHERE id = ?`, walletID).
		Scan(&address).Error; err != nil || address == "" {
		t.Fatalf("resolve seeded wallet address: %q err=%v", address, err)
	}
	eventID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.ChainEvent{
		ID: eventID, BlockchainID: blockchainID, ChainTransactionID: &transactionID,
		EventKey: "amounts:" + key + ":" + eventID.String(), TxID: key,
		EventKind: "transfer", Source: models.ChainEventSourceIndexer,
		Status: models.ChainEventStatusCanonical, Finality: models.ChainFinalityConfirmed,
		AllowlistRevision: 1, EventTime: &now, Metadata: datatypes.JSON([]byte(`{}`)),
		CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed chain event: %v", err)
	}
	exact := ledger.MustParseExactAmount(amount)
	if err := db.Omit(clause.Associations).Create(&models.ChainEffect{
		ID: uuid.New(), BlockchainID: blockchainID, EventID: eventID,
		EffectKey: "amounts:" + key + ":0", EffectIndex: 0,
		ChainAssetID: assetID, WalletID: &walletID,
		Address: address,
		Amount:  exact, RawAmount: exact.String(),
		Kind: kind, Metadata: datatypes.JSON([]byte(`{}`)),
		CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed chain effect: %v", err)
	}
}

func seedTransactionRole(t *testing.T, db *gorm.DB, blockchainID, transactionID uuid.UUID, role string) {
	t.Helper()
	if err := db.Exec(`
		INSERT INTO project_chain_transaction_roles (
			project_id, chain_transaction_id, blockchain_id, role, created_at
		) VALUES (?, ?, ?, ?, now())
	`, defaultExternalProjectID, transactionID, blockchainID, role).Error; err != nil {
		t.Fatalf("seed transaction role: %v", err)
	}
}

func seedConfirmedWithdrawal(
	t *testing.T,
	db *gorm.DB,
	fixture outboundAssetFixture,
	assetID uuid.UUID,
	amount string,
	transactionID uuid.UUID,
	txHash string,
) uuid.UUID {
	t.Helper()
	withdrawal := createOutboundWithdrawal(t, db, fixture, assetID, amount)
	// The durable state machine refuses queued -> confirmed, so the fixture
	// walks the same transitions production does.
	claimOutboundWithdrawal(t, db, withdrawal.ID, "amounts-fixture")
	now := time.Now().UTC()
	if err := db.Exec(`
		UPDATE withdrawals
		   SET status = 'broadcast', tx_hash = ?, broadcast_at = ?,
		       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
		       updated_at = ?
		 WHERE id = ?
	`, txHash, now, now, withdrawal.ID).Error; err != nil {
		t.Fatalf("broadcast fixture withdrawal: %v", err)
	}
	if err := db.Exec(`
		UPDATE withdrawals
		   SET status = 'confirmed', chain_transaction_id = ?, completed_at = ?,
		       updated_at = ?
		 WHERE id = ?
	`, transactionID, now, now, withdrawal.ID).Error; err != nil {
		t.Fatalf("bind withdrawal to its chain transaction: %v", err)
	}
	return withdrawal.ID
}

func seedActiveDepositWallet(
	t *testing.T,
	db *gorm.DB,
	blockchainID uuid.UUID,
	address string,
) uuid.UUID {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Microsecond)
	metaID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.WalletMeta{
		ID: metaID, MainWallet: address, BlockchainID: blockchainID,
	}).Error; err != nil {
		t.Fatalf("seed wallet metadata: %v", err)
	}
	walletID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.Wallet{
		ID: walletID, Address: address, MetaID: metaID, Index: 1,
		DerivationPath: "m/44'/60'/0'/0/1", CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed wallet: %v", err)
	}
	depositID := uuid.New()
	addressType := "evm_hex"
	if err := db.Omit(clause.Associations).Create(&models.DepositWallet{
		ID: depositID, ProjectID: defaultExternalProjectID, BlockchainID: blockchainID,
		WalletID: &walletID, ExternalID: "amounts-" + depositID.String(),
		RequestedAddressType: addressType, ActualAddressType: &addressType, Address: &address,
		Status: models.DepositWalletStatusActive, HistorySyncStatus: models.DepositHistorySyncStatusCompleted,
		HistorySyncCompletedAt: &now,
		MaxAttempts:            10, RequestedBy: "external-amounts-test", CompletedAt: &now,
		CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed active deposit wallet: %v", err)
	}
	return walletID
}
