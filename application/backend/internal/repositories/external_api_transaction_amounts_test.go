package repositories_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/repositories/repositoriestest"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// All three cases at once: one alone cannot tell a correct sign from a coincidence.
func TestExternalAPITransactionAmountsSignCreditsAndDebits(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedOutboundAssetFixture(t, db)
	store := repositoriestest.NewExternalStore(t, db, fixture.BlockchainID)
	policyID, policyVersion := seedAmountsConfirmationPolicy(t, db, fixture.BlockchainID)

	walletID := seedActiveDepositWallet(
		t, db, fixture.BlockchainID, "0x1111111111111111111111111111111111111111")

	depositTx := seedAmountsTransaction(t, db, fixture.BlockchainID, policyID, policyVersion, "0xdeposit")
	seedAmountsEffect(t, db, fixture.BlockchainID, depositTx, walletID,
		fixture.TokenAssetID, "deposit", "100.5")
	seedTransactionRole(t, db, fixture.BlockchainID, depositTx, "deposit")

	withdrawalTx := seedAmountsTransaction(t, db, fixture.BlockchainID, policyID, policyVersion, "0xwithdrawal")
	seedTransactionRole(t, db, fixture.BlockchainID, withdrawalTx, "withdrawal")
	seedConfirmedWithdrawal(t, db, fixture, fixture.TokenAssetID, "25.25", withdrawalTx, "0xwithdrawal")

	selfTx := seedAmountsTransaction(t, db, fixture.BlockchainID, policyID, policyVersion, "0xself")
	seedTransactionRole(t, db, fixture.BlockchainID, selfTx, "withdrawal")
	seedConfirmedWithdrawal(t, db, fixture, fixture.TokenAssetID, "7", selfTx, "0xself")
	seedAmountsEffect(t, db, fixture.BlockchainID, selfTx, walletID,
		fixture.TokenAssetID, "self", "7")
	// The treasury, an index-0 wallet beside the customer's, sends both payouts.
	const treasury = "0x2222222222222222222222222222222222222222"
	testutil.MustExec(t, db, `
		INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path, created_at, updated_at)
		SELECT ?, ?, meta_id, 0, ?, now(), now() FROM wallets WHERE id = ?`,
		uuid.New(), treasury, "m/44'/60'/0'/0/0", walletID)
	testutil.MustExec(t, db, `UPDATE chain_transactions SET sender_address = ? WHERE id IN (?, ?)`,
		treasury, withdrawalTx, selfTx)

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
			record, err := store.GetTransaction(t.Context(), want.transactionID)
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
	// A payout into a customer address pays that address but no customer: the treasury sent it.
	repositoriestest.AssertTransactionWallets(t, db, depositTx, repositoriestest.CustomerWallet(t, db, walletID, fixture.TokenAssetID, "100.5"))
	repositoriestest.AssertTransactionWallets(t, db, withdrawalTx)
	repositoriestest.AssertTransactionWallets(t, db, selfTx)

	records, err := store.ListTransactions(t.Context(),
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
	// By asset: the transactions with an effect in it, not a payout row's.
	for asset, want := range map[uuid.UUID][]uuid.UUID{fixture.TokenAssetID: {depositTx, selfTx}, fixture.NativeAssetID: nil} {
		records, err := store.ListTransactions(t.Context(), repositories.TransactionListQuery{AssetID: &asset, Limit: 10})
		if err != nil {
			t.Fatalf("list transactions of %s: %v", asset, err)
		}
		var got []uuid.UUID
		for _, record := range records {
			got = append(got, record.ID)
		}
		slices.SortFunc(got, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
		slices.SortFunc(want, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
		if !slices.Equal(got, want) {
			t.Fatalf("transactions listed by asset %s = %v, want %v", asset, got, want)
		}
	}

	// What each is to the merchant, picked by it, by the customer's reference and by the status the API shows.
	listedBy := func(query repositories.TransactionListQuery) []uuid.UUID {
		query.Limit = 10
		records, err := store.ListTransactions(t.Context(), query)
		if err != nil {
			t.Fatalf("list transactions by %+v: %v", query, err)
		}
		got := []uuid.UUID{}
		for _, record := range records {
			got = append(got, record.ID)
		}
		slices.SortFunc(got, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
		return got
	}
	sorted := func(ids ...uuid.UUID) []uuid.UUID {
		slices.SortFunc(ids, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
		return ids
	}
	var externalID string
	if err := db.Raw(`SELECT external_id FROM deposit_wallets WHERE wallet_id = ?`, walletID).Scan(&externalID).Error; err != nil {
		t.Fatal(err)
	}
	for _, check := range []struct {
		query repositories.TransactionListQuery
		want  []uuid.UUID
	}{
		{repositories.TransactionListQuery{Type: "payment"}, []uuid.UUID{depositTx}},
		{repositories.TransactionListQuery{Type: "payout"}, sorted(withdrawalTx, selfTx)},
		{repositories.TransactionListQuery{Type: "sweep"}, []uuid.UUID{}},
		{repositories.TransactionListQuery{ExternalID: externalID}, sorted(depositTx, selfTx)},
		{repositories.TransactionListQuery{ExternalID: externalID + "-other"}, []uuid.UUID{}},
		{repositories.TransactionListQuery{ExternalID: externalID, Type: "payment"}, []uuid.UUID{depositTx}},
		{repositories.TransactionListQuery{Status: "confirmed"}, sorted(depositTx, withdrawalTx, selfTx)},
		{repositories.TransactionListQuery{Status: "pending"}, []uuid.UUID{}},
	} {
		if got := listedBy(check.query); !slices.Equal(got, check.want) {
			t.Fatalf("transactions listed by %+v = %v, want %v", check.query, got, check.want)
		}
	}
	// Codes beside the ids, and the USD rate kept at confirmation beside each amount of its asset.
	testutil.MustExec(t, db, `INSERT INTO transaction_usd_rates (chain_transaction_id, chain_asset_id, usd_rate, rated_at)
		VALUES (?, ?, 1.0002, now())`, depositTx, fixture.TokenAssetID)
	var codes struct{ Network, Asset string }
	if err := db.Raw(`SELECT chain.code AS network, coin.code AS asset FROM chain_assets AS asset
		JOIN blockchains AS blockchain ON blockchain.id = asset.blockchain_id JOIN chains AS chain ON chain.id = blockchain.chain_id
		JOIN coins AS coin ON coin.id = asset.coin_id WHERE asset.id = ?`, fixture.TokenAssetID).Scan(&codes).Error; err != nil ||
		codes.Network == "" || codes.Asset == "" {
		t.Fatalf("the token's codes %+v (err %v)", codes, err)
	}
	for id, want := range map[uuid.UUID]struct {
		types []string
		rate  string
	}{depositTx: {[]string{"payment"}, "1.0002"}, withdrawalTx: {[]string{"payout"}, ""}, selfTx: {[]string{"payout"}, ""}} {
		record, err := store.GetTransaction(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		rate := ""
		if record.Amounts[0].USDRate != nil {
			rate = record.Amounts[0].USDRate.String()
		}
		if !slices.Equal(record.Types, want.types) || record.Network != codes.Network ||
			record.Amounts[0].Asset != codes.Asset || rate != want.rate {
			t.Fatalf("transaction %s: types %v on %s, amounts %+v; want %v on %s, %s at %q", id, record.Types,
				record.Network, record.Amounts, want.types, codes.Network, codes.Asset, want.rate)
		}
		for _, credit := range record.Credits {
			if credit.Asset != codes.Asset || credit.USDRate == nil || credit.USDRate.String() != want.rate {
				t.Fatalf("transaction %s credit %+v, want %s at %s", id, credit, codes.Asset, want.rate)
			}
		}
	}
	// A stranger's call that takes back what it gave credits nobody.
	takenBack := seedAmountsTransaction(t, db, fixture.BlockchainID, policyID, policyVersion, "0xtaken-back")
	seedTransactionRole(t, db, fixture.BlockchainID, takenBack, "deposit")
	seedAmountsEffect(t, db, fixture.BlockchainID, takenBack, walletID, fixture.TokenAssetID, "given", "7")
	seedAmountsEffect(t, db, fixture.BlockchainID, takenBack, walletID, fixture.TokenAssetID, "taken", "-7")
	testutil.MustExec(t, db, `UPDATE chain_transactions SET sender_address = ? WHERE id = ?`,
		"0x9999999999999999999999999999999999999999", takenBack)
	repositoriestest.AssertTransactionWallets(t, db, takenBack)
}

// Attacker-sized: one stranger's transaction pays 10,000 customers, on statistics from before them. Whether the
// payment's own wallet sent it is asked once per asset, not once per customer: each asking reads the whole payment,
// which took minutes per call once per customer.
func TestExternalAPIReadsATransactionToTenThousandCustomersOnce(t *testing.T) {
	testutil.Budget(t)
	t.Parallel()
	if testing.Short() {
		t.Skip("seeds 10,000 customers")
	}
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedOutboundAssetFixture(t, db)
	store := repositoriestest.NewExternalStore(t, db, fixture.BlockchainID)
	policyID, policyVersion := seedAmountsConfirmationPolicy(t, db, fixture.BlockchainID)
	first := seedActiveDepositWallet(t, db, fixture.BlockchainID, "0x1111111111111111111111111111111111111111")
	testutil.MustExec(t, db, `ANALYZE`)
	const customers = 10000
	testutil.MustExec(t, db, `
		WITH made AS (
		    INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path, created_at, updated_at)
		    SELECT gen_random_uuid(), '0x' || lpad(to_hex(i), 40, '0'), meta_id, 1000 + i, 'm/44''/60''/0''/0/' || i,
		           now(), now()
		      FROM wallets, generate_series(1, ?) AS i WHERE id = ?
		    RETURNING id, address)
		INSERT INTO deposit_wallets (id, blockchain_id, wallet_id, external_id,
		    actual_address_type, address, status, history_sync_status, history_sync_completed_at, requested_by, created_at, updated_at)
		SELECT gen_random_uuid(), ?, made.id, 'airdrop-' || made.address, 'evm_hex', made.address, 'active', 'completed', now(), 'external-amounts-test', now(), now()
		  FROM made`, customers, first, fixture.BlockchainID)
	airdrop := seedAmountsTransaction(t, db, fixture.BlockchainID, policyID, policyVersion, "0xairdrop")
	seedTransactionRole(t, db, fixture.BlockchainID, airdrop, "deposit")
	testutil.MustExec(t, db, `UPDATE chain_transactions SET sender_address = ? WHERE id = ?`,
		"0x3333333333333333333333333333333333333333", airdrop)
	testutil.MustExec(t, db, `
		INSERT INTO chain_events (id, blockchain_id, chain_transaction_id, event_key, tx_id, event_kind, source, status,
		    finality, allowlist_revision, event_time, metadata, created_at, updated_at)
		SELECT md5('airdrop:' || i)::uuid, ?, ?, 'airdrop:' || i, '0xairdrop', 'transfer', 'indexer', 'canonical',
		       'confirmed', 1, now(), '{}', now(), now()
		  FROM generate_series(1, ?) AS i`, fixture.BlockchainID, airdrop, customers)
	testutil.MustExec(t, db, `
		INSERT INTO chain_effects (id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, wallet_id,
		    address, amount, raw_amount, kind, metadata, created_at)
		SELECT gen_random_uuid(), ?, md5('airdrop:' || i)::uuid, 'airdrop:' || i || ':' || side.index, side.index, ?,
		       CASE WHEN side.index = 1 THEN wallet.id END,
		       CASE WHEN side.index = 1 THEN wallet.address ELSE '0x3333333333333333333333333333333333333333' END,
		       side.amount, side.amount::text, 'balance_delta', '{}', now()
		  FROM generate_series(1, ?) AS i
		  JOIN wallets AS wallet ON wallet.address = '0x' || lpad(to_hex(i), 40, '0')
		 CROSS JOIN (VALUES (0, -1), (1, 1)) AS side (index, amount)`,
		fixture.BlockchainID, fixture.TokenAssetID, customers)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	started := time.Now()
	record, err := store.GetTransaction(ctx, airdrop)
	if err != nil {
		t.Fatalf("get the airdrop after %s: %v", time.Since(started), err)
	}
	t.Logf("the merchant API read the airdrop's %d customers in %s", len(record.Credits), time.Since(started))
	if len(record.Credits) != customers {
		t.Fatalf("the airdrop names %d customers, want %d", len(record.Credits), customers)
	}
}

func TestExternalAPIRevertedWithdrawalMovesNothing(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedOutboundAssetFixture(t, db)
	store := repositoriestest.NewExternalStore(t, db, fixture.BlockchainID)
	policyID, policyVersion := seedAmountsConfirmationPolicy(t, db, fixture.BlockchainID)

	transactionID := seedAmountsTransaction(t, db, fixture.BlockchainID, policyID, policyVersion, "0xreverted")
	seedTransactionRole(t, db, fixture.BlockchainID, transactionID, "withdrawal")
	seedConfirmedWithdrawal(t, db, fixture, fixture.TokenAssetID, "9", transactionID, "0xreverted")

	before, err := store.GetTransaction(t.Context(), transactionID)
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

	after, err := store.GetTransaction(t.Context(), transactionID)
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
		RequiredConfirmationCount: &required,
		CreatedBy:                 "external-amounts-test", ChangeReason: "amount projection fixture",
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
	exact := testutil.MustParseExactAmount(amount)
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
		INSERT INTO ledger_chain_transaction_roles (
			chain_transaction_id, blockchain_id, role, created_at
		) VALUES (?, ?, ?, now())
	`, transactionID, blockchainID, role).Error; err != nil {
		t.Fatalf("seed transaction role: %v", err)
	}
}

func seedConfirmedWithdrawal(
	t *testing.T,
	db *gorm.DB,
	fixture testutil.OutboundAssetFixture,
	assetID uuid.UUID,
	amount string,
	transactionID uuid.UUID,
	txHash string,
) uuid.UUID {
	t.Helper()
	withdrawal := testutil.CreateOutboundWithdrawal(t, db, fixture, assetID, amount)
	testutil.ClaimOutboundWithdrawal(t, db, withdrawal.ID, "amounts-fixture")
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
	testutil.SeedChargedPrincipal(t, db, withdrawal.ID)
	// The fixture's payout signed nothing.
	testutil.PastThePayoutEndingRules(t, db, func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			UPDATE withdrawals
			   SET status = 'confirmed', chain_transaction_id = ?, completed_at = ?,
			       updated_at = ?
			 WHERE id = ?`, transactionID, now, now, withdrawal.ID)
	})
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
	testutil.SeedCustodyRoot(t, db, metaID, blockchainID, address)
	walletID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.Wallet{
		ID: walletID, Address: address, MetaID: metaID, DerivationIndex: 1,
		DerivationPath: "m/44'/60'/0'/0/1", CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed wallet: %v", err)
	}
	depositID := uuid.New()
	addressType := "evm_hex"
	if err := db.Omit(clause.Associations).Create(&models.DepositWallet{
		ID: depositID, BlockchainID: blockchainID,
		WalletID: &walletID, ExternalID: "amounts-" + depositID.String(),
		ActualAddressType: &addressType, Address: &address,
		Status: models.DepositWalletStatusActive, HistorySyncStatus: models.DepositHistorySyncStatusCompleted,
		HistorySyncCompletedAt: &now,
		RequestedBy:            "external-amounts-test",
		CreatedAt:              now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed active deposit wallet: %v", err)
	}
	return walletID
}
