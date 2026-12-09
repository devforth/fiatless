package evmoutbound

import (
	"math/big"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
)

// Before: the lane read a treasury nonce only where a payout was due, so after a restore a send of the old database
// pending where no restored payout waited went unseen, and the drift it last saw where one did stayed as it was once that
// payout was matched. Now, while a recovery is open, it reads every network whose scanner is current: the drift shows,
// and once the nodes drop that send the next reading clears it and records the network read.
func TestAnOpenRecoveryReadsTheTreasuryNonceWhereNoPayoutIsDue(t *testing.T) {
	t.Parallel()
	fixture := seedPreparationFixture(t)
	confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, proofTip)
	// Pending 1 over a chain nonce of 0: a send no record here names, and no payout waits.
	node := &fakeOutboundNode{nonce: 1, gasPrice: big.NewInt(1_000_000_000), noncesAt: map[common.Hash]uint64{}}
	tick := func() {
		asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node}, func(worker *Worker) {
			cycle(t, worker, 1)
		})
	}
	readings := func() string {
		var read string
		if err := fixture.db.Raw(`SELECT count(*)::text FROM recovery_send_readings WHERE blockchain_id = ?`,
			fixture.blockchainID).Scan(&read).Error; err != nil {
			t.Fatal(err)
		}
		return read
	}
	tick()
	if drifts := loadNonceDrifts(t, fixture.db, fixture.blockchainID); len(drifts) != 0 || len(node.nonceReads) != 0 {
		t.Fatalf("premise: with no recovery the lane read a network where no payout is due: %+v, %d reads", drifts,
			len(node.nonceReads))
	}
	testutil.OpenRecoveryHold(t, fixture.db)
	tick()
	if drifts := loadNonceDrifts(t, fixture.db, fixture.blockchainID); len(drifts) != 1 || drifts[0].Pending != "1" ||
		drifts[0].Next != "0" || readings() != "0" {
		t.Fatalf("during the recovery the pending send is recorded as %+v with %s readings, want pending 1 over next 0",
			drifts, readings())
	}
	node.nonce = 0
	tick()
	if drifts := loadNonceDrifts(t, fixture.db, fixture.blockchainID); len(drifts) != 0 || readings() != "1" {
		t.Fatalf("once the nodes dropped it the drift is %+v with %s readings, want none and the network read", drifts,
			readings())
	}
	if len(node.sent) != 0 {
		t.Fatalf("%d sends went out during the recovery", len(node.sent))
	}
}
