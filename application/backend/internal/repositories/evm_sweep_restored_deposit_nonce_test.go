package repositories_test

import (
	"context"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	"fiatless/internal/evmoutbound"
	"fiatless/internal/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

const restoredDepositHold = "an EVM deposit address's pending nonce is above the gateway's next one, so its sweep waits"

// A point-in-time restore: the native wallet's leg at nonce 0 was sent before the point and the old database's at nonce
// 1 after it, both landed (blocks 3 and 4), and the restored cursor is 1. The node counts 2, pending and at every block
// from 4; the restored scanner stored the first `stored` of the two sends.
func (f *drainFixture) restoreDepositCursor(t *testing.T, stored int) string {
	t.Helper()
	deposit := strings.ToLower(*f.nativeWallet.Address)
	signer := sweepFixtureSignerForWallet(t, f.db, *f.nativeWallet.WalletID)
	to := common.HexToAddress(sweepTreasuryAddress)
	f.world.mu.Lock()
	var hashes []string
	for nonce := range uint64(2) {
		signed, err := types.SignTx(types.NewTx(&types.LegacyTx{
			Nonce: nonce, GasPrice: big.NewInt(drainGasPrice), Gas: drainNativeGas, To: &to, Value: new(big.Int),
		}), types.LatestSignerForChainID(big.NewInt(drainChainID)), signer.GetPrivateKey())
		if err != nil {
			f.world.mu.Unlock()
			t.Fatal(err)
		}
		f.world.sent = append(f.world.sent, signed)
		f.world.landed[signed.Hash()] = int64(3 + nonce)
		hashes = append(hashes, strings.ToLower(signed.Hash().Hex()))
	}
	f.world.nonces[common.HexToAddress(deposit)] = 2
	f.world.mu.Unlock()
	for index, hash := range hashes[:stored] {
		testutil.MustExec(t, f.db, `
			INSERT INTO chain_transactions (
				id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash, state,
				effective_policy_id, effective_policy_version, confirmation_mode, required_confirmation_count,
				current_confirmation_count, remaining_confirmation_count, progress_percent, required_position,
				confirmation_calculated_at, scanner_stale, sender_address, created_at, updated_at)
			SELECT ?, block.blockchain_id, ?, block.id, block.position, block.block_hash, 'detected',
			       head.policy_id, head.policy_version, 'count', ?, 0, ?, 0, block.position + ? - 1, now(), false, ?,
			       now(), now()
			  FROM chain_blocks AS block
			  JOIN confirmation_policy_heads AS head ON head.blockchain_id = block.blockchain_id
			 WHERE block.blockchain_id = ? AND block.position = ? AND block.status = 'canonical'`,
			uuid.New(), hash, drainRequired, drainRequired, drainRequired, deposit, f.asset.BlockchainID, 3+index)
	}
	if got := f.scalar(t, `SELECT count(*) FROM chain_transactions WHERE blockchain_id = ? AND sender_address = ?`,
		f.asset.BlockchainID, deposit); got != int64(stored) {
		t.Fatalf("the scanner holds %d of the address's sends, want %d", got, stored)
	}
	testutil.MustExec(t, f.db, `
		INSERT INTO evm_account_nonce_states (
			id, blockchain_id, address, next_nonce, observed_pending_nonce, observed_at, version, metadata)
		VALUES (?, ?, ?, 1, 1, clock_timestamp(), 0, '{}'::jsonb)`, uuid.New(), f.asset.BlockchainID, deposit)
	return deposit
}

// The deposit's state as "signed nonces | cursor | kept answers as position/account nonce/depth | audit rows".
func (f *drainFixture) restoredDepositState(t *testing.T, deposit string) string {
	t.Helper()
	var signed, proofs, audits []string
	var cursor string
	for _, read := range []struct {
		into  any
		query string
	}{
		{&signed, `SELECT intent.protocol_identity->>'nonce' FROM evm_sweep_signed_transaction_intents AS intent
			JOIN evm_sweep_leg_executions AS execution ON execution.id = intent.evm_sweep_leg_execution_id
			WHERE execution.blockchain_id = ? AND execution.source_address = ? ORDER BY 1`},
		{&cursor, `SELECT next_nonce::text FROM evm_account_nonce_states WHERE blockchain_id = ? AND address = ?`},
		{&proofs, `SELECT block_position || '/' || account_nonce || '/' || followed_reorg_depth
			FROM evm_nonce_consumption_proofs AS proof
			WHERE blockchain_id = ? AND address = ?
			  AND NOT EXISTS (SELECT 1 FROM evm_nonce_proof_retirements AS retired WHERE retired.proof_id = proof.id)
			ORDER BY block_position, account_nonce`},
		{&audits, `SELECT (before_state->>'next_nonce') || '->' || (after_state->>'next_nonce') || ' at ' ||
			(metadata->>'proof_block_position') || ' by ' || actor_type
			FROM audit_events
			WHERE action = 'evm_sweep.deposit_nonce_adopted' AND target_type = 'evm_account_nonce_state'
			  AND metadata->>'blockchain_id' = ?::text AND metadata->>'address' = ? ORDER BY occurred_at`},
	} {
		if err := f.db.Raw(read.query, f.asset.BlockchainID, deposit).Scan(read.into).Error; err != nil {
			t.Fatal(err)
		}
	}
	return fmt.Sprintf("%s | %s | %s | %s", strings.Join(signed, ","), cursor, strings.Join(proofs, ","),
		strings.Join(audits, ","))
}

// Claims as the runtime would, each lease, until done or the deadline; every error a cycle returned.
func (f *drainFixture) claimRestoredDeposit(
	t *testing.T, runtime *gorm.DB, depth uint64, deadline time.Duration, done func() bool,
) []error {
	t.Helper()
	ctx := context.Background()
	f.sweeps = f.runtimeLane(t, runtime, f.world, 6*time.Second, depth)
	f.planAll(t)
	for range 4 {
		if err := f.sweeps.ReserveNext(ctx); err != nil {
			t.Fatal(err)
		}
	}
	var failed []error
	for end := time.Now().Add(deadline); time.Now().Before(end) && !done(); time.Sleep(200 * time.Millisecond) {
		for _, step := range []func(context.Context) error{f.sweeps.ProcessNext, f.sweeps.RecoverExpired} {
			if err := step(ctx); err != nil {
				failed = append(failed, err)
			}
		}
	}
	return failed
}

func (f *drainFixture) depositSends(t *testing.T, deposit string) []uint64 {
	t.Helper()
	var nonces []uint64
	for _, sent := range f.world.Sent() {
		sender, err := types.Sender(types.LatestSignerForChainID(big.NewInt(drainChainID)), sent)
		if err == nil && sender == common.HexToAddress(deposit) {
			nonces = append(nonces, sent.Nonce())
		}
	}
	return nonces
}

// R19B-M3: D's next leg waits named and keeps its reference's answer (2, at block 9); once that answer has sunk and the
// scanner holds both sends, the leg adopts 2 under an audit row and signs and sends there, once.
func TestADepositTheOldDatabaseSweptAfterThePointIsSweptAgainOnceItsCountIsProven(t *testing.T) {
	f := newDrainFixture(t, time.Second, "FOR UPDATE")
	deposit := f.restoreDepositCursor(t, 2)
	logs := captureSweepLaneLog(t)
	reference := drainChainLength + 1 - drainRequired
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		held := f.claimRestoredDeposit(t, runtime, 2, 60*time.Second, func() bool {
			return strings.HasPrefix(f.restoredDepositState(t, deposit), "2 ")
		})
		state := f.restoredDepositState(t, deposit)
		want := fmt.Sprintf("2 | 3 | %d/2/2 | 1->2 at %d by worker", reference, reference)
		if state != want || len(held) != 0 {
			t.Fatalf("D is %q after cycle errors %v; want %q:\n%s", state, held, want, f.sweepReport(t))
		}
		if sends := f.depositSends(t, deposit); fmt.Sprint(sends) != "[0 1 2]" || len(f.world.Refused()) != 0 {
			t.Fatalf("D sent %v, refused %v; want the restored leg sent once at 2", sends, f.world.Refused())
		}
		hold := fmt.Sprintf("address=%s pending_nonce=2 next_nonce=1 account_nonce=2 block_position=%d",
			deposit, reference)
		if logged := logs.String(); !strings.Contains(logged, restoredDepositHold) || !strings.Contains(logged, hold) ||
			!strings.Contains(logged, "the sweep adopts the count once") {
			t.Fatalf("logged %s; want the hold named with %s and its next step", logged, hold)
		}
	})
}

// A count the scanner does not hold, the old database's send unread, adopts nothing: the leg waits named, and its
// second claim, which finds the answer kept and sunk, waits too, with no audit row.
func TestADepositCountTheScannerDoesNotHoldIsNotAdopted(t *testing.T) {
	f := newDrainFixture(t, time.Second, "FOR UPDATE")
	deposit := f.restoreDepositCursor(t, 1)
	logs := captureSweepLaneLog(t)
	reference := drainChainLength + 1 - drainRequired
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		held := f.claimRestoredDeposit(t, runtime, 2, 14*time.Second, func() bool {
			return strings.Count(logs.String(), restoredDepositHold) >= 2
		})
		if state, want := f.restoredDepositState(t, deposit), fmt.Sprintf(" | 1 | %d/2/2 | ", reference); state != want ||
			len(held) != 0 || strings.Count(logs.String(), restoredDepositHold) < 2 {
			t.Fatalf("D is %q after cycle errors %v and %d holds named; want %q, held at both claims:\n%s", state, held,
				strings.Count(logs.String(), restoredDepositHold), want, f.sweepReport(t))
		}
	})
}

// The old database's send still pending: the reference counts 1, so nothing is kept or adopted and no cycle fails.
func TestADepositWhoseOldSendIsStillPendingWaitsKeepingNothing(t *testing.T) {
	t.Parallel()
	f := newDrainFixture(t, time.Second, "FOR UPDATE")
	deposit := f.restoreDepositCursor(t, 1)
	f.world.mu.Lock()
	for hash, position := range f.world.landed {
		if position == 4 {
			delete(f.world.landed, hash)
		}
	}
	f.world.mu.Unlock()
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		held := f.claimRestoredDeposit(t, runtime, 2, 8*time.Second, func() bool { return false })
		if state := f.restoredDepositState(t, deposit); state != " | 1 |  | " || len(held) != 0 {
			t.Fatalf("D is %q after cycle errors %v; want it unsigned at cursor 1, nothing kept", state, held)
		}
	})
}

// A wrong answer kept for D above its count (5 at block 5) would block the adoption for good: the leg's lower answer at
// its newer reference retires it, as the payout lane's read does, and the leg then adopts.
func TestAWrongAnswerKeptForADepositIsRetiredAndTheLegAdopts(t *testing.T) {
	t.Parallel()
	f := newDrainFixture(t, time.Second, "FOR UPDATE")
	deposit := f.restoreDepositCursor(t, 2)
	var block struct {
		ID   uuid.UUID `gorm:"column:id"`
		Hash string    `gorm:"column:block_hash"`
	}
	if err := f.db.Raw(`SELECT id, block_hash FROM chain_blocks WHERE blockchain_id = ? AND position = 5`,
		f.asset.BlockchainID).Scan(&block).Error; err != nil {
		t.Fatal(err)
	}
	if err := evmoutbound.RecordNonceConsumption(f.db, evmoutbound.ConsumedNonceCheck{
		BlockchainID: f.asset.BlockchainID, Address: deposit, Nonce: "4", BlockID: block.ID,
		BlockPosition: 5, BlockHash: block.Hash, ReorgDepth: 2,
	}, 5, "drain-rpc", "a-wrong-provider"); err != nil {
		t.Fatal(err)
	}
	reference := drainChainLength + 1 - drainRequired
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		held := f.claimRestoredDeposit(t, runtime, 2, 40*time.Second, func() bool {
			return strings.HasPrefix(f.restoredDepositState(t, deposit), "2 ")
		})
		if state, want := f.restoredDepositState(t, deposit), fmt.Sprintf("2 | 3 | %d/2/2 | 1->2 at %d by worker",
			reference, reference); state != want || len(held) != 0 {
			t.Fatalf("D is %q after cycle errors %v; want %q", state, held, want)
		}
	})
}

// Without the followed reorg depth no answer ever counts, so none is kept and the leg waits named.
func TestADepositWithoutAReorgDepthKeepsNoAnswer(t *testing.T) {
	t.Parallel()
	f := newDrainFixture(t, time.Second, "FOR UPDATE")
	deposit := f.restoreDepositCursor(t, 2)
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		held := f.claimRestoredDeposit(t, runtime, 0, 8*time.Second, func() bool { return false })
		if state := f.restoredDepositState(t, deposit); state != " | 1 |  | " || len(held) != 0 {
			t.Fatalf("D is %q after cycle errors %v; want it unsigned at cursor 1, nothing kept", state, held)
		}
	})
}
