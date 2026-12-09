package evmoutbound

import (
	"context"
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Each sending address is its own lane: two deposit addresses sign while a treasury payout signs, a gas top-up waits
// behind the payout on the treasury's lane, and a second sweep of one address waits for its first.
func TestSweepsSignInParallelAcrossDepositAddressesAndTopUpsWaitOnTheTreasury(t *testing.T) {
	t.Parallel()
	f := seedSweepFixture(t)
	first, second := f.source(t, 21), f.source(t, 22)
	payoutID := createPreparationWithdrawal(t, f.preparationFixture, f.nativeAssetID, "1")
	firstID := f.sweep(t, f.db, first, f.nativeAssetID, "1", roomyFee, nil)
	secondID := f.sweep(t, f.db, second, f.tokenAssetID, "100", roomyFee, nil)
	topUpID, _ := f.toppedUpSweep(t, f.source(t, 23), "0.001", "100", roomyFee)
	networks := []uuid.UUID{f.blockchainID}
	claim := func(sweeps bool) (*Execution, error) {
		return f.store.claim(t.Context(), "evm-lane-test", time.Minute, networks, sweeps, "")
	}

	payout, err := claim(false)
	if err != nil || payout.Lease.WithdrawalID != payoutID {
		t.Fatalf("the payout claim took %+v, %v", payout, err)
	}
	signing := map[uuid.UUID]bool{}
	for range 2 {
		sweep, err := claim(true)
		if err != nil {
			t.Fatalf("a sweep waited on another address's lane: %v", err)
		}
		signing[sweep.Lease.WithdrawalID] = true
	}
	if !signing[firstID] || !signing[secondID] {
		t.Fatalf("signing sweeps %v, want both deposit addresses at once", signing)
	}
	if top, err := claim(false); !errors.Is(err, ErrNoWithdrawal) {
		t.Fatalf("a gas top-up took the treasury's lane while a payout signed: %+v %v", top, err)
	}
	if state := sweepState(t, f.db, topUpID); state != "queued/0/-/0/0/-" {
		t.Fatalf("the top-up is %s, want queued behind the payout", state)
	}
}

// While one replica's claim of a deposit address is in flight, uncommitted, another replica claims the next address's
// sweep and the treasury's payout without waiting on it; once it ends, its sweep is claimed.
func TestASweepClaimInFlightHoldsBackNoOtherAddress(t *testing.T) {
	t.Parallel()
	f := seedSweepFixture(t)
	first, second := f.source(t, 27), f.source(t, 28)
	firstID := f.sweep(t, f.db, first, f.nativeAssetID, "1", roomyFee, nil)
	secondID := f.sweep(t, f.db, second, f.nativeAssetID, "1", roomyFee, nil)
	payoutID := createPreparationWithdrawal(t, f.preparationFixture, f.nativeAssetID, "1")
	// What a claim holds until it commits: its row, and its address's lane.
	inFlight := f.db.Begin()
	defer inFlight.Rollback()
	testutil.MustExec(t, inFlight, `SELECT 1 FROM withdrawals WHERE id = ? FOR UPDATE`, firstID)
	testutil.MustExec(t, inFlight, `SELECT pg_advisory_xact_lock(hashtextextended(?, 0))`,
		"evm-outbound-lane:"+f.blockchainID.String()+":"+first.lower())
	var inFlightPID int
	if err := inFlight.Raw(`SELECT pg_backend_pid()`).Scan(&inFlightPID).Error; err != nil {
		t.Fatal(err)
	}
	networks := []uuid.UUID{f.blockchainID}
	claim := func(sweeps bool) func() (*Execution, error) {
		return func() (*Execution, error) {
			return f.store.claim(context.Background(), "evm-in-flight-test", time.Minute, networks, sweeps, "")
		}
	}
	if got := claimNeverWaiting(t, f.db, inFlightPID, claim(true)); got.Lease.WithdrawalID != secondID {
		t.Fatalf("beside the claim in flight the sweep instance took %s, want the next address's %s",
			got.Lease.WithdrawalID, secondID)
	}
	if got := claimNeverWaiting(t, f.db, inFlightPID, claim(false)); got.Lease.WithdrawalID != payoutID {
		t.Fatalf("beside the claim in flight the treasury took %s, want its payout %s", got.Lease.WithdrawalID,
			payoutID)
	}
	if err := inFlight.Rollback().Error; err != nil {
		t.Fatal(err)
	}
	if got, err := claim(true)(); err != nil || got.Lease.WithdrawalID != firstID {
		t.Fatalf("once the claim in flight ended the sweep instance took %+v, %v; want %s", got, err, firstID)
	}
}

// One hold for every money movement: an open recovery and an operator's hold on sends keep the sweep instance from
// claiming a sweep, spending no attempt; released, it claims it.
func TestHeldSendsAndAnOpenRecoveryHoldEVMSweeps(t *testing.T) {
	t.Parallel()
	f := seedSweepFixture(t)
	sweepID := f.sweep(t, f.db, f.source(t, 29), f.nativeAssetID, "1", roomyFee, nil)
	claim := func() (*Execution, error) {
		return f.store.claim(t.Context(), "evm-hold-test", time.Minute, []uuid.UUID{f.blockchainID}, true, "")
	}
	held := func(hold string) {
		t.Helper()
		if got, err := claim(); !errors.Is(err, ErrNoWithdrawal) {
			t.Fatalf("under the %s hold the sweep instance claimed %+v, %v; want no work", hold, got, err)
		}
		if state := sweepState(t, f.db, sweepID); state != "queued/0/-/0/0/-" {
			t.Fatalf("under the %s hold the sweep is %s, want queued with no attempt spent", hold, state)
		}
	}
	accept := testutil.OpenRecoveryHold(t, f.db)
	held("recovery")
	accept()
	audit := uuid.New()
	testutil.MustExec(t, f.db, `
		INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata, occurred_at)
		VALUES (?, 'admin_user', 'cli:evm-hold-test', 'payout_sends.held', 'payout_send_holds', 'singleton', '{}',
		        now())`, audit)
	testutil.MustExec(t, f.db, `INSERT INTO payout_send_holds (held_by, hold_reason, audit_event_id)
		VALUES ('cli:evm-hold-test', 'a test hold', ?)`, audit)
	held("sends")
	testutil.MustExec(t, f.db, `DELETE FROM payout_send_holds`)
	if got, err := claim(); err != nil || got.Lease.WithdrawalID != sweepID {
		t.Fatalf("with no hold the sweep instance claimed %+v, %v; want %s", got, err, sweepID)
	}
}

// Runs claim while polling for a session of the test's database that the claim in flight blocks: the claim answers
// without one.
func claimNeverWaiting(t *testing.T, db *gorm.DB, inFlight int, claim func() (*Execution, error)) *Execution {
	t.Helper()
	type answer struct {
		execution *Execution
		err       error
	}
	done := make(chan answer, 1)
	go func() {
		execution, err := claim()
		done <- answer{execution, err}
	}()
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		select {
		case got := <-done:
			if got.err != nil {
				t.Fatalf("the claim: %v", got.err)
			}
			return got.execution
		default:
		}
		var waiting int64
		// Blocked by the claim in flight alone: a commit's NOTIFY waits on a lock every test database shares.
		if err := db.Raw(`SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'
			  AND ? = ANY(pg_blocking_pids(pid))`, inFlight).Scan(&waiting).Error; err != nil {
			t.Fatal(err)
		}
		if waiting > 0 || time.Now().After(deadline) {
			t.Fatalf("the claim waited on the claim in flight (%d sessions waiting on a lock)", waiting)
		}
	}
}

// A sweep prepares beside a payout's send on the same token and native accounts, so both lock them in one order, by
// id: a send holding one account and asking for the other never meets a sweep holding the other.
func TestASweepsPreparationLocksTheAccountsAsTheSendGateDoes(t *testing.T) {
	t.Parallel()
	f := seedSweepFixture(t)
	source := f.source(t, 26)
	f.sweep(t, f.db, source, f.tokenAssetID, "100", roomyFee, nil)
	var native uuid.UUID
	if err := f.db.Raw(`SELECT id FROM ledger_accounts WHERE chain_asset_id = ?`, f.nativeAssetID).
		Row().Scan(&native); err != nil {
		t.Fatal(err)
	}
	// The token's account takes an id that orders the two accounts against their assets' order.
	token := uuid.MustParse("00000000-0000-0000-0000-000000000001")
	if strings.Compare(f.tokenAssetID.String(), f.nativeAssetID.String()) < 0 {
		token = uuid.MustParse("ffffffff-ffff-ffff-ffff-ffffffffffff")
	}
	testutil.MustExec(t, f.db, `
		INSERT INTO ledger_accounts (id, blockchain_id, chain_asset_id, status, metadata)
		VALUES (?, ?, ?, 'active', '{}'::jsonb)`, token, f.blockchainID, f.tokenAssetID)
	first, second := native, token
	if strings.Compare(token.String(), native.String()) < 0 {
		first, second = token, native
	}
	execution, err := f.store.claim(t.Context(), "evm-lock-order", time.Minute, []uuid.UUID{f.blockchainID}, true,
		"")
	if err != nil {
		t.Fatal(err)
	}
	signer, err := f.keys.Signer(t.Context(), outbound.DepositKey{
		WalletID: source.walletID, DerivationPath: source.path, Address: source.lower(),
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	pool, err := f.db.DB()
	if err != nil {
		t.Fatal(err)
	}
	send, err := pool.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer send.Rollback()
	if _, err := send.ExecContext(ctx, `SELECT 1 FROM ledger_accounts WHERE id = $1 FOR UPDATE`, first); err != nil {
		t.Fatal(err)
	}
	prepared := make(chan error, 1)
	go func() {
		_, err := f.store.PrepareSignedAttempt(ctx, execution.Lease, signer, SignedAttemptEstimate{
			GasLimit: 60_000, LegacyGasPrice: big.NewInt(1_000_000_000), ProviderID: preparationProviderID,
		})
		prepared <- err
	}()
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		var waiting int64
		if err := f.db.Raw(`SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock' AND wait_event <> 'advisory'`).
			Scan(&waiting).Error; err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			break
		}
		if len(prepared) > 0 || time.Now().After(deadline) {
			t.Fatal("the sweep's preparation never waited on the send's account")
		}
	}
	if _, err := send.ExecContext(ctx, `SELECT 1 FROM ledger_accounts WHERE id = $1 FOR UPDATE`, second); err != nil {
		t.Fatalf("the send, holding one account, met the sweep holding the other: %v", err)
	}
	if err := send.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-prepared; err != nil {
		t.Fatalf("the sweep prepared after the send: %v", err)
	}
}

// ATTACK S3 (2): the allocator itself refuses a nonce allocated at another address than its nonce state's, before
// the cross-family guard the old sweep tables need, so dropping that guard with them drops no fence.
func TestTheAllocatorRefusesANonceAtAnotherAddressThanItsState(t *testing.T) {
	t.Parallel()
	f := seedSweepFixture(t)
	source := f.source(t, 25)
	f.sweep(t, f.db, source, f.nativeAssetID, "1", roomyFee, nil)
	execution, err := f.store.claim(t.Context(), "evm-allocator-test", time.Minute, []uuid.UUID{f.blockchainID}, true,
		"")
	if err != nil {
		t.Fatal(err)
	}
	seedNonceCursor(t, f.preparationFixture, 0)
	err = f.db.Exec(`
		INSERT INTO evm_nonce_allocations (
			id, nonce_state_id, blockchain_id, address, withdrawal_id, generation, nonce, allocation_fencing_token,
			withdrawal_fencing_token, allocated_by, status)
		SELECT gen_random_uuid(), state.id, state.blockchain_id, ?, ?, ?, 0, 1, ?, ?, 'allocated'
		  FROM evm_account_nonce_states AS state WHERE state.blockchain_id = ? AND state.address = ?`,
		source.lower(), execution.Lease.WithdrawalID, execution.Lease.AttemptCount, execution.Lease.FencingToken,
		execution.Lease.Owner, f.blockchainID, f.signerAddress).Error
	if err == nil || !strings.Contains(err.Error(), "EVM nonce state identity does not match allocation") {
		t.Fatalf("an allocation at the deposit over the treasury's nonce state was answered %v, want the "+
			"allocator's identity refusal", err)
	}
}

// The sweep's claim takes the lane lock the payout lane's own key names for the deposit address, byte for byte, and
// a treasury payout's claim is not held behind it.
func TestASweepClaimLocksItsDepositAddressesLaneKey(t *testing.T) {
	t.Parallel()
	f := seedSweepFixture(t)
	source := f.source(t, 24)
	sweepID := f.sweep(t, f.db, source, f.nativeAssetID, "1", roomyFee, nil)
	payoutID := createPreparationWithdrawal(t, f.preparationFixture, f.nativeAssetID, "1")
	ctx := context.Background()
	pool, err := f.db.DB()
	if err != nil {
		t.Fatal(err)
	}
	holder, err := pool.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	laneKey := "evm-outbound-lane:" + f.blockchainID.String() + ":" + source.lower()
	if _, err := holder.ExecContext(ctx, `SELECT pg_advisory_lock(hashtextextended($1, 0))`, laneKey); err != nil {
		t.Fatal(err)
	}
	type claimed struct {
		execution *Execution
		err       error
	}
	result, done := make(chan claimed, 1), make(chan error, 1)
	go func() {
		execution, err := f.store.claim(ctx, "evm-lane-key-test", time.Minute, []uuid.UUID{f.blockchainID}, true, "")
		result <- claimed{execution, err}
		done <- err
	}()
	waitForAdvisoryWaiters(t, f.db, 1, done, "the sweep claim")
	payout, err := f.store.claim(ctx, "evm-lane-key-test", time.Minute, []uuid.UUID{f.blockchainID}, false, "")
	if err != nil || payout.Lease.WithdrawalID != payoutID {
		t.Fatalf("the treasury's payout waited behind a deposit address's lane: %+v %v", payout, err)
	}
	if _, err := holder.ExecContext(ctx, `SELECT pg_advisory_unlock(hashtextextended($1, 0))`, laneKey); err != nil {
		t.Fatal(err)
	}
	if got := <-result; got.err != nil || got.execution.Lease.WithdrawalID != sweepID {
		t.Fatalf("the sweep claim after its lane was free = %+v, %v", got.execution, got.err)
	}
}
