package app

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/app/chains"
	"github.com/devforth/fiatless/application/backend/internal/applog"
	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	"github.com/devforth/fiatless/application/backend/internal/tasks"
)

// What a treasury used before Fiatless risks, as the log and the network page name it.
const TreasuryUsedBeforeRisk = "this treasury had activity on chain before Fiatless bound it: if anyone else ever " +
	"held its seed, a permit or permission they signed can still move the treasury's money"

// Reads each network's bound treasury once a binding, at the first start and after a network starts over, and warns
// when it was used before; it never blocks the network.
func treasuryFreshnessTask(db *gorm.DB, probes func() []chains.TreasuryFreshnessProbe) tasks.Task {
	delay := time.Minute
	return tasks.Task{
		Name: "treasury-freshness", Timeout: time.Minute, CycleDelay: &delay, Optional: true,
		Do: func(ctx context.Context) error {
			var failures []error
			for _, probe := range probes() {
				failures = append(failures, checkTreasuryFreshness(ctx, db, probe))
			}
			return errors.Join(failures...)
		},
	}
}

// The floor is fixed when this first sees the binding, so the treasury's own later sends never count against it; a
// node that cannot answer leaves the reading for the next pass.
func checkTreasuryFreshness(ctx context.Context, db *gorm.DB, probe chains.TreasuryFreshnessProbe) error {
	var state []struct {
		Address, Recorded string
		Scanned, Floor    *int64
		Read              bool
	}
	if err := db.WithContext(ctx).Raw(`
		SELECT binding.main_address AS address, COALESCE(fresh.main_address, '') AS recorded,
		       (SELECT max(checkpoint.next_position) - 1 FROM chain_sync_checkpoints AS checkpoint
		         WHERE checkpoint.blockchain_id = binding.blockchain_id) AS scanned,
		       fresh.floor_position AS floor, fresh.used_before IS NOT NULL AS read
		  FROM chain_signer_bindings AS binding
		  LEFT JOIN treasury_freshness AS fresh ON fresh.blockchain_id = binding.blockchain_id
		 WHERE binding.blockchain_id = ?`, probe.BlockchainID).Scan(&state).Error; err != nil {
		return err
	}
	if len(state) != 1 {
		return nil
	}
	treasury := state[0]
	if treasury.Recorded == treasury.Address && treasury.Read {
		return nil
	}
	if treasury.Recorded != treasury.Address {
		if treasury.Scanned == nil || *treasury.Scanned < 0 {
			return nil
		}
		if err := db.WithContext(ctx).Exec(`
			INSERT INTO treasury_freshness (blockchain_id, main_address, floor_position) VALUES (?, ?, ?)
			ON CONFLICT (blockchain_id) DO UPDATE
			   SET main_address = EXCLUDED.main_address, floor_position = EXCLUDED.floor_position,
			       used_before = NULL, finding = NULL, checked_at = NULL`,
			probe.BlockchainID, treasury.Address, *treasury.Scanned).Error; err != nil {
			return err
		}
		treasury.Floor = treasury.Scanned
	}
	verdict := probe.Probe.Fresh(ctx, treasury.Address, *treasury.Floor)
	var named *historybackfill.SafeError
	switch {
	case verdict == nil:
		return recordTreasuryFreshness(ctx, db, probe.BlockchainID, treasury.Address, "")
	case errors.As(verdict, &named) &&
		(named.Code == historybackfill.UsedBeforeCode || strings.HasSuffix(named.Code, "_address_too_busy")):
		finding := verdict.Error()
		if named.Cause != nil {
			finding = named.Cause.Error()
		}
		applog.L().Warn("treasury used before Fiatless", "blockchain_id", probe.BlockchainID.String(),
			"address", treasury.Address, "floor", *treasury.Floor, "finding", finding, "risk", TreasuryUsedBeforeRisk)
		return recordTreasuryFreshness(ctx, db, probe.BlockchainID, treasury.Address, finding)
	}
	applog.L().Info("the treasury's past is not read yet", "blockchain_id", probe.BlockchainID.String(),
		"reason", verdict.Error())
	return nil
}

// Only the reading of the address it read: a binding changed meanwhile is read anew.
func recordTreasuryFreshness(ctx context.Context, db *gorm.DB, network uuid.UUID, address, finding string) error {
	return db.WithContext(ctx).Exec(`
		UPDATE treasury_freshness
		   SET used_before = ? <> '', finding = NULLIF(?, ''), checked_at = clock_timestamp()
		 WHERE blockchain_id = ? AND main_address = ?`, finding, finding, network, address).Error
}
