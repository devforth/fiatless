package repositories_test

import (
	"context"
	"errors"
	"math/big"
	"strings"
	"testing"

	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/ledger"
	"fiatless/internal/testutil"
)

// TestAKnownFeeConvergesWithAnObservationThatRecordedNone.
//
// The event content digest carries the transaction's fee. Until 2026-09-14
// the Tron decoder recorded no fee at all for a free transaction, so every
// observation of one was digested with fee null; the decoder now records the
// fee it knows, zero, and the same transaction re-observed -- a second wallet's
// history backfill sharing it, a reorg re-import -- digests with fee "0" and
// was refused as a content conflict. On Nile that failed the first history
// backfill after the fix with history_canonical_content_conflict, which
// stranded the wallet with a partial ledger of -26,456 TRX against a chain
// balance of zero.
//
// A missing fee records the ABSENCE of fee evidence, not a contradictory fee
// claim -- the same rule the writer already applies to a missing execution
// outcome -- so it converges with a known fee, and the known fee is persisted.
// Two known fees that differ are still a conflict.
func TestAKnownFeeConvergesWithAnObservationThatRecordedNone(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	network := newCanonicalWriterNetwork(t, db, "writer-fee-converge")
	writer, err := canonical.NewWriter(db)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	from, to := "0x"+strings.Repeat("41", 20), "0x"+strings.Repeat("42", 20)

	// The old shape: the fee was never recorded.
	first := network.transferBatch(t, "74", 4, from, to, "1000000000000000000")
	first.Transactions[0].Fee, first.Transactions[0].RawFee = nil, nil
	if _, err := writer.Write(ctx, first); err != nil {
		t.Fatalf("first observation: %v", err)
	}

	// The same transaction re-observed by another lane with its fee known at zero.
	zero, err := ledger.ExactAmountFromAtomic(big.NewInt(0), 18)
	if err != nil {
		t.Fatal(err)
	}
	rawZero := "0"
	second := network.transferBatch(t, "74", 4, from, to, "1000000000000000000")
	// The same provider page re-observed by another wallet's history job: the
	// observation key is the provider's block and event, never the wallet, so
	// it is the SAME key as the first observation's.
	second.Transactions[0].Fee, second.Transactions[0].RawFee = &zero, &rawZero
	if _, err := writer.Write(ctx, second); err != nil {
		t.Fatalf("a known fee of zero did not converge with an observation that recorded none: %v", err)
	}
	var stored struct {
		Fee    *string `gorm:"column:fee"`
		RawFee *string `gorm:"column:raw_fee"`
	}
	if err := db.Raw(`SELECT fee::text AS fee, raw_fee FROM chain_transactions WHERE blockchain_id = ? AND tx_hash = ?`,
		network.blockchainID, second.Transactions[0].TxHash).Scan(&stored).Error; err != nil {
		t.Fatal(err)
	}
	if stored.Fee == nil || *stored.Fee != "0" || stored.RawFee == nil || *stored.RawFee != "0" {
		t.Fatalf("stored fee = %v/%v after convergence, want the known zero persisted", stored.Fee, stored.RawFee)
	}

	// Two KNOWN fees that disagree are still a conflict: convergence is for
	// absence, never for contradiction.
	five, err := ledger.ExactAmountFromAtomic(big.NewInt(5), 18)
	if err != nil {
		t.Fatal(err)
	}
	rawFive := "5"
	third := network.transferBatch(t, "74", 4, from, to, "1000000000000000000")
	third.Transactions[0].Fee, third.Transactions[0].RawFee = &five, &rawFive
	var conflict *canonical.ContentConflictError
	if _, err := writer.Write(ctx, third); !errors.As(err, &conflict) {
		t.Fatalf("a contradicting known fee was accepted: err=%v", err)
	}
}
