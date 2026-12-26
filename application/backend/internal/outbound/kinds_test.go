package outbound

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
)

// The treasury's key pays payouts and gas top-ups, a deposit key sweeps: neither instance ever claims the other's rows.
func TestEachInstanceClaimsOnlyTheKindsItsKeySigns(t *testing.T) {
	t.Parallel()
	f := newKindsFixture(t)
	payout := f.payout(t, f.native, "2.5")
	wallet, address := f.depositWallet(t)
	topUp, tokenSweep := f.topUp(t, wallet, address, "1.1")
	other, otherAddress := f.depositWallet(t)
	nativeSweep := f.sweep(t, f.native, other, otherAddress, "3")

	var swept []Lease
	for _, want := range []uuid.UUID{tokenSweep, nativeSweep} {
		lease := f.claim(t, true)
		if lease.WithdrawalID != want {
			t.Fatalf("the sweep instance claimed %s, want %s", lease.WithdrawalID, want)
		}
		swept = append(swept, lease)
	}
	if _, err := f.claimOn(f.store, true); !errors.Is(err, ErrNoWork) {
		t.Fatalf("the sweep instance's third claim = %v, want no work: it claimed a payout or a top-up", err)
	}
	// Queued again, so the treasury's instance passes them over rather than finding them taken.
	for _, lease := range swept {
		if err := f.store.ReleaseClaim(context.Background(), lease, 0, "kinds_test"); err != nil {
			t.Fatalf("release the sweep's claim: %v", err)
		}
	}
	for _, want := range []uuid.UUID{payout, topUp} {
		if got := f.claim(t, false).WithdrawalID; got != want {
			t.Fatalf("the treasury's instance claimed %s, want %s", got, want)
		}
	}
	if _, err := f.claimOn(f.store, false); !errors.Is(err, ErrNoWork) {
		t.Fatalf("the treasury's instance's third claim = %v, want no work", err)
	}
}

// A token the treasury cannot send (its issuer froze it) is not swept in, unclaimed; native is never held so.
func TestASweepOfATokenTheTreasuryCannotSendWaitsUnclaimed(t *testing.T) {
	t.Parallel()
	f := newKindsFixture(t)
	wallet, address := f.depositWallet(t)
	tokenSweep := f.sweep(t, f.token, wallet, address, "5")
	other, otherAddress := f.depositWallet(t)
	nativeSweep := f.sweep(t, f.native, other, otherAddress, "3")
	for _, asset := range []uuid.UUID{f.token, f.native} {
		testutil.MustExec(t, f.db, `INSERT INTO treasury_transfer_refusals (blockchain_id, chain_asset_id) VALUES (?, ?)`,
			f.network, asset)
	}
	if got := f.claim(t, true).WithdrawalID; got != nativeSweep {
		t.Fatalf("claimed %s, want the native sweep %s", got, nativeSweep)
	}
	if _, err := f.claimOn(f.store, true); !errors.Is(err, ErrNoWork) {
		t.Fatalf("the refused token's sweep: %v, want no work", err)
	}
	if got := f.count(t, `SELECT attempt_count FROM withdrawals WHERE id = ?`, tokenSweep); got != 0 {
		t.Fatalf("the waiting token sweep spent %d attempts", got)
	}
	testutil.MustExec(t, f.db, `DELETE FROM treasury_transfer_refusals WHERE chain_asset_id = ?`, f.token)
	if got := f.claim(t, true).WithdrawalID; got != tokenSweep {
		t.Fatalf("claimed %s once the refusal lifted, want the token sweep %s", got, tokenSweep)
	}
}

// One hold for every money movement: an operator's hold on sends and an open recovery hold sweeps and top-ups too.
func TestHeldSendsAndAnOpenRecoveryHoldEveryKind(t *testing.T) {
	t.Parallel()
	f := newKindsFixture(t)
	wallet, address := f.depositWallet(t)
	f.topUp(t, wallet, address, "1.1")
	held := func(hold string) {
		t.Helper()
		for _, sweeps := range []bool{false, true} {
			if _, err := f.claimOn(f.store, sweeps); !errors.Is(err, ErrNoWork) {
				t.Fatalf("under the %s hold the claim (sweeps %t) = %v, want no work", hold, sweeps, err)
			}
		}
	}
	accept := testutil.OpenRecoveryHold(t, f.db)
	held("recovery")
	accept()
	audit := uuid.New()
	testutil.MustExec(t, f.db, `
		INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata, occurred_at)
		VALUES (?, 'admin_user', 'cli:kinds-test', 'payout_sends.held', 'payout_send_holds', 'singleton', '{}', now())`,
		audit)
	testutil.MustExec(t, f.db, `INSERT INTO payout_send_holds (held_by, hold_reason, audit_event_id)
		VALUES ('cli:kinds-test', 'a test hold', ?)`, audit)
	held("sends")
	testutil.MustExec(t, f.db, `DELETE FROM payout_send_holds`)
	f.claim(t, false)
	f.claim(t, true)
}

// An incident's outflow that already paid a payout or a gas top-up holds it; a sweep leaves a deposit address, so the
// same rule never holds one, even beside an incident that moved exactly its amount.
func TestARepeatHoldWaitsAPayoutAndAGasTopUpButNeverASweep(t *testing.T) {
	t.Parallel()
	f := newKindsFixture(t)
	f.payout(t, f.native, "2.5")
	wallet, address := f.depositWallet(t)
	_, tokenSweep := f.topUp(t, wallet, address, "1.1")
	other, otherAddress := f.depositWallet(t)
	nativeSweep := f.sweep(t, f.native, other, otherAddress, "3")

	outflow := f.confirm(t, kindsHash(9000), kindsTreasury, "0", true)
	for index, moved := range []struct{ from, to, amount string }{
		{kindsTreasury, kindsDestination, "2.5"}, {kindsTreasury, address, "1.1"}, {otherAddress, kindsTreasury, "3"},
	} {
		f.transfer(t, outflow, index, moved.from, moved.to, moved.amount)
	}
	testutil.MustExec(t, f.db, `
		INSERT INTO treasury_incidents (blockchain_id, chain_transaction_id, wallet_id, chain_asset_id, amount, kind)
		VALUES (?, ?, ?, ?, -3.6, 'outside_outflow')`, f.network, outflow, wallet, f.native)

	if _, err := f.claimOn(f.store, false); !errors.Is(err, ErrNoWork) {
		t.Fatalf("the treasury's claim beside the incident = %v, want no work: it repeated a paid outflow", err)
	}
	for _, want := range []uuid.UUID{tokenSweep, nativeSweep} {
		if got := f.claim(t, true).WithdrawalID; got != want {
			t.Fatalf("the sweep instance claimed %s, want %s", got, want)
		}
	}
}

// A transfer event of the transaction: from's debit and to's credit of the native amount, as the decoder writes them.
func (f *kindsFixture) transfer(t *testing.T, transaction uuid.UUID, index int, from, to, amount string) {
	t.Helper()
	key := "tron:" + transaction.String() + ":transfer:" + string(rune('a'+index))
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id, event_key, tx_id,
			event_kind, source, status, finality, allowlist_revision, event_time, created_at, updated_at
		) SELECT gen_random_uuid(), landed.blockchain_id, landed.inclusion_block_id, landed.inclusion_position,
		         landed.inclusion_block_hash, landed.id, ?, landed.tx_hash, 'tron_native_transfer', 'node', 'canonical',
		         'finalized', 1, now(), now(), now()
		    FROM chain_transactions AS landed WHERE landed.id = ?`, key, transaction)
	for effect, side := range []struct{ address, amount string }{{from, "-" + amount}, {to, amount}} {
		testutil.MustExec(t, f.db, `
			INSERT INTO chain_effects (
				id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address, amount, raw_amount, kind
			) SELECT gen_random_uuid(), event.blockchain_id, event.id, ?, ?, ?, ?, ?::numeric,
			         trim_scale(?::numeric * 1000000)::text, 'balance_delta'
			    FROM chain_events AS event WHERE event.blockchain_id = ? AND event.event_key = ?`,
			"side:"+side.address, effect, f.native, side.address, side.amount, side.amount, f.network, key)
	}
}

// A sweep moves what its policy sweeps, signs only while that policy stands, and holds it so it cannot go mid-signing.
func TestASweepSignsOnlyWhileItsPolicyStands(t *testing.T) {
	t.Parallel()
	f := newKindsFixture(t)
	wallet, address := f.depositWallet(t)
	f.sweep(t, f.native, wallet, address, "3")
	f.payout(t, f.native, "1")
	testutil.MustExec(t, f.db, `UPDATE chain_assets SET withdraw_enabled = false WHERE id = ?`,
		f.native)

	lease := f.claim(t, true)
	if _, err := f.claimOn(f.store, false); !errors.Is(err, ErrNotAdmitted) {
		t.Fatalf("a payout of an asset withdrawals left: %v, want it not admitted", err)
	}

	signing := f.db.Begin()
	defer signing.Rollback()
	if err := admitted(signing, lease); err != nil {
		t.Fatalf("the sweep under its policy: %v", err)
	}
	removal := f.db.Begin()
	defer removal.Rollback()
	testutil.MustExec(t, removal, `SET LOCAL lock_timeout = '200ms'`)
	err := removal.Exec(`DELETE FROM chain_sweep_policies WHERE chain_asset_id = ?`, f.native).Error
	testutil.RequireRefusal(t, err, "55P03", "", "removing the policy a sweep is signing under") // the lock alone
	removal.Rollback()
	signing.Rollback()

	testutil.MustExec(t, f.db, `DELETE FROM chain_sweep_policies WHERE chain_asset_id = ?`, f.native)
	if err := f.db.Transaction(func(tx *gorm.DB) error { return admitted(tx, lease) }); !errors.Is(err, ErrNotAdmitted) {
		t.Fatalf("a sweep whose policy is gone: %v, want it not admitted", err)
	}
}

// While one replica's claim of a sweep is in flight, uncommitted, another replica's claim takes the next sweep and the
// treasury's instance its payout, neither waiting on it.
func TestAClaimInFlightHoldsBackNoOtherClaim(t *testing.T) {
	t.Parallel()
	f := newKindsFixture(t)
	wallet, address := f.depositWallet(t)
	first := f.sweep(t, f.native, wallet, address, "3")
	other, otherAddress := f.depositWallet(t)
	second := f.sweep(t, f.native, other, otherAddress, "3")
	payout := f.payout(t, f.native, "2.5")
	inFlight := f.db.Begin()
	defer inFlight.Rollback()
	testutil.MustExec(t, inFlight, `SELECT 1 FROM withdrawals WHERE id = ? FOR UPDATE`, first)
	var inFlightPID int
	if err := inFlight.Raw(`SELECT pg_backend_pid()`).Scan(&inFlightPID).Error; err != nil {
		t.Fatal(err)
	}
	for _, want := range []struct {
		sweeps bool
		id     uuid.UUID
	}{{true, second}, {false, payout}} {
		if got := f.claimNeverWaiting(t, want.sweeps, inFlightPID); got.WithdrawalID != want.id {
			t.Fatalf("beside the claim in flight (sweeps %t) took %s, want %s", want.sweeps, got.WithdrawalID, want.id)
		}
	}
}

// Claims while polling for a session of the test's database that the claim in flight blocks: the claim answers without
// one. A commit's NOTIFY waits on a lock every test database shares, so a wait on anything else is no wait on it.
func (f *kindsFixture) claimNeverWaiting(t *testing.T, sweeps bool, inFlight int) Lease {
	t.Helper()
	type answer struct {
		lease Lease
		err   error
	}
	done := make(chan answer, 1)
	go func() {
		lease, err := f.claimOn(f.store, sweeps)
		done <- answer{lease, err}
	}()
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		select {
		case got := <-done:
			if got.err != nil {
				t.Fatalf("the claim (sweeps %t): %v", sweeps, got.err)
			}
			return got.lease
		default:
		}
		if waiting := f.count(t, `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock' AND ? = ANY(pg_blocking_pids(pid))`,
			inFlight); waiting > 0 || time.Now().After(deadline) {
			t.Fatalf("the claim (sweeps %t) waited on the claim in flight (%d waiting)", sweeps, waiting)
		}
	}
}

// A sweep its lane can no longer sign as planned ends at its claim, unsigned, uncharged and named, rather than parking
// for every attempt in front of the sweeps behind it; the next claim takes the next sweep.
func TestASweepThatNoLongerLoadsEndsAtItsClaim(t *testing.T) {
	t.Parallel()
	f := newKindsFixture(t)
	wallet, address := f.depositWallet(t)
	ended := f.sweep(t, f.token, wallet, address, "5")
	other, otherAddress := f.depositWallet(t)
	next := f.sweep(t, f.native, other, otherAddress, "3")
	testutil.MustExec(t, f.db, `DELETE FROM chain_sweep_policies WHERE chain_asset_id = ?`, f.token)

	if _, err := f.claimOn(f.store, true); !errors.Is(err, ErrNoWork) {
		t.Fatalf("the claim of a sweep whose policy is gone = %v, want it ended and no work", err)
	}
	state := `SELECT status || '/' || attempt_count || '/' || COALESCE(failure_code, '-') || '/' ||
		(SELECT count(*) FROM withdrawal_reservations WHERE withdrawal_id = w.id) || '/' ||
		(SELECT count(*) FROM signed_transaction_intents WHERE withdrawal_id = w.id) FROM withdrawals AS w WHERE id = ?`
	if got := f.text(t, state, ended); got != "failed/1/"+SweepNotAdmittedCode+"/0/0" {
		t.Fatalf("the sweep whose policy is gone is %s, want ended unsigned and uncharged", got)
	}
	if got := f.text(t, state, next); got != "queued/0/-/0/0" {
		t.Fatalf("the sweep behind it is %s, want untouched", got)
	}
	if got := f.claim(t, true).WithdrawalID; got != next {
		t.Fatalf("the next claim took %s, want the sweep behind %s", got, next)
	}
}

// The policy doors lock the asset's state, then its policy; a sweep's signing takes them in that order too, so one
// waiting on the other never holds what the other waits for.
func TestASweepLocksItsAssetBeforeItsPolicyAsThePolicyDoorsDo(t *testing.T) {
	t.Parallel()
	f := newKindsFixture(t)
	wallet, address := f.depositWallet(t)
	f.sweep(t, f.native, wallet, address, "3")
	lease := f.claim(t, true)

	ctx := context.Background()
	door := f.db.Begin()
	defer door.Rollback()
	testutil.MustExec(t, door, `SELECT 1 FROM chain_assets WHERE id = ? FOR NO KEY UPDATE`, f.native)

	// Sent without waiting for its answer, so the signing blocks on the server while this test acts as the door.
	signing, err := pgconn.Connect(ctx, testutil.PostgresRoleDSN(t, f.db, testutil.PostgresRuntimeRole))
	if err != nil {
		t.Fatal(err)
	}
	defer signing.Close(ctx)
	source := ExecutionSource("")
	for _, value := range []string{"'" + lease.WithdrawalID.String() + "'", "'" + lease.BlockchainID.String() + "'",
		"'" + lease.Owner + "'", strconv.FormatInt(lease.FencingToken, 10)} {
		source = strings.Replace(source, "?", value, 1)
	}
	pending := signing.Exec(ctx, `BEGIN; SET LOCAL lock_timeout = '10s'; SELECT 1`+source)
	for waited := 0; ; waited++ {
		if f.count(t, `SELECT count(*) FROM pg_locks WHERE pid = ? AND NOT granted`, signing.PID()) > 0 {
			break
		}
		if waited == 1000 {
			t.Fatal("the signing never waited for the door's lock on the asset")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := door.Exec(`SELECT 1 FROM chain_sweep_policies WHERE chain_asset_id = ? FOR UPDATE NOWAIT`,
		f.native).Error; err != nil {
		t.Fatalf("the signing holds the policy while it waits for the asset, so the door deadlocks with it: %v", err)
	}
	door.Rollback()
	results, err := pending.ReadAll()
	if err != nil || len(results) != 3 || len(results[2].Rows) != 1 {
		t.Fatalf("the signing once the door let go: %d results, %v", len(results), err)
	}
	if err := signing.Exec(ctx, `ROLLBACK`).Close(); err != nil {
		t.Fatal(err)
	}
}

// A sweep holds its fee alone, signed by the key of the wallet it leaves; its intent names that key.
func TestASweepHoldsItsFeeAloneUnderItsDepositKey(t *testing.T) {
	t.Parallel()
	f := newKindsFixture(t)
	wallet, address := f.depositWallet(t)
	sweep := f.sweep(t, f.native, wallet, address, "3")
	lease := f.claim(t, true)
	prepared, err := f.prepareOn(t, f.store, lease, f.signedFor(t, lease, "0.5"))
	if err != nil {
		t.Fatalf("prepare the sweep: %v", err)
	}
	if prepared.PrincipalReservationID != uuid.Nil {
		t.Fatal("a sweep names a principal hold")
	}
	if got := f.count(t, `SELECT count(*) FROM withdrawal_reservations WHERE withdrawal_id = ? AND status = 'active'
		AND purpose = 'network_fee' AND amount = 0.5`, sweep); got != 1 {
		t.Fatalf("%d fee holds of 0.5, want 1", got)
	}
	if got := f.count(t, `SELECT count(*) FROM withdrawal_reservations WHERE withdrawal_id = ? AND purpose <> 'network_fee'`,
		sweep); got != 0 {
		t.Fatalf("a sweep holds %d more than its fee", got)
	}
	if got, want := f.text(t, `SELECT signer_key_reference FROM signed_transaction_intents WHERE withdrawal_id = ?`,
		sweep), (DepositKey{WalletID: wallet}).Reference(); got != want {
		t.Fatalf("the intent names %q, want %q", got, want)
	}
}

// A lane that signs a row with the wrong key, or holds what its kind does not, is refused before anything is written.
func TestASignedTransactionMustFitItsWithdrawalsKind(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		sweeps, topUp bool
		alter         func(f *kindsFixture, signed *Signed)
	}{
		"a sweep signed by the treasury": {sweeps: true, alter: func(f *kindsFixture, signed *Signed) {
			signed.KeyReference = TreasuryKeyReference(f.network)
		}},
		"a sweep signed by another wallet's key": {sweeps: true, alter: func(_ *kindsFixture, signed *Signed) {
			signed.KeyReference = DepositKey{WalletID: uuid.New()}.Reference()
		}},
		"a sweep holding a principal": {sweeps: true, alter: func(f *kindsFixture, signed *Signed) {
			signed.Principal = Hold{Purpose: "principal", AccountID: f.nativeAccount, AssetID: f.native,
				Amount: signed.Fee.Amount}
		}},
		"a payout signed by a deposit key": {alter: func(_ *kindsFixture, signed *Signed) {
			signed.KeyReference = DepositKey{WalletID: uuid.New()}.Reference()
		}},
		"a payout holding no principal": {alter: func(_ *kindsFixture, signed *Signed) { signed.Principal = Hold{} }},
		"a gas top-up holding no principal": {topUp: true, alter: func(_ *kindsFixture, signed *Signed) {
			signed.Principal = Hold{}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newKindsFixture(t)
			wallet, address := f.depositWallet(t)
			switch {
			case test.sweeps:
				f.sweep(t, f.native, wallet, address, "3")
			case test.topUp:
				f.topUp(t, wallet, address, "1.1")
			default:
				f.payout(t, f.native, "2")
			}
			lease := f.claim(t, test.sweeps)
			signed := f.signedFor(t, lease, "0.5")
			test.alter(f, &signed)
			if _, err := f.prepareOn(t, f.store, lease, signed); !errors.Is(err, ErrSignedForAnotherKind) {
				t.Fatalf("prepare = %v, want it refused as signed for another kind", err)
			}
			if got := f.count(t, `SELECT (SELECT count(*) FROM signed_transaction_intents WHERE withdrawal_id = ?)
				+ (SELECT count(*) FROM withdrawal_reservations WHERE withdrawal_id = ?)`,
				lease.WithdrawalID, lease.WithdrawalID); got != 0 {
				t.Fatalf("a refused signing left %d rows", got)
			}
		})
	}
}

// A sweep's amount leaves a deposit address, not the ledger: the ledger covers its fee alone, from native.
func TestASweepsLedgerCheckCountsItsFeeAlone(t *testing.T) {
	t.Parallel()
	f := newKindsFixture(t)
	wallet, address := f.depositWallet(t)
	nativeSweep := f.sweep(t, f.native, wallet, address, "500")
	other, otherAddress := f.depositWallet(t)
	tokenSweep := f.sweep(t, f.token, other, otherAddress, "500")
	payout := f.payout(t, f.native, "500")
	for _, test := range []struct {
		name       string
		withdrawal uuid.UUID
		fee        string
		want       error
	}{
		{"a native sweep past the posted balance", nativeSweep, "1", nil},
		{"a token sweep past the token's posted balance", tokenSweep, "1", nil},
		{"a payout past the posted balance", payout, "1", ErrInsufficientBalance},
		{"a native sweep whose fee is past native", nativeSweep, "101", ErrInsufficientBalance},
		{"a token sweep whose fee is past native", tokenSweep, "101", ErrInsufficientBalance},
	} {
		if err := CheckLedger(f.db, test.withdrawal, sun(t, test.fee)); !errors.Is(err, test.want) {
			t.Errorf("%s: %v, want %v", test.name, err, test.want)
		}
	}
}

// An internal move posts nothing: linked and seen as a sweep first, it waits apart (payouts settle past it) until the
// scanner posted its fee, then releases its hold. No withdrawal role, no settlement posting, no payout event.
func TestAnInternalMoveWaitsForItsFeePostingAndPostsNothing(t *testing.T) {
	t.Parallel()
	f := newKindsFixture(t)
	wallet, address := f.depositWallet(t)
	sweep := f.insert(t, f.db, kindsRow{kind: "sweep", asset: f.native, amount: "3", source: wallet,
		sourceAddress: address, maxFee: "2000000", destination: kindsTreasury, attempts: 1})
	payout := f.payout(t, f.native, "2")
	swept := f.send(t, f.store, f.claim(t, true), "1")
	paid := f.send(t, f.store, f.claim(t, false), "1")
	sweepTx := f.land(t, swept.TxHash, address, "0.5", true)
	f.land(t, paid.TxHash, kindsTreasury, "0.5", true)

	// The sweep signed at the later generation heads the queue: it links, takes its role and waits.
	if err := f.settle(); err != nil {
		t.Fatalf("the sweep's first settlement: %v", err)
	}
	if got := f.count(t, `SELECT count(*) FROM withdrawals WHERE id = ? AND status = 'confirming'
		AND chain_transaction_id = ? AND last_error IS DISTINCT FROM ?`, sweep, sweepTx, SettlementRefusedCode); got != 1 {
		t.Fatal("the waiting sweep is not linked, or its wait was recorded as a refusal")
	}
	if got := f.count(t, `SELECT count(*) FROM ledger_chain_transaction_roles WHERE chain_transaction_id = ?
		AND role = 'sweep'`, sweepTx); got != 1 {
		t.Fatal("the sweep's transaction has no sweep role while it waits")
	}
	if got := f.count(t, `SELECT count(*) FROM withdrawal_reservations WHERE withdrawal_id = ? AND status = 'active'`,
		sweep); got != 1 {
		t.Fatalf("%d active holds while the fee waits, want the fee hold", got)
	}
	if err := f.settle(); err != nil {
		t.Fatalf("the payout behind the waiting sweep: %v", err)
	}
	if got := f.count(t, `SELECT count(*) FROM withdrawals WHERE id = ? AND status = 'confirmed'`, payout); got != 1 {
		t.Fatal("the waiting sweep starved the payout behind it")
	}
	if err := f.settle(); !errors.Is(err, ErrNothingToSettle) {
		t.Fatalf("with the fee unposted: %v, want nothing to settle", err)
	}

	f.postFee(t, sweepTx)
	if err := f.settle(); err != nil {
		t.Fatalf("settle the sweep: %v", err)
	}
	if got := f.count(t, `SELECT count(*) FROM withdrawals WHERE id = ? AND status = 'confirmed'`, sweep); got != 1 {
		t.Fatal("the sweep did not confirm")
	}
	if got := f.count(t, `SELECT count(*) FROM withdrawal_reservations WHERE withdrawal_id = ? AND status = 'released'
		AND release_reason_code = ?`, sweep, PostedFromChainEffects); got != 1 {
		t.Fatal("the sweep's fee hold was not released as posted from chain effects")
	}
	if got := f.count(t, `SELECT (SELECT count(*) FROM ledger_postings WHERE withdrawal_id = ?)
		+ (SELECT count(*) FROM ledger_chain_transaction_roles WHERE chain_transaction_id = ? AND role = 'withdrawal')
		+ (SELECT count(*) FROM outbox_events WHERE aggregate_id = ?::text)`, sweep, sweepTx, sweep); got != 0 {
		t.Fatalf("the sweep left %d settlement postings, withdrawal roles or payout events", got)
	}
}

// A payout whose transaction is in a block but short of its depth waits: not settled, and not counted as refused. A
// failed free one posts nothing, so no ledger rule stands behind the lane's own condition.
func TestAPayoutShortOfItsDepthIsNeitherSettledNorRefused(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		fee       string
		succeeded bool
		settled   string
	}{
		"paid":            {fee: "0.5", succeeded: true, settled: "confirmed"},
		"failed and free": {fee: "0", settled: "failed"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newKindsFixture(t)
			payout := f.payout(t, f.native, "2")
			sent := f.send(t, f.store, f.claim(t, false), "1")
			landed := f.land(t, sent.TxHash, kindsTreasury, tc.fee, tc.succeeded)
			testutil.MustExec(t, f.db, `
				UPDATE chain_transactions
				   SET state = 'confirming', current_confirmation_count = 1, remaining_confirmation_count = 1,
				       progress_percent = 50, confirmed_at = NULL
				 WHERE id = ?`, landed)
			if err := f.settle(); !errors.Is(err, ErrNothingToSettle) {
				t.Errorf("one block short of its depth: %v, want nothing to settle", err)
			}
			if got := f.text(t, `
				SELECT status || '/' || COALESCE(last_error, '-')
				    || '/holds=' || (SELECT count(*) FROM withdrawal_reservations
				                      WHERE withdrawal_id = w.id AND status = 'active')
				    || '/failures=' || (SELECT count(*) FROM lane_item_quarantine WHERE item_id = w.id)
				  FROM withdrawals AS w WHERE id = ?`, payout); got != "broadcast/-/holds=2/failures=0" {
				t.Fatalf("one block short of its depth the payout is %s, want it untouched", got)
			}

			testutil.MustExec(t, f.db, `
				UPDATE chain_transactions
				   SET state = 'confirmed', current_confirmation_count = 2, remaining_confirmation_count = 0,
				       progress_percent = 100, confirmed_at = now()
				 WHERE id = ?`, landed)
			if err := f.settle(); err != nil {
				t.Fatalf("at its depth: %v", err)
			}
			if got := f.text(t, `SELECT status FROM withdrawals WHERE id = ?`, payout); got != tc.settled {
				t.Fatalf("at its depth the payout is %s, want %s", got, tc.settled)
			}
		})
	}
}

// A gas top-up's principal and fee post from chain effects too: a free one releases both holds at once.
func TestAFreeGasTopUpReleasesItsHolds(t *testing.T) {
	t.Parallel()
	f := newKindsFixture(t)
	wallet, address := f.depositWallet(t)
	topUp, _ := f.topUp(t, wallet, address, "1.1")
	sent := f.send(t, f.store, f.claim(t, false), "1")
	landed := f.land(t, sent.TxHash, kindsTreasury, "0", true)
	if err := f.settle(); err != nil {
		t.Fatalf("settle the top-up: %v", err)
	}
	if got := f.count(t, `SELECT count(*) FROM withdrawals WHERE id = ? AND status = 'confirmed'`, topUp); got != 1 {
		t.Fatal("the free top-up did not confirm")
	}
	for purpose, code := range map[string]string{"principal": PostedFromChainEffects, "network_fee": FeeNotCharged} {
		if got := f.count(t, `SELECT count(*) FROM withdrawal_reservations WHERE withdrawal_id = ? AND purpose = ?
			AND status = 'released' AND release_reason_code = ?`, topUp, purpose, code); got != 1 {
			t.Fatalf("the top-up's %s hold was not released as %s", purpose, code)
		}
	}
	if got := f.count(t, `SELECT (SELECT count(*) FROM ledger_postings WHERE withdrawal_id = ?)
		+ (SELECT count(*) FROM ledger_chain_transaction_roles WHERE chain_transaction_id = ? AND role = 'withdrawal')`,
		topUp, landed); got != 0 {
		t.Fatalf("the top-up left %d settlement postings or withdrawal roles", got)
	}
}

// A top-up the chain confirmed while its row still said signing (its send's record lost) is adopted, then seen as a
// sweep before it waits: the role that lets its fee post commits, and the wait records no refusal.
func TestATopUpConfirmedWhileSigningTakesItsRoleBeforeItWaits(t *testing.T) {
	t.Parallel()
	f := newKindsFixture(t)
	wallet, address := f.depositWallet(t)
	topUp, _ := f.topUp(t, wallet, address, "1.1")
	lease := f.claim(t, false)
	prepared, err := f.prepareOn(t, f.store, lease, f.signedFor(t, lease, "1"))
	if err != nil {
		t.Fatalf("prepare the top-up: %v", err)
	}
	landed := f.land(t, prepared.TxHash, kindsTreasury, "0.5", true)
	if err := f.db.Transaction(func(tx *gorm.DB) error {
		return f.store.MarkBroadcast(tx, topUp, lease.FencingToken, prepared.TxHash)
	}); err != nil {
		t.Fatalf("adopt the landed top-up: %v", err)
	}
	for pass := range 2 {
		if err := f.settle(); err != nil && !(pass == 1 && errors.Is(err, ErrNothingToSettle)) {
			t.Fatalf("settlement pass %d: %v", pass, err)
		}
	}
	if got := f.count(t, `SELECT count(*) FROM ledger_chain_transaction_roles AS role
		  JOIN withdrawals AS top_up ON top_up.chain_transaction_id = role.chain_transaction_id
		 WHERE top_up.id = ? AND top_up.status = 'confirming' AND role.role = 'sweep'
		   AND top_up.last_error IS DISTINCT FROM ?`, topUp, SettlementRefusedCode); got != 1 {
		t.Fatal("the waiting top-up is not seen as a sweep, or its wait was recorded as a refusal")
	}
	f.postFee(t, landed)
	if err := f.settle(); err != nil {
		t.Fatalf("settle the top-up once its fee posted: %v", err)
	}
	if got := f.count(t, `SELECT count(*) FROM withdrawal_reservations WHERE withdrawal_id = ? AND status = 'released'
		AND release_reason_code = ?`, topUp, PostedFromChainEffects); got != 2 {
		t.Fatalf("%d of the top-up's two holds released as posted from chain effects", got)
	}
}

// A fee past an internal move's hold stands as the chain took it, named at its payer; one the chain failed ends failed.
func TestAnInternalMovesFeePastItsHoldIsNamedAndAFailedOneEndsFailed(t *testing.T) {
	t.Parallel()
	f := newKindsFixture(t)
	wallet, address := f.depositWallet(t)
	overrun := f.sweep(t, f.native, wallet, address, "3")
	other, otherAddress := f.depositWallet(t)
	failed := f.sweep(t, f.native, other, otherAddress, "3")
	first := f.send(t, f.store, f.claim(t, true), "0.5")
	second := f.send(t, f.store, f.claim(t, true), "0.5")
	overrunTx := f.land(t, first.TxHash, address, "0.7", true)
	failedTx := f.land(t, second.TxHash, otherAddress, "0.3", false)
	f.postFee(t, overrunTx)
	f.postFee(t, failedTx)
	for range 2 {
		if err := f.settle(); err != nil {
			t.Fatalf("settle: %v", err)
		}
	}
	if got := f.count(t, `SELECT count(*) FROM treasury_incidents WHERE chain_transaction_id = ? AND wallet_id = ?
		AND kind = 'fee_hold_overrun' AND amount = -0.2`, overrunTx, wallet); got != 1 {
		t.Fatal("the fee past the sweep's hold is not named at its payer")
	}
	if got := f.count(t, `SELECT count(*) FROM withdrawals WHERE id = ? AND status = 'confirmed'`, overrun); got != 1 {
		t.Fatal("the sweep whose fee outgrew its hold did not confirm")
	}
	if got := f.count(t, `SELECT count(*) FROM withdrawals WHERE id = ? AND status = 'failed'
		AND failure_code = ?`, failed, ProtocolExecutionFailed); got != 1 {
		t.Fatal("the sweep the chain failed did not end failed")
	}
	if got := f.count(t, `SELECT count(*) FROM withdrawal_reservations WHERE withdrawal_id IN (?, ?) AND status = 'active'`,
		overrun, failed); got != 0 {
		t.Fatalf("%d holds outlived their settlement", got)
	}
	if got := f.count(t, `SELECT count(*) FROM ledger_postings WHERE withdrawal_id IN (?, ?)`,
		overrun, failed); got != 0 {
		t.Fatalf("internal moves posted %d settlements", got)
	}
}

// A move that reads failed is planned again and its fee alone counted: one whose transaction moved the money is never
// written so, and one the chain failed is.
func TestAnInternalMoveFailsOnlyWhereItsTransactionDid(t *testing.T) {
	t.Parallel()
	for _, kind := range []models.WithdrawalKind{models.WithdrawalKindSweep, models.WithdrawalKindGasTopUp} {
		for _, succeeded := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s succeeded %t", kind, succeeded), func(t *testing.T) {
				t.Parallel()
				f := newKindsFixture(t)
				wallet, address := f.depositWallet(t)
				payer := address
				if kind == models.WithdrawalKindSweep {
					f.sweep(t, f.native, wallet, address, "3")
				} else {
					f.topUp(t, wallet, address, "1.1")
					payer = kindsTreasury
				}
				sent := f.send(t, f.store, f.claim(t, kind == models.WithdrawalKindSweep), "1")
				landed := f.land(t, sent.TxHash, payer, "0.5", succeeded)
				if err := f.settle(); err != nil {
					t.Fatalf("link the move: %v", err)
				}
				if succeeded {
					testutil.RequireRefusal(t, FinishWithdrawal(f.db, sent.WithdrawalID, landed, false, "failed", time.Now()),
						"23514", "payout_failed_on_chain", "fail a move its transaction made")
					return
				}
				f.postFee(t, landed)
				if err := f.settle(); err != nil {
					t.Fatalf("settle the move the chain failed: %v", err)
				}
				if got := f.text(t, `SELECT status || '/' || failure_code FROM withdrawals WHERE id = ?`,
					sent.WithdrawalID); got != "failed/"+ProtocolExecutionFailed {
					t.Fatalf("the move the chain failed is %s", got)
				}
			})
		}
	}
}

// Only a payout's transaction carries the withdrawal role; an internal move's carries the sweep role, or links nowhere.
func TestAnInternalMoveIsSeenOnlyThroughTheSweepRole(t *testing.T) {
	t.Parallel()
	f := newKindsFixture(t)
	wallet, address := f.depositWallet(t)
	sweep := f.sweep(t, f.native, wallet, address, "3")
	payout := f.payout(t, f.native, "2")
	swept := f.send(t, f.store, f.claim(t, true), "1")
	paid := f.send(t, f.store, f.claim(t, false), "1")
	for _, test := range []struct {
		withdrawal uuid.UUID
		txHash     string
		payer      string
		wrong      string
	}{
		{sweep, swept.TxHash, address, "withdrawal"},
		{payout, paid.TxHash, kindsTreasury, "sweep"},
	} {
		landed := f.land(t, test.txHash, test.payer, "0.5", true)
		err := f.db.Transaction(func(tx *gorm.DB) error {
			testutil.MustExec(t, tx, `INSERT INTO ledger_chain_transaction_roles (chain_transaction_id, blockchain_id,
				role, created_at) VALUES (?, ?, ?, now())`, landed, f.network, test.wrong)
			testutil.MustExec(t, tx, `UPDATE withdrawals SET status = 'confirming', chain_transaction_id = ?, tx_hash = ?
				WHERE id = ?`, landed, test.txHash, test.withdrawal)
			return tx.Exec(`SET CONSTRAINTS ALL IMMEDIATE`).Error
		})
		testutil.RequireRefusal(t, err, "23514", "withdrawal_seen_in_its_kinds_role",
			"linking a withdrawal seen only through the "+test.wrong+" role")
	}
}

// The recovery door matches a restored payout to a transfer; an internal move is no payout, so it settles nothing.
func TestARecoveredMatchSettlesOnlyAPayout(t *testing.T) {
	t.Parallel()
	f := newKindsFixture(t)
	wallet, address := f.depositWallet(t)
	topUp, _ := f.topUp(t, wallet, address, "1.1")
	lease := f.claim(t, false)
	landed := f.confirm(t, kindsHash(7000), kindsTreasury, "0.5", true)
	f.transfer(t, landed, 0, kindsTreasury, address, "1.1")
	err := f.db.Transaction(func(tx *gorm.DB) error { return SettleRecovered(tx, lease, landed) })
	if !errors.Is(err, ErrStateConflict) {
		t.Fatalf("matching a gas top-up = %v, want a state conflict", err)
	}
	if got := f.count(t, `SELECT (SELECT count(*) FROM withdrawal_reservations WHERE withdrawal_id = ?)
		+ (SELECT count(*) FROM withdrawals WHERE id = ? AND status <> 'signing')`, topUp, topUp); got != 0 {
		t.Fatalf("the match moved the top-up: %d rows", got)
	}
}

// The core runs as the binary does, never as the schema's owner: a sweep's claim, signing, send and settlement.
func TestTheKindAwareCoreRunsAsTheRoleItActuallyHas(t *testing.T) {
	t.Parallel()
	f := newKindsFixture(t)
	wallet, address := f.depositWallet(t)
	f.sweep(t, f.native, wallet, address, "3")
	var prepared Prepared
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store, err := NewStore(runtime, Lane{Name: "kinds", Namespace: "tron", Protocol: "tron", GasTopUps: true})
		if err != nil {
			t.Fatal(err)
		}
		lease, err := f.claimOn(store, true)
		if err != nil {
			t.Fatalf("claim the sweep as the runtime: %v", err)
		}
		prepared = f.send(t, store, lease, "0.5")
	})
	f.postFee(t, f.land(t, prepared.TxHash, address, "0.5", true))
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store, err := NewStore(runtime, Lane{Name: "kinds", Namespace: "tron", Protocol: "tron", GasTopUps: true})
		if err != nil {
			t.Fatal(err)
		}
		if err := store.SettleNext(context.Background(), "kinds-settler", "failed"); err != nil {
			t.Fatalf("settle the sweep as the runtime: %v", err)
		}
	})
	if got := f.count(t, `SELECT count(*) FROM withdrawals WHERE id = ? AND status = 'confirmed'`,
		prepared.WithdrawalID); got != 1 {
		t.Fatal("the sweep did not confirm under the runtime role")
	}
}
