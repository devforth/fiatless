package evmoutbound

import (
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/models"
)

// A nonce drift writes its code on every queued payout of the network; api/facts.json lists it by the merchant API's
// reason, so the console says why they wait, not an error.
func TestTheConsoleSaysWhyAPayoutWaitsOnTheTreasurysNonce(t *testing.T) {
	t.Parallel()
	if treasuryNonceDriftCode != string(models.WithdrawalWaitingTreasuryNonceDrift) {
		t.Errorf("the lane stamps %q, but the waiting codes the console describes name %q",
			treasuryNonceDriftCode, models.WithdrawalWaitingTreasuryNonceDrift)
	}
}
