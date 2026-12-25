package evmoutbound

import (
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// A settled payout's nonce allocation is frozen whole by its guard alone, now that no terminal time marks it.
func TestASettledNonceAllocationIsFrozen(t *testing.T) {
	t.Parallel()
	fixture := seedCanonicalSettlementFixture(
		t, models.ChainTransactionStateConfirmed, true, true, true, testSignerAddress,
	)
	settled, err := fixture.broadcast.store.processNextCanonicalWithdrawalAllNetworks(t.Context(), "freeze-settlement")
	if err != nil || !settled.Settled || settled.Status != models.WithdrawalStatusConfirmed {
		t.Fatalf("settle the payout: result=%+v err=%v", settled, err)
	}
	allocation := fixture.broadcast.prepared.NonceAllocationID
	var status string
	if err := fixture.broadcast.db.Raw(`SELECT status FROM evm_nonce_allocations WHERE id = ?`, allocation).
		Scan(&status).Error; err != nil || status != string(testutil.EVMNonceAllocationStatusConfirmed) {
		t.Fatalf("the settled payout's allocation is %q (%v), want confirmed", status, err)
	}
	// A column no other arm of the guard reads: only the terminal freeze can refuse it.
	testutil.RequireRefusal(t, fixture.broadcast.db.Exec(`
		UPDATE evm_nonce_allocations SET updated_at = updated_at + interval '1 second' WHERE id = ?`, allocation).Error,
		"55000", "terminal EVM nonce allocations are immutable", "touch a confirmed allocation")
}
