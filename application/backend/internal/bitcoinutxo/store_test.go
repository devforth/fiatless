package bitcoinutxo

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// defaultProjectID is the project seeded by the base migrations.
var defaultProjectID = uuid.MustParse("00000000-0000-0000-0000-000000000001")

type fixture struct {
	db           *gorm.DB
	blockchainID uuid.UUID
	blockID      uuid.UUID
	chainTxID    uuid.UUID
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	db := testutil.NewPostgresDB(t)

	// Built by hand rather than through a shared confirmation-blockchain helper,
	// which creates a chain with no native coin -- and provisioning.Seed refuses
	// that, correctly: a network whose native asset is unknown cannot have a
	// canonical asset.
	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	suffix := blockchainID.String()[:8]
	mustExec(t, db, `
		INSERT INTO coins (id, code, name, symbol, is_active)
		VALUES (?, ?, 'Bitcoin', 'BTC', true)`, coinID, "btc-"+suffix)
	mustExec(t, db, `
		INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, ?, 'Bitcoin', 'BTC', ?, true)`, chainID, "bitcoin-"+suffix, coinID)
	mustExec(t, db, `
		INSERT INTO blockchains (id, chain_id, name, symbol, network)
		VALUES (?, ?, 'Bitcoin reservation test', 'BTC', 'testnet')`, blockchainID, chainID)

	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: blockchainID, Namespace: "bip122", Reference: "000000000019d6689c085ae1",
		NativeDecimals: 8, RequiredConfirmations: 1,
		ProvisioningReason: "bitcoin reservation test", VerificationSource: "test",
	}}, "bitcoin-reservation-test"); err != nil {
		t.Fatalf("provision the canonical Bitcoin configuration: %v", err)
	}

	blockHash := "0x" + strings.Repeat("11", 32)
	blockID := uuid.New()
	mustExec(t, db, `
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, finality, created_at, updated_at
		) VALUES (?, ?, 1, ?, ?, now(), 'canonical', 'finalized', now(), now())`,
		blockID, blockchainID, blockHash, "0x"+strings.Repeat("22", 32))

	var policyHead struct {
		PolicyID uuid.UUID `gorm:"column:policy_id"`
	}
	if err := db.Raw(`
		SELECT policy_id FROM confirmation_policy_heads WHERE blockchain_id = ?
	`, blockchainID).Scan(&policyHead).Error; err != nil {
		t.Fatalf("load the confirmation policy head: %v", err)
	}

	chainTxID := uuid.New()
	mustExec(t, db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position,
			inclusion_block_hash, state, effective_policy_id,
			effective_policy_version, confirmation_mode,
			required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent, confirmed_at,
			confirmation_calculated_at, scanner_stale, created_at, updated_at
		) VALUES (?, ?, ?, ?, 1, ?, 'confirmed', ?, 1, 'count', 1, 1, 0, 100,
			now(), now(), false, now(), now())`,
		chainTxID, blockchainID, "0x"+strings.Repeat("33", 32), blockID,
		blockHash, policyHead.PolicyID)

	return fixture{db: db, blockchainID: blockchainID, blockID: blockID, chainTxID: chainTxID}
}

// addCoin inserts one available coin with a real P2WPKH script, so the size and
// dust arithmetic under test is the arithmetic production runs.
func (f fixture) addCoin(t *testing.T, txidByte string, vout int, sats int64) uuid.UUID {
	t.Helper()
	id := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO bitcoin_utxos (
			id, blockchain_id, txid, vout, address, script_pubkey, amount_sat,
			observed_block_id, observed_position, chain_transaction_id, status
		) VALUES (?, ?, ?, ?, 'bc1qtestaddress', ?, ?, ?, 1, ?, 'available')`,
		id, f.blockchainID, "0x"+strings.Repeat(txidByte, 32), vout,
		p2wpkhScript(0x11), sats, f.blockID, f.chainTxID)
	return id
}

func (f fixture) seedWithdrawal(t *testing.T) uuid.UUID {
	t.Helper()
	var assetID uuid.UUID
	if err := f.db.Raw(`
		SELECT id FROM chain_assets WHERE blockchain_id = ? AND standard = 'native'
	`, f.blockchainID).Row().Scan(&assetID); err != nil {
		t.Fatalf("load the native asset: %v", err)
	}
	id := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO withdrawals (
			id, project_id, blockchain_id, chain_asset_id, allowlist_revision,
			source, amount, raw_amount, destination_type, destination_address,
			fee_policy, status, next_attempt_at, requested_by, created_at, updated_at
		) VALUES (?, ?, ?, ?, 1, 'treasury', 0.001, '0.001', 'address',
			'bc1qdestination', 'normal', 'queued', now(), 'reservation-test', now(), now())`,
		id, defaultProjectID, f.blockchainID, assetID)
	return id
}

func (f fixture) consolidationRequest(targetSat int64, owner string) ReserveRequest {
	return ReserveRequest{
		BlockchainID: f.blockchainID, ProjectID: defaultProjectID,
		Purpose: PurposeConsolidation, TargetSat: targetSat,
		RecipientScript: p2wpkhScript(0x22), ChangeScript: p2wpkhScript(0x33),
		FeeRateSatPerVByte: 10, Owner: owner, LeaseDuration: 5 * time.Minute,
	}
}

func (f fixture) coinStatus(t *testing.T, id uuid.UUID) (string, *uuid.UUID) {
	t.Helper()
	var row struct {
		Status        string     `gorm:"column:status"`
		ReservationID *uuid.UUID `gorm:"column:reserved_by_reservation_id"`
	}
	if err := f.db.Raw(`
		SELECT status, reserved_by_reservation_id FROM bitcoin_utxos WHERE id = ?
	`, id).Scan(&row).Error; err != nil {
		t.Fatalf("read coin %s: %v", id, err)
	}
	return row.Status, row.ReservationID
}

func mustExec(t *testing.T, db *gorm.DB, query string, args ...any) {
	t.Helper()
	if err := db.Exec(query, args...).Error; err != nil {
		t.Fatalf("exec %q: %v", strings.Fields(query)[0], err)
	}
}

func newStore(t *testing.T, db *gorm.DB) *Store {
	t.Helper()
	store, err := NewStore(db)
	if err != nil {
		t.Fatalf("build the reservation store: %v", err)
	}
	return store
}

// TestReserveHoldsExactlyTheCoinsItClaims proves the round trip AND that the
// deferred totals trigger accepted it. The trigger fires at COMMIT, so a
// reservation whose totals disagreed with its coins would fail here and nowhere
// earlier -- which is why this test reads back through Load rather than trusting
// the value Reserve returned.
func TestReserveHoldsExactlyTheCoinsItClaims(t *testing.T) {
	f := newFixture(t)
	store := newStore(t, f.db)
	big := f.addCoin(t, "aa", 0, 900_000)
	small := f.addCoin(t, "bb", 0, 10_000)

	reservation, err := store.Reserve(context.Background(), f.consolidationRequest(500_000, "worker-1"))
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	if len(reservation.Coins) != 1 || reservation.Coins[0].ID != big {
		t.Fatalf("expected the 900000 sat coin alone, got %d coins", len(reservation.Coins))
	}
	if reservation.ReservedSat != 900_000 {
		t.Fatalf("reserved %d sat, want 900000", reservation.ReservedSat)
	}
	if reservation.ReservedSat != reservation.TargetSat+reservation.FeeSat+reservation.ChangeSat {
		t.Fatalf("reservation does not balance: %d = %d + %d + %d",
			reservation.ReservedSat, reservation.TargetSat,
			reservation.FeeSat, reservation.ChangeSat)
	}

	if status, pointer := f.coinStatus(t, big); status != "reserved" || pointer == nil ||
		*pointer != reservation.ID {
		t.Fatalf("the selected coin is %s pointing at %v", status, pointer)
	}
	// The coin that was not selected must be untouched and still selectable.
	if status, pointer := f.coinStatus(t, small); status != "available" || pointer != nil {
		t.Fatalf("an unselected coin became %s pointing at %v", status, pointer)
	}

	loaded, err := store.Load(context.Background(), reservation.ID)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if loaded.Status != "active" || len(loaded.Coins) != 1 || loaded.Coins[0].ID != big {
		t.Fatalf("loaded reservation is %s with %d coins", loaded.Status, len(loaded.Coins))
	}
}

// TestTwoConcurrentReservationsNeverShareACoin is the reason this lane exists.
//
// Two transactions spending one outpoint are mutually exclusive on chain: one
// confirms and the other is invalid forever, while both payments are recorded as
// funded. The assertion is deliberately weak on WHICH outcome each caller gets --
// a loser may legitimately see insufficient funds because the winner is holding
// the window -- and absolute on the thing that must never happen.
func TestTwoConcurrentReservationsNeverShareACoin(t *testing.T) {
	f := newFixture(t)
	store := newStore(t, f.db)
	for index, byteValue := range []string{"aa", "bb", "cc", "dd"} {
		f.addCoin(t, byteValue, index, 600_000)
	}

	type outcome struct {
		reservation *Reservation
		err         error
	}
	outcomes := make([]outcome, 2)
	var waitGroup sync.WaitGroup
	for worker := 0; worker < 2; worker++ {
		waitGroup.Add(1)
		go func(index int) {
			defer waitGroup.Done()
			request := f.consolidationRequest(500_000, "worker")
			reservation, err := store.Reserve(context.Background(), request)
			outcomes[index] = outcome{reservation: reservation, err: err}
		}(worker)
	}
	waitGroup.Wait()

	held := make(map[uuid.UUID]int)
	succeeded := 0
	for index, result := range outcomes {
		if result.err != nil {
			if !errors.Is(result.err, ErrInsufficientFunds) {
				t.Fatalf("worker %d failed for an unexpected reason: %v", index, result.err)
			}
			continue
		}
		succeeded++
		for _, coin := range result.reservation.Coins {
			held[coin.ID]++
			if held[coin.ID] > 1 {
				t.Fatalf("coin %s was reserved by two reservations at once", coin.ID)
			}
		}
	}
	if succeeded == 0 {
		t.Fatal("with four fundable coins at least one reservation must succeed")
	}
}

// TestConsumeSpendsTheCoinsAndClosesTheReservation.
func TestConsumeSpendsTheCoinsAndClosesTheReservation(t *testing.T) {
	f := newFixture(t)
	store := newStore(t, f.db)
	coin := f.addCoin(t, "aa", 0, 900_000)

	reservation, err := store.Reserve(context.Background(), f.consolidationRequest(500_000, "worker-1"))
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	spendingTxID := "0x" + strings.Repeat("ee", 32)
	observedAt := time.Now().Add(-time.Minute).UTC()
	if err := store.Consume(context.Background(), ConsumeRequest{
		ReservationID: reservation.ID, Owner: "worker-1",
		FencingToken: reservation.FencingToken,
		SpendingTxID: spendingTxID, ObservedAt: observedAt,
	}); err != nil {
		t.Fatalf("consume: %v", err)
	}

	// The pointer must be cleared as the coin becomes spent: migration 41 pins
	// the pointer to the status in both directions, and the deferred release
	// trigger refuses a terminal reservation that still holds coins.
	if status, pointer := f.coinStatus(t, coin); status != "spent" || pointer != nil {
		t.Fatalf("consumed coin is %s pointing at %v", status, pointer)
	}
	loaded, err := store.Load(context.Background(), reservation.ID)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if loaded.Status != "consumed" {
		t.Fatalf("reservation is %s, want consumed", loaded.Status)
	}
	if len(loaded.Coins) != 0 {
		t.Fatalf("a consumed reservation holds no coins, got %d", len(loaded.Coins))
	}
	// Its recorded total survives termination: it is the record of what moved.
	if loaded.ReservedSat != 900_000 {
		t.Fatalf("consumed reservation records %d sat, want 900000", loaded.ReservedSat)
	}
}

// TestConsumeIsNotReachableTwice. A second consume would look like a second
// payment; `spent` is terminal by trigger, so the reservation must be the thing
// that refuses.
func TestConsumeIsNotReachableTwice(t *testing.T) {
	f := newFixture(t)
	store := newStore(t, f.db)
	f.addCoin(t, "aa", 0, 900_000)

	reservation, err := store.Reserve(context.Background(), f.consolidationRequest(500_000, "worker-1"))
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	consume := ConsumeRequest{
		ReservationID: reservation.ID, Owner: "worker-1",
		FencingToken: reservation.FencingToken,
		SpendingTxID: "0x" + strings.Repeat("ee", 32), ObservedAt: time.Now().UTC(),
	}
	if err := store.Consume(context.Background(), consume); err != nil {
		t.Fatalf("first consume: %v", err)
	}
	if err := store.Consume(context.Background(), consume); !errors.Is(err, ErrReservationNotActive) {
		t.Fatalf("second consume returned %v, want ErrReservationNotActive", err)
	}
}

// TestReleaseReturnsTheCoinsToTheSelectableSet.
func TestReleaseReturnsTheCoinsToTheSelectableSet(t *testing.T) {
	f := newFixture(t)
	store := newStore(t, f.db)
	coin := f.addCoin(t, "aa", 0, 900_000)

	reservation, err := store.Reserve(context.Background(), f.consolidationRequest(500_000, "worker-1"))
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	if err := store.Release(context.Background(), ReleaseRequest{
		ReservationID: reservation.ID, Owner: "worker-1",
		FencingToken: reservation.FencingToken,
		ReasonCode:   "quote_expired", ReleasedBy: "worker-1",
	}); err != nil {
		t.Fatalf("release: %v", err)
	}
	if status, pointer := f.coinStatus(t, coin); status != "available" || pointer != nil {
		t.Fatalf("released coin is %s pointing at %v", status, pointer)
	}
	// And it is genuinely selectable again, not merely labelled available.
	second, err := store.Reserve(context.Background(), f.consolidationRequest(500_000, "worker-2"))
	if err != nil {
		t.Fatalf("reserve after release: %v", err)
	}
	if len(second.Coins) != 1 || second.Coins[0].ID != coin {
		t.Fatalf("the released coin was not reselected")
	}
}

// TestAStaleWorkerCannotActOnAReservationItNoLongerHolds.
//
// The fencing token is what separates "this worker owns the lease" from "this
// worker owned it once". Without the check, a partitioned worker that resumed
// could consume a reservation a newer worker had already taken over.
func TestAStaleWorkerCannotActOnAReservationItNoLongerHolds(t *testing.T) {
	f := newFixture(t)
	store := newStore(t, f.db)
	f.addCoin(t, "aa", 0, 900_000)

	reservation, err := store.Reserve(context.Background(), f.consolidationRequest(500_000, "worker-1"))
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	for name, request := range map[string]ConsumeRequest{
		"wrong owner": {
			ReservationID: reservation.ID, Owner: "worker-2",
			FencingToken: reservation.FencingToken,
			SpendingTxID: "0x" + strings.Repeat("ee", 32), ObservedAt: time.Now().UTC(),
		},
		"stale fencing token": {
			ReservationID: reservation.ID, Owner: "worker-1",
			FencingToken: reservation.FencingToken - 1,
			SpendingTxID: "0x" + strings.Repeat("ee", 32), ObservedAt: time.Now().UTC(),
		},
	} {
		t.Run(name, func(t *testing.T) {
			if err := store.Consume(context.Background(), request); !errors.Is(err, ErrLeaseNotHeld) {
				t.Fatalf("consume returned %v, want ErrLeaseNotHeld", err)
			}
		})
	}
}

// TestAnExpiredLeaseIsOnlyReclaimableDeliberately.
//
// A crashed worker's reservation must be recoverable or its coins are held
// forever. But reclaiming is never automatic: an expired lease proves a worker
// stopped, never that it stopped before broadcasting, so the caller has to ask.
func TestAnExpiredLeaseIsOnlyReclaimableDeliberately(t *testing.T) {
	f := newFixture(t)
	store := newStore(t, f.db)
	coin := f.addCoin(t, "aa", 0, 900_000)

	reservation, err := store.Reserve(context.Background(), f.consolidationRequest(500_000, "crashed"))
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	// Age the WHOLE lease, not just its expiry: ck_bitcoin_utxo_reservations_lease
	// requires lease_expires_at > lease_acquired_at for an active reservation, so
	// a row with an expiry behind its acquisition is not a state the schema will
	// hold. This is what a lease taken ten minutes ago with a five minute duration
	// actually looks like.
	//
	// Both timestamps come from the DATABASE's clock, because the reclaim decision
	// is made against clock_timestamp(); an app-side timestamp would test a
	// comparison the code never performs.
	mustExec(t, f.db, `
		UPDATE bitcoin_utxo_reservations
		   SET lease_acquired_at = clock_timestamp() - interval '10 minutes',
		       lease_expires_at  = clock_timestamp() - interval '5 minutes'
		 WHERE id = ?`, reservation.ID)

	release := ReleaseRequest{
		ReservationID: reservation.ID, Owner: "recovery", FencingToken: 999,
		ReasonCode: "lease_expired", ReleasedBy: "recovery",
	}
	if err := store.Release(context.Background(), release); !errors.Is(err, ErrLeaseNotHeld) {
		t.Fatalf("an expired lease must not be releasable by accident, got %v", err)
	}

	release.Reclaim = true
	if err := store.Release(context.Background(), release); err != nil {
		t.Fatalf("reclaim: %v", err)
	}
	if status, _ := f.coinStatus(t, coin); status != "available" {
		t.Fatalf("reclaimed coin is %s, want available", status)
	}
}

// TestALiveLeaseCannotBeReclaimed. Reclaim must key on actual expiry, not on the
// caller merely asking for it -- otherwise it is a way to steal coins from a
// worker that is still using them.
func TestALiveLeaseCannotBeReclaimed(t *testing.T) {
	f := newFixture(t)
	store := newStore(t, f.db)
	f.addCoin(t, "aa", 0, 900_000)

	reservation, err := store.Reserve(context.Background(), f.consolidationRequest(500_000, "worker-1"))
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	err = store.Release(context.Background(), ReleaseRequest{
		ReservationID: reservation.ID, Owner: "intruder", FencingToken: 1,
		ReasonCode: "nope", ReleasedBy: "intruder", Reclaim: true,
	})
	if !errors.Is(err, ErrLeaseNotHeld) {
		t.Fatalf("a live lease must not be reclaimable, got %v", err)
	}
}

// TestOneWithdrawalGetsOneReservation. A second set of coins committed to a
// payment that is already funded is money held twice for one obligation.
func TestOneWithdrawalGetsOneReservation(t *testing.T) {
	f := newFixture(t)
	store := newStore(t, f.db)
	f.addCoin(t, "aa", 0, 900_000)
	f.addCoin(t, "bb", 0, 900_000)
	withdrawalID := f.seedWithdrawal(t)

	request := f.consolidationRequest(500_000, "worker-1")
	request.Purpose = PurposeWithdrawal
	request.WithdrawalID = &withdrawalID

	if _, err := store.Reserve(context.Background(), request); err != nil {
		t.Fatalf("first reserve: %v", err)
	}
	_, err := store.Reserve(context.Background(), request)
	if !errors.Is(err, ErrWithdrawalAlreadyReserved) {
		t.Fatalf("second reserve returned %v, want ErrWithdrawalAlreadyReserved", err)
	}
}

// TestConsumeRefusesAHashInTheWrongSpelling. Every chain here stores hashes
// 0x-prefixed and lowercase; admitting a second spelling would let one
// transaction exist under two identities and defeat the outpoint uniqueness the
// whole lane depends on.
func TestConsumeRefusesAHashInTheWrongSpelling(t *testing.T) {
	f := newFixture(t)
	store := newStore(t, f.db)
	f.addCoin(t, "aa", 0, 900_000)

	reservation, err := store.Reserve(context.Background(), f.consolidationRequest(500_000, "worker-1"))
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	for _, spelling := range []string{
		strings.Repeat("ee", 32),                         // bare hex, no prefix
		"0x" + strings.ToUpper(strings.Repeat("ee", 32)), // uppercase
		"0x" + strings.Repeat("ee", 31),                  // short
	} {
		err := store.Consume(context.Background(), ConsumeRequest{
			ReservationID: reservation.ID, Owner: "worker-1",
			FencingToken: reservation.FencingToken,
			SpendingTxID: spelling, ObservedAt: time.Now().UTC(),
		})
		if err == nil {
			t.Fatalf("txid %q must be refused", spelling)
		}
	}
}

// TestReserveRefusesAMismatchedPurposeAndWithdrawal mirrors the CHECK in
// migration 41 so the refusal is legible in Go rather than surfacing as a
// constraint violation from three layers down.
func TestReserveRefusesAMismatchedPurposeAndWithdrawal(t *testing.T) {
	f := newFixture(t)
	store := newStore(t, f.db)
	f.addCoin(t, "aa", 0, 900_000)
	withdrawalID := f.seedWithdrawal(t)

	withdrawalWithoutLink := f.consolidationRequest(500_000, "worker-1")
	withdrawalWithoutLink.Purpose = PurposeWithdrawal

	consolidationWithLink := f.consolidationRequest(500_000, "worker-1")
	consolidationWithLink.WithdrawalID = &withdrawalID

	for name, request := range map[string]ReserveRequest{
		"withdrawal with no withdrawal id": withdrawalWithoutLink,
		"consolidation with one":           consolidationWithLink,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := store.Reserve(context.Background(), request); err == nil {
				t.Fatal("expected a refusal")
			}
		})
	}
}

// TestASpentCoinRecordsTheReservationItWasSpentUnder.
//
// Migration 41 forces the spend to clear reserved_by_reservation_id, so this
// carried copy is the ONLY surviving record of which reservation committed the
// coin. Settlement reads it to find its own coins; without it that query matched
// every spent coin on the network and refused every settlement after the first.
func TestASpentCoinRecordsTheReservationItWasSpentUnder(t *testing.T) {
	f := newFixture(t)
	store := newStore(t, f.db)
	coin := f.addCoin(t, "aa", 0, 900_000)

	reservation, err := store.Reserve(
		context.Background(), f.consolidationRequest(500_000, "worker-1"))
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	if err := store.Consume(context.Background(), ConsumeRequest{
		ReservationID: reservation.ID, Owner: "worker-1",
		FencingToken: reservation.FencingToken,
		SpendingTxID: "0x" + strings.Repeat("ee", 32), ObservedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("consume: %v", err)
	}

	var spentUnder *uuid.UUID
	if err := f.db.Raw(`
		SELECT spent_by_reservation_id FROM bitcoin_utxos WHERE id = ?
	`, coin).Row().Scan(&spentUnder); err != nil {
		t.Fatalf("read the spend attribution: %v", err)
	}
	if spentUnder == nil || *spentUnder != reservation.ID {
		t.Fatalf("coin was spent under %v, want reservation %s", spentUnder, reservation.ID)
	}

	// And it is evidence, not state: a settlement posts money against it, so
	// re-pointing it at another reservation would move a confirmed payment's
	// proof onto a different withdrawal.
	err = f.db.Exec(`
		UPDATE bitcoin_utxos SET spent_by_reservation_id = NULL WHERE id = ?
	`, coin).Error
	if err == nil {
		t.Fatal("clearing the spend attribution was accepted")
	}
	if !strings.Contains(err.Error(),
		"the reservation a spent bitcoin UTXO was spent under is immutable") {
		t.Fatalf("clearing it was refused for the wrong reason: %v", err)
	}

	// Nor may a coin still in the selectable set carry one: that would say a
	// reservation had already consumed money anyone can still spend.
	available := f.addCoin(t, "bb", 0, 900_000)
	err = f.db.Exec(`
		UPDATE bitcoin_utxos SET spent_by_reservation_id = ? WHERE id = ?
	`, reservation.ID, available).Error
	if err == nil {
		t.Fatal("an available coin was allowed to name a spending reservation")
	}
	if !strings.Contains(err.Error(), "ck_bitcoin_utxos_spend_attribution") {
		t.Fatalf("it was refused for the wrong reason: %v", err)
	}
}

// TestACoinWhoseTransactionWasRevertedIsNotSelectable is the reorg case the
// script matrix's empty reorg row was hiding.
//
// A coin is materialised only after its transaction confirms, and the Bitcoin
// scanner refuses to start unless MaxReorgDepth < RequiredConfirmations — so a
// SINGLE rewind can never reach a block whose coins exist. That clamp is the
// entire defence: nothing anywhere retires a coin, and ReverseReorgTx reverses
// ledger postings without touching bitcoin_utxos.
//
// The clamp bounds one rewind against the CURRENT head, and a successful rewind
// LOWERS chain_sync_checkpoints.next_position to the ancestor while clearing
// scanner_stale, halted_at and halt_reason — the lane comes back healthy at a
// lower head. Meanwhile `confirmed` is sticky: the confirmation worker only ever
// rewrites rows in ('detected','confirming'), so nothing demotes a transaction
// when the yardstick that confirmed it moves backwards. A second rewind is then
// measured from the new, lower head, and a depth of 1 can revert a transaction
// that had six confirmations and a live coin. The scanner's revert is ungated on
// confirmation count.
//
// What the deployment does next is the reason this matters: it selects a coin
// that no longer exists, signs a consolidation over it, and the node rejects it
// as bad-txns-inputs-missingorspent. The run keeps its coins and retries the
// same impossible spend — and because a Bitcoin withdrawal spends only the
// treasury, a wedged consolidation lane means no payouts at all.
//
// Selection is where the invariant is enforced, because selection is the only
// door money leaves through: both the withdrawal and the consolidation paths
// reach lockAvailableCoins.
func TestACoinWhoseTransactionWasRevertedIsNotSelectable(t *testing.T) {
	f := newFixture(t)
	store := newStore(t, f.db)
	f.addCoin(t, "aa", 0, 900_000)

	// Exactly what the scanner writes when a rewind orphans the block: state
	// reverted and the inclusion cleared. Nothing demotes it back.
	// The scanner's own column set, not a shorthand: the confirmation-state
	// CHECK refuses a partial revert, which is the schema insisting a reverted
	// row cannot keep the progress it had.
	mustExec(t, f.db, `
		UPDATE chain_transactions
		   SET state = 'reverted', inclusion_block_id = NULL,
		       inclusion_position = NULL, inclusion_block_hash = NULL,
		       current_confirmation_count = CASE WHEN confirmation_mode = 'count'
		           THEN 0 ELSE NULL END,
		       remaining_confirmation_count = CASE WHEN confirmation_mode = 'count'
		           THEN required_confirmation_count ELSE NULL END,
		       progress_percent = CASE WHEN confirmation_mode = 'count'
		           THEN 0 ELSE NULL END,
		       required_position = NULL, processed_position = NULL,
		       confirmation_calculated_at = clock_timestamp(),
		       scanner_stale = true, scanner_lag = NULL,
		       reverted_at = clock_timestamp(), confirmed_at = NULL,
		       updated_at = clock_timestamp()
		 WHERE id = ?`, f.chainTxID)

	_, err := store.Reserve(context.Background(), f.consolidationRequest(500_000, "worker-1"))
	if !errors.Is(err, ErrInsufficientFunds) && !errors.Is(err, ErrNothingToConsolidate) {
		t.Fatalf("reserving over a reverted transaction's coin returned %v; the coin "+
			"does not exist on chain, so any transaction spending it is rejected as "+
			"bad-txns-inputs-missingorspent and the lane retries it forever", err)
	}
	if status, _ := f.coinStatus(t, f.addCoin(t, "cc", 0, 1)); status != "available" {
		t.Fatalf("fixture check: a freshly added coin is %q", status)
	}
}
