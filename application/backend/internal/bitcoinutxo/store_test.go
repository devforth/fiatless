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

type fixture struct {
	db           *gorm.DB
	blockchainID uuid.UUID
	blockID      uuid.UUID
	chainTxID    uuid.UUID
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	db := testutil.NewPostgresDB(t)

	// Built by hand: the shared chain helper has no native coin, which provisioning.Seed refuses.
	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	suffix := blockchainID.String()[:8]
	testutil.MustExec(t, db, `
		INSERT INTO coins (id, code, name, symbol)
		VALUES (?, ?, 'Bitcoin', 'BTC')`, coinID, "btc-"+suffix)
	testutil.MustExec(t, db, `
		INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, ?, 'Bitcoin', 'BTC', ?, true)`, chainID, "bitcoin-"+suffix, coinID)
	testutil.MustExec(t, db, `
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
	testutil.MustExec(t, db, `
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
	testutil.MustExec(t, db, `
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

func (f fixture) addCoin(t *testing.T, txidByte string, vout int, sats int64) uuid.UUID {
	t.Helper()
	id := uuid.New()
	testutil.MustExec(t, f.db, `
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
	testutil.MustExec(t, f.db, `
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id, allowlist_revision,
			amount, raw_amount, destination_type, destination_address,
			fee_policy, status, next_attempt_at, requested_by, created_at, updated_at, external_id
		) VALUES (?, ?, ?, 1, 0.001, '0.001', 'address',
			'bc1qdestination', 'normal', 'queued', now(), 'reservation-test', now(), now(), gen_random_uuid()::text)`,
		id, f.blockchainID, assetID)
	return id
}

func (f fixture) consolidationRequest(targetSat int64, owner string) ReserveRequest {
	return ReserveRequest{
		BlockchainID: f.blockchainID,
		Purpose:      PurposeConsolidation, TargetSat: targetSat,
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

func newStore(t *testing.T, db *gorm.DB) *Store {
	t.Helper()
	store, err := NewStore(db)
	if err != nil {
		t.Fatalf("build the reservation store: %v", err)
	}
	return store
}

// Reads back through Load: the deferred totals trigger fires only at commit.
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

// Either caller may lose with insufficient funds; only a shared coin fails the test.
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

func TestReserveRefusesAMismatchedPurposeAndWithdrawal(t *testing.T) {
	f := newFixture(t)
	store := newStore(t, f.db)
	f.addCoin(t, "aa", 0, 900_000)
	withdrawalID := f.seedWithdrawal(t)

	withdrawalWithoutLink := f.consolidationRequest(500_000, "worker-1")
	withdrawalWithoutLink.Purpose = PurposeWithdrawal

	consolidationWithLink := f.consolidationRequest(500_000, "worker-1")
	consolidationWithLink.WithdrawalID = &withdrawalID

	for _, test := range []struct {
		name    string
		request ReserveRequest
		want    string
	}{
		{
			name:    "withdrawal with no withdrawal id",
			request: withdrawalWithoutLink,
			want:    "a withdrawal reservation must name its withdrawal",
		},
		{
			name:    "consolidation with one",
			request: consolidationWithLink,
			want:    "a consolidation reservation must not name a withdrawal",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := store.Reserve(context.Background(), test.request)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("%s: err = %v, want %q", test.name, err, test.want)
			}
		})
	}
}

func TestASpentCoinRecordsTheReservationItWasSpentUnder(t *testing.T) {
	f := newFixture(t)
	store := newStore(t, f.db)
	coin := f.addCoin(t, "aa", 0, 900_000)

	reservation, err := store.Reserve(
		context.Background(), f.consolidationRequest(500_000, "worker-1"))
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	// Mirrors spendCoins' UPDATE, so the fences below are tested against production's shape.
	testutil.MustExec(t, f.db, `
		UPDATE bitcoin_utxos
		   SET status = 'spent',
		       spent_by_reservation_id = reserved_by_reservation_id,
		       reserved_by_reservation_id = NULL,
		       spent_by_txid = ?,
		       spent_at = clock_timestamp(),
		       updated_at = clock_timestamp()
		 WHERE id = ? AND status <> 'spent'`,
		"0x"+strings.Repeat("ee", 32), coin)

	var spentUnder *uuid.UUID
	if err := f.db.Raw(`
		SELECT spent_by_reservation_id FROM bitcoin_utxos WHERE id = ?
	`, coin).Row().Scan(&spentUnder); err != nil {
		t.Fatalf("read the spend attribution: %v", err)
	}
	if spentUnder == nil || *spentUnder != reservation.ID {
		t.Fatalf("coin was spent under %v, want reservation %s", spentUnder, reservation.ID)
	}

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

func TestACoinWhoseTransactionWasRevertedIsNotSelectable(t *testing.T) {
	f := newFixture(t)
	store := newStore(t, f.db)
	f.addCoin(t, "aa", 0, 900_000)

	testutil.MustExec(t, f.db, `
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
