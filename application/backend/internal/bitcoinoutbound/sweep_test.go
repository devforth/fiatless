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

// fundDeposit adds one spendable coin on a DEPOSIT address rather than the
// treasury. That distinction is the whole point of this lane: a withdrawal can
// only spend the treasury, so a coin here is money the project cannot pay out
// until a consolidation moves it.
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

// testKeyResolver hands back the deposit keys the fixture derived, which is what
// the wallet manager does in production: look the address up and re-derive.
type testKeyResolver struct{ keys map[string]*btcec.PrivateKey }

func (r *testKeyResolver) KeyFor(address string) (*btcec.PrivateKey, error) {
	key, ok := r.keys[address]
	if !ok {
		return nil, fmt.Errorf("no deposit key for %s", address)
	}
	return key, nil
}

// sweepSigner is the treasury signer plus the deposit keys, which is the only
// difference between a signer that can withdraw and one that can consolidate.
func (f *outboundFixture) sweepSigner(t *testing.T) *TreasurySigner {
	t.Helper()
	signer, err := f.signer.WithDepositKeys(&testKeyResolver{keys: f.depositKeys})
	if err != nil {
		t.Fatalf("build the consolidation signer: %v", err)
	}
	return signer
}

// sweepWorker is a worker whose signer can spend deposit addresses.
func (f *outboundFixture) sweepWorker(t *testing.T, node Node, fees FeeSource) *Worker {
	t.Helper()
	worker, err := NewWorker(f.store, node, fees, f.sweepSigner(t), WorkerConfig{
		Owner: "sweep-worker", NetworkIDs: []uuid.UUID{f.blockchainID},
		LeaseDuration: 5 * time.Minute, CoinLeaseDuration: 10 * time.Minute,
		RetryDelay: time.Second, ProviderID: "bitcoin-core",
	})
	if err != nil {
		t.Fatalf("build the sweep worker: %v", err)
	}
	return worker
}

// registerDepositWallet makes an address a deposit wallet of the project, which
// is how the lane learns whose coins it is sweeping. Without it the run cannot
// open at all — deliberately, because a coin whose owner is unknown must not be
// swept into anyone's treasury.
func (f *outboundFixture) registerDepositWallet(t *testing.T, address string) {
	t.Helper()
	f.registerDepositWalletFor(t, address, defaultProjectID)
}

// registerDepositWalletFor attributes the wallet to a named project. Which
// project owns a coin is the whole question a consolidation has to answer
// before it spends one, so a fixture that can only make coins for one project
// cannot ask it.
func (f *outboundFixture) registerDepositWalletFor(
	t *testing.T, address string, projectID uuid.UUID,
) {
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
			id, project_id, blockchain_id, wallet_id, external_id,
			requested_address_type, actual_address_type, address, status,
			history_sync_status, history_sync_completed_at, max_attempts,
			next_attempt_at, requested_by, completed_at, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, 'p2tr', 'p2tr', ?, 'active', 'completed',
			now(), 10, NULL, 'sweep-test', now(), now(), now())`,
		uuid.New(), projectID, f.blockchainID, walletID,
		fmt.Sprintf("sweep-%s-%d", f.blockchainID.String()[:8], index), address)
}

func (f *outboundFixture) sweepNetwork() SweepNetwork {
	return SweepNetworkFor(f.blockchainID, f.assetID, f.treasury)
}

func (f *outboundFixture) sweepSettings() SweepSettings {
	return SweepSettings{Enabled: true, MinimumSweepSat: 10_000}
}

// TestAConsolidationGathersDepositCoinsIntoTheTreasury is the lane end to end:
// open a run, reserve every deposit coin, sign one transaction over exactly
// them, and send it.
func TestAConsolidationGathersDepositCoinsIntoTheTreasury(t *testing.T) {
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

	// Exactly the two deposit coins are held, and the treasury's is untouched.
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

	// The intent balances: everything in, minus the fee, out to the treasury.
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

// TestASweepLinksItsTreasuryBeforeConfirmation is the ledger-correctness test,
// and the most important one here.
//
// The confirmation worker materialises a transaction's effects once and admits
// the treasury's credit only if a link already names its address. Without the
// link the project is debited for every deposit coin and credited nothing — the
// swept principal vanishes from the ledger with no error anywhere.
func TestASweepLinksItsTreasuryBeforeConfirmation(t *testing.T) {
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

	// Nothing to link yet: the chain has not seen the transaction.
	if err := worker.LinkSweeps(context.Background(), settings); err != nil {
		t.Fatalf("link with nothing on chain: %v", err)
	}
	if got := fixture.scalar(t, `
		SELECT count(*)::text FROM bitcoin_sweep_transaction_links`); got != "0" {
		t.Fatalf("%s links written before the transaction was seen", got)
	}

	// The scanner detects it — DETECTED, not confirmed, which is the state the
	// link has to be written in.
	sweepTxID := fixture.scalar(t, `
		SELECT txid FROM bitcoin_sweep_intents WHERE blockchain_id = ?`, fixture.blockchainID)
	fixture.observeDetected(t, sweepTxID)

	if err := worker.LinkSweeps(context.Background(), settings); err != nil {
		t.Fatalf("link the detected sweep: %v", err)
	}

	// One treasury row, and one row per swept address.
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

	// And the project can see the transaction at all, which the ownership query
	// requires before it will read any link.
	if got := fixture.scalar(t, `
		SELECT count(*)::text FROM project_chain_transaction_roles
		 WHERE project_id = ? AND role = 'sweep'`, defaultProjectID); got != "1" {
		t.Fatalf("%s sweep visibility roles, want 1", got)
	}

	// Idempotent: a second pass must not double the rows.
	if err := worker.LinkSweeps(context.Background(), settings); err != nil {
		t.Fatalf("link a second time: %v", err)
	}
	if got := fixture.scalar(t, `
		SELECT count(*)::text FROM bitcoin_sweep_transaction_links`); got != "3" {
		t.Fatalf("%s links after a second pass, want the same 3", got)
	}
}

// observeDetected records the sweep transaction on chain in the DETECTED state.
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

// TestASweepSettlesOnlyOnceItsCoinsAreGone. Retiring the run earlier would close
// the only record still reporting the consolidation as unfinished.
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

	// The coins are still reserved, so there is nothing to settle.
	if err := worker.SettleSweeps(context.Background(), settings); err != nil {
		t.Fatalf("settle before the spend: %v", err)
	}
	if got := fixture.scalar(t, `
		SELECT status FROM bitcoin_sweep_runs WHERE blockchain_id = ?
	`, fixture.blockchainID); got != "broadcast" {
		t.Fatalf("run settled at %q before its coins were spent", got)
	}

	// The ingester observes the spend and consumes the reservation. Settlement
	// waits for exactly that rather than doing it, because a reservation whose
	// coins are gone but which is still active is subtracted from every solvency
	// read forever.
	reservationID := fixture.scalar(t, `
		SELECT reservation_id::text FROM bitcoin_sweep_runs WHERE blockchain_id = ?
	`, fixture.blockchainID)
	mustExec(t, fixture.db, `
		UPDATE bitcoin_utxos
		   SET status = 'spent', reserved_by_reservation_id = NULL,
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

// TestASweepWaitsWhenTheCoinsAreNotWorthMoving. The lane must be quiet rather
// than failing: dust becomes worth sweeping when the rate falls or more arrives.
func TestASweepWaitsWhenTheCoinsAreNotWorthMoving(t *testing.T) {
	fixture := newOutboundFixture(t)
	fixture.fundDeposit(t, 21, "0x"+strings.Repeat("a1", 32), 0, 20_000)

	settings := fixture.sweepSettings()
	settings.MinimumSweepSat = 5_000_000
	node := &stubNode{outcome: SendAccepted}
	worker := fixture.sweepWorker(t, node, &stubFees{rate: 10})
	if err := worker.OpenSweep(context.Background(), fixture.sweepNetwork(), settings); err != nil {
		t.Fatalf("open a sweep: %v", err)
	}
	if err := worker.SweepNext(context.Background(), settings); err != nil {
		t.Fatalf("a sweep below the minimum reported an error instead of waiting: %v", err)
	}
	if node.calls != 0 {
		t.Fatalf("the node was called %d times for a sweep that should not have run", node.calls)
	}
	// Requeued, not stuck: the coins were never reserved so the run can retry.
	if got := fixture.scalar(t, `
		SELECT status FROM bitcoin_sweep_runs WHERE blockchain_id = ?
	`, fixture.blockchainID); got != "queued" {
		t.Fatalf("run status = %q, want queued", got)
	}
	if got := fixture.scalar(t, `
		SELECT count(*)::text FROM bitcoin_utxos
		 WHERE blockchain_id = ? AND status = 'reserved'`, fixture.blockchainID); got != "0" {
		t.Fatalf("%s coins reserved by a sweep that did not run", got)
	}
}

// TestASweepWithNoDepositCoinsIsQuiet. An empty deposit set is the ordinary
// state of a healthy deployment between deposits.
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

// TestOnlyOneSweepRunsPerNetwork. Two concurrent runs would race for the same
// coins.
func TestOnlyOneSweepRunsPerNetwork(t *testing.T) {
	fixture := newOutboundFixture(t)
	fixture.fundDeposit(t, 21, "0x"+strings.Repeat("a1", 32), 0, 400_000)
	settings := fixture.sweepSettings()
	worker := fixture.sweepWorker(t, &stubNode{outcome: SendAccepted}, &stubFees{rate: 10})

	if err := worker.OpenSweep(context.Background(), fixture.sweepNetwork(), settings); err != nil {
		t.Fatalf("open the first sweep: %v", err)
	}
	// The second open is absorbed, not an error: it is the ordinary outcome of a
	// loop that runs on a timer.
	if err := worker.OpenSweep(context.Background(), fixture.sweepNetwork(), settings); err != nil {
		t.Fatalf("the second open reported an error instead of doing nothing: %v", err)
	}
	if got := fixture.scalar(t, `
		SELECT count(*)::text FROM bitcoin_sweep_runs WHERE blockchain_id = ?
	`, fixture.blockchainID); got != "1" {
		t.Fatalf("%s runs open, want 1", got)
	}
}

// TestARefusedSweepKeepsItsCoins. Handing them back would let a withdrawal spend
// coins a still-valid consolidation can also spend — one confirms, the other is
// invalid forever while its ledger entry says funded.
func TestARefusedSweepKeepsItsCoins(t *testing.T) {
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
	// And the reservation cannot be handed back, because its transaction was
	// signed and those bytes never expire.
	reservationID := fixture.scalar(t, `
		SELECT reservation_id::text FROM bitcoin_sweep_runs WHERE blockchain_id = ?
	`, fixture.blockchainID)
	err := fixture.db.Exec(`
		UPDATE bitcoin_utxos SET status = 'available', reserved_by_reservation_id = NULL,
		       updated_at = clock_timestamp()
		 WHERE reserved_by_reservation_id = ?::uuid`, reservationID).Error
	if err != nil {
		t.Fatalf("free the coins: %v", err)
	}
	err = fixture.db.Exec(`
		UPDATE bitcoin_utxo_reservations
		   SET status = 'released', release_reason_code = 'test', released_by = 'test',
		       terminal_at = clock_timestamp(), lease_owner = NULL,
		       lease_acquired_at = NULL, lease_expires_at = NULL
		 WHERE id = ?::uuid`, reservationID).Error
	if err == nil {
		t.Fatal("a signed sweep's reservation was released")
	}
	if !strings.Contains(err.Error(), "signed by sweep intent") {
		t.Fatalf("refused with %q, which is not the signed-coins guard", err)
	}
}

// TestAConsolidationRetrySpendsTheSameCoins. It is the shared outpoints that
// make the old transaction and the new one mutually exclusive on chain;
// reserving a second, disjoint set would produce two that could both confirm.
func TestAConsolidationRetrySpendsTheSameCoins(t *testing.T) {
	fixture := newOutboundFixture(t)
	fixture.fundDeposit(t, 21, "0x"+strings.Repeat("a1", 32), 0, 400_000)
	fixture.fundDeposit(t, 22, "0x"+strings.Repeat("b2", 32), 0, 600_000)

	settings := fixture.sweepSettings()
	worker := fixture.sweepWorker(t, &stubNode{outcome: SendAccepted}, &stubFees{rate: 10})
	if err := worker.OpenSweep(context.Background(), fixture.sweepNetwork(), settings); err != nil {
		t.Fatalf("open a sweep: %v", err)
	}

	// A lease short enough to lapse before the re-claim below.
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

	// The lease lapses and another worker claims the same run. Both timestamps
	// move: the CHECK requires expiry to be after acquisition, so backdating only
	// the expiry describes a lease that ended before it began.
	//
	// Note what is NOT relied on here — this run's mutex is its RESERVATION, not
	// its lease. Two workers claiming it would re-sign the same outpoints, which
	// the chain makes mutually exclusive, so the lease is a politeness rather
	// than a safety boundary as it is for a withdrawal.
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
	// A higher fee rate: the fee may change, the coins may not.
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

// TestASweepRefusesAMismatchedTreasury. The signer's address and the run's are
// derived independently, and a divergence would send the whole sweep somewhere
// this deployment cannot spend from.
func TestASweepRefusesAMismatchedTreasury(t *testing.T) {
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

// TestConsolidationSelectionExcludesTheTreasury at the store level, because a
// sweep that swept the treasury would put the coins a withdrawal is about to
// spend under a consolidation hold.
func TestConsolidationSelectionExcludesTheTreasury(t *testing.T) {
	fixture := newOutboundFixture(t)
	fixture.fund(t, "0x"+strings.Repeat("c3", 32), 0, 900_000)

	err := fixture.db.Transaction(func(tx *gorm.DB) error {
		_, reserveErr := bitcoinutxo.ReserveConsolidationTx(
			tx, bitcoinutxo.ConsolidationRequest{
				BlockchainID: fixture.blockchainID, ProjectID: defaultProjectID,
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

// TestWaitingForMoreCoinsNeverExhaustsTheSweepLane is the other half of
// TestASweepWaitsWhenTheCoinsAreNotWorthMoving, and the half that decides
// whether Bitcoin can pay out at all.
//
// The lane is designed to wait: SweepSettings.MinimumSweepSat exists so a run
// declines dust until more arrives or the fee rate falls, and the code says so
// — "nothing to sweep and not worth sweeping are both ordinary waits". But
// ClaimSweep increments attempt_count on every claim and ReleaseSweepClaim did
// not give it back, so each ordinary wait spent one of twenty attempts. After
// twenty (about twenty minutes at the default retry delay) ClaimSweep's
// `attempt_count < max_attempts` predicate excluded the run forever.
//
// Nothing rescues it. The run sits in `queued`, which is inside
// uq_bitcoin_sweep_runs_in_flight, so OpenSweep's INSERT ... ON CONFLICT DO
// NOTHING can never create a replacement; AdoptLandedSweep and
// RecoverStrandedSweepSend both require `signing`. Every sweep task then
// returns nil forever with no error and no operator-attention case, while
// deposits pile up on deposit addresses — and because a Bitcoin withdrawal
// spends the treasury and nothing else, every payout fails for insufficient
// funds. Waiting for a deposit to be worth moving would have disabled the
// chain's ability to pay.
func TestWaitingForMoreCoinsNeverExhaustsTheSweepLane(t *testing.T) {
	fixture := newOutboundFixture(t)
	fixture.fundDeposit(t, 21, "0x"+strings.Repeat("a1", 32), 0, 20_000)

	settings := fixture.sweepSettings()
	settings.MinimumSweepSat = 5_000_000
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
	// One more than the budget: if waiting consumes attempts at all, the last
	// cycle is the one that can no longer claim.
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

	// The real proof: more coins arrive, and the lane must still be able to act.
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

// secondProjectID is a project other than the one the fixture's deposits belong
// to. Migration 8 seeds only the default project, so this row is created by the
// test that needs it.
var secondProjectID = uuid.MustParse("00000000-0000-0000-0000-0000000000b2")

func (f *outboundFixture) seedSecondProject(t *testing.T) {
	t.Helper()
	mustExec(t, f.db, `
		INSERT INTO projects (id, slug, name, status, metadata)
		VALUES (?, 'second', 'Second project', 'active', '{}'::jsonb)
		ON CONFLICT DO NOTHING`, secondProjectID)
}

// fundDepositFor is fundDeposit for a named project.
func (f *outboundFixture) fundDepositFor(
	t *testing.T, keySeed byte, txid string, vout int, sats int64, projectID uuid.UUID,
) string {
	t.Helper()
	key := testKey(keySeed)
	address, script := taprootAddress(t, key)
	if f.depositKeys == nil {
		f.depositKeys = map[string]*btcec.PrivateKey{}
	}
	f.depositKeys[address] = key
	f.registerDepositWalletFor(t, address, projectID)
	mustExec(t, f.db, `
		INSERT INTO bitcoin_utxos (
			id, blockchain_id, txid, vout, address, script_pubkey, amount_sat,
			observed_block_id, observed_position, chain_transaction_id, status
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 5, ?, 'available')`,
		uuid.New(), f.blockchainID, txid, vout, address, script, sats,
		f.blockID, f.chainTxID)
	return address
}

// TestAConsolidationNeverSpendsAnotherProjectsCoins is the invariant
// ErrSweepSpansProjects exists to protect, enforced where the coins are
// actually chosen.
//
// A Bitcoin consolidation has ONE treasury output, and that output is credited
// to ONE project — the one frozen on the run when it opened. sweepProject
// derives it and refuses a set spanning several, but it runs at OpenSweep,
// while the coins are selected later, in a different transaction, by
// ReserveConsolidationTx. The selection asked only for coins on this network
// that are available and not the treasury's: no project, and no restriction to
// deposit wallets at all.
//
// The two are minutes apart by design — the open loop ticks every 15 minutes
// and the execute loop every 30 seconds — and the whole point of waiting is
// that "more coins arrive" in between. Because the in-flight uniqueness index
// is keyed on blockchain_id alone, a second project cannot open its own run, so
// its newly confirmed deposits were simply absorbed into the first one's.
//
// Nothing errors. Materialisation splits cleanly and wrongly: each input's
// debit posts to its own deposit wallet's project, while the single treasury
// credit posts to the run's project. Project B's balance drops by its whole
// deposit and never returns; project A's rises by the same amount; every
// invariant holds and no reconciliation reports it.
func TestAConsolidationNeverSpendsAnotherProjectsCoins(t *testing.T) {
	fixture := newOutboundFixture(t)
	fixture.seedSecondProject(t)
	_, ownAddress := fixture.fundDeposit(t, 21, "0x"+strings.Repeat("a1", 32), 0, 400_000)

	settings := fixture.sweepSettings()
	node := &stubNode{outcome: SendAccepted}
	worker := fixture.sweepWorker(t, node, &stubFees{rate: 10})
	if err := worker.OpenSweep(context.Background(), fixture.sweepNetwork(), settings); err != nil {
		t.Fatalf("open a sweep: %v", err)
	}
	if got := fixture.scalar(t, `
		SELECT project_id::text FROM bitcoin_sweep_runs WHERE blockchain_id = ?
	`, fixture.blockchainID); got != defaultProjectID.String() {
		t.Fatalf("the run opened for project %s, want the depositor %s", got, defaultProjectID)
	}

	// The window the lane is designed to leave open: another project's deposit
	// confirms after the run opened and before it selects.
	otherAddress := fixture.fundDepositFor(
		t, 22, "0x"+strings.Repeat("b2", 32), 0, 900_000, secondProjectID)

	if err := worker.SweepNext(context.Background(), settings); err != nil {
		t.Fatalf("run the consolidation: %v", err)
	}

	if got := fixture.scalar(t, `
		SELECT status FROM bitcoin_utxos WHERE blockchain_id = ? AND address = ?
	`, fixture.blockchainID, otherAddress); got != "available" {
		t.Fatalf("another project's coin is %q; a consolidation credits ONE project's "+
			"treasury, so spending %s's coin credits %s for it and the loss is permanent",
			got, secondProjectID, defaultProjectID)
	}
	if got := fixture.scalar(t, `
		SELECT status FROM bitcoin_utxos WHERE blockchain_id = ? AND address = ?
	`, fixture.blockchainID, ownAddress); got == "available" {
		t.Fatal("the run's own project's coin was not swept; the fixture proves " +
			"nothing if the consolidation simply did not run")
	}
}
