package repositories_test

import (
	"context"
	"testing"

	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// seedTokenFK creates the coin -> chain -> blockchain -> token chain a
// transactions row needs and returns the token and blockchain ids.
func seedTokenFK(t *testing.T, db *gorm.DB) (tokenID, blockchainID uuid.UUID) {
	t.Helper()

	coinID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.Coin{
		ID: coinID, Code: "usdt-dedup-test", Name: "Tether", Symbol: "USDT", IsActive: true,
	}).Error; err != nil {
		t.Fatalf("seed coin: %v", err)
	}
	chainID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.Chain{
		ID: chainID, Code: "eth-dedup-test", Name: "Ethereum", Symbol: "ETH", IsActive: true,
	}).Error; err != nil {
		t.Fatalf("seed chain: %v", err)
	}
	blockchainID = uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.Blockchain{
		ID: blockchainID, ChainID: chainID, Name: "Ethereum", Symbol: "ETH", Network: "MAINNET",
	}).Error; err != nil {
		t.Fatalf("seed blockchain: %v", err)
	}
	tokenID = uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.Token{
		ID: tokenID, CoinID: coinID, Name: "Tether", Symbol: "USDT", BlockchainID: blockchainID, Decimals: 6,
	}).Error; err != nil {
		t.Fatalf("seed token: %v", err)
	}
	return tokenID, blockchainID
}

// TestLedgerDedupIdentityLimits documents both faces of the
// uq_transactions_dedup identity (tx_id, token_id, to_address, amount).
//
// The good face: replaying the same observation — the block scanner and the
// wallet history sync both reporting one on-chain transfer — is dropped
// silently, which is what makes overlapping ingestion paths safe.
//
// The accepted limitation: two genuinely distinct transfers that share all
// four fields (one tx emitting two equal-value transfers to the same wallet)
// also collapse to a single row, losing the second credit. If this ever
// matters in practice, transactions needs a transfer-level source identity
// (e.g. a source_event_key column joining the unique index); until then the
// wallet history sync knowingly accepts it.
func TestLedgerDedupIdentityLimits(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	repos := repositories.NewRepositories(db)
	ctx := context.Background()
	tokenID, _ := seedTokenFK(t, db)

	const wallet = "0xDedupWallet111111111111111111111111111111"
	deposit := func() error {
		return repos.Transaction.CreateTransaction(ctx, &models.Transaction{
			ID:        uuid.New(),
			TxID:      "tx-dedup-1",
			TokenID:   tokenID,
			ToAddress: wallet,
			Amount:    decimal.RequireFromString("50"),
			Type:      models.TransactionTypeDeposit,
		})
	}

	wantBal := func(want string) {
		t.Helper()
		got, err := repos.Wallet.Balance(ctx, wallet, tokenID)
		if err != nil {
			t.Fatalf("balance: %v", err)
		}
		if !got.Equal(decimal.RequireFromString(want)) {
			t.Fatalf("balance = %s, want %s", got.String(), want)
		}
	}

	// First observation lands.
	if err := deposit(); err != nil {
		t.Fatalf("first insert: %v", err)
	}
	wantBal("50")

	// A replay of the same transfer (scanner/sync overlap) is dropped without
	// error and without double-crediting.
	if err := deposit(); err != nil {
		t.Fatalf("replay insert should be silently dropped: %v", err)
	}
	wantBal("50")

	// A second, DISTINCT transfer with identical (tx, token, wallet, amount)
	// collapses too. This asserts the current, known-lossy behavior on
	// purpose: if this test starts failing because the balance is 100, the
	// dedup identity was strengthened and this file should be updated.
	if err := deposit(); err != nil {
		t.Fatalf("identical distinct transfer insert: %v", err)
	}
	wantBal("50")

	var rows int64
	if err := db.Model(&models.Transaction{}).Where("tx_id = ?", "tx-dedup-1").Count(&rows).Error; err != nil {
		t.Fatalf("count rows: %v", err)
	}
	if rows != 1 {
		t.Fatalf("expected exactly 1 ledger row after collapses, got %d", rows)
	}
}
