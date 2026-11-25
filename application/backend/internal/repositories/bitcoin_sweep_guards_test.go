package repositories_test

import (
	"strings"
	"testing"

	"github.com/google/uuid"
)

func (f bitcoinUTXOFixture) sweepRun(
	t *testing.T, reservation *uuid.UUID, status string,
) (uuid.UUID, error) {
	t.Helper()
	var assetID uuid.UUID
	if err := f.db.Raw(`
		SELECT id FROM chain_assets WHERE blockchain_id = ? AND standard = 'native'
	`, f.blockchainID).Row().Scan(&assetID); err != nil {
		t.Fatalf("load the native asset: %v", err)
	}
	id := uuid.New()
	lease := "NULL"
	if status == "signing" {
		lease = "clock_timestamp()"
	}
	query := `
		INSERT INTO bitcoin_sweep_runs (
			id, blockchain_id, chain_asset_id, status, reservation_id,
			treasury_address, lease_owner, lease_acquired_at, lease_expires_at,
			lease_fencing_token, attempt_count, last_attempt_at, created_by
		) VALUES (?, ?, ?, ?, ?, 'tb1qtreasury0000000000000000000000000000',
			CASE WHEN ? = 'signing' THEN 'sweep-test' ELSE NULL END,
			` + lease + `,
			CASE WHEN ? = 'signing' THEN clock_timestamp() + interval '5 minutes' ELSE NULL END,
			CASE WHEN ? = 'signing' THEN 1 ELSE 0 END,
			CASE WHEN ? = 'signing' THEN 1 ELSE 0 END,
			CASE WHEN ? = 'signing' THEN clock_timestamp() ELSE NULL END,
			'sweep-test')`
	return id, f.db.Exec(query, id, f.blockchainID,
		assetID, status, reservation, status, status, status, status, status).Error
}

type sweepIntent struct {
	runID         uuid.UUID
	reservationID uuid.UUID
	txid          string
	inputCount    int
	inputTotalSat int64
	treasurySat   int64
	feeSat        int64
	vsize         int
}

func (f bitcoinUTXOFixture) signSweep(t *testing.T, intent sweepIntent) (uuid.UUID, error) {
	t.Helper()
	id := uuid.New()
	return id, f.db.Exec(`
		INSERT INTO bitcoin_sweep_intents (
			id, run_id, blockchain_id, reservation_id, txid,
			input_count, input_total_sat, treasury_sat, fee_sat,
			treasury_script, fee_rate_sat_per_vbyte, estimated_vsize,
			-- Migration 70 requires the exact wire bytes and their digest before
			-- a consolidation may exist at all, because a send that is not
			-- recorded first cannot be recovered.
			signed_transaction_bytes, signed_transaction_sha256
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, '\x001422'::bytea, 10, ?,
			'\x0200000001'::bytea, sha256('\x0200000001'::bytea))
	`, id, intent.runID, f.blockchainID,
		intent.reservationID, intent.txid, intent.inputCount, intent.inputTotalSat,
		intent.treasurySat, intent.feeSat, intent.vsize).Error
}

type consolidationFixture struct {
	bitcoinUTXOFixture
	runID         uuid.UUID
	reservationID uuid.UUID
	totalSat      int64
	inputCount    int
}

func seedConsolidation(t *testing.T) consolidationFixture {
	t.Helper()
	fixture := seedBitcoinUTXOFixture(t)
	coins := map[string]int64{
		"0x" + strings.Repeat("a1", 32): 400_000,
		"0x" + strings.Repeat("b2", 32): 600_000,
	}
	for txid, sats := range coins {
		if err := fixture.insertUTXO(txid, 0, sats); err != nil {
			t.Fatalf("mint a coin: %v", err)
		}
	}
	reservation := fixture.reserveCoins(t, "consolidation", nil, coins)
	runID, err := fixture.sweepRun(t, &reservation, "signing")
	if err != nil {
		t.Fatalf("open a sweep run: %v", err)
	}
	return consolidationFixture{
		bitcoinUTXOFixture: fixture, runID: runID, reservationID: reservation,
		totalSat: 1_000_000, inputCount: len(coins),
	}
}

func TestAConsolidationSignsOverExactlyItsReservedCoins(t *testing.T) {
	t.Parallel()
	fixture := seedConsolidation(t)
	if _, err := fixture.signSweep(t, sweepIntent{
		runID: fixture.runID, reservationID: fixture.reservationID,
		txid:       "0x" + strings.Repeat("c3", 32),
		inputCount: fixture.inputCount, inputTotalSat: fixture.totalSat,
		treasurySat: 995_000, feeSat: 5_000, vsize: 400,
	}); err != nil {
		t.Fatalf("sign a well-formed consolidation: %v", err)
	}
}

func TestAConsolidationCannotLeaveReservedCoinsBehind(t *testing.T) {
	t.Parallel()
	fixture := seedConsolidation(t)
	_, err := fixture.signSweep(t, sweepIntent{
		runID: fixture.runID, reservationID: fixture.reservationID,
		txid:       "0x" + strings.Repeat("c3", 32),
		inputCount: 1, inputTotalSat: 400_000,
		treasurySat: 395_000, feeSat: 5_000, vsize: 200,
	})
	assertRefusedBecause(t, err, "reservation", "spends")
}

func TestAConsolidationCannotInventInputValue(t *testing.T) {
	t.Parallel()
	fixture := seedConsolidation(t)
	_, err := fixture.signSweep(t, sweepIntent{
		runID: fixture.runID, reservationID: fixture.reservationID,
		txid:       "0x" + strings.Repeat("c3", 32),
		inputCount: fixture.inputCount, inputTotalSat: 9_000_000,
		treasurySat: 8_995_000, feeSat: 5_000, vsize: 400,
	})
	assertRefusedBecause(t, err, "reservation", "spends")
}

// The miner takes whatever the outputs do not account for.
func TestAConsolidationBalancesToTheSatoshi(t *testing.T) {
	t.Parallel()
	fixture := seedConsolidation(t)
	_, err := fixture.signSweep(t, sweepIntent{
		runID: fixture.runID, reservationID: fixture.reservationID,
		txid:       "0x" + strings.Repeat("c3", 32),
		inputCount: fixture.inputCount, inputTotalSat: fixture.totalSat,
		// One satoshi unaccounted for.
		treasurySat: 994_999, feeSat: 5_000, vsize: 400,
	})
	assertRefusedBecause(t, err, "ck_bitcoin_sweep_intents_balance")
}

func TestAConsolidationCannotCostMoreThanItMoves(t *testing.T) {
	t.Parallel()
	fixture := seedConsolidation(t)
	_, err := fixture.signSweep(t, sweepIntent{
		runID: fixture.runID, reservationID: fixture.reservationID,
		txid:       "0x" + strings.Repeat("c3", 32),
		inputCount: fixture.inputCount, inputTotalSat: fixture.totalSat,
		treasurySat: 400_000, feeSat: 600_000, vsize: 400,
	})
	assertRefusedBecause(t, err, "ck_bitcoin_sweep_intents_fee_below_principal")
}

// Below 1 sat/vbyte nodes refuse to relay, yet the send would report success.
func TestAConsolidationMeetsTheRelayFloor(t *testing.T) {
	t.Parallel()
	fixture := seedConsolidation(t)
	_, err := fixture.signSweep(t, sweepIntent{
		runID: fixture.runID, reservationID: fixture.reservationID,
		txid:       "0x" + strings.Repeat("c3", 32),
		inputCount: fixture.inputCount, inputTotalSat: fixture.totalSat,
		treasurySat: 999_900, feeSat: 100, vsize: 400,
	})
	assertRefusedBecause(t, err, "ck_bitcoin_sweep_intents_relay_floor")
}

func TestASweepRunCannotClaimAWithdrawalsCoins(t *testing.T) {
	t.Parallel()
	fixture := seedBitcoinUTXOFixture(t)
	txid := "0x" + strings.Repeat("d4", 32)
	if err := fixture.insertUTXO(txid, 0, 500_000); err != nil {
		t.Fatalf("mint a coin: %v", err)
	}
	withdrawal := fixture.seedWithdrawal(t)
	reservation := fixture.reserveCoins(
		t, "withdrawal", &withdrawal, map[string]int64{txid: 500_000})

	_, err := fixture.sweepRun(t, &reservation, "signing")
	assertRefusedBecause(t, err, "not a consolidation")
}

// signing is exempt: a run is claimed with no coins and selects them a statement later.
func TestASweepRunThatHasSentMustNameItsCoins(t *testing.T) {
	t.Parallel()
	fixture := seedBitcoinUTXOFixture(t)
	if _, err := fixture.sweepRun(t, nil, "signing"); err != nil {
		t.Fatalf("a claim into signing with no coins yet was refused: %v", err)
	}

	txid := "0x" + strings.Repeat("e5", 32)
	if err := fixture.insertUTXO(txid, 0, 500_000); err != nil {
		t.Fatalf("mint a coin: %v", err)
	}
	reservation := fixture.reserveCoins(
		t, "consolidation", nil, map[string]int64{txid: 500_000})
	_, err := fixture.sweepRun(t, &reservation, "queued")
	assertRefusedBecause(t, err, "ck_bitcoin_sweep_runs_reservation_by_status")

	_, err = fixture.sweepRun(t, nil, "broadcast")
	assertRefusedBecause(t, err, "ck_bitcoin_sweep_runs_reservation_by_status")
}

func TestOnlyOneConsolidationRunsAtATime(t *testing.T) {
	t.Parallel()
	fixture := seedConsolidation(t)
	second := "0x" + strings.Repeat("f6", 32)
	if err := fixture.insertUTXO(second, 0, 300_000); err != nil {
		t.Fatalf("mint a coin: %v", err)
	}
	other := fixture.reserveCoins(
		t, "consolidation", nil, map[string]int64{second: 300_000})
	_, err := fixture.sweepRun(t, &other, "signing")
	assertRefusedBecause(t, err, "uq_bitcoin_sweep_runs_in_flight")
}

// Released coins could go to a withdrawal that the still-valid sweep bytes then invalidate.
func TestSignedSweepCoinsCannotBeHandedBack(t *testing.T) {
	t.Parallel()
	fixture := seedConsolidation(t)
	if _, err := fixture.signSweep(t, sweepIntent{
		runID: fixture.runID, reservationID: fixture.reservationID,
		txid:       "0x" + strings.Repeat("c3", 32),
		inputCount: fixture.inputCount, inputTotalSat: fixture.totalSat,
		treasurySat: 995_000, feeSat: 5_000, vsize: 400,
	}); err != nil {
		t.Fatalf("sign the consolidation: %v", err)
	}

	// Free the coins first: otherwise another constraint refuses the release and this guard goes untested.
	if err := fixture.db.Exec(`
		UPDATE bitcoin_utxos
		   SET status = 'available', reserved_by_reservation_id = NULL,
		       updated_at = clock_timestamp()
		 WHERE reserved_by_reservation_id = ?`, fixture.reservationID).Error; err != nil {
		t.Fatalf("return the coins to the selectable set: %v", err)
	}
	err := fixture.db.Exec(`
		UPDATE bitcoin_utxo_reservations
		   SET status = 'released', release_reason_code = 'operator_cancelled',
		       released_by = 'sweep-test', terminal_at = clock_timestamp(),
		       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL
		 WHERE id = ?`, fixture.reservationID).Error
	assertRefusedBecause(t, err, "signed by sweep intent", "cannot be released")

	if err := fixture.db.Exec(`
		UPDATE bitcoin_utxos
		   SET status = 'spent', reserved_by_reservation_id = NULL,
		       spent_by_txid = ?, spent_at = clock_timestamp(),
		       updated_at = clock_timestamp()
		 WHERE blockchain_id = ? AND status = 'available'`,
		"0x"+strings.Repeat("c3", 32), fixture.blockchainID).Error; err != nil {
		t.Fatalf("observe the coins spent: %v", err)
	}
	if err := fixture.db.Exec(`
		UPDATE bitcoin_utxo_reservations
		   SET status = 'consumed', terminal_at = clock_timestamp(),
		       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL
		 WHERE id = ?`, fixture.reservationID).Error; err != nil {
		t.Fatalf("consume the reservation: %v", err)
	}
}

// CREATE OR REPLACE restates the whole guard, so the withdrawal half must be proved, not assumed.
func TestTheWithdrawalReleaseGuardStillWorks(t *testing.T) {
	t.Parallel()
	fixture := seedBitcoinSigningFixture(t)
	if err := fixture.signIntent(t, fixture.intent(1, "07")); err != nil {
		t.Fatalf("sign the withdrawal: %v", err)
	}
	err := fixture.db.Exec(`
		UPDATE bitcoin_utxo_reservations
		   SET status = 'released', release_reason_code = 'operator_cancelled',
		       released_by = 'sweep-test', terminal_at = clock_timestamp(),
		       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL
		 WHERE id = ?`, fixture.reservationID).Error
	assertRefusedBecause(t, err, "was signed by intent", "cannot be released")
}

func TestASweepIntentIsImmutable(t *testing.T) {
	t.Parallel()
	fixture := seedConsolidation(t)
	if _, err := fixture.signSweep(t, sweepIntent{
		runID: fixture.runID, reservationID: fixture.reservationID,
		txid:       "0x" + strings.Repeat("c3", 32),
		inputCount: fixture.inputCount, inputTotalSat: fixture.totalSat,
		treasurySat: 995_000, feeSat: 5_000, vsize: 400,
	}); err != nil {
		t.Fatalf("sign the consolidation: %v", err)
	}
	err := fixture.db.Exec(
		`UPDATE bitcoin_sweep_intents SET fee_sat = 1 WHERE run_id = ?`,
		fixture.runID).Error
	assertRefusedBecause(t, err, "immutable")

	err = fixture.db.Exec(
		`DELETE FROM bitcoin_sweep_intents WHERE run_id = ?`, fixture.runID).Error
	assertRefusedBecause(t, err, "immutable")
}

// A node answers in bare hex; accepting both spellings would give one transaction two identities.
func TestATxidMustBeThisDeploymentsSpelling(t *testing.T) {
	t.Parallel()
	fixture := seedConsolidation(t)
	for name, txid := range map[string]string{
		"bare hex":  strings.Repeat("c3", 32),
		"uppercase": "0x" + strings.ToUpper(strings.Repeat("c3", 32)),
		"truncated": "0x" + strings.Repeat("c3", 20),
	} {
		_, err := fixture.signSweep(t, sweepIntent{
			runID: fixture.runID, reservationID: fixture.reservationID, txid: txid,
			inputCount: fixture.inputCount, inputTotalSat: fixture.totalSat,
			treasurySat: 995_000, feeSat: 5_000, vsize: 400,
		})
		if err == nil {
			t.Fatalf("%s txid %q was accepted", name, txid)
		}
		if !strings.Contains(err.Error(), "bitcoin_sweep_intents_txid_check") {
			t.Fatalf("%s txid %q was refused for another reason: %v", name, txid, err)
		}
	}
}

// Must match the named refusal: a typo'd column also errors, and would pass a bare err != nil.
func assertRefusedBecause(t *testing.T, err error, fragments ...string) {
	t.Helper()
	if err == nil {
		t.Fatalf("the write was accepted; expected a refusal mentioning %v", fragments)
	}
	for _, fragment := range fragments {
		if !strings.Contains(err.Error(), fragment) {
			t.Fatalf("refused with %q, which does not mention %q", err.Error(), fragment)
		}
	}
}

func TestASweepLinkIsImmutable(t *testing.T) {
	t.Parallel()
	fixture := seedConsolidation(t)
	txid := "0x" + strings.Repeat("c3", 32)
	intentID, err := fixture.signSweep(t, sweepIntent{
		runID: fixture.runID, reservationID: fixture.reservationID, txid: txid,
		inputCount: fixture.inputCount, inputTotalSat: fixture.totalSat,
		treasurySat: 995_000, feeSat: 5_000, vsize: 400,
	})
	if err != nil {
		t.Fatalf("sign the consolidation: %v", err)
	}
	linkID := uuid.New()
	if err := fixture.db.Exec(`
		INSERT INTO bitcoin_sweep_transaction_links (
			id, run_id, sweep_intent_id, chain_transaction_id,
			blockchain_id, tx_hash, address, is_treasury, linked_by, linked_at, created_at
		) VALUES (?, ?, ?, ?, ?, ?, 'tb1qtreasury0000000000000000000000000000',
			true, 'sweep-test', clock_timestamp(), clock_timestamp())`,
		linkID, fixture.runID, intentID, fixture.chainTxID,
		fixture.blockchainID, txid).Error; err != nil {
		t.Fatalf("link the consolidation to its transaction: %v", err)
	}
	err = fixture.db.Exec(`UPDATE bitcoin_sweep_transaction_links SET linked_by = 'forged' WHERE id = ?`, linkID).Error
	assertRefusedBecause(t, err, "Bitcoin sweep transaction links are immutable")
	err = fixture.db.Exec(`DELETE FROM bitcoin_sweep_transaction_links WHERE id = ?`, linkID).Error
	assertRefusedBecause(t, err, "Bitcoin sweep transaction links are immutable")
}
