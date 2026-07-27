package repositories_test

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// bitcoinIntent is one signed Bitcoin transaction, inserted the way the outbound
// worker would: the chain-neutral signed_transaction_intents row first, then the
// Bitcoin sidecar that binds it to the coins it spends.
type bitcoinIntent struct {
	withdrawalID  uuid.UUID
	reservationID uuid.UUID
	txid          string
	generation    int64
	fence         int64
	owner         string
	inputCount    int
	inputTotalSat int64
	recipientSat  int64
	changeSat     int64
	feeSat        int64
	vsize         int
	seed          byte
}

func (f bitcoinUTXOFixture) signIntent(t *testing.T, intent bitcoinIntent) error {
	t.Helper()
	var assetID uuid.UUID
	if err := f.db.Raw(`
		SELECT id FROM chain_assets WHERE blockchain_id = ? AND standard = 'native'
	`, f.blockchainID).Row().Scan(&assetID); err != nil {
		t.Fatalf("load the native asset: %v", err)
	}
	intentID := uuid.New()
	digest := make([]byte, 32)
	digest[0] = intent.seed
	if err := f.db.Exec(`
		INSERT INTO signed_transaction_intents (
			id, withdrawal_id, project_id, blockchain_id, chain_asset_id,
			signing_generation, withdrawal_fencing_token, protocol,
			protocol_identity, tx_hash, signed_transaction_bytes,
			signed_transaction_sha256, serializer, signer_key_reference,
			signer_key_version, signed_by, signed_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, 'bitcoin', '{}'::jsonb, ?, ?, ?,
			'bitcoin-raw-v1', ?, 'local-signer-v1', ?, now())
	`, intentID, intent.withdrawalID, outboundDefaultProjectID, f.blockchainID,
		assetID, intent.generation, intent.fence, intent.txid,
		[]byte{intent.seed, 0x01, 0x02}, digest,
		"local-chain-signer-binding-v1:"+f.blockchainID.String(),
		intent.owner).Error; err != nil {
		t.Fatalf("seed the signed transaction intent: %v", err)
	}

	var changeScript any
	if intent.changeSat > 0 {
		changeScript = []byte{0x00, 0x14, 0x33}
	}
	return f.db.Exec(`
		INSERT INTO bitcoin_transaction_intents (
			signed_transaction_intent_id, withdrawal_id, project_id, blockchain_id,
			reservation_id, txid, input_count, input_total_sat, recipient_sat,
			change_sat, fee_sat, recipient_script, change_script,
			fee_rate_sat_per_vbyte, estimated_vsize
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '\x001422'::bytea, ?, 10, ?)
	`, intentID, intent.withdrawalID, outboundDefaultProjectID, f.blockchainID,
		intent.reservationID, intent.txid, intent.inputCount, intent.inputTotalSat,
		intent.recipientSat, intent.changeSat, intent.feeSat, changeScript,
		intent.vsize).Error
}

// bitcoinSigningFixture is a claimed Bitcoin withdrawal holding one reservation
// over one coin, which is the state signing starts from.
type bitcoinSigningFixture struct {
	bitcoinUTXOFixture
	withdrawalID  uuid.UUID
	reservationID uuid.UUID
	fence         int64
	owner         string
}

func seedBitcoinSigningFixture(t *testing.T) bitcoinSigningFixture {
	t.Helper()
	f := seedBitcoinUTXOFixture(t)
	withdrawalID := f.seedWithdrawal(t)
	owner := "bitcoin-outbound-test"
	fence := claimOutboundWithdrawal(t, f.db, withdrawalID, owner)

	if err := f.insertUTXO("0x"+strings.Repeat("aa", 32), 0, 900_000); err != nil {
		t.Fatalf("insert a coin: %v", err)
	}
	reservationID := f.reserveCoins(t, "withdrawal", &withdrawalID, map[string]int64{
		"0x" + strings.Repeat("aa", 32): 900_000,
	})
	return bitcoinSigningFixture{
		bitcoinUTXOFixture: f, withdrawalID: withdrawalID,
		reservationID: reservationID, fence: fence, owner: owner,
	}
}

func (f bitcoinSigningFixture) intent(seed byte, txByte string) bitcoinIntent {
	return bitcoinIntent{
		withdrawalID: f.withdrawalID, reservationID: f.reservationID,
		txid: "0x" + strings.Repeat(txByte, 32), generation: int64(seed),
		fence: f.fence, owner: f.owner,
		inputCount: 1, inputTotalSat: 900_000,
		recipientSat: 500_000, changeSat: 390_000, feeSat: 10_000,
		vsize: 150, seed: seed,
	}
}

func TestBitcoinIntentMigration42RoundTrip(t *testing.T) {
	f := seedBitcoinSigningFixture(t)
	if err := f.signIntent(t, f.intent(1, "b1")); err != nil {
		t.Fatalf("sign a Bitcoin intent: %v", err)
	}
	if got := f.scalarCount(t, `
		SELECT count(*) FROM bitcoin_transaction_intents WHERE withdrawal_id = ?
	`, f.withdrawalID); got != 1 {
		t.Fatalf("intents = %d, want 1", got)
	}
}

// TestABitcoinIntentMustSpendExactlyItsReservation is the binding the whole lane
// rests on.
//
// Spending FEWER coins than were reserved leaves the rest held by a reservation
// whose totals describe a transaction nobody built. Spending MORE spends money
// this system never held. Neither would raise an error anywhere else — the
// transaction would simply be signed and sent.
func TestABitcoinIntentMustSpendExactlyItsReservation(t *testing.T) {
	for name, mutate := range map[string]func(*bitcoinIntent){
		"fewer inputs than reserved": func(i *bitcoinIntent) { i.inputCount = 2 },
		"a different total": func(i *bitcoinIntent) {
			// Still internally balanced, so only the reservation comparison
			// can catch it.
			i.inputTotalSat, i.changeSat = 800_000, 290_000
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := seedBitcoinSigningFixture(t)
			intent := f.intent(1, "b1")
			mutate(&intent)
			err := f.signIntent(t, intent)
			if err == nil {
				t.Fatal("an intent that does not match its reservation was accepted")
			}
			if !strings.Contains(err.Error(), "its reservation holds") {
				t.Fatalf("refused for the wrong reason: %v", err)
			}
		})
	}
}

// TestTheBitcoinValueIdentityIsEnforced. On a UTXO chain the fee is not a field,
// it is inputs minus outputs — and that difference is exactly what a miner takes.
// If these numbers could disagree the surplus would be paid out with no record.
func TestTheBitcoinValueIdentityIsEnforced(t *testing.T) {
	f := seedBitcoinSigningFixture(t)
	intent := f.intent(1, "b1")
	intent.changeSat = 380_000 // 500000 + 380000 + 10000 <> 900000
	err := f.signIntent(t, intent)
	if err == nil {
		t.Fatal("an unbalanced intent was accepted")
	}
	if !strings.Contains(err.Error(), "ck_bitcoin_transaction_intents_balance") {
		t.Fatalf("refused for the wrong reason: %v", err)
	}
}

// TestReSigningTheSameCoinsIsAllowed is where Bitcoin differs from Tron.
//
// Tron must refuse a second signing outright, because nothing on chain stops two
// of its transactions from both landing. Bitcoin's outpoint IS the exclusion: two
// transactions spending the same coins are mutually exclusive, one confirms and
// the other is invalid forever. So re-signing the same reservation — a fee bump,
// a retry after a lost broadcast — is safe and must not be blocked.
func TestReSigningTheSameCoinsIsAllowed(t *testing.T) {
	f := seedBitcoinSigningFixture(t)
	if err := f.signIntent(t, f.intent(1, "b1")); err != nil {
		t.Fatalf("first signing: %v", err)
	}
	second := f.intent(2, "b2")
	second.feeSat, second.changeSat = 20_000, 380_000 // a fee bump over the same coins
	if err := f.signIntent(t, second); err != nil {
		t.Fatalf("re-signing the same coins must be allowed: %v", err)
	}
	if got := f.scalarCount(t, `
		SELECT count(*) FROM bitcoin_transaction_intents WHERE withdrawal_id = ?
	`, f.withdrawalID); got != 2 {
		t.Fatalf("intents = %d, want both signings recorded", got)
	}
}

// TestSigningDifferentCoinsForOneWithdrawalIsRefused.
//
// Reached the only way it can be: the first reservation is consumed — the money
// moved — and a second set of coins is then reserved and signed. That second
// transaction is a second payment for one obligation, and unlike the fee-bump
// case above the chain cannot stop it, because the two spend disjoint outpoints.
func TestSigningDifferentCoinsForOneWithdrawalIsRefused(t *testing.T) {
	f := seedBitcoinSigningFixture(t)
	if err := f.signIntent(t, f.intent(1, "b1")); err != nil {
		t.Fatalf("first signing: %v", err)
	}
	f.consumeReservation(t, f.reservationID, "0x"+strings.Repeat("b1", 32))

	if err := f.insertUTXO("0x"+strings.Repeat("cc", 32), 0, 900_000); err != nil {
		t.Fatalf("insert a second coin: %v", err)
	}
	second := f.reserveCoins(t, "withdrawal", &f.withdrawalID, map[string]int64{
		"0x" + strings.Repeat("cc", 32): 900_000,
	})

	intent := f.intent(2, "b2")
	intent.reservationID = second
	err := f.signIntent(t, intent)
	if err == nil {
		t.Fatal("a second payment over different coins was accepted")
	}
	if !strings.Contains(err.Error(), "never expires") {
		t.Fatalf("refused for the wrong reason: %v", err)
	}
}

// TestSignedCoinsCannotBeReleased is migration 42's distinctive guard, and it has
// no counterpart on EVM or Tron.
//
// A signed Bitcoin transaction has no expiration: its bytes stay valid for as
// long as its inputs are unspent. Handing those coins back to the selectable set
// would let a second withdrawal spend them while the first transaction is still
// broadcastable by anyone holding it. Consuming stays available — that is the
// path that requires the coins to be observed spent first.
func TestSignedCoinsCannotBeReleased(t *testing.T) {
	f := seedBitcoinSigningFixture(t)
	if err := f.signIntent(t, f.intent(1, "b1")); err != nil {
		t.Fatalf("signing: %v", err)
	}

	err := f.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`
			UPDATE bitcoin_utxos
			   SET status = 'available', reserved_by_reservation_id = NULL
			 WHERE reserved_by_reservation_id = ?`, f.reservationID).Error; err != nil {
			return err
		}
		return tx.Exec(`
			UPDATE bitcoin_utxo_reservations
			   SET status = 'released', lease_owner = NULL, lease_acquired_at = NULL,
			       lease_expires_at = NULL, release_reason_code = 'operator',
			       released_by = 'operator', terminal_at = clock_timestamp()
			 WHERE id = ?`, f.reservationID).Error
	})
	if err == nil {
		t.Fatal("a signed reservation was released, leaving its coins double-spendable")
	}
	if !strings.Contains(err.Error(), "cannot be released") {
		t.Fatalf("refused for the wrong reason: %v", err)
	}

	// The coins are still held, so nothing else can select them.
	if got := f.scalarCount(t, `
		SELECT count(*) FROM bitcoin_utxos
		 WHERE reserved_by_reservation_id = ? AND status = 'reserved'
	`, f.reservationID); got != 1 {
		t.Fatalf("held coins = %d, want the reservation intact", got)
	}

	// Consuming remains available: that is the safe recovery, and it requires the
	// spend to have been observed.
	f.consumeReservation(t, f.reservationID, "0x"+strings.Repeat("b1", 32))
}

// TestABitcoinIntentIsImmutable. The signed parameters ARE the transaction;
// editing one would describe a different transaction than the bytes that were
// signed and possibly sent.
func TestABitcoinIntentIsImmutable(t *testing.T) {
	f := seedBitcoinSigningFixture(t)
	if err := f.signIntent(t, f.intent(1, "b1")); err != nil {
		t.Fatalf("signing: %v", err)
	}
	for name, query := range map[string]string{
		"update": `UPDATE bitcoin_transaction_intents SET fee_sat = 1 WHERE withdrawal_id = ?`,
		"delete": `DELETE FROM bitcoin_transaction_intents WHERE withdrawal_id = ?`,
	} {
		t.Run(name, func(t *testing.T) {
			err := f.db.Exec(query, f.withdrawalID).Error
			if err == nil || !strings.Contains(err.Error(), "immutable") {
				t.Fatalf("expected an immutability refusal, got %v", err)
			}
		})
	}
}

// consumeReservation performs the safe termination: the coins are observed spent
// and the reservation closes. The two writes are one transaction because the
// release-check trigger is deferred and the coins must be gone before the
// reservation is terminal.
func (f bitcoinUTXOFixture) consumeReservation(
	t *testing.T, reservationID uuid.UUID, spendingTxID string,
) {
	t.Helper()
	if err := f.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`
			UPDATE bitcoin_utxos
			   SET status = 'spent', reserved_by_reservation_id = NULL,
			       spent_by_txid = ?, spent_at = clock_timestamp()
			 WHERE reserved_by_reservation_id = ?`,
			spendingTxID, reservationID).Error; err != nil {
			return err
		}
		return tx.Exec(`
			UPDATE bitcoin_utxo_reservations
			   SET status = 'consumed', lease_owner = NULL, lease_acquired_at = NULL,
			       lease_expires_at = NULL, terminal_at = clock_timestamp()
			 WHERE id = ?`, reservationID).Error
	}); err != nil {
		t.Fatalf("consume reservation %s: %v", reservationID, err)
	}
}

func (f bitcoinUTXOFixture) scalarCount(t *testing.T, query string, args ...any) int64 {
	t.Helper()
	var count int64
	if err := f.db.Raw(query, args...).Row().Scan(&count); err != nil {
		t.Fatalf("scalar %q: %v", strings.Fields(query)[0], err)
	}
	return count
}
