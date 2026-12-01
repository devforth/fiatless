// Package quarantine sets aside a lane item that keeps failing the same way, so its lane moves on to the next one.
// The item waits as an operator case until the console's door returns it; nothing here moves money.
package quarantine

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"net"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
)

// Lanes, as ck_lane_item_quarantine_lane admits them.
const (
	Payout              = "payout"
	Reconciliation      = "reconciliation"
	SweepReconciliation = "sweep_reconciliation"
	SweepPlanning       = "sweep_planning"
	SweepItem           = "sweep_item"
	History             = "history"
)

// Failures in a row, the same way, after which an item waits for an operator.
const Threshold = 5

const maxCode = 128

type Item struct {
	Lane         string
	ID           uuid.UUID
	BlockchainID uuid.UUID
	// The sweep lanes only: a deposit wallet is set aside per asset.
	ChainAssetID *uuid.UUID
}

// Fail counts one item-specific failure; another code starts a new run. A waiting case keeps its evidence.
func Fail(db *gorm.DB, item Item, code string) error {
	code = strings.TrimSpace(code)
	if db == nil || item.Lane == "" || item.ID == uuid.Nil || item.BlockchainID == uuid.Nil ||
		code == "" || len(code) > maxCode {
		return errors.New("invalid lane item failure")
	}
	return db.Transaction(func(tx *gorm.DB) error {
		var run struct {
			ID       uuid.UUID `gorm:"column:id"`
			Failures int       `gorm:"column:consecutive_failures"`
		}
		if err := tx.Raw(`
			INSERT INTO lane_item_quarantine AS run (
				lane, item_id, chain_asset_id, blockchain_id, failure_code,
				consecutive_failures, status, first_failed_at, last_failed_at
			)
			SELECT ?, ?, ?, ?, ?, 1, 'counting', db_time.now, db_time.now
			  FROM (SELECT clock_timestamp() AS now) AS db_time
			ON CONFLICT ON CONSTRAINT uq_lane_item_quarantine_item DO UPDATE
			   SET consecutive_failures = CASE WHEN run.failure_code = EXCLUDED.failure_code
			                                   THEN run.consecutive_failures + 1 ELSE 1 END,
			       first_failed_at = CASE WHEN run.failure_code = EXCLUDED.failure_code
			                              THEN run.first_failed_at ELSE EXCLUDED.first_failed_at END,
			       failure_code = EXCLUDED.failure_code,
			       last_failed_at = EXCLUDED.last_failed_at
			 WHERE run.status = 'counting'
			RETURNING run.id, run.consecutive_failures
		`, item.Lane, item.ID, item.ChainAssetID, item.BlockchainID, code).Scan(&run).Error; err != nil {
			return fmt.Errorf("record a %s item failure: %w", item.Lane, err)
		}
		if run.ID == uuid.Nil || run.Failures < Threshold {
			return nil
		}
		if err := tx.Exec(`
			UPDATE lane_item_quarantine
			   SET status = 'operator_attention', quarantined_at = last_failed_at
			 WHERE id = ? AND status = 'counting'
		`, run.ID).Error; err != nil {
			return fmt.Errorf("set the %s item aside for an operator: %w", item.Lane, err)
		}
		return nil
	})
}

// SetAside sets the item aside at once, for a failure every retry repeats; a waiting case keeps its evidence.
func SetAside(db *gorm.DB, item Item, code string) error {
	code = strings.TrimSpace(code)
	if db == nil || item.Lane == "" || item.ID == uuid.Nil || item.BlockchainID == uuid.Nil ||
		code == "" || len(code) > maxCode {
		return errors.New("invalid lane item failure")
	}
	if err := db.Exec(`
		INSERT INTO lane_item_quarantine AS run (
			lane, item_id, chain_asset_id, blockchain_id, failure_code,
			consecutive_failures, status, first_failed_at, last_failed_at, quarantined_at
		)
		SELECT ?, ?, ?, ?, ?, 1, 'operator_attention', db_time.now, db_time.now, db_time.now
		  FROM (SELECT clock_timestamp() AS now) AS db_time
		ON CONFLICT ON CONSTRAINT uq_lane_item_quarantine_item DO UPDATE
		   SET consecutive_failures = CASE WHEN run.failure_code = EXCLUDED.failure_code
		                                   THEN run.consecutive_failures + 1 ELSE 1 END,
		       first_failed_at = CASE WHEN run.failure_code = EXCLUDED.failure_code
		                              THEN run.first_failed_at ELSE EXCLUDED.first_failed_at END,
		       failure_code = EXCLUDED.failure_code, status = 'operator_attention',
		       last_failed_at = EXCLUDED.last_failed_at, quarantined_at = EXCLUDED.quarantined_at
		 WHERE run.status = 'counting'
	`, item.Lane, item.ID, item.ChainAssetID, item.BlockchainID, code).Error; err != nil {
		return fmt.Errorf("set the %s item aside for an operator: %w", item.Lane, err)
	}
	return nil
}

// Clear ends the runs of items that just succeeded; an item already waiting for an operator keeps waiting.
func Clear(db *gorm.DB, lane string, chainAssetID *uuid.UUID, ids ...uuid.UUID) error {
	if len(ids) == 0 {
		return nil
	}
	if err := db.Exec(`
		DELETE FROM lane_item_quarantine
		 WHERE lane = ? AND item_id IN ? AND chain_asset_id IS NOT DISTINCT FROM ?
		   AND status = 'counting'
	`, lane, ids, chainAssetID).Error; err != nil {
		return fmt.Errorf("clear the %s item failures: %w", lane, err)
	}
	return nil
}

// End removes the items' cases, waiting ones too: another door ended them, so neither the lane nor Retry has work left.
func End(db *gorm.DB, lane string, ids ...uuid.UUID) error {
	if len(ids) == 0 {
		return nil
	}
	if err := db.Exec(`DELETE FROM lane_item_quarantine WHERE lane = ? AND item_id IN ?`, lane, ids).Error; err != nil {
		return fmt.Errorf("end the %s item cases: %w", lane, err)
	}
	return nil
}

// Filter is ANDed into a claim: false while the item waits for an operator. Arguments are SQL; lanes are constants,
// each still written as an escaped literal.
func Filter(item, asset string, lanes ...string) string {
	literals := make([]string, len(lanes))
	for i, lane := range lanes {
		literals[i] = "'" + strings.ReplaceAll(lane, "'", "''") + "'"
	}
	clause := `NOT EXISTS (
		SELECT 1 FROM lane_item_quarantine AS quarantined
		 WHERE quarantined.lane IN (` + strings.Join(literals, ", ") + `)
		   AND quarantined.item_id = ` + item + `
		   AND quarantined.status = 'operator_attention'`
	if asset != "" {
		clause += `
		   AND quarantined.chain_asset_id = ` + asset
	}
	return clause + `)`
}

// Code names a failure without quoting error text, which can carry addresses: a refusal by SQLSTATE and constraint.
func Code(name string, err error) string {
	var refusal *pgconn.PgError
	if errors.As(err, &refusal) {
		name += " SQLSTATE " + refusal.Code
		if refusal.ConstraintName != "" {
			name += " " + refusal.ConstraintName
		}
	}
	if len(name) > maxCode {
		name = name[:maxCode]
	}
	return name
}

// Transient is back-pressure, never the item's fault: a cancelled or timed-out call, or a database that did not answer.
func Transient(err error) bool {
	var refusal *pgconn.PgError
	if errors.As(err, &refusal) {
		// Connection, rollback (serialization, deadlock), resources, operator intervention, system, lock wait.
		class := refusal.Code[:min(2, len(refusal.Code))]
		return class == "08" || class == "40" || class == "53" || class == "57" || class == "58" ||
			refusal.Code == "55P03"
	}
	var network net.Error
	var connect *pgconn.ConnectError
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, driver.ErrBadConn) || errors.As(err, &network) || errors.As(err, &connect) ||
		pgconn.Timeout(err)
}
