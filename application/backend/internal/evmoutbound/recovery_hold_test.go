package evmoutbound

import (
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/withdrawalreaper"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
)

// A restored database may queue a payout its old self already sent: no claim while the recovery is open, no attempt spent.
func TestStoreClaimWaitsWhileARecoveryIsOpen(t *testing.T) {
	t.Parallel()
	fixture := seedStoreFixture(t, fixtureOptions{
		withdrawals: 1, runtimeActivate: -time.Minute, signerActivate: -time.Minute,
	})
	accept := testutil.OpenRecoveryHold(t, fixture.db)
	if execution, err := fixture.store.claimAllNetworks(t.Context(), "recovery-held-worker", time.Minute); !errors.Is(err, ErrNoWithdrawal) || execution != nil {
		t.Fatalf("claim during the recovery = execution:%#v err:%v, want ErrNoWithdrawal", execution, err)
	}
	var state string
	if err := fixture.db.Raw(`SELECT status || '/' || attempt_count FROM withdrawals WHERE id = ?`,
		fixture.withdrawalIDs[0]).Scan(&state).Error; err != nil || state != "queued/0" {
		t.Fatalf("the held payout is %s (%v), want queued with no attempt spent", state, err)
	}
	accept()
	execution, err := fixture.store.claimAllNetworks(t.Context(), "recovery-held-worker", time.Minute)
	if err != nil || execution == nil || execution.Lease.WithdrawalID != fixture.withdrawalIDs[0] {
		t.Fatalf("claim after the recovery = execution:%#v err:%v", execution, err)
	}
}

// An operator's hold on payout sends (Hold sends, for a planned backup): no claim, no attempt spent, until released.
func TestStoreClaimWaitsWhileAnOperatorHoldsPayoutSends(t *testing.T) {
	t.Parallel()
	fixture := seedStoreFixture(t, fixtureOptions{
		withdrawals: 1, runtimeActivate: -time.Minute, signerActivate: -time.Minute,
	})
	audit := uuid.New()
	testutil.MustExec(t, fixture.db, `
		INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata, occurred_at)
		VALUES (?, 'admin_user', 'cli:alice', 'payout_sends.held', 'payout_sends', 'every network', '{}', now())`, audit)
	testutil.MustExec(t, fixture.db, `INSERT INTO payout_send_holds (held_by, hold_reason, audit_event_id)
		VALUES ('cli:alice', 'a backup', ?)`, audit)
	if execution, err := fixture.store.claimAllNetworks(t.Context(), "send-held-worker", time.Minute); !errors.Is(err, ErrNoWithdrawal) || execution != nil {
		t.Fatalf("claim while sends are held = execution:%#v err:%v, want ErrNoWithdrawal", execution, err)
	}
	var state string
	if err := fixture.db.Raw(`SELECT status || '/' || attempt_count FROM withdrawals WHERE id = ?`,
		fixture.withdrawalIDs[0]).Scan(&state).Error; err != nil || state != "queued/0" {
		t.Fatalf("the held payout is %s (%v), want queued with no attempt spent", state, err)
	}
	testutil.MustExec(t, fixture.db, `DELETE FROM payout_send_holds`)
	execution, err := fixture.store.claimAllNetworks(t.Context(), "send-held-worker", time.Minute)
	if err != nil || execution == nil || execution.Lease.WithdrawalID != fixture.withdrawalIDs[0] {
		t.Fatalf("claim after the release = execution:%#v err:%v", execution, err)
	}
}

// recovery-accept takes the lane's checked treasury nonce as its proof that no transaction of the old database is
// still coming or unread: an EVM send never expires. Only a nonce the lane would sign at counts. A restored payout
// with every attempt spent is read too: its last attempt may be the transaction still coming.
func TestARecoveryTakesOnlyACheckedTreasuryNonce(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		node      *fakeOutboundNode
		exhausted bool
		want      int64
	}{
		"an unproven pending nonce above the cursor": {node: &fakeOutboundNode{nonce: 1}},
		"a cursor the confirmed block could not check": {
			node: &fakeOutboundNode{nonceErr: errors.New("missing trie node")}},
		"a cursor the confirmed block shows free": {node: &fakeOutboundNode{}, want: 1},
		"a pending nonce spent below the followed reorg depth": {node: &fakeOutboundNode{nonce: 1, canonicalNonce: 1},
			want: 1},
		"a free cursor behind a payout with every attempt spent": {node: &fakeOutboundNode{}, exhausted: true,
			want: 1},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := seedPreparationFixture(t)
			confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, proofTip)
			withdrawalID, attempts := uuid.New(), "queued/10/"
			if tc.exhausted {
				testutil.MustExec(t, fixture.db, `
					INSERT INTO withdrawals (id, blockchain_id, chain_asset_id, amount,
					                         destination_type, destination_address, fee_policy, status,
					                         requested_by, attempt_count, max_attempts, next_attempt_at, external_id)
					VALUES (?, ?, ?, 1, 'address', ?, 'normal', 'queued', 'evm-prepare-test', 10, 10,
					        clock_timestamp() - interval '1 minute', gen_random_uuid()::text)`,
					withdrawalID, fixture.blockchainID, fixture.nativeAssetID, storeDestination)
			} else {
				withdrawalID, attempts = createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "1.0"), "queued/0/"
			}
			fundPreparationAccount(t, fixture, fixture.nativeAssetID, "5")
			accept := testutil.OpenRecoveryHold(t, fixture.db)
			tc.node.gasPrice, tc.node.noncesAt = big.NewInt(1_000_000_000), map[common.Hash]uint64{}
			asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: tc.node}, func(worker *Worker) {
				cycle(t, worker, 2)
			})
			var readings int64
			if err := fixture.db.Raw(`SELECT count(*) FROM recovery_send_readings WHERE blockchain_id = ?`,
				fixture.blockchainID).Scan(&readings).Error; err != nil {
				t.Fatal(err)
			}
			if readings != tc.want {
				t.Fatalf("%d readings for the recovery, want %d", readings, tc.want)
			}
			if state := payoutState(t, fixture, withdrawalID); !strings.HasPrefix(state, attempts) || len(tc.node.sent) != 0 {
				t.Fatalf("the payout is %s and %d sends went out during the recovery", state, len(tc.node.sent))
			}
			if !tc.exhausted {
				return
			}
			// Once accepted, a spent payout is the reaper's: the lane reads nothing for it.
			accept()
			tc.node.balanceReads = nil
			asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: tc.node}, func(worker *Worker) {
				cycle(t, worker, 1)
			})
			if len(tc.node.balanceReads) != 0 {
				t.Fatalf("the lane read the treasury %d times for a spent payout after the recovery",
					len(tc.node.balanceReads))
			}
		})
	}
}

// Its last attempt was claimed before the point and may have paid after it: while a recovery is open the expired claim
// goes back to the queue for recovery-match-payout instead of failing as unsent; once it is accepted the reaper fails it.
func TestAnExhaustedUnsignedClaimWaitsForTheRecovery(t *testing.T) {
	t.Parallel()
	fixture := seedUnsignedRecoveryFixture(t, 1, unsignedRecoveryTestLease)
	accept := testutil.OpenRecoveryHold(t, fixture.db)
	waitForRecoveryLeaseExpiry(t, fixture.db, fixture.execution.Lease.WithdrawalID)
	if err := fixture.store.recoverExpiredUnsignedClaimAllNetworks(t.Context(), "exhausted-unsigned-recovery"); err != nil {
		t.Fatalf("recover the exhausted claim during the recovery: %v", err)
	}
	assertUnsignedRecoveryStatus(t, fixture, "queued", 0)
	reaper, err := withdrawalreaper.NewStore(fixture.db)
	if err != nil {
		t.Fatal(err)
	}
	networks := []uuid.UUID{fixture.blockchainID}
	if failed, err := reaper.FailExhausted(t.Context(), networks, 10); err != nil || failed != 0 {
		t.Fatalf("the reaper failed %d payouts during the recovery (%v)", failed, err)
	}
	accept()
	if failed, err := reaper.FailExhausted(t.Context(), networks, 10); err != nil || failed != 1 {
		t.Fatalf("the reaper failed %d payouts after the recovery (%v), want the spent one", failed, err)
	}
	assertUnsignedRecoveryStatus(t, fixture, "failed", 1)
}
