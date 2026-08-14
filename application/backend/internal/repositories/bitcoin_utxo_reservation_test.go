package repositories_test

import (
	"context"
	"strings"
	"testing"

	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

var bitcoinUTXORelations = []string{
	"bitcoin_utxos",
	"bitcoin_utxo_reservations",
}

// The migration-41 round trip that used to stand here is gone with version 41
// itself. It asserted only that bitcoin_utxos and bitcoin_utxo_reservations exist
// and disappear on rollback; every test below inserts into both and exercises the
// constraints on them, which proves presence AND enforcement rather than presence
// alone. Migration 41's down was unguarded, so no fail-closed property went with it.

// TestOneOutpointIsOneRow is the single most important property in the lane.
//
// A UTXO's identity IS its outpoint. The legacy `utxos` table has no such
// constraint, so one coin can exist as two rows -- and then two withdrawals can
// each reserve a "different" row for the same money, sign two transactions that
// spend it, and one of them can never confirm while its funds are already
// committed. No amount of application locking fixes a duplicated identity.
func TestOneOutpointIsOneRow(t *testing.T) {
	fixture := seedBitcoinUTXOFixture(t)
	txid := "0x" + strings.Repeat("a1", 32)

	if err := fixture.insertUTXO(txid, 0, 100_000); err != nil {
		t.Fatalf("the first coin was refused: %v", err)
	}
	// The same outpoint again.
	err := fixture.insertUTXO(txid, 0, 100_000)
	if err == nil {
		t.Fatal("the same outpoint was inserted twice")
	}
	if !strings.Contains(err.Error(), "uq_bitcoin_utxos_outpoint") {
		t.Fatalf("the duplicate was refused for an unrelated reason: %v", err)
	}
	// A different vout of the same transaction is a DIFFERENT coin and must be
	// accepted -- a constraint that refused it would make change unspendable.
	if err := fixture.insertUTXO(txid, 1, 50_000); err != nil {
		t.Fatalf("a second vout of the same transaction was refused: %v", err)
	}
}

// TestAnOutpointCanOnlyBeReservedOnce is the double-spend guard.
//
// The reservation pointer lives ON the coin, so one outpoint has at most one
// reservation by construction. Reserving is a single conditional UPDATE, which
// is what makes concurrent reservers resolve to exactly one winner in the
// database rather than in hopeful application code.
func TestAnOutpointCanOnlyBeReservedOnce(t *testing.T) {
	fixture := seedBitcoinUTXOFixture(t)
	txid := "0x" + strings.Repeat("b2", 32)
	if err := fixture.insertUTXO(txid, 0, 250_000); err != nil {
		t.Fatal(err)
	}
	fixture.reserveCoins(t, "consolidation", nil, map[string]int64{txid: 250_000})

	// A SECOND reservation trying to take the same coin. The conditional UPDATE
	// is what makes this safe: the second reserver sees no available row.
	second := uuid.New()
	affected, err := fixture.reserveAffected(txid, 0, second)
	if err != nil {
		t.Fatalf("the second reservation errored: %v", err)
	}
	if affected != 0 {
		t.Fatal("an already-reserved outpoint was reserved a second time")
	}
}

// TestACoinAndItsReservationAgreeOnStatus pins the pairing in both directions.
//
// The status and the pointer are two spellings of one fact. A reserved coin with
// no pointer is unreservable and invisible to release; an available coin WITH a
// pointer is offered to a second signer while already committed.
func TestACoinAndItsReservationAgreeOnStatus(t *testing.T) {
	fixture := seedBitcoinUTXOFixture(t)
	subject := "0x" + strings.Repeat("c3", 32)
	other := "0x" + strings.Repeat("c4", 32)
	if err := fixture.insertUTXO(subject, 0, 10_000); err != nil {
		t.Fatal(err)
	}
	if err := fixture.insertUTXO(other, 0, 20_000); err != nil {
		t.Fatal(err)
	}
	// A LIVE reservation, holding a different coin. It has to be live: the
	// network trigger refuses a pointer to a terminal reservation before the
	// pairing check is ever reached, which would make this test pass for the
	// wrong reason.
	live := fixture.reserveCoins(
		t, "consolidation", nil, map[string]int64{other: 20_000},
	)

	// 'reserved' with no pointer.
	err := fixture.db.Exec(`
		UPDATE bitcoin_utxos SET status = 'reserved', updated_at = clock_timestamp()
		 WHERE txid = ? AND vout = 0`, subject).Error
	if err == nil {
		t.Fatal("a coin was marked reserved with no reservation pointer")
	}
	if !strings.Contains(err.Error(), "reservation_pairing") {
		t.Fatalf("refused for an unrelated reason: %v", err)
	}

	// A pointer while still 'available'.
	err = fixture.db.Exec(`
		UPDATE bitcoin_utxos
		   SET reserved_by_reservation_id = ?, updated_at = clock_timestamp()
		 WHERE txid = ? AND vout = 0`, live, subject).Error
	if err == nil {
		t.Fatal("an available coin was given a reservation pointer")
	}
	if !strings.Contains(err.Error(), "reservation_pairing") {
		t.Fatalf("refused for an unrelated reason: %v", err)
	}
}

// TestACoinCannotPointAtATerminalReservation covers the guard that fired above.
//
// A coin pointing at a released or consumed reservation is stranded: nothing
// releases a reservation that is already terminal, so the money is unreservable
// forever with no error anywhere.
func TestACoinCannotPointAtATerminalReservation(t *testing.T) {
	fixture := seedBitcoinUTXOFixture(t)
	held := "0x" + strings.Repeat("d1", 32)
	free := "0x" + strings.Repeat("d2", 32)
	if err := fixture.insertUTXO(held, 0, 11_000); err != nil {
		t.Fatal(err)
	}
	if err := fixture.insertUTXO(free, 0, 12_000); err != nil {
		t.Fatal(err)
	}
	reservation := fixture.reserveCoins(
		t, "consolidation", nil, map[string]int64{held: 11_000},
	)
	if err := fixture.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`
			UPDATE bitcoin_utxos SET status = 'available',
			       reserved_by_reservation_id = NULL, updated_at = clock_timestamp()
			 WHERE reserved_by_reservation_id = ?`, reservation).Error; err != nil {
			return err
		}
		return tx.Exec(`
			UPDATE bitcoin_utxo_reservations
			   SET status = 'released', release_reason_code = 'test',
			       released_by = 'test', terminal_at = clock_timestamp(),
			       lease_owner = NULL, lease_acquired_at = NULL,
			       lease_expires_at = NULL, updated_at = clock_timestamp()
			 WHERE id = ?`, reservation).Error
	}); err != nil {
		t.Fatalf("release the reservation: %v", err)
	}

	err := fixture.db.Exec(`
		UPDATE bitcoin_utxos
		   SET status = 'reserved', reserved_by_reservation_id = ?,
		       updated_at = clock_timestamp()
		 WHERE txid = ? AND vout = 0`, reservation, free).Error
	if err == nil {
		t.Fatal("a coin was attached to a released reservation")
	}
	if !strings.Contains(err.Error(), "released reservation") {
		t.Fatalf("refused for an unrelated reason: %v", err)
	}
}

// TestTheOutpointAndItsValueAreImmutable covers the rewrite that changes nothing
// visible.
//
// Moving a reservation onto a different coin, or changing a coin's value, needs
// no status transition at all -- so a lifecycle guard that only watches `status`
// would let it through, and the reservation's totals would then describe money
// that is not there.
func TestTheOutpointAndItsValueAreImmutable(t *testing.T) {
	fixture := seedBitcoinUTXOFixture(t)
	txid := "0x" + strings.Repeat("d4", 32)
	if err := fixture.insertUTXO(txid, 0, 77_000); err != nil {
		t.Fatal(err)
	}
	for name, mutation := range map[string]string{
		"the txid":   `txid = '0x` + strings.Repeat("ee", 32) + `'`,
		"the vout":   `vout = 9`,
		"the amount": `amount_sat = 78000`,
		"the script": `script_pubkey = '\x00'::bytea`,
	} {
		err := fixture.db.Exec(
			`UPDATE bitcoin_utxos SET ` + mutation +
				`, updated_at = clock_timestamp() WHERE txid = '` + txid + `' AND vout = 0`,
		).Error
		if err == nil {
			t.Fatalf("%s was mutated", name)
		}
		if !strings.Contains(err.Error(), "immutable") {
			t.Fatalf("%s was refused for an unrelated reason: %v", name, err)
		}
	}
}

// TestASpentCoinCannotComeBack proves the terminal is terminal.
//
// A spent coin returning to available would be offered to a signer as fundable
// money that no longer exists on chain, and the transaction built from it would
// be rejected by every node.
func TestASpentCoinCannotComeBack(t *testing.T) {
	fixture := seedBitcoinUTXOFixture(t)
	txid := "0x" + strings.Repeat("e5", 32)
	if err := fixture.insertUTXO(txid, 0, 5_000); err != nil {
		t.Fatal(err)
	}
	spender := "0x" + strings.Repeat("f6", 32)
	if err := fixture.db.Exec(`
		UPDATE bitcoin_utxos
		   SET status = 'spent', spent_by_txid = ?, spent_at = clock_timestamp(),
		       updated_at = clock_timestamp()
		 WHERE txid = ? AND vout = 0`, spender, txid).Error; err != nil {
		t.Fatalf("marking a coin spent was refused: %v", err)
	}
	err := fixture.db.Exec(`
		UPDATE bitcoin_utxos
		   SET status = 'available', spent_by_txid = NULL, spent_at = NULL,
		       updated_at = clock_timestamp()
		 WHERE txid = ? AND vout = 0`, txid).Error
	if err == nil {
		t.Fatal("a spent coin was returned to available")
	}
	// protect_bitcoin_utxo_lifecycle's status-transition allowlist (checked
	// before its later, more specific "cannot be un-spent" guard) already
	// excludes spent->available, so that generic message is what actually fires
	// here -- not the identity/value-immutability branch above it, and not some
	// unrelated failure the bare err != nil check could not tell apart.
	if !strings.Contains(err.Error(), "invalid bitcoin UTXO status transition spent -> available") {
		t.Fatalf("update was refused for the wrong reason: %v", err)
	}
}

// TestAReservationCannotOutliveItsCoins covers the release barrier.
//
// A terminal reservation that still points at coins leaves them unreservable
// forever: nothing releases a reservation that is already terminal, so the money
// is stranded with no error anywhere.
func TestAReservationCannotOutliveItsCoins(t *testing.T) {
	fixture := seedBitcoinUTXOFixture(t)
	txid := "0x" + strings.Repeat("a7", 32)
	if err := fixture.insertUTXO(txid, 0, 30_000); err != nil {
		t.Fatal(err)
	}
	reservation := fixture.reserveCoins(
		t, "consolidation", nil, map[string]int64{txid: 30_000},
	)

	// Releasing without freeing the coin must be refused at COMMIT.
	err := fixture.db.Transaction(func(tx *gorm.DB) error {
		return tx.Exec(`
			UPDATE bitcoin_utxo_reservations
			   SET status = 'released', release_reason_code = 'test',
			       released_by = 'test', terminal_at = clock_timestamp(),
			       lease_owner = NULL, lease_acquired_at = NULL,
			       lease_expires_at = NULL, updated_at = clock_timestamp()
			 WHERE id = ?`, reservation).Error
	})
	if err == nil {
		t.Fatal("a reservation was released while still holding coins")
	}
	if !strings.Contains(err.Error(), "still holds") {
		t.Fatalf("refused for an unrelated reason: %v", err)
	}

	// Freeing the coin in the same transaction is accepted.
	if err := fixture.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`
			UPDATE bitcoin_utxos
			   SET status = 'available', reserved_by_reservation_id = NULL,
			       updated_at = clock_timestamp()
			 WHERE reserved_by_reservation_id = ?`, reservation).Error; err != nil {
			return err
		}
		return tx.Exec(`
			UPDATE bitcoin_utxo_reservations
			   SET status = 'released', release_reason_code = 'test',
			       released_by = 'test', terminal_at = clock_timestamp(),
			       lease_owner = NULL, lease_acquired_at = NULL,
			       lease_expires_at = NULL, updated_at = clock_timestamp()
			 WHERE id = ?`, reservation).Error
	}); err != nil {
		t.Fatalf("releasing a reservation and its coins together was refused: %v", err)
	}
}

// TestReservationTotalsMustEqualItsCoins covers the denormalised sum.
//
// reserved_amount_sat is what a solvency check reads. If it could exceed the real
// sum a withdrawal would be signed against coins that are not there; if it could
// fall short, change would be miscomputed and the difference paid to miners.
func TestReservationTotalsMustEqualItsCoins(t *testing.T) {
	fixture := seedBitcoinUTXOFixture(t)
	txid := "0x" + strings.Repeat("b8", 32)
	if err := fixture.insertUTXO(txid, 0, 40_000); err != nil {
		t.Fatal(err)
	}
	// A reservation claiming more than it holds.
	err := fixture.db.Transaction(func(tx *gorm.DB) error {
		reservation := uuid.New()
		if err := tx.Exec(`
			INSERT INTO bitcoin_utxo_reservations (
				id, blockchain_id, project_id, purpose, status, lease_owner,
				lease_acquired_at, lease_expires_at, reserved_amount_sat,
				input_count, created_by
			) VALUES (?, ?, ?, 'consolidation', 'active', 'w', clock_timestamp(),
				clock_timestamp() + interval '1 minute', 999999, 1, 'test')`,
			reservation, fixture.blockchainID, outboundDefaultProjectID).Error; err != nil {
			return err
		}
		return tx.Exec(`
			UPDATE bitcoin_utxos
			   SET status = 'reserved', reserved_by_reservation_id = ?,
			       updated_at = clock_timestamp()
			 WHERE txid = ? AND vout = 0`, reservation, txid).Error
	})
	if err == nil {
		t.Fatal("a reservation claiming more satoshis than it holds was accepted")
	}
	if !strings.Contains(err.Error(), "sat but holds") {
		t.Fatalf("refused for an unrelated reason: %v", err)
	}
}

// TestAWithdrawalGetsAtMostOneActiveReservation stops a payment being funded
// twice from two different coin sets.
func TestAWithdrawalGetsAtMostOneActiveReservation(t *testing.T) {
	fixture := seedBitcoinUTXOFixture(t)
	withdrawal := fixture.seedWithdrawal(t)

	first := "0x" + strings.Repeat("c9", 32)
	if err := fixture.insertUTXO(first, 0, 60_000); err != nil {
		t.Fatal(err)
	}
	fixture.reserveCoins(t, "withdrawal", &withdrawal, map[string]int64{first: 60_000})

	// A second active reservation for the SAME withdrawal, funded by a
	// different coin. Everything about it is individually valid; only the
	// partial unique index refuses it.
	second := "0x" + strings.Repeat("ca", 32)
	if err := fixture.insertUTXO(second, 0, 70_000); err != nil {
		t.Fatal(err)
	}
	err := fixture.db.Transaction(func(tx *gorm.DB) error {
		duplicate := uuid.New()
		if err := tx.Exec(`
			INSERT INTO bitcoin_utxo_reservations (
				id, blockchain_id, project_id, withdrawal_id, purpose, status,
				lease_owner, lease_acquired_at, lease_expires_at,
				reserved_amount_sat, input_count, created_by
			) VALUES (?, ?, ?, ?, 'withdrawal', 'active', 'w', clock_timestamp(),
				clock_timestamp() + interval '1 minute', 70000, 1, 'test')`,
			duplicate, fixture.blockchainID, outboundDefaultProjectID,
			withdrawal).Error; err != nil {
			return err
		}
		return tx.Exec(`
			UPDATE bitcoin_utxos
			   SET status = 'reserved', reserved_by_reservation_id = ?,
			       updated_at = clock_timestamp()
			 WHERE txid = ? AND vout = 0`, duplicate, second).Error
	})
	if err == nil {
		t.Fatal("a withdrawal was given a second active reservation")
	}
	if !strings.Contains(err.Error(), "uq_bitcoin_utxo_reservations_active_withdrawal") {
		t.Fatalf("refused for an unrelated reason: %v", err)
	}
}

// TestAConsolidationHasNoWithdrawalAndAWithdrawalMustHaveOne pins the pairing
// that keeps a hold attributable.
//
// A withdrawal reservation that lost its link would be an unattributable hold on
// customer funds; a consolidation carrying one would attribute treasury
// housekeeping to a customer's payment.
func TestAConsolidationHasNoWithdrawalAndAWithdrawalMustHaveOne(t *testing.T) {
	fixture := seedBitcoinUTXOFixture(t)
	withdrawal := fixture.seedWithdrawal(t)

	err := fixture.db.Exec(`
		INSERT INTO bitcoin_utxo_reservations (
			id, blockchain_id, project_id, purpose, status, lease_owner,
			lease_acquired_at, lease_expires_at, reserved_amount_sat,
			input_count, created_by
		) VALUES (?, ?, ?, 'withdrawal', 'active', 'w', clock_timestamp(),
			clock_timestamp() + interval '1 minute', 1000, 1, 'test')`,
		uuid.New(), fixture.blockchainID, outboundDefaultProjectID).Error
	if err == nil {
		t.Fatal("a withdrawal reservation with no withdrawal was accepted")
	}
	if !strings.Contains(err.Error(), "purpose_link") {
		t.Fatalf("refused for an unrelated reason: %v", err)
	}

	err = fixture.db.Exec(`
		INSERT INTO bitcoin_utxo_reservations (
			id, blockchain_id, project_id, withdrawal_id, purpose, status,
			lease_owner, lease_acquired_at, lease_expires_at,
			reserved_amount_sat, input_count, created_by
		) VALUES (?, ?, ?, ?, 'consolidation', 'active', 'w', clock_timestamp(),
			clock_timestamp() + interval '1 minute', 1000, 1, 'test')`,
		uuid.New(), fixture.blockchainID, outboundDefaultProjectID, withdrawal).Error
	if err == nil {
		t.Fatal("a consolidation reservation naming a withdrawal was accepted")
	}
	if !strings.Contains(err.Error(), "purpose_link") {
		t.Fatalf("refused for an unrelated reason: %v", err)
	}
}

// TestTheUTXOSetRequiresProvenance proves a coin cannot enter the set without
// saying where it was seen.
//
// A reservation lane over coins of unknown origin is durable and wrong, which is
// worse than absent: it would confidently commit to money that may not exist.
// These NOT NULLs are also what forces canonical Bitcoin ingestion to be built
// before this lane can be fed.
func TestTheUTXOSetRequiresProvenance(t *testing.T) {
	fixture := seedBitcoinUTXOFixture(t)
	err := fixture.db.Exec(`
		INSERT INTO bitcoin_utxos (
			id, blockchain_id, txid, vout, address, script_pubkey, amount_sat,
			observed_position, status
		) VALUES (?, ?, ?, 0, 'bc1qtest', '\x0014'::bytea, 1000, 1, 'available')`,
		uuid.New(), fixture.blockchainID, "0x"+strings.Repeat("db", 32),
	).Error
	if err == nil {
		t.Fatal("a coin was inserted with no block or transaction provenance")
	}
	if !strings.Contains(err.Error(), "observed_block_id") &&
		!strings.Contains(err.Error(), "chain_transaction_id") {
		t.Fatalf("refused for an unrelated reason: %v", err)
	}
}

// TestTheTxidStaysOnOneSpelling keeps the outpoint's identity single-valued.
//
// This deployment stores every chain's hashes 0x-prefixed and lowercase. A bare
// or uppercase spelling would be a SECOND identity for one coin, which defeats
// the unique index that the whole lane's safety rests on.
func TestTheTxidStaysOnOneSpelling(t *testing.T) {
	fixture := seedBitcoinUTXOFixture(t)
	bare := strings.Repeat("ab", 32)
	for name, txid := range map[string]string{
		"bare hex":      bare,
		"uppercase":     "0x" + strings.ToUpper(bare),
		"truncated":     "0x" + strings.Repeat("ab", 31),
		"the zero hash": "0x" + strings.Repeat("00", 32),
	} {
		err := fixture.insertUTXO(txid, 0, 1000)
		if err == nil {
			t.Fatalf("a %s txid was accepted", name)
		}
		// ck_bitcoin_utxos_txid is the one constraint covering every malformed
		// spelling in this table (format and the reserved zero hash alike), so
		// naming it here is what tells this apart from, say, a coincidental
		// uniqueness collision on a still-fresh, never-inserted txid.
		if got := postgresConstraint(err); got != "ck_bitcoin_utxos_txid" {
			t.Fatalf("a %s txid was refused by %q, want ck_bitcoin_utxos_txid: %v", name, got, err)
		}
	}
	if err := fixture.insertUTXO("0x"+bare, 0, 1000); err != nil {
		t.Fatalf("the canonical spelling was refused: %v", err)
	}
}

// bitcoinUTXOFixture is a canonical network with a confirmed block and
// transaction, so a coin can carry the provenance the schema demands.
type bitcoinUTXOFixture struct {
	db           *gorm.DB
	blockchainID uuid.UUID
	blockID      uuid.UUID
	chainTxID    uuid.UUID
	withdrawalID uuid.UUID
}

func seedBitcoinUTXOFixture(t *testing.T) bitcoinUTXOFixture {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	// Built by hand rather than via seedConfirmationBlockchain, which creates a
	// chain with no native coin -- and provisioning.Seed refuses that, correctly:
	// a network whose native asset is unknown cannot have a canonical asset.
	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	suffix := blockchainID.String()[:8]
	mustExecTron(t, db, `
		INSERT INTO coins (id, code, name, symbol, is_active)
		VALUES (?, ?, 'Bitcoin', 'BTC', true)`, coinID, "btc-"+suffix)
	mustExecTron(t, db, `
		INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, ?, 'Bitcoin', 'BTC', ?, true)`, chainID, "bitcoin-"+suffix, coinID)
	mustExecTron(t, db, `
		INSERT INTO blockchains (id, chain_id, name, symbol, network)
		VALUES (?, ?, 'Bitcoin UTXO test', 'BTC', 'testnet')`, blockchainID, chainID)

	// A confirmation policy, because chain_transactions binds to one and the
	// UTXO's provenance binds to a chain_transaction. bip122 is Bitcoin's CAIP-2
	// namespace; provisioning.Seed is chain-neutral and does not gate on the
	// sweep lane's supported-family list.
	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: blockchainID, Namespace: "bip122", Reference: "000000000019d6689c085ae1",
		NativeDecimals: 8, RequiredConfirmations: 1,
		ProvisioningReason: "bitcoin utxo test", VerificationSource: "test",
	}}, "bitcoin-utxo-test"); err != nil {
		t.Fatalf("provision the canonical Bitcoin configuration: %v", err)
	}

	blockHash := "0x" + strings.Repeat("11", 32)
	blockID := uuid.New()
	mustExecTron(t, db, `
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
	mustExecTron(t, db, `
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

	return bitcoinUTXOFixture{
		db: db, blockchainID: blockchainID, blockID: blockID,
		chainTxID: chainTxID, withdrawalID: uuid.Nil,
	}
}

func (f bitcoinUTXOFixture) insertUTXO(txid string, vout int, sats int64) error {
	return f.db.Exec(`
		INSERT INTO bitcoin_utxos (
			id, blockchain_id, txid, vout, address, script_pubkey, amount_sat,
			observed_block_id, observed_position, chain_transaction_id, status
		) VALUES (?, ?, ?, ?, 'bc1qtestaddress', '\x0014aabb'::bytea, ?, ?, 1, ?,
			'available')`,
		uuid.New(), f.blockchainID, txid, vout, sats, f.blockID, f.chainTxID,
	).Error
}

// reserveCoins creates a reservation AND attaches its coins in one transaction.
//
// That is not a convenience: assert_bitcoin_reservation_totals is DEFERRABLE
// INITIALLY DEFERRED precisely because neither ordering satisfies an immediate
// check -- the reservation must exist before a coin may point at it, and its
// totals are only correct once every coin does. A helper that inserted the
// reservation alone would be refused at COMMIT, which is the schema working.
func (f bitcoinUTXOFixture) reserveCoins(
	t *testing.T,
	purpose string,
	withdrawalID *uuid.UUID,
	outpoints map[string]int64,
) uuid.UUID {
	t.Helper()
	id := uuid.New()
	total := int64(0)
	for _, sats := range outpoints {
		total += sats
	}
	if err := f.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`
			INSERT INTO bitcoin_utxo_reservations (
				id, blockchain_id, project_id, withdrawal_id, purpose, status,
				lease_owner, lease_acquired_at, lease_expires_at,
				reserved_amount_sat, input_count, created_by
			) VALUES (?, ?, ?, ?, ?, 'active', 'utxo-test', clock_timestamp(),
				clock_timestamp() + interval '5 minutes', ?, ?, 'utxo-test')`,
			id, f.blockchainID, outboundDefaultProjectID, withdrawalID, purpose,
			total, len(outpoints),
		).Error; err != nil {
			return err
		}
		for txid := range outpoints {
			result := tx.Exec(`
				UPDATE bitcoin_utxos
				   SET status = 'reserved', reserved_by_reservation_id = ?,
				       updated_at = clock_timestamp()
				 WHERE blockchain_id = ? AND txid = ? AND vout = 0
				   AND status = 'available'`, id, f.blockchainID, txid)
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected != 1 {
				return gorm.ErrRecordNotFound
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("reserve %d coins for a %s: %v", len(outpoints), purpose, err)
	}
	return id
}

// seedWithdrawal creates the row a withdrawal-purpose reservation must point at.
func (f bitcoinUTXOFixture) seedWithdrawal(t *testing.T) uuid.UUID {
	t.Helper()
	var assetID uuid.UUID
	if err := f.db.Raw(`
		SELECT id FROM chain_assets WHERE blockchain_id = ? AND standard = 'native'
	`, f.blockchainID).Row().Scan(&assetID); err != nil {
		t.Fatalf("load the native asset: %v", err)
	}
	id := uuid.New()
	mustExecTron(t, f.db, `
		INSERT INTO withdrawals (
			id, project_id, blockchain_id, chain_asset_id, allowlist_revision,
			source, amount, raw_amount, destination_type, destination_address,
			fee_policy, status, next_attempt_at, requested_by, created_at, updated_at
		) VALUES (?, ?, ?, ?, 1, 'treasury', 0.001, '0.001', 'address',
			'bc1qdestination', 'normal', 'queued', now(), 'utxo-test', now(), now())`,
		id, outboundDefaultProjectID, f.blockchainID, assetID)
	return id
}

// reserve performs the conditional UPDATE the lane's safety rests on: only a
// coin that is still available can be taken.
func (f bitcoinUTXOFixture) reserve(txid string, vout int, reservation uuid.UUID) error {
	affected, err := f.reserveAffected(txid, vout, reservation)
	if err != nil {
		return err
	}
	if affected != 1 {
		return gorm.ErrRecordNotFound
	}
	return nil
}

func (f bitcoinUTXOFixture) reserveAffected(
	txid string, vout int, reservation uuid.UUID,
) (int64, error) {
	result := f.db.Exec(`
		UPDATE bitcoin_utxos
		   SET status = 'reserved', reserved_by_reservation_id = ?,
		       updated_at = clock_timestamp()
		 WHERE blockchain_id = ? AND txid = ? AND vout = ?
		   AND status = 'available'`,
		reservation, f.blockchainID, txid, vout)
	return result.RowsAffected, result.Error
}
