package testutil

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"
)

// Runs after every DB test: each verdict stored on a transaction still confirmed is sqlfrag.SentByOwnWallet's answer
// now. sqlfrag.OwnSpend reads no other.
func CheckOwnSpendVerdicts(tb testing.TB, db *gorm.DB) {
	tb.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	var present bool
	if err := db.WithContext(ctx).Raw(`SELECT to_regclass('public.own_spend_verdicts') IS NOT NULL`).
		Scan(&present).Error; err != nil {
		tb.Errorf("own-spend verdict check: %v", err)
		return
	}
	if !present {
		return
	}
	var wrong []struct {
		TransactionID uuid.UUID `gorm:"column:chain_transaction_id"`
		AssetID       uuid.UUID `gorm:"column:chain_asset_id"`
		Stored        bool      `gorm:"column:stored"`
	}
	if err := db.WithContext(ctx).Raw(`
		SELECT verdict.chain_transaction_id, verdict.chain_asset_id, verdict.sent_by_own_wallet AS stored
		  FROM own_spend_verdicts AS verdict
		  JOIN chain_transactions AS payment ON payment.id = verdict.chain_transaction_id
		 WHERE payment.state = 'confirmed'
		   AND verdict.sent_by_own_wallet IS DISTINCT FROM ` + sqlfrag.SentByOwnWallet("payment", "verdict.chain_asset_id") + `
		 ORDER BY 1, 2`).Scan(&wrong).Error; err != nil {
		tb.Errorf("own-spend verdict check: %v", err)
		return
	}
	for _, row := range wrong {
		tb.Errorf("transaction %s stores sent_by_own_wallet %t for asset %s, but sqlfrag.SentByOwnWallet answers %t",
			row.TransactionID, row.Stored, row.AssetID, !row.Stored)
	}
}
