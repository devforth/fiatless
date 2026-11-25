package evmoutbound

import (
	"math/big"
	"strings"
	"testing"
	"time"

	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// What adoption writes when a token is admitted: a newer activated revision, and the checkpoint and every
// asset state moved to it. The payouts keep the revision they were created under.
func adoptANewerRevision(t *testing.T, db *gorm.DB, blockchainID uuid.UUID) {
	t.Helper()
	testutil.MustExec(t, db, `
		INSERT INTO asset_allowlist_revisions (
			blockchain_id, revision, manifest, asset_count, content_hash, created_by, activated_at, created_at)
		VALUES (?, 2, '[]'::jsonb, 0, ?, 'evm-admission-test', CURRENT_TIMESTAMP - interval '1 second',
		        CURRENT_TIMESTAMP - interval '1 second')`,
		blockchainID, "sha256:admission-revision-2-"+blockchainID.String())
	testutil.MustExec(t, db, `UPDATE chain_sync_checkpoints SET allowlist_revision = 2,
		updated_at = clock_timestamp() WHERE blockchain_id = ?`, blockchainID)
	testutil.MustExec(t, db, `UPDATE chain_asset_states SET allowlist_revision = 2,
		updated_at = clock_timestamp() WHERE blockchain_id = ?`, blockchainID)
}

// A queued payout created before an admission is claimed, reserved, signed and sent as before.
func TestAnEVMPayoutQueuedBeforeATokenAdmissionIsStillPaid(t *testing.T) {
	t.Parallel()
	fixture := seedPreparationFixture(t)
	payout := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "1.0")
	fundPreparationAccount(t, fixture, fixture.nativeAssetID, "5")
	adoptANewerRevision(t, fixture.db, fixture.blockchainID)
	node := &fakeOutboundNode{gasPrice: big.NewInt(1_000_000_000)}
	asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node},
		func(worker *Worker) { cycle(t, worker, 1) })
	if got := payoutState(t, fixture, payout); !strings.HasPrefix(got, "broadcast/1/") || len(node.sent) != 1 {
		t.Fatalf("the payout queued before the admission is %s after %d sends, want broadcast/1 after 1",
			got, len(node.sent))
	}
}

// A payout in reconciliation when the admission lands is still reconciled: its exact bytes go out again.
func TestAnEVMPayoutInReconciliationAcrossATokenAdmissionIsStillSent(t *testing.T) {
	t.Parallel()
	fixture := seedReconciliationFixture(t)
	signed := reconciliationTestTransaction(t, fixture.prepared.SignedTransactionBytes())
	adoptANewerRevision(t, fixture.db, fixture.blockchainID)
	// The node never had the bytes, the nonce is still ours and the fee is within the cap: a resend goes out.
	node := evictionNode(signed)
	node.header = underCap(signed)
	asRuntime(t, fixture.preparationFixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node},
		func(worker *Worker) {
			worker.retryDelay = time.Hour
			if err := worker.ReconcileNext(t.Context()); err != nil {
				t.Fatalf("reconcile across the admission: %v", err)
			}
		})
	payout := loadPayoutLane(t, fixture.db, fixture.prepared.WithdrawalID)
	if status := withdrawalCaseStatus(t, fixture.db, fixture.caseID); status != "resolved" ||
		len(node.sent) != 1 || payout.Withdrawal != "broadcast" || payout.Allocation != "broadcast" {
		t.Fatalf("case %s, payout %+v, %d sends: want the case resolved by one exact resend", status, payout,
			len(node.sent))
	}
}
