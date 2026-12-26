package schemarules

import (
	"context"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/bitcoinutxo"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A UTXO's identity is its outpoint: two rows for one coin let two withdrawals reserve the same money.
func TestOneOutpointIsOneRow(t *testing.T) {
	t.Parallel()
	fixture := seedBitcoinUTXOFixture(t)
	txid := strings.Repeat("a1", 32)

	if err := fixture.insertUTXO(txid, 0, 100_000); err != nil {
		t.Fatalf("the first coin was refused: %v", err)
	}
	err := fixture.insertUTXO(txid, 0, 100_000)
	if err == nil {
		t.Fatal("the same outpoint was inserted twice")
	}
	if !strings.Contains(err.Error(), "uq_bitcoin_utxos_outpoint") {
		t.Fatalf("the duplicate was refused for an unrelated reason: %v", err)
	}
	if err := fixture.insertUTXO(txid, 1, 50_000); err != nil {
		t.Fatalf("a second vout of the same transaction was refused: %v", err)
	}
}

func TestAnOutpointCanOnlyBeReservedOnce(t *testing.T) {
	t.Parallel()
	fixture := seedBitcoinUTXOFixture(t)
	txid := strings.Repeat("b2", 32)
	if err := fixture.insertUTXO(txid, 0, 250_000); err != nil {
		t.Fatal(err)
	}
	fixture.reserveCoins(t, "consolidation", nil, map[string]int64{txid: 250_000})

	second := uuid.New()
	affected, err := fixture.reserveAffected(txid, 0, second)
	if err != nil {
		t.Fatalf("the second reservation errored: %v", err)
	}
	if affected != 0 {
		t.Fatal("an already-reserved outpoint was reserved a second time")
	}
}

func TestACoinAndItsReservationAgreeOnStatus(t *testing.T) {
	t.Parallel()
	fixture := seedBitcoinUTXOFixture(t)
	subject := strings.Repeat("c3", 32)
	other := strings.Repeat("c4", 32)
	if err := fixture.insertUTXO(subject, 0, 10_000); err != nil {
		t.Fatal(err)
	}
	if err := fixture.insertUTXO(other, 0, 20_000); err != nil {
		t.Fatal(err)
	}
	// Must be live: a pointer to a terminal reservation is refused before the pairing check runs.
	live := fixture.reserveCoins(
		t, "consolidation", nil, map[string]int64{other: 20_000},
	)

	err := fixture.db.Exec(`
		UPDATE bitcoin_utxos SET status = 'reserved', updated_at = clock_timestamp()
		 WHERE txid = ? AND vout = 0`, subject).Error
	if err == nil {
		t.Fatal("a coin was marked reserved with no reservation pointer")
	}
	if !strings.Contains(err.Error(), "reservation_pairing") {
		t.Fatalf("refused for an unrelated reason: %v", err)
	}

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

func TestACoinCannotPointAtATerminalReservation(t *testing.T) {
	t.Parallel()
	fixture := seedBitcoinUTXOFixture(t)
	held := strings.Repeat("d1", 32)
	free := strings.Repeat("d2", 32)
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
			       updated_at = clock_timestamp()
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

func TestACoinCannotPointAtAnotherNetworksReservation(t *testing.T) {
	t.Parallel()
	f, reservation, free := seedHeldAndFreeCoin(t)
	network := f.seedOtherNetwork(t)
	testutil.WithTriggersDisabled(t, f.db, "bitcoin_utxo_reservations", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `UPDATE bitcoin_utxo_reservations SET blockchain_id = ?`, network)
	})
	_, err := f.reserveAffected(free, 0, reservation)
	testutil.RequireRefusal(t, err, "23514", "reservation of its network", "hold a coin for another network's reservation")
}

// The deferred check of the release cannot see this coin: held by an ended reservation, it could never be spent again.
func TestACoinThatWaitedForAReleaseIsNotHeldByIt(t *testing.T) {
	t.Parallel()
	f, reservation, free := seedHeldAndFreeCoin(t)
	err := f.whileReleasing(t, reservation, "UPDATE bitcoin_utxos", func() error {
		_, err := f.reserveAffected(free, 0, reservation)
		return err
	})
	testutil.RequireRefusal(t, err, "23514", "released reservation", "hold a coin for a released reservation")
}

// Every change is whole in all other ways, so only the lifecycle guard refuses it.
func TestAReservationKeepsItsIdentityItsTotalsAndItsEnd(t *testing.T) {
	t.Parallel()
	f, reservation, free := seedHeldAndFreeCoin(t)
	change := func(db *gorm.DB, set string, args ...any) error {
		return db.Exec(`UPDATE bitcoin_utxo_reservations SET `+set+` WHERE id = ?`, append(args, reservation)...).Error
	}
	withTheFreeCoin := func(set string) error {
		return f.db.Transaction(func(tx *gorm.DB) error {
			if err := change(tx, set); err != nil {
				return err
			}
			on := f
			on.db = tx
			_, err := on.reserveAffected(free, 0, reservation)
			return err
		})
	}

	for what, err := range map[string]error{
		"move it to a payout":  change(f.db, `purpose = 'withdrawal', withdrawal_id = ?`, f.seedWithdrawal(t)),
		"name another creator": change(f.db, `created_by = 'another'`),
	} {
		testutil.RequireRefusal(t, err, "23514", "reservation identity is immutable", what)
	}
	testutil.RequireRefusal(t, withTheFreeCoin(`reserved_amount_sat = 22000, input_count = 2`),
		"23514", "totals are fixed while it is active", "take one more coin")
	testutil.RequireRefusal(t, change(f.db, `status = 'released'`),
		"23514", "ck_bitcoin_utxo_reservations_terminal", "end it with no time, reason or person")

	if err := f.db.Transaction(func(tx *gorm.DB) error {
		_, err := bitcoinutxo.ReleaseTx(tx, reservation, "test", "test")
		return err
	}); err != nil {
		t.Fatalf("release the reservation: %v", err)
	}
	testutil.RequireRefusal(t,
		withTheFreeCoin(`status = 'active', terminal_at = NULL, release_reason_code = NULL, released_by = NULL`),
		"23514", "status transition released -> active", "open a released reservation again")
}

// A live reservation holding one coin, and the txid of another coin that is free.
func seedHeldAndFreeCoin(t *testing.T) (bitcoinUTXOFixture, uuid.UUID, string) {
	t.Helper()
	f := seedBitcoinUTXOFixture(t)
	held, free := strings.Repeat("d1", 32), strings.Repeat("d2", 32)
	for _, txid := range []string{held, free} {
		if err := f.insertUTXO(txid, 0, 11_000); err != nil {
			t.Fatal(err)
		}
	}
	return f, f.reserveCoins(t, "consolidation", nil, map[string]int64{held: 11_000}), free
}

func TestTheOutpointAndItsValueAreImmutable(t *testing.T) {
	t.Parallel()
	fixture := seedBitcoinUTXOFixture(t)
	txid := strings.Repeat("d4", 32)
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

func TestASpentCoinCannotComeBack(t *testing.T) {
	t.Parallel()
	fixture := seedBitcoinUTXOFixture(t)
	txid := strings.Repeat("e5", 32)
	if err := fixture.insertUTXO(txid, 0, 5_000); err != nil {
		t.Fatal(err)
	}
	spender := strings.Repeat("f6", 32)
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
	// The generic transition allowlist fires before the later "cannot be un-spent" guard.
	if !strings.Contains(err.Error(), "invalid bitcoin UTXO status transition spent -> available") {
		t.Fatalf("update was refused for the wrong reason: %v", err)
	}
}

func TestAReservationCannotOutliveItsCoins(t *testing.T) {
	t.Parallel()
	fixture := seedBitcoinUTXOFixture(t)
	txid := strings.Repeat("a7", 32)
	if err := fixture.insertUTXO(txid, 0, 30_000); err != nil {
		t.Fatal(err)
	}
	reservation := fixture.reserveCoins(
		t, "consolidation", nil, map[string]int64{txid: 30_000},
	)

	// Refused at COMMIT: the barrier is deferred.
	err := fixture.db.Transaction(func(tx *gorm.DB) error {
		return tx.Exec(`
			UPDATE bitcoin_utxo_reservations
			   SET status = 'released', release_reason_code = 'test',
			       released_by = 'test', terminal_at = clock_timestamp(),
			       updated_at = clock_timestamp()
			 WHERE id = ?`, reservation).Error
	})
	if err == nil {
		t.Fatal("a reservation was released while still holding coins")
	}
	if !strings.Contains(err.Error(), "still holds") {
		t.Fatalf("refused for an unrelated reason: %v", err)
	}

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
			       updated_at = clock_timestamp()
			 WHERE id = ?`, reservation).Error
	}); err != nil {
		t.Fatalf("releasing a reservation and its coins together was refused: %v", err)
	}
}

func TestReservationTotalsMustEqualItsCoins(t *testing.T) {
	t.Parallel()
	fixture := seedBitcoinUTXOFixture(t)
	txid := strings.Repeat("b8", 32)
	if err := fixture.insertUTXO(txid, 0, 40_000); err != nil {
		t.Fatal(err)
	}
	for name, claims := range map[string]struct{ sats, coins int64 }{
		"more satoshis than it holds": {999_999, 1},
		"more coins than it holds":    {40_000, 2},
	} {
		err := fixture.db.Transaction(func(tx *gorm.DB) error {
			reservation := uuid.New()
			if err := tx.Exec(`
				INSERT INTO bitcoin_utxo_reservations (
					id, blockchain_id, purpose, status, reserved_amount_sat, input_count, created_by
				) VALUES (?, ?, 'consolidation', 'active', ?, ?, 'test')`,
				reservation, fixture.blockchainID, claims.sats, claims.coins).Error; err != nil {
				return err
			}
			return tx.Exec(`
				UPDATE bitcoin_utxos
				   SET status = 'reserved', reserved_by_reservation_id = ?,
				       updated_at = clock_timestamp()
				 WHERE txid = ? AND vout = 0`, reservation, txid).Error
		})
		testutil.RequireRefusal(t, err, "23514", "sat but holds", "a reservation claiming "+name)
	}
}

func TestAWithdrawalGetsAtMostOneActiveReservation(t *testing.T) {
	t.Parallel()
	fixture := seedBitcoinUTXOFixture(t)
	withdrawal := fixture.seedWithdrawal(t)

	first := strings.Repeat("c9", 32)
	if err := fixture.insertUTXO(first, 0, 60_000); err != nil {
		t.Fatal(err)
	}
	fixture.reserveCoins(t, "withdrawal", &withdrawal, map[string]int64{first: 60_000})

	// Individually valid in every other way: only the partial unique index refuses it.
	second := strings.Repeat("ca", 32)
	if err := fixture.insertUTXO(second, 0, 70_000); err != nil {
		t.Fatal(err)
	}
	err := fixture.db.Transaction(func(tx *gorm.DB) error {
		duplicate := uuid.New()
		if err := tx.Exec(`
			INSERT INTO bitcoin_utxo_reservations (
				id, blockchain_id, withdrawal_id, purpose, status, reserved_amount_sat, input_count, created_by
			) VALUES (?, ?, ?, 'withdrawal', 'active', 70000, 1, 'test')`,
			duplicate, fixture.blockchainID,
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

func TestAConsolidationHasNoWithdrawalAndAWithdrawalMustHaveOne(t *testing.T) {
	t.Parallel()
	fixture := seedBitcoinUTXOFixture(t)
	withdrawal := fixture.seedWithdrawal(t)

	err := fixture.db.Exec(`
		INSERT INTO bitcoin_utxo_reservations (
			id, blockchain_id, purpose, status, reserved_amount_sat, input_count, created_by
		) VALUES (?, ?, 'withdrawal', 'active', 1000, 1, 'test')`,
		uuid.New(), fixture.blockchainID).Error
	if err == nil {
		t.Fatal("a withdrawal reservation with no withdrawal was accepted")
	}
	if !strings.Contains(err.Error(), "purpose_link") {
		t.Fatalf("refused for an unrelated reason: %v", err)
	}

	err = fixture.db.Exec(`
		INSERT INTO bitcoin_utxo_reservations (
			id, blockchain_id, withdrawal_id, purpose, status, reserved_amount_sat, input_count, created_by
		) VALUES (?, ?, ?, 'consolidation', 'active', 1000, 1, 'test')`,
		uuid.New(), fixture.blockchainID, withdrawal).Error
	if err == nil {
		t.Fatal("a consolidation reservation naming a withdrawal was accepted")
	}
	if !strings.Contains(err.Error(), "purpose_link") {
		t.Fatalf("refused for an unrelated reason: %v", err)
	}
}

func TestTheUTXOSetRequiresProvenance(t *testing.T) {
	t.Parallel()
	fixture := seedBitcoinUTXOFixture(t)
	err := fixture.db.Exec(`
		INSERT INTO bitcoin_utxos (
			id, blockchain_id, txid, vout, address, script_pubkey, amount_sat,
			observed_position, status
		) VALUES (?, ?, ?, 0, 'bc1qtest', '\x0014'::bytea, 1000, 1, 'available')`,
		uuid.New(), fixture.blockchainID, strings.Repeat("db", 32),
	).Error
	if err == nil {
		t.Fatal("a coin was inserted with no block or transaction provenance")
	}
	if !strings.Contains(err.Error(), "observed_block_id") &&
		!strings.Contains(err.Error(), "chain_transaction_id") {
		t.Fatalf("refused for an unrelated reason: %v", err)
	}
}

// Bitcoin txids are stored as Core spells them, bare lowercase; another spelling would be a second identity for one coin.
func TestTheTxidStaysOnOneSpelling(t *testing.T) {
	t.Parallel()
	fixture := seedBitcoinUTXOFixture(t)
	bare := strings.Repeat("ab", 32)
	for name, txid := range map[string]string{
		"0x-prefixed":   "0x" + bare,
		"uppercase":     strings.ToUpper(bare),
		"truncated":     strings.Repeat("ab", 31),
		"the zero hash": strings.Repeat("00", 32),
	} {
		err := fixture.insertUTXO(txid, 0, 1000)
		if err == nil {
			t.Fatalf("a %s txid was accepted", name)
		}
		if got := testutil.PostgresConstraint(err); got != "ck_bitcoin_utxos_txid" {
			t.Fatalf("a %s txid was refused by %q, want ck_bitcoin_utxos_txid: %v", name, got, err)
		}
	}
	if err := fixture.insertUTXO(bare, 0, 1000); err != nil {
		t.Fatalf("the canonical spelling was refused: %v", err)
	}
}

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
	// Not seedConfirmationBlockchain: its chain has no native coin, which provisioning.Seed refuses.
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
		VALUES (?, ?, 'Bitcoin UTXO test', 'BTC', 'testnet')`, blockchainID, chainID)

	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: blockchainID, Namespace: "bip122", Reference: "000000000019d6689c085ae1",
		NativeDecimals: 8, RequiredConfirmations: 1,
		ProvisioningReason: "bitcoin utxo test", VerificationSource: "test",
	}}, "bitcoin-utxo-test"); err != nil {
		t.Fatalf("provision the canonical Bitcoin configuration: %v", err)
	}

	blockHash := strings.Repeat("11", 32)
	blockID := uuid.New()
	testutil.MustExec(t, db, `
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, created_at, updated_at
		) VALUES (?, ?, 1, ?, ?, now(), 'canonical', now(), now())`,
		blockID, blockchainID, blockHash, strings.Repeat("22", 32))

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
			effective_policy_version,
			required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent, confirmed_at,
			confirmation_calculated_at, scanner_stale, created_at, updated_at
		) VALUES (?, ?, ?, ?, 1, ?, 'confirmed', ?, 1, 1, 1, 0, 100,
			now(), now(), false, now(), now())`,
		chainTxID, blockchainID, strings.Repeat("33", 32), blockID,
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

// One transaction: the deferred totals check needs the reservation and all its coins by COMMIT.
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
				id, blockchain_id, withdrawal_id, purpose, status, reserved_amount_sat, input_count, created_by
			) VALUES (?, ?, ?, ?, 'active', ?, ?, 'utxo-test')`,
			id, f.blockchainID, withdrawalID, purpose,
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

func (f bitcoinUTXOFixture) seedWithdrawal(t *testing.T) uuid.UUID {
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
			id, blockchain_id, chain_asset_id,
			amount, destination_type, destination_address,
			fee_policy, status, next_attempt_at, requested_by, created_at, updated_at, external_id
		) VALUES (?, ?, ?, 0.001, 'address',
			'bc1qdestination', 'normal', 'queued', now(), 'utxo-test', now(), now(), gen_random_uuid()::text)`,
		id, f.blockchainID, assetID)
	return id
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
