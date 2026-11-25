package repositories_test

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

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
			id, withdrawal_id, blockchain_id, chain_asset_id,
			signing_generation, withdrawal_fencing_token, protocol,
			protocol_identity, tx_hash, signed_transaction_bytes,
			signed_transaction_sha256, serializer, signer_key_reference,
			signer_key_version, signed_by, signed_at
		) VALUES (?, ?, ?, ?, ?, ?, 'bitcoin', '{}'::jsonb, ?, ?, ?,
			'bitcoin-raw-v1', ?, 'local-signer-v1', ?, now())
	`, intentID, intent.withdrawalID, f.blockchainID,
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
			signed_transaction_intent_id, withdrawal_id, blockchain_id,
			reservation_id, txid, input_count, input_total_sat, recipient_sat,
			change_sat, fee_sat, recipient_script, change_script,
			fee_rate_sat_per_vbyte, estimated_vsize
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '\x001422'::bytea, ?, 10, ?)
	`, intentID, intent.withdrawalID, f.blockchainID,
		intent.reservationID, intent.txid, intent.inputCount, intent.inputTotalSat,
		intent.recipientSat, intent.changeSat, intent.feeSat, changeScript,
		intent.vsize).Error
}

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

// Nothing else would catch a mismatch: the transaction would simply be signed and sent.
func TestABitcoinIntentMustSpendExactlyItsReservation(t *testing.T) {
	t.Parallel()
	for name, mutate := range map[string]func(*bitcoinIntent){
		"fewer inputs than reserved": func(i *bitcoinIntent) { i.inputCount = 2 },
		"a different total": func(i *bitcoinIntent) {
			// Still internally balanced, so only the reservation comparison can catch it.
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

// On a UTXO chain the fee is inputs minus outputs: any unrecorded surplus goes to the miner.
func TestTheBitcoinValueIdentityIsEnforced(t *testing.T) {
	t.Parallel()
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

// Safe on Bitcoin: two transactions over the same outpoints exclude each other on chain.
func TestReSigningTheSameCoinsIsAllowed(t *testing.T) {
	t.Parallel()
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

// Disjoint outpoints: unlike a fee bump, the chain cannot stop both from paying.
func TestSigningDifferentCoinsForOneWithdrawalIsRefused(t *testing.T) {
	t.Parallel()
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

// Signed bytes never expire, so released coins could be spent twice; only consuming may end it.
func TestSignedCoinsCannotBeReleased(t *testing.T) {
	t.Parallel()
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

	if got := f.scalarCount(t, `
		SELECT count(*) FROM bitcoin_utxos
		 WHERE reserved_by_reservation_id = ? AND status = 'reserved'
	`, f.reservationID); got != 1 {
		t.Fatalf("held coins = %d, want the reservation intact", got)
	}

	f.consumeReservation(t, f.reservationID, "0x"+strings.Repeat("b1", 32))
}

func TestABitcoinIntentIsImmutable(t *testing.T) {
	t.Parallel()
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

// One transaction: the deferred release check needs the coins spent before the reservation is terminal.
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
