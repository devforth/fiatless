package bitcoinoutbound

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/bitcoinutxo"
)

func (f *outboundFixture) fundDeposit(
	t *testing.T, keySeed byte, txid string, vout int, sats int64,
) (uuid.UUID, string) {
	t.Helper()
	key := testKey(keySeed)
	address, script := taprootAddress(t, key)
	if f.depositKeys == nil {
		f.depositKeys = map[string]*btcec.PrivateKey{}
	}
	f.depositKeys[address] = key
	f.registerDepositWallet(t, address)
	id := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO bitcoin_utxos (
			id, blockchain_id, txid, vout, address, script_pubkey, amount_sat,
			observed_block_id, observed_position, chain_transaction_id, status
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 5, ?, 'available')`,
		id, f.blockchainID, txid, vout, address, script, sats,
		f.blockID, f.chainTxID)
	return id, address
}

type testKeyResolver struct{ keys map[string]*btcec.PrivateKey }

func (r *testKeyResolver) KeyFor(address string) (*btcec.PrivateKey, error) {
	key, ok := r.keys[address]
	if !ok {
		return nil, fmt.Errorf("no deposit key for %s", address)
	}
	return key, nil
}

func (f *outboundFixture) sweepSigner(t *testing.T) *TreasurySigner {
	t.Helper()
	signer, err := f.signer.WithDepositKeys(&testKeyResolver{keys: f.depositKeys})
	if err != nil {
		t.Fatalf("build the consolidation signer: %v", err)
	}
	return signer
}

func (f *outboundFixture) sweepWorker(t *testing.T, node Node, fees FeeSource) *Worker {
	t.Helper()
	return f.sweepWorkerOn(t, f.store, node, fees)
}

func (f *outboundFixture) sweepWorkerOn(t *testing.T, store *Store, node Node, fees FeeSource) *Worker {
	t.Helper()
	worker, err := NewWorker(store, node, fees, f.sweepSigner(t), WorkerConfig{
		Owner: "sweep-worker", NetworkIDs: []uuid.UUID{f.blockchainID},
		LeaseDuration: 5 * time.Minute, CoinLeaseDuration: 10 * time.Minute,
		RetryDelay: time.Second, ProviderID: "bitcoin-core",
	})
	if err != nil {
		t.Fatalf("build the sweep worker: %v", err)
	}
	return worker
}

func (f *outboundFixture) registerDepositWallet(t *testing.T, address string) {
	t.Helper()
	if f.walletMetaID == uuid.Nil {
		f.walletMetaID = uuid.New()
		mustExec(t, f.db, `
			INSERT INTO wallet_meta (id, main_wallet, blockchain_id)
			VALUES (?, ?, ?)`, f.walletMetaID, f.treasury, f.blockchainID)
	}
	index := len(f.depositKeys)
	walletID := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO wallets (id, address, meta_id, "index", derivation_path,
			created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, now(), now())`,
		walletID, address, f.walletMetaID, index,
		fmt.Sprintf("m/86'/1'/0'/0/%d", index))
	mustExec(t, f.db, `
		INSERT INTO deposit_wallets (
			id, blockchain_id, wallet_id, external_id,
			requested_address_type, actual_address_type, address, status,
			history_sync_status, history_sync_completed_at, max_attempts,
			next_attempt_at, requested_by, completed_at, created_at, updated_at
		) VALUES (?, ?, ?, ?, 'p2tr', 'p2tr', ?, 'active', 'completed',
			now(), 10, NULL, 'sweep-test', now(), now(), now())`,
		uuid.New(), f.blockchainID, walletID,
		fmt.Sprintf("sweep-%s-%d", f.blockchainID.String()[:8], index), address)
}

func (f *outboundFixture) sweepNetwork() SweepNetwork {
	return SweepNetworkFor(f.blockchainID, f.assetID, f.treasury)
}

func (f *outboundFixture) sweepSettings() SweepSettings {
	return SweepSettings{Enabled: true, MinimumSweepSat: 10_000}
}

func TestAConsolidationGathersDepositCoinsIntoTheTreasury(t *testing.T) {
	t.Parallel()
	fixture := newOutboundFixture(t)
	_, firstAddress := fixture.fundDeposit(t, 21, "0x"+strings.Repeat("a1", 32), 0, 400_000)
	_, secondAddress := fixture.fundDeposit(t, 22, "0x"+strings.Repeat("b2", 32), 0, 600_000)
	if firstAddress == secondAddress {
		t.Fatal("the two deposit fixtures derived one address; the test proves nothing")
	}
	// A treasury coin too, to prove it is left alone.
	fixture.fund(t, "0x"+strings.Repeat("c3", 32), 0, 900_000)

	settings := fixture.sweepSettings()
	node := &stubNode{outcome: SendAccepted}
	worker := fixture.sweepWorker(t, node, &stubFees{rate: 10})

	if err := worker.OpenSweep(context.Background(), fixture.sweepNetwork(), settings); err != nil {
		t.Fatalf("open a sweep: %v", err)
	}
	if err := worker.SweepNext(context.Background(), settings); err != nil {
		t.Fatalf("run the sweep: %v", err)
	}

	if node.calls != 1 {
		t.Fatalf("the node was called %d times, want 1", node.calls)
	}
	if got := fixture.scalar(t, `
		SELECT status FROM bitcoin_sweep_runs WHERE blockchain_id = ?
	`, fixture.blockchainID); got != "broadcast" {
		t.Fatalf("run status = %q, want broadcast", got)
	}

	if got := fixture.scalar(t, `
		SELECT count(*)::text FROM bitcoin_utxos
		 WHERE blockchain_id = ? AND status = 'reserved'
	`, fixture.blockchainID); got != "2" {
		t.Fatalf("%s coins reserved, want the 2 deposit coins", got)
	}
	if got := fixture.scalar(t, `
		SELECT status FROM bitcoin_utxos WHERE blockchain_id = ? AND address = ?
	`, fixture.blockchainID, fixture.treasury); got != "available" {
		t.Fatalf("the treasury coin is %q; a consolidation must not spend it", got)
	}

	var intent struct {
		InputTotal  int64 `gorm:"column:input_total_sat"`
		TreasurySat int64 `gorm:"column:treasury_sat"`
		FeeSat      int64 `gorm:"column:fee_sat"`
		InputCount  int   `gorm:"column:input_count"`
	}
	if err := fixture.db.Raw(`
		SELECT input_total_sat, treasury_sat, fee_sat, input_count
		  FROM bitcoin_sweep_intents WHERE blockchain_id = ?
	`, fixture.blockchainID).Scan(&intent).Error; err != nil {
		t.Fatalf("load the sweep intent: %v", err)
	}
	if intent.InputTotal != 1_000_000 || intent.InputCount != 2 {
		t.Fatalf("swept %d sat over %d inputs, want 1000000 over 2",
			intent.InputTotal, intent.InputCount)
	}
	if intent.TreasurySat+intent.FeeSat != intent.InputTotal {
		t.Fatalf("%d + %d != %d", intent.TreasurySat, intent.FeeSat, intent.InputTotal)
	}
	if intent.FeeSat <= 0 {
		t.Fatalf("fee = %d; a consolidation always pays one", intent.FeeSat)
	}
}

func TestASweepLinksItsTreasuryBeforeConfirmation(t *testing.T) {
	t.Parallel()
	fixture := newOutboundFixture(t)
	_, firstAddress := fixture.fundDeposit(t, 21, "0x"+strings.Repeat("a1", 32), 0, 400_000)
	_, secondAddress := fixture.fundDeposit(t, 22, "0x"+strings.Repeat("b2", 32), 0, 600_000)

	settings := fixture.sweepSettings()
	node := &stubNode{outcome: SendAccepted}
	worker := fixture.sweepWorker(t, node, &stubFees{rate: 10})
	if err := worker.OpenSweep(context.Background(), fixture.sweepNetwork(), settings); err != nil {
		t.Fatalf("open a sweep: %v", err)
	}
	if err := worker.SweepNext(context.Background(), settings); err != nil {
		t.Fatalf("run the sweep: %v", err)
	}

	if err := worker.LinkSweeps(context.Background(), settings); err != nil {
		t.Fatalf("link with nothing on chain: %v", err)
	}
	if got := fixture.scalar(t, `
		SELECT count(*)::text FROM bitcoin_sweep_transaction_links`); got != "0" {
		t.Fatalf("%s links written before the transaction was seen", got)
	}

	sweepTxID := fixture.scalar(t, `
		SELECT txid FROM bitcoin_sweep_intents WHERE blockchain_id = ?`, fixture.blockchainID)
	fixture.observeDetected(t, sweepTxID)

	if err := worker.LinkSweeps(context.Background(), settings); err != nil {
		t.Fatalf("link the detected sweep: %v", err)
	}

	if got := fixture.scalar(t, `
		SELECT count(*)::text FROM bitcoin_sweep_transaction_links WHERE is_treasury`); got != "1" {
		t.Fatalf("%s treasury links, want exactly 1", got)
	}
	treasuryLinked := fixture.scalar(t, `
		SELECT address FROM bitcoin_sweep_transaction_links WHERE is_treasury`)
	if treasuryLinked != fixture.treasury {
		t.Fatalf("linked treasury %q, want %q", treasuryLinked, fixture.treasury)
	}
	sources := fixture.scalar(t, `
		SELECT string_agg(address, ',' ORDER BY address)
		  FROM bitcoin_sweep_transaction_links WHERE NOT is_treasury`)
	for _, want := range []string{firstAddress, secondAddress} {
		if !strings.Contains(sources, want) {
			t.Fatalf("swept address %s is not linked (got %s)", want, sources)
		}
	}

	if got := fixture.scalar(t, `
		SELECT count(*)::text FROM project_chain_transaction_roles
		 WHERE blockchain_id = ? AND role = 'sweep'`, fixture.blockchainID); got != "1" {
		t.Fatalf("%s sweep visibility roles, want 1", got)
	}

	if err := worker.LinkSweeps(context.Background(), settings); err != nil {
		t.Fatalf("link a second time: %v", err)
	}
	if got := fixture.scalar(t, `
		SELECT count(*)::text FROM bitcoin_sweep_transaction_links`); got != "3" {
		t.Fatalf("%s links after a second pass, want the same 3", got)
	}
}

func (f *outboundFixture) observeDetected(t *testing.T, txHash string) uuid.UUID {
	t.Helper()
	var policyID uuid.UUID
	if err := f.db.Raw(`
		SELECT policy_id FROM confirmation_policy_heads WHERE blockchain_id = ?
	`, f.blockchainID).Row().Scan(&policyID); err != nil {
		t.Fatalf("load the confirmation policy head: %v", err)
	}
	id := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, state, effective_policy_id,
			effective_policy_version, confirmation_mode, required_confirmation_count,
			current_confirmation_count, remaining_confirmation_count, progress_percent,
			confirmation_calculated_at, scanner_stale, created_at, updated_at
		) VALUES (?, ?, ?, 'detected', ?, 1, 'count', 1, 0, 1, 0,
			now(), false, now(), now())`,
		id, f.blockchainID, txHash, policyID)
	return id
}

func TestASweepSettlesOnlyOnceItsCoinsAreGone(t *testing.T) {
	fixture := newOutboundFixture(t)
	fixture.fundDeposit(t, 21, "0x"+strings.Repeat("a1", 32), 0, 400_000)
	fixture.fundDeposit(t, 22, "0x"+strings.Repeat("b2", 32), 0, 600_000)

	settings := fixture.sweepSettings()
	worker := fixture.sweepWorker(t, &stubNode{outcome: SendAccepted}, &stubFees{rate: 10})
	if err := worker.OpenSweep(context.Background(), fixture.sweepNetwork(), settings); err != nil {
		t.Fatalf("open a sweep: %v", err)
	}
	if err := worker.SweepNext(context.Background(), settings); err != nil {
		t.Fatalf("run the sweep: %v", err)
	}
	sweepTxID := fixture.scalar(t, `
		SELECT txid FROM bitcoin_sweep_intents WHERE blockchain_id = ?`, fixture.blockchainID)
	fixture.observeDetected(t, sweepTxID)
	if err := worker.LinkSweeps(context.Background(), settings); err != nil {
		t.Fatalf("link: %v", err)
	}

	if err := worker.SettleSweeps(context.Background(), settings); err != nil {
		t.Fatalf("settle before the spend: %v", err)
	}
	if got := fixture.scalar(t, `
		SELECT status FROM bitcoin_sweep_runs WHERE blockchain_id = ?
	`, fixture.blockchainID); got != "broadcast" {
		t.Fatalf("run settled at %q before its coins were spent", got)
	}

	reservationID := fixture.scalar(t, `
		SELECT reservation_id::text FROM bitcoin_sweep_runs WHERE blockchain_id = ?
	`, fixture.blockchainID)
	mustExec(t, fixture.db, `
		UPDATE bitcoin_utxos
		   SET status = 'spent', spent_by_reservation_id = reserved_by_reservation_id,
		       reserved_by_reservation_id = NULL,
		       spent_by_txid = ?, spent_at = clock_timestamp(),
		       updated_at = clock_timestamp()
		 WHERE reserved_by_reservation_id = ?::uuid`, sweepTxID, reservationID)
	mustExec(t, fixture.db, `
		UPDATE bitcoin_utxo_reservations
		   SET status = 'consumed', terminal_at = clock_timestamp(),
		       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
		       updated_at = clock_timestamp()
		 WHERE id = ?::uuid`, reservationID)

	if err := worker.SettleSweeps(context.Background(), settings); err != nil {
		t.Fatalf("settle: %v", err)
	}
	if got := fixture.scalar(t, `
		SELECT status FROM bitcoin_sweep_runs WHERE blockchain_id = ?
	`, fixture.blockchainID); got != "confirmed" {
		t.Fatalf("run status = %q, want confirmed", got)
	}
}

// The open asks what its claim would take (BITCOIN_SWEEP_MINIMUM_SAT included): coins below it open no run, by the
// schedule or by Sweep now, and coins that reach it open one (TABLE-AUDIT 11-27, nile2 run 627c0d4b).
func TestNoSweepOpensOverCoinsBelowTheMinimum(t *testing.T) {
	t.Parallel()
	fixture := newOutboundFixture(t)
	_, address := fixture.fundDeposit(t, 21, "0x"+strings.Repeat("a1", 32), 0, 15_000)
	settings := fixture.sweepSettings()
	settings.MinimumSweepSat = 100_000
	worker := fixture.sweepWorker(t, &stubNode{outcome: SendAccepted}, &stubFees{rate: 10})
	if err := worker.OpenSweep(context.Background(), fixture.sweepNetwork(), settings); err != nil {
		t.Fatalf("the scheduled open: %v", err)
	}
	if err := worker.OpenSweepNow(context.Background(), fixture.sweepNetwork(), settings); err != nil {
		t.Fatalf("Sweep now: %v", err)
	}
	if got := fixture.scalar(t, `SELECT count(*)::text FROM bitcoin_sweep_runs WHERE blockchain_id = ?`,
		fixture.blockchainID); got != "0" {
		t.Fatalf("%s runs opened over 15,000 sat against a 100,000 sat minimum, want none", got)
	}

	// Exactly the minimum, before the fee, is what the claim's selection could still send.
	fixture.moreDepositCoins(t, address, 1, 85_000)
	if err := worker.OpenSweep(context.Background(), fixture.sweepNetwork(), settings); err != nil {
		t.Fatalf("the scheduled open: %v", err)
	}
	if got := fixture.scalar(t, `
		SELECT COALESCE(string_agg(status, ','), 'none') FROM bitcoin_sweep_runs WHERE blockchain_id = ?`,
		fixture.blockchainID); got != "queued" {
		t.Fatalf("runs = %s once the coins reach the minimum, want one queued", got)
	}
}

func TestASweepWithNoDepositCoinsIsQuiet(t *testing.T) {
	fixture := newOutboundFixture(t)
	// Only a treasury coin, which the sweep must ignore.
	fixture.fund(t, "0x"+strings.Repeat("c3", 32), 0, 900_000)

	settings := fixture.sweepSettings()
	node := &stubNode{outcome: SendAccepted}
	worker := fixture.sweepWorker(t, node, &stubFees{rate: 10})
	if err := worker.OpenSweep(context.Background(), fixture.sweepNetwork(), settings); err != nil {
		t.Fatalf("open a sweep: %v", err)
	}
	if err := worker.SweepNext(context.Background(), settings); err != nil {
		t.Fatalf("an empty sweep reported an error: %v", err)
	}
	if node.calls != 0 {
		t.Fatalf("the node was called %d times with nothing to sweep", node.calls)
	}
	if got := fixture.scalar(t, `
		SELECT status FROM bitcoin_utxos WHERE blockchain_id = ? AND address = ?
	`, fixture.blockchainID, fixture.treasury); got != "available" {
		t.Fatalf("the treasury coin is %q; a sweep must never touch it", got)
	}
}

func TestOnlyOneSweepRunsPerNetwork(t *testing.T) {
	t.Parallel()
	fixture := newOutboundFixture(t)
	fixture.fundDeposit(t, 21, "0x"+strings.Repeat("a1", 32), 0, 400_000)
	settings := fixture.sweepSettings()
	worker := fixture.sweepWorker(t, &stubNode{outcome: SendAccepted}, &stubFees{rate: 10})

	if err := worker.OpenSweep(context.Background(), fixture.sweepNetwork(), settings); err != nil {
		t.Fatalf("open the first sweep: %v", err)
	}
	if err := worker.OpenSweep(context.Background(), fixture.sweepNetwork(), settings); err != nil {
		t.Fatalf("the second open reported an error instead of doing nothing: %v", err)
	}
	if got := fixture.scalar(t, `
		SELECT count(*)::text FROM bitcoin_sweep_runs WHERE blockchain_id = ?
	`, fixture.blockchainID); got != "1" {
		t.Fatalf("%s runs open, want 1", got)
	}
}

func TestARefusedSweepKeepsItsCoins(t *testing.T) {
	t.Parallel()
	fixture := newOutboundFixture(t)
	fixture.fundDeposit(t, 21, "0x"+strings.Repeat("a1", 32), 0, 400_000)
	fixture.fundDeposit(t, 22, "0x"+strings.Repeat("b2", 32), 0, 600_000)

	settings := fixture.sweepSettings()
	node := &stubNode{outcome: SendRejected, err: errors.New("min relay fee not met")}
	worker := fixture.sweepWorker(t, node, &stubFees{rate: 10})
	if err := worker.OpenSweep(context.Background(), fixture.sweepNetwork(), settings); err != nil {
		t.Fatalf("open a sweep: %v", err)
	}
	if err := worker.SweepNext(context.Background(), settings); err == nil {
		t.Fatal("a rejected send reported success")
	}
	if got := fixture.scalar(t, `
		SELECT count(*)::text FROM bitcoin_utxos
		 WHERE blockchain_id = ? AND status = 'reserved'`, fixture.blockchainID); got != "2" {
		t.Fatalf("%s coins still held after a rejected sweep, want 2", got)
	}
}

func TestAConsolidationRetrySpendsTheSameCoins(t *testing.T) {
	fixture := newOutboundFixture(t)
	fixture.fundDeposit(t, 21, "0x"+strings.Repeat("a1", 32), 0, 400_000)
	fixture.fundDeposit(t, 22, "0x"+strings.Repeat("b2", 32), 0, 600_000)

	settings := fixture.sweepSettings()
	worker := fixture.sweepWorker(t, &stubNode{outcome: SendAccepted}, &stubFees{rate: 10})
	if err := worker.OpenSweep(context.Background(), fixture.sweepNetwork(), settings); err != nil {
		t.Fatalf("open a sweep: %v", err)
	}

	run, err := fixture.store.ClaimSweep(
		context.Background(), "sweep-worker", []uuid.UUID{fixture.blockchainID},
		time.Millisecond)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	first, err := fixture.store.PrepareSweep(
		context.Background(), *run, fixture.sweepSigner(t), 10, SweepPolicy{
			MinimumSweepSat: settings.MinimumSweepSat, CoinLeaseDuration: time.Hour,
			ProviderID: "bitcoin-core",
		})
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}

	// Move both timestamps: the CHECK requires expiry after acquisition.
	// A sweep's mutex is its reservation, not its lease: two claimers re-sign the same outpoints.
	mustExec(t, fixture.db, `
		UPDATE bitcoin_sweep_runs
		   SET lease_acquired_at = clock_timestamp() - interval '2 minutes',
		       lease_expires_at = clock_timestamp() - interval '1 minute'
		 WHERE id = ?`, run.ID)
	retry, err := fixture.store.ClaimSweep(
		context.Background(), "sweep-worker-2", []uuid.UUID{fixture.blockchainID}, time.Hour)
	if err != nil {
		t.Fatalf("re-claim: %v", err)
	}
	if retry.ReservationID == nil || *retry.ReservationID != first.ReservationID {
		t.Fatalf("the retry holds reservation %v, want the original %s",
			retry.ReservationID, first.ReservationID)
	}
	second, err := fixture.store.PrepareSweep(
		context.Background(), *retry, fixture.sweepSigner(t), 20, SweepPolicy{
			MinimumSweepSat: settings.MinimumSweepSat, CoinLeaseDuration: time.Hour,
			ProviderID: "bitcoin-core",
		})
	if err != nil {
		t.Fatalf("re-prepare: %v", err)
	}
	if second.ReservationID != first.ReservationID {
		t.Fatalf("the retry reserved %s, want the original %s",
			second.ReservationID, first.ReservationID)
	}
	if second.TxID == first.TxID {
		t.Fatal("a re-priced sweep produced the same txid; the fee bump did nothing")
	}
	if second.FeeSat <= first.FeeSat {
		t.Fatalf("re-priced fee %d is not above the original %d",
			second.FeeSat, first.FeeSat)
	}
	if second.InputSat != first.InputSat {
		t.Fatalf("the retry spends %d sat, want the original %d",
			second.InputSat, first.InputSat)
	}
}

func TestASweepRefusesAMismatchedTreasury(t *testing.T) {
	t.Parallel()
	fixture := newOutboundFixture(t)
	fixture.fundDeposit(t, 21, "0x"+strings.Repeat("a1", 32), 0, 400_000)
	settings := fixture.sweepSettings()
	worker := fixture.sweepWorker(t, &stubNode{outcome: SendAccepted}, &stubFees{rate: 10})
	if err := worker.OpenSweep(context.Background(), fixture.sweepNetwork(), settings); err != nil {
		t.Fatalf("open a sweep: %v", err)
	}
	run, err := fixture.store.ClaimSweep(
		context.Background(), "sweep-worker", []uuid.UUID{fixture.blockchainID}, time.Hour)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	stranger, _ := taprootAddress(t, testKey(99))
	run.TreasuryAddress = stranger
	_, err = fixture.store.PrepareSweep(
		context.Background(), *run, fixture.sweepSigner(t), 10, SweepPolicy{
			MinimumSweepSat: 1, CoinLeaseDuration: time.Hour,
			ProviderID: "bitcoin-core",
		})
	if !errors.Is(err, ErrInvalidSweepPlan) {
		t.Fatalf("got %v, want ErrInvalidSweepPlan", err)
	}
}

func TestConsolidationSelectionExcludesTheTreasury(t *testing.T) {
	t.Parallel()
	fixture := newOutboundFixture(t)
	fixture.fund(t, "0x"+strings.Repeat("c3", 32), 0, 900_000)

	err := fixture.db.Transaction(func(tx *gorm.DB) error {
		_, reserveErr := bitcoinutxo.ReserveConsolidationTx(
			tx, bitcoinutxo.ConsolidationRequest{
				BlockchainID:   fixture.blockchainID,
				TreasuryScript: fixture.script, TreasuryAddress: fixture.treasury,
				FeeRateSatPerVByte: 10, MinimumSweepSat: 1,
				Owner: "sweep-test", LeaseDuration: time.Hour,
			})
		return reserveErr
	})
	if !errors.Is(err, bitcoinutxo.ErrNothingToConsolidate) {
		t.Fatalf("got %v, want ErrNothingToConsolidate — the treasury coin must be invisible", err)
	}
}

// As on every other family: a deposit wallet is consolidated only once its history completed.
func TestOnlyWalletsWhoseHistoryCompletedAreConsolidated(t *testing.T) {
	t.Parallel()
	fixture := newOutboundFixture(t)
	ctx, settings := context.Background(), fixture.sweepSettings()
	_, pending := fixture.fundDeposit(t, 21, "0x"+strings.Repeat("a1", 32), 0, 600_000)
	mustExec(t, fixture.db, `
		UPDATE deposit_wallets SET history_sync_status = 'pending', history_sync_completed_at = NULL
		 WHERE address = ?`, pending)
	worker := fixture.sweepWorker(t, &stubNode{outcome: SendAccepted}, &stubFees{rate: 10})
	if err := worker.OpenSweep(ctx, fixture.sweepNetwork(), settings); err != nil {
		t.Fatalf("open: %v", err)
	}
	if got := fixture.scalar(t, `SELECT count(*)::text FROM bitcoin_sweep_runs WHERE blockchain_id = ?`,
		fixture.blockchainID); got != "0" {
		t.Fatalf("%s runs opened over a wallet whose history is pending, want none", got)
	}

	_, completed := fixture.fundDeposit(t, 22, "0x"+strings.Repeat("b2", 32), 0, 400_000)
	fixture.sweepCycles(t, worker, 1)
	if got := fixture.scalar(t, `
		SELECT string_agg(address, ',') FROM bitcoin_utxos WHERE blockchain_id = ? AND status = 'reserved'`,
		fixture.blockchainID); got != completed {
		t.Fatalf("the run holds coins at %s, want only the completed wallet %s", got, completed)
	}
}

// More coins at a funded deposit address, each its own outpoint.
func (f *outboundFixture) moreDepositCoins(t *testing.T, address string, count int, sats int64) {
	t.Helper()
	mustExec(t, f.db, `
		INSERT INTO bitcoin_utxos (
			id, blockchain_id, txid, vout, address, script_pubkey, amount_sat,
			observed_block_id, observed_position, chain_transaction_id, status)
		SELECT gen_random_uuid(), model.blockchain_id,
		       '0x' || encode(sha256(gen_random_uuid()::text::bytea), 'hex'), 0,
		       model.address, model.script_pubkey, ?,
		       model.observed_block_id, model.observed_position, model.chain_transaction_id, 'available'
		  FROM (SELECT * FROM bitcoin_utxos WHERE blockchain_id = ? AND address = ? LIMIT 1) AS model,
		       generate_series(1, ?)`,
		sats, f.blockchainID, address, count)
}

func (f *outboundFixture) sweepCycles(t *testing.T, worker *Worker, cycles int) {
	t.Helper()
	settings := f.sweepSettings()
	for cycle := 0; cycle < cycles; cycle++ {
		if err := worker.OpenSweep(context.Background(), f.sweepNetwork(), settings); err != nil {
			t.Fatalf("open cycle %d: %v", cycle, err)
		}
		if err := worker.SweepNext(context.Background(), settings); err != nil {
			t.Fatalf("sweep cycle %d: %v", cycle, err)
		}
	}
}

// One transaction holds 200 inputs; the rest wait for the next run instead of stopping every run.
func TestMoreDepositCoinsThanOneTransactionHoldsStillConsolidate(t *testing.T) {
	t.Parallel()
	fixture := newOutboundFixture(t)
	_, address := fixture.fundDeposit(t, 21, "0x"+strings.Repeat("a1", 32), 0, 50_000)
	fixture.moreDepositCoins(t, address, 200, 50_000)
	node := &stubNode{outcome: SendAccepted}
	fixture.sweepCycles(t, fixture.sweepWorker(t, node, &stubFees{rate: 2}), 1)

	if node.calls != 1 {
		t.Fatalf("the node was called %d times with 201 deposit coins, want one consolidation", node.calls)
	}
	if got := fixture.scalar(t, `
		SELECT input_count || '/' || (SELECT count(*) FROM bitcoin_utxos
		                               WHERE blockchain_id = ? AND status = 'available')
		  FROM bitcoin_sweep_intents WHERE blockchain_id = ?`,
		fixture.blockchainID, fixture.blockchainID); got != "200/1" {
		t.Fatalf("inputs/coins left = %s, want 200/1", got)
	}
}

// A stranger's dust sorts last; left in, 199 dust inputs cost more than the real coin brings.
func TestDustCannotCrowdOutARealDeposit(t *testing.T) {
	t.Parallel()
	fixture := newOutboundFixture(t)
	_, address := fixture.fundDeposit(t, 21, "0x"+strings.Repeat("a1", 32), 0, 100_000)
	fixture.moreDepositCoins(t, address, 201, 300)
	node := &stubNode{outcome: SendAccepted}
	fixture.sweepCycles(t, fixture.sweepWorker(t, node, &stubFees{rate: 20}), 1)

	if node.calls != 1 {
		t.Fatalf("the node was called %d times; 201 dust coins stopped the real deposit's sweep", node.calls)
	}
	if got := fixture.scalar(t, `
		SELECT input_count || '/' || input_total_sat FROM bitcoin_sweep_intents WHERE blockchain_id = ?`,
		fixture.blockchainID); got != "1/100000" {
		t.Fatalf("swept inputs/sat = %s, want the one real coin 1/100000", got)
	}
}

// A run an earlier open left over dust alone (nile2 run 627c0d4b, queued over one 15,000 sat coin) is retired by its
// next claim under a named reason, its attempt refunded and nothing sent; the next open waits for coins that reach it.
func TestARunOpenOverDustAloneIsRetiredBelowTheMinimum(t *testing.T) {
	t.Parallel()
	fixture := newOutboundFixture(t)
	_, address := fixture.fundDeposit(t, 21, "0x"+strings.Repeat("a1", 32), 0, 300)
	fixture.moreDepositCoins(t, address, 3, 300)
	mustExec(t, fixture.db, `
		INSERT INTO bitcoin_sweep_runs (id, blockchain_id, chain_asset_id, status, treasury_address, next_attempt_at,
		                                created_by)
		VALUES (gen_random_uuid(), ?, ?, 'queued', ?, clock_timestamp(), 'fiatless-bitcoin-sweep')`,
		fixture.blockchainID, fixture.assetID, fixture.treasury)
	node := &stubNode{outcome: SendAccepted}
	fixture.sweepCycles(t, fixture.sweepWorker(t, node, &stubFees{rate: 20}), 3)
	if got := fixture.scalar(t, `
		SELECT string_agg(status || '/' || COALESCE(failure_code, '-') || '/' || attempt_count, ',')
		  FROM bitcoin_sweep_runs WHERE blockchain_id = ?`, fixture.blockchainID); got != "failed/below_sweep_minimum/0" ||
		node.calls != 0 {
		t.Fatalf("runs = %s after %d sends over dust alone, want one failed/below_sweep_minimum/0 and no send",
			got, node.calls)
	}
	if got := fixture.scalar(t, `
		SELECT count(*)::text FROM bitcoin_utxos WHERE blockchain_id = ? AND status = 'available'`,
		fixture.blockchainID); got != "4" {
		t.Fatalf("%s of the 4 dust coins are still available, want all", got)
	}

	fixture.moreDepositCoins(t, address, 1, 50_000)
	fixture.sweepCycles(t, fixture.sweepWorker(t, node, &stubFees{rate: 20}), 1)
	if got := fixture.scalar(t, `
		SELECT string_agg(status, ',' ORDER BY created_at) FROM bitcoin_sweep_runs WHERE blockchain_id = ?`,
		fixture.blockchainID); got != "failed,broadcast" || node.calls != 1 {
		t.Fatalf("runs = %s after %d sends, want the retired run and one consolidation", got, node.calls)
	}
}

// Coins that reach the minimum before the fee but not after it wait for the fee to fall or for more coins, unpaid.
func TestWaitingForMoreCoinsNeverExhaustsTheSweepLane(t *testing.T) {
	t.Parallel()
	fixture := newOutboundFixture(t)
	fixture.fundDeposit(t, 21, "0x"+strings.Repeat("a1", 32), 0, 100_500)

	settings := fixture.sweepSettings()
	settings.MinimumSweepSat = 100_000
	node := &stubNode{outcome: SendAccepted}
	// No retry delay, so every cycle below can claim the run again at once.
	worker, err := NewWorker(fixture.store, node, &stubFees{rate: 10}, fixture.sweepSigner(t), WorkerConfig{
		Owner: "sweep-worker", NetworkIDs: []uuid.UUID{fixture.blockchainID},
		LeaseDuration: 5 * time.Minute, CoinLeaseDuration: 10 * time.Minute,
		ProviderID: "bitcoin-core",
	})
	if err != nil {
		t.Fatalf("build the sweep worker: %v", err)
	}
	if err := worker.OpenSweep(context.Background(), fixture.sweepNetwork(), settings); err != nil {
		t.Fatalf("open a sweep: %v", err)
	}

	maxAttempts := fixture.scalar(t, `
		SELECT max_attempts::text FROM bitcoin_sweep_runs WHERE blockchain_id = ?
	`, fixture.blockchainID)
	cycles, err := strconv.Atoi(maxAttempts)
	if err != nil {
		t.Fatalf("read max_attempts: %v", err)
	}
	// One more than the budget, so a wait that spends attempts cannot claim on the last cycle.
	for cycle := 0; cycle <= cycles; cycle++ {
		if err := worker.SweepNext(context.Background(), settings); err != nil {
			t.Fatalf("wait cycle %d reported an error instead of waiting: %v", cycle, err)
		}
	}

	if node.calls != 0 {
		t.Fatalf("the node was called %d times while the lane was only waiting", node.calls)
	}
	if got := fixture.scalar(t, `
		SELECT attempt_count::text FROM bitcoin_sweep_runs WHERE blockchain_id = ?
	`, fixture.blockchainID); got != "0" {
		t.Fatalf("after %d ordinary waits the run has spent %s attempts; waiting must "+
			"be free, or the lane retires itself while deposits accumulate", cycles+1, got)
	}

	fixture.fundDeposit(t, 22, "0x"+strings.Repeat("b2", 32), 0, 9_000_000)
	if err := worker.SweepNext(context.Background(), settings); err != nil {
		t.Fatalf("the lane could not act once the coins were worth moving: %v", err)
	}
	if node.calls != 1 {
		t.Fatalf("the node was called %d times, want the one consolidation that is "+
			"now worth making", node.calls)
	}
	if got := fixture.scalar(t, `
		SELECT status FROM bitcoin_sweep_runs WHERE blockchain_id = ?
	`, fixture.blockchainID); got != "broadcast" {
		t.Fatalf("run status = %q after a consolidation that should have been sent", got)
	}
}
