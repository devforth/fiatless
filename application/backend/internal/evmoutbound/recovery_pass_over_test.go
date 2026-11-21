package evmoutbound

import (
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// R28-MONEY-12: past as many contradictory payouts as one cycle passes over, the next cycle resumes after the last of
// them, so the payouts behind still recover; once none is left after it, the contradictory ones are named again.
func TestThePayoutsBehindMoreContradictoryOnesThanACyclePassesOverStillRecover(t *testing.T) {
	corrupt := seedRecoveryPreparedFixture(t, recoveryTestLease)
	behind := prepareRecoveryFixture(t, seedPreparationNetwork(t, corrupt.db, "10"), recoveryTestLease)
	setRecoveryTrigger(t, corrupt.db, "outbound_broadcast_attempts_identity_guard", false)
	if err := corrupt.db.Exec(`UPDATE outbound_broadcast_attempts SET safe_context = '{"torn":true}'::jsonb
		WHERE id = ?`, corrupt.prepared.BroadcastAttemptID).Error; err != nil {
		t.Fatalf("corrupt the first payout's attempt: %v", err)
	}
	setRecoveryTrigger(t, corrupt.db, "outbound_broadcast_attempts_identity_guard", true)
	waitForRecoveryLeaseExpiry(t, corrupt.db, behind.execution.Lease.WithdrawalID)
	passes := preparedRecoveryPasses
	preparedRecoveryPasses = 1
	t.Cleanup(func() { preparedRecoveryPasses = passes })

	networks := []uuid.UUID{corrupt.blockchainID, behind.blockchainID}
	recover := func() error {
		return corrupt.store.RecoverExpiredPreparedAttemptForNetworks(t.Context(), "pass-over-recoverer", networks)
	}
	named := func(err error) bool {
		return errors.Is(err, ErrInvalidPreparedRecoveryEvidence) &&
			strings.Contains(err.Error(), corrupt.prepared.WithdrawalID.String())
	}
	if err := recover(); !named(err) {
		t.Fatalf("the first cycle = %v, want the contradictory payout named", err)
	}
	assertRecoveryInitialState(t, behind)
	if err := recover(); err != nil {
		t.Fatalf("the next cycle = %v, want it to resume past the contradictory payout and recover the one behind", err)
	}
	assertRecoveryDurableState(t, behind, "pass-over-recoverer", false)
	if err := recover(); !named(err) {
		t.Fatalf("with none left past it, a cycle = %v, want the contradictory payout named again", err)
	}
	assertRecoveryInitialState(t, corrupt)
}
