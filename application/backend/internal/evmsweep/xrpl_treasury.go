package evmsweep

import (
	"context"

	"fiatless/internal/applog"
	"fiatless/internal/models"
	"fiatless/internal/sweeps"

	"github.com/google/uuid"
)

const xrplTreasuryRunbookStep = " (DepositsNotSwept in docs/runbooks/lane-backlog-alerts.md)"

var xrplTreasuryRefusals = map[string]struct{ cause, nextStep string }{
	sweeps.XRPLTreasuryUnfunded: {
		"the treasury account does not exist yet, and a payment below the base reserve cannot create it: it would " +
			"be included as tecNO_DST_INSUF_XRP, its fee burned",
		"send the treasury at least the base reserve from outside; smaller consolidations resume once it exists" +
			xrplTreasuryRunbookStep,
	},
	sweeps.XRPLTreasuryNeedsTag: {
		"the treasury sets RequireDest, and a consolidation carries no destination tag: it would be included as " +
			"tecDST_TAG_NEEDED, its fee burned",
		"clear RequireDest on the treasury (AccountSet ClearFlag 1)" + xrplTreasuryRunbookStep,
	},
	sweeps.XRPLTreasuryNeedsAuth: {
		"the treasury sets DepositAuth: a consolidation from a deposit address it did not preauthorize is included " +
			"as tecNO_PERMISSION, its fee burned, and this lane holds every one rather than ask which it did",
		"clear DepositAuth on the treasury (AccountSet ClearFlag 9)" + xrplTreasuryRunbookStep,
	},
}

// Asks the treasury about the plan's amount before any hold: a refusal skips the item uncharged, by name.
func (w *XRPLSweepWorker) treasuryRefuses(
	ctx context.Context, plan models.EVMSweepNativePlan, baseReserveDrops int64,
) (bool, error) {
	amount, err := xrplDropAmount(plan.AmountAtomic.Coefficient())
	if err != nil {
		return false, err
	}
	treasury, readErr := w.planning.node.AccountAtValidatedLedger(ctx, plan.DestinationAddress)
	reason, err := sweeps.XRPLTreasuryRefusal(treasury.Flags, readErr, amount, baseReserveDrops)
	if err != nil || reason == "" {
		if err == nil {
			w.treasuryAccepts(plan)
		}
		return false, err
	}
	if err := w.store.skipXRPLItem(ctx, plan.EVMSweepItemID, reason); err != nil {
		return false, err
	}
	w.treasuryRefused(plan, reason)
	return true, nil
}

// Once per reason until it changes; the skip itself is recorded on every item.
func (w *XRPLSweepWorker) treasuryRefused(plan models.EVMSweepNativePlan, reason string) {
	if previous, _ := w.refusals.Swap(plan.BlockchainID, reason); previous == reason {
		return
	}
	refusal := xrplTreasuryRefusals[reason]
	applog.L().Warn("the XRPL treasury cannot receive consolidations: each waits, uncharged and named "+reason,
		"network_id", plan.BlockchainID, "treasury", plan.DestinationAddress,
		"cause", refusal.cause, "next_step", refusal.nextStep)
}

func (w *XRPLSweepWorker) treasuryAccepts(plan models.EVMSweepNativePlan) {
	if _, was := w.refusals.LoadAndDelete(plan.BlockchainID); was {
		applog.L().Info("the XRPL treasury receives consolidations again", "network_id", plan.BlockchainID)
	}
}

// Uncharged: no hold was taken and no attempt spent.
func (s *Store) skipXRPLItem(ctx context.Context, itemID uuid.UUID, reason string) error {
	result := s.db.WithContext(ctx).Exec(`
		UPDATE evm_sweep_items
		   SET status = 'skipped', skip_reason_code = ?, updated_at = clock_timestamp()
		 WHERE id = ? AND status = 'queued' AND skip_reason_code IS NULL
	`, reason, itemID)
	return requireOneRow(result, "skip an XRPL sweep item the treasury cannot receive", ErrNativeObservationStale)
}
