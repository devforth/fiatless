package canonical_test

import (
	"context"
	"errors"
	"math/big"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical/canonicaltest"
	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

func TestAKnownFeeConvergesWithAnObservationThatRecordedNone(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	network := canonicaltest.NewNetwork(t, db, "writer-fee-converge")
	writer, err := canonical.NewWriter(db)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	from, to := "0x"+strings.Repeat("41", 20), "0x"+strings.Repeat("42", 20)

	first := network.TransferBatch(t, "74", 4, from, to, "1000000000000000000")
	first.Transactions[0].Fee, first.Transactions[0].RawFee = nil, nil
	if _, err := writer.Write(ctx, first); err != nil {
		t.Fatalf("first observation: %v", err)
	}

	zero, err := ledger.ExactAmountFromAtomic(big.NewInt(0), 18)
	if err != nil {
		t.Fatal(err)
	}
	rawZero := "0"
	second := network.TransferBatch(t, "74", 4, from, to, "1000000000000000000")
	second.Transactions[0].Fee, second.Transactions[0].RawFee = &zero, &rawZero
	if _, err := writer.Write(ctx, second); err != nil {
		t.Fatalf("a known fee of zero did not converge with an observation that recorded none: %v", err)
	}
	var stored struct {
		Fee    *string `gorm:"column:fee"`
		RawFee *string `gorm:"column:raw_fee"`
	}
	if err := db.Raw(`SELECT fee::text AS fee, raw_fee FROM chain_transactions WHERE blockchain_id = ? AND tx_hash = ?`,
		network.BlockchainID, second.Transactions[0].TxHash).Scan(&stored).Error; err != nil {
		t.Fatal(err)
	}
	if stored.Fee == nil || *stored.Fee != "0" || stored.RawFee == nil || *stored.RawFee != "0" {
		t.Fatalf("stored fee = %v/%v after convergence, want the known zero persisted", stored.Fee, stored.RawFee)
	}

	five, err := ledger.ExactAmountFromAtomic(big.NewInt(5), 18)
	if err != nil {
		t.Fatal(err)
	}
	rawFive := "5"
	third := network.TransferBatch(t, "74", 4, from, to, "1000000000000000000")
	third.Transactions[0].Fee, third.Transactions[0].RawFee = &five, &rawFive
	var conflict *canonical.ContentConflictError
	if _, err := writer.Write(ctx, third); !errors.As(err, &conflict) {
		t.Fatalf("a contradicting known fee was accepted: err=%v", err)
	}
}
