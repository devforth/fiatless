package repositories_test

import (
	"context"
	"fmt"
	"os"
	"testing"

	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"gorm.io/gorm/clause"
)

func TestMain(m *testing.M) {
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		fmt.Fprintln(os.Stderr, "start shared postgres:", err)
		os.Exit(1)
	}
	code := m.Run()
	cleanup()
	os.Exit(code)
}

// TestLedgerSignedDoubleEntryBalances verifies the C-5 fix end-to-end against a
// real Postgres: deposits credit, an internal transfer (sweep) debits the source
// and credits the destination so the source drops to zero, a failed sweep (amount
// 0) is a no-op, and an external withdrawal debits the source.
func TestLedgerSignedDoubleEntryBalances(t *testing.T) {
	db := testutil.NewPostgresDB(t) // already migrated (cloned from template)
	repos := repositories.NewRepositories(db)
	ctx := context.Background()

	// Seed the FK chain: coin/chain -> blockchain -> token. Omit associations so
	// gorm doesn't try to upsert the zero-valued nested structs.
	coinID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.Coin{
		ID: coinID, Code: "usdt-test", Name: "Tether", Symbol: "USDT", IsActive: true,
	}).Error; err != nil {
		t.Fatalf("seed coin: %v", err)
	}
	chainID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.Chain{
		ID: chainID, Code: "tron-test", Name: "Tron", Symbol: "TRX", IsActive: true,
	}).Error; err != nil {
		t.Fatalf("seed chain: %v", err)
	}
	bcID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.Blockchain{
		ID: bcID, ChainID: chainID, Name: "Tron", Symbol: "TRX", Network: "MAINNET",
	}).Error; err != nil {
		t.Fatalf("seed blockchain: %v", err)
	}
	tokenID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.Token{
		ID: tokenID, CoinID: coinID, Name: "Tether", Symbol: "USDT", BlockchainID: bcID, Decimals: 6,
	}).Error; err != nil {
		t.Fatalf("seed token: %v", err)
	}

	const deposit = "TDeposit1111111111111111111111111"
	const main = "TMain2222222222222222222222222222"

	wantBal := func(addr, want string) {
		t.Helper()
		got, err := repos.Wallet.Balance(ctx, addr, tokenID)
		if err != nil {
			t.Fatalf("balance(%s): %v", addr, err)
		}
		if !got.Equal(decimal.RequireFromString(want)) {
			t.Fatalf("balance(%s) = %s, want %s", addr, got.String(), want)
		}
	}

	// Deposit 100 to the deposit wallet.
	if err := repos.Transaction.CreateTransaction(ctx, &models.Transaction{
		ID: uuid.New(), TxID: "dep-1", TokenID: tokenID, ToAddress: deposit,
		Amount: decimal.RequireFromString("100"), Type: models.TransactionTypeDeposit,
	}); err != nil {
		t.Fatalf("deposit: %v", err)
	}
	wantBal(deposit, "100")
	wantBal(main, "0")

	// Sweep 100 from deposit -> main: source debited to 0, main credited to 100.
	if _, err := repos.Transaction.RecordInternalTransfer(ctx, tokenID, deposit, main, decimal.RequireFromString("100"), decimal.RequireFromString("1"), "sweep-1"); err != nil {
		t.Fatalf("sweep transfer: %v", err)
	}
	wantBal(deposit, "0")
	wantBal(main, "100")

	// A failed sweep records amount 0 and must not change any balance.
	if err := repos.Transaction.CreateTransaction(ctx, &models.Transaction{
		ID: uuid.New(), TxID: "failed:" + uuid.NewString(), TokenID: tokenID, ToAddress: deposit,
		Amount: decimal.Zero, Type: models.TransactionTypeWithdraw,
	}); err != nil {
		t.Fatalf("failed sweep record: %v", err)
	}
	wantBal(deposit, "0")

	// External withdrawal of 30 from main debits main to 70.
	if _, err := repos.Transaction.RecordWithdrawal(ctx, tokenID, main, decimal.RequireFromString("30"), decimal.Zero, "wd-1"); err != nil {
		t.Fatalf("withdrawal: %v", err)
	}
	wantBal(main, "70")
}
