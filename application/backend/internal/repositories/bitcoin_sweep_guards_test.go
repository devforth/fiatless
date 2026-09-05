package repositories_test

import (
	"strings"
	"testing"

	"github.com/google/uuid"
)

// sweepRun inserts a consolidation run the way the lane would.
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
			id, project_id, blockchain_id, chain_asset_id, status, reservation_id,
			treasury_address, lease_owner, lease_acquired_at, lease_expires_at,
			lease_fencing_token, attempt_count, last_attempt_at, created_by
		) VALUES (?, ?, ?, ?, ?, ?, 'tb1qtreasury0000000000000000000000000000',
			CASE WHEN ? = 'signing' THEN 'sweep-test' ELSE NULL END,
			` + lease + `,
			CASE WHEN ? = 'signing' THEN clock_timestamp() + interval '5 minutes' ELSE NULL END,
			CASE WHEN ? = 'signing' THEN 1 ELSE 0 END,
			CASE WHEN ? = 'signing' THEN 1 ELSE 0 END,
			CASE WHEN ? = 'signing' THEN clock_timestamp() ELSE NULL END,
			'sweep-test')`
	return id, f.db.Exec(query, id, outboundDefaultProjectID, f.blockchainID,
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
			id, run_id, project_id, blockchain_id, reservation_id, txid,
			input_count, input_total_sat, treasury_sat, fee_sat,
			treasury_script, fee_rate_sat_per_vbyte, estimated_vsize,
			-- Migration 70 requires the exact wire bytes and their digest before
			-- a consolidation may exist at all, because a send that is not
			-- recorded first cannot be recovered.
			signed_transaction_bytes, signed_transaction_sha256
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '\x001422'::bytea, 10, ?,
			'\x0200000001'::bytea, sha256('\x0200000001'::bytea))
	`, id, intent.runID, outboundDefaultProjectID, f.blockchainID,
		intent.reservationID, intent.txid, intent.inputCount, intent.inputTotalSat,
		intent.treasurySat, intent.feeSat, intent.vsize).Error
}

// consolidationFixture is a run holding one reservation over two deposit coins,
// which is the state a signing starts from.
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

// TestAConsolidationSignsOverExactlyItsReservedCoins is the positive case, and
// it comes first on purpose: a suite of refusals proves only that the table
// rejects things, which a table with a broken NOT NULL also does.
func TestAConsolidationSignsOverExactlyItsReservedCoins(t *testing.T) {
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

// TestAConsolidationCannotLeaveReservedCoinsBehind covers the guard that makes
// the reservation the plan. A transaction spending fewer coins than were held
// would strand the remainder out of the selectable set forever while the run
// reported that it had swept them.
func TestAConsolidationCannotLeaveReservedCoinsBehind(t *testing.T) {
	fixture := seedConsolidation(t)
	_, err := fixture.signSweep(t, sweepIntent{
		runID: fixture.runID, reservationID: fixture.reservationID,
		txid: "0x" + strings.Repeat("c3", 32),
		// One of the two coins, and only its value.
		inputCount: 1, inputTotalSat: 400_000,
		treasurySat: 395_000, feeSat: 5_000, vsize: 200,
	})
	assertRefusedBecause(t, err, "reservation", "spends")
}

// TestAConsolidationCannotInventInputValue is the same guard from the other
// side: claiming more value than was reserved would let the fee arithmetic
// balance against satoshis that do not exist.
func TestAConsolidationCannotInventInputValue(t *testing.T) {
	fixture := seedConsolidation(t)
	_, err := fixture.signSweep(t, sweepIntent{
		runID: fixture.runID, reservationID: fixture.reservationID,
		txid:       "0x" + strings.Repeat("c3", 32),
		inputCount: fixture.inputCount, inputTotalSat: 9_000_000,
		treasurySat: 8_995_000, feeSat: 5_000, vsize: 400,
	})
	assertRefusedBecause(t, err, "reservation", "spends")
}

// TestAConsolidationBalancesToTheSatoshi. On a UTXO chain the fee is whatever
// the outputs do not account for, and a miner takes exactly that — so a row
// whose numbers do not add up describes a payment to the miner that nobody
// authorised.
func TestAConsolidationBalancesToTheSatoshi(t *testing.T) {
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

// TestAConsolidationCannotCostMoreThanItMoves. A sweep that pays more in fees
// than it consolidates destroys value; it is refused by the schema rather than
// left to a policy setting, because no configuration should authorise it.
func TestAConsolidationCannotCostMoreThanItMoves(t *testing.T) {
	fixture := seedConsolidation(t)
	_, err := fixture.signSweep(t, sweepIntent{
		runID: fixture.runID, reservationID: fixture.reservationID,
		txid:       "0x" + strings.Repeat("c3", 32),
		inputCount: fixture.inputCount, inputTotalSat: fixture.totalSat,
		treasurySat: 400_000, feeSat: 600_000, vsize: 400,
	})
	assertRefusedBecause(t, err, "ck_bitcoin_sweep_intents_fee_below_principal")
}

// TestAConsolidationMeetsTheRelayFloor. Below one satoshi per vbyte a
// transaction is not slow — every node refuses to forward it — and the send
// would report success.
func TestAConsolidationMeetsTheRelayFloor(t *testing.T) {
	fixture := seedConsolidation(t)
	_, err := fixture.signSweep(t, sweepIntent{
		runID: fixture.runID, reservationID: fixture.reservationID,
		txid:       "0x" + strings.Repeat("c3", 32),
		inputCount: fixture.inputCount, inputTotalSat: fixture.totalSat,
		treasurySat: 999_900, feeSat: 100, vsize: 400,
	})
	assertRefusedBecause(t, err, "ck_bitcoin_sweep_intents_relay_floor")
}

// TestASweepRunCannotClaimAWithdrawalsCoins. A withdrawal's reservation reaching
// this lane would have its coins swept to the treasury while the withdrawal
// still believed it was funded by them.
func TestASweepRunCannotClaimAWithdrawalsCoins(t *testing.T) {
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

// TestASweepRunThatHasSentMustNameItsCoins. A broadcast run with no reservation
// has money in flight that nothing is holding coins for.
//
// `signing` is exempt in both directions and that is the point of the test:
// selection happens inside it, so a run is claimed with no coins and acquires
// them a statement later. An earlier version of this constraint required a
// reservation from `signing` onwards and made the claim itself impossible.
func TestASweepRunThatHasSentMustNameItsCoins(t *testing.T) {
	fixture := seedBitcoinUTXOFixture(t)
	if _, err := fixture.sweepRun(t, nil, "signing"); err != nil {
		t.Fatalf("a claim into signing with no coins yet was refused: %v", err)
	}

	// A queued run has not selected, so naming coins would claim a commitment
	// that has not been made.
	txid := "0x" + strings.Repeat("e5", 32)
	if err := fixture.insertUTXO(txid, 0, 500_000); err != nil {
		t.Fatalf("mint a coin: %v", err)
	}
	reservation := fixture.reserveCoins(
		t, "consolidation", nil, map[string]int64{txid: 500_000})
	_, err := fixture.sweepRun(t, &reservation, "queued")
	assertRefusedBecause(t, err, "ck_bitcoin_sweep_runs_reservation_by_status")

	// And a broadcast run with no coins is refused: it has sent money that
	// nothing is holding inputs for.
	_, err = fixture.sweepRun(t, nil, "broadcast")
	assertRefusedBecause(t, err, "ck_bitcoin_sweep_runs_reservation_by_status")
}

// TestOnlyOneConsolidationRunsAtATime. Two concurrent runs would race for the
// same coins, and a consolidation is never urgent enough to be worth that.
func TestOnlyOneConsolidationRunsAtATime(t *testing.T) {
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

// TestSignedSweepCoinsCannotBeHandedBack is migration 42's guard, extended.
//
// The hazard is sharper for a sweep than for a withdrawal: these coins are
// exactly the ones a withdrawal would select next. Release them, let a
// withdrawal spend and broadcast, and the still-valid consolidation bytes can
// confirm first — invalidating the withdrawal, which reports broadcast and never
// confirms.
func TestSignedSweepCoinsCannotBeHandedBack(t *testing.T) {
	fixture := seedConsolidation(t)
	if _, err := fixture.signSweep(t, sweepIntent{
		runID: fixture.runID, reservationID: fixture.reservationID,
		txid:       "0x" + strings.Repeat("c3", 32),
		inputCount: fixture.inputCount, inputTotalSat: fixture.totalSat,
		treasurySat: 995_000, feeSat: 5_000, vsize: 400,
	}); err != nil {
		t.Fatalf("sign the consolidation: %v", err)
	}

	// The coins are returned to the selectable set FIRST. That ordering matters:
	// releasing while they still point at the reservation is refused by a
	// different constraint entirely ("still holds 2 coins"), so a test that
	// skipped this step would pass with this guard deleted — it would be
	// measuring the ordering rule, not the signed-coins rule.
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

	// Consuming stays open, and is the only safe recovery. It cannot be reached
	// by fiat either: the schema requires the coins to be spent first, which is
	// exactly the evidence that makes handing them back a non-question.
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

// TestTheWithdrawalReleaseGuardStillWorks. Migration 47 REPLACES migration 42's
// function to check a second table, and a replace restates the whole body — so
// the half that was already there has to be proved present, not assumed.
func TestTheWithdrawalReleaseGuardStillWorks(t *testing.T) {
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

// TestASweepIntentIsImmutable. The signed parameters ARE the transaction;
// editing one describes different bytes than the ones that were signed.
func TestASweepIntentIsImmutable(t *testing.T) {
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

// TestATxidMustBeThisDeploymentsSpelling. A node answers in bare hex; admitting
// that spelling too would let one transaction exist under two identities, and
// every lookup keyed on one of them would miss the other.
func TestATxidMustBeThisDeploymentsSpelling(t *testing.T) {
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

// assertRefusedBecause requires the error to be present AND to be the one the
// test is about. Without the second half, a typo in a column name produces a
// different refusal and the test passes having proved nothing.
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

// TestASweepLinkIsImmutable pins bitcoin_sweep_transaction_links_immutable
// (migration 8): the row that ties a consolidation to the transaction the chain
// confirmed is append-only, because settlement reads it to decide which coins are
// really gone.
func TestASweepLinkIsImmutable(t *testing.T) {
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
			id, run_id, sweep_intent_id, chain_transaction_id, project_id,
			blockchain_id, tx_hash, address, is_treasury, linked_by, linked_at, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, 'tb1qtreasury0000000000000000000000000000',
			true, 'sweep-test', clock_timestamp(), clock_timestamp())`,
		linkID, fixture.runID, intentID, fixture.chainTxID, outboundDefaultProjectID,
		fixture.blockchainID, txid).Error; err != nil {
		t.Fatalf("link the consolidation to its transaction: %v", err)
	}
	err = fixture.db.Exec(`UPDATE bitcoin_sweep_transaction_links SET linked_by = 'forged' WHERE id = ?`, linkID).Error
	assertRefusedBecause(t, err, "Bitcoin sweep transaction links are immutable")
	err = fixture.db.Exec(`DELETE FROM bitcoin_sweep_transaction_links WHERE id = ?`, linkID).Error
	assertRefusedBecause(t, err, "Bitcoin sweep transaction links are immutable")
}
