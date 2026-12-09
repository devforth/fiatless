package schemaupgrade

import (
	"encoding/json"
	"fmt"
	"maps"
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// What a signed intent of each protocol carries beside the columns every one has, and its hash as its scanner stores one.
var signedAs = map[string]struct {
	hash  string
	terms map[string]any
}{
	"evm":     {"0x" + strings.Repeat("ab", 32), map[string]any{"evm_nonce_allocation_id": uuid.New()}},
	"bitcoin": {strings.Repeat("ab", 32), nil},
	"tron": {strings.Repeat("ab", 32), map[string]any{
		"tron_expiration": "2026-12-01T00:00:00Z", "tron_contract_address": "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"}},
	"xrpl": {strings.Repeat("AB", 32), map[string]any{
		"xrpl_account_sequence": 42, "xrpl_last_ledger_sequence": 1020, "xrpl_fee_drops": 12,
		"xrpl_source_address": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh", "xrpl_destination_address": "rPT1Sjq2YGrBMTttX4GZHjKu9dyfzbpAYe",
		"xrpl_issued_currency": "USD", "xrpl_issued_issuer": "rvYAfWj5gh67oV6fW32ZzP3Aw4Eubs59B", "xrpl_issued_value": "2.5"}},
	"solana": {strings.Repeat("5", 87), map[string]any{
		"solana_last_valid_block_height": 100_150, "solana_signed_at_block_height": 100_000, "solana_rent_lamports": 2_039_280,
		"solana_token_mint": "4zMMC9srt5Ri5X14GAgXhaHii3GnPAEERYPJgZJDncDU", "solana_fee_payer_address": liveTreasury}},
}

// One stored intent of protocol with changes over what signedAs gives it; a nil change leaves the column out. Past the
// triggers, whose rules are the lanes' tests; the table's own checks answer.
func storeIntent(t *testing.T, f *liveFixture, tx *gorm.DB, withdrawal uuid.UUID, protocol string, changes map[string]any) error {
	t.Helper()
	signed := signedAs[protocol]
	f.seq++
	row := map[string]any{
		"id": uuid.New(), "withdrawal_id": withdrawal, "blockchain_id": f.blockchainID, "chain_asset_id": f.assetID,
		"signing_generation": f.seq, "withdrawal_fencing_token": 1, "protocol": protocol, "protocol_identity": map[string]any{},
		"tx_hash": signed.hash, "signed_transaction_bytes": `\x01`, "signed_transaction_sha256": fmt.Sprintf(`\x%064x`, f.seq),
		"signer_key_reference": "terms-test", "signed_by": "terms-test",
		"signed_at": "2026-11-30T23:59:00Z", "created_at": "2026-11-30T23:59:00Z",
	}
	maps.Copy(row, signed.terms)
	maps.Copy(row, changes)
	body, err := json.Marshal(row)
	if err != nil {
		t.Fatal(err)
	}
	return tx.Exec(`INSERT INTO signed_transaction_intents
		SELECT (jsonb_populate_record(NULL::public.signed_transaction_intents, ?::jsonb)).*`, string(body)).Error
}

// An intent cannot be stored without its own protocol's terms, with another's, or under a hash its scanner would spell
// another way: the single-send and absence rules join the two by that hash, so a payout could be paid twice.
func TestASignedIntentCarriesItsOwnProtocolsTermsAndHashAlone(t *testing.T) {
	t.Parallel()
	f := seedLiveFixture(t)
	withdrawal := f.signingWithdrawal(t, "terms-test")
	// EVM's terms are another table's row, which this test does not need.
	mustExec(t, f.db, `ALTER TABLE signed_transaction_intents DROP CONSTRAINT fk_signed_transaction_intents_evm_nonce`)
	misspelled := map[string]string{
		"evm": strings.Repeat("ab", 32), "tron": "0x" + strings.Repeat("ab", 32), "bitcoin": "0x" + strings.Repeat("ab", 32),
		"xrpl": strings.Repeat("ab", 32), "solana": "0x" + strings.Repeat("ab", 64),
	}
	for protocol := range signedAs {
		t.Run(protocol, func(t *testing.T) {
			refused := map[string]map[string]any{
				"ck_signed_transaction_intents_tx_hash_format": {"tx_hash": misspelled[protocol]},
			}
			switch protocol {
			case "tron":
				refused["ck_signed_transaction_intents_tron"] = map[string]any{"tron_expiration": nil}
				refused["ck_signed_transaction_intents_xrpl"] = map[string]any{"xrpl_issued_currency": "USD"}
			case "xrpl":
				refused["ck_signed_transaction_intents_xrpl"] = map[string]any{"xrpl_last_ledger_sequence": nil}
				refused["ck_xrpl_transaction_intents_one_amount"] = map[string]any{"xrpl_amount_drops": 1}
				refused["ck_signed_transaction_intents_solana"] = map[string]any{"solana_rent_lamports": 0}
			case "solana":
				refused["ck_signed_transaction_intents_solana"] = map[string]any{"solana_last_valid_block_height": nil}
				refused["ck_solana_transaction_intents_asset_shape"] = map[string]any{"solana_token_mint": nil}
				refused["ck_signed_transaction_intents_tron"] = map[string]any{"tron_expiration": "2026-12-01T00:00:00Z"}
			}
			testutil.WithTriggersDisabled(t, f.db, "signed_transaction_intents", func(tx *gorm.DB) {
				for constraint, changes := range refused {
					mustExec(t, tx, `SAVEPOINT stored`)
					testutil.RequireRefusal(t, storeIntent(t, f, tx, withdrawal, protocol, changes), "23514", constraint,
						fmt.Sprintf("a %s intent with %v", protocol, changes))
					mustExec(t, tx, `ROLLBACK TO SAVEPOINT stored`)
				}
				mustExec(t, tx, `SAVEPOINT stored`)
				if err := storeIntent(t, f, tx, withdrawal, protocol, nil); err != nil {
					t.Fatalf("control: a %s intent with its own terms and hash: %v", protocol, err)
				}
				mustExec(t, tx, `ROLLBACK TO SAVEPOINT stored`)
			})
		})
	}
}

// Each absence proof reads its own family's intents alone, though one table now holds every family's: a payout with any
// other intent has proven nothing, or a broadcast EVM or Bitcoin payout could be queued and paid again.
func TestAnAbsenceProofReadsItsOwnFamilysIntentsAlone(t *testing.T) {
	t.Parallel()
	f := seedLiveFixture(t)
	withdrawal := f.signingWithdrawal(t, "terms-test")
	mustExec(t, f.db, `ALTER TABLE signed_transaction_intents DROP CONSTRAINT fk_signed_transaction_intents_evm_nonce`)
	for protocol := range signedAs {
		testutil.WithTriggersDisabled(t, f.db, "signed_transaction_intents", func(tx *gorm.DB) {
			mustExec(t, tx, `SAVEPOINT stored`)
			if err := storeIntent(t, f, tx, withdrawal, protocol, nil); err != nil {
				t.Fatalf("store the %s intent: %v", protocol, err)
			}
			for _, proof := range []string{"tron", "xrpl", "solana"} {
				var absent bool
				if err := tx.Raw(`SELECT `+proof+`_signed_send_is_provably_absent(?, ?)`, withdrawal, f.blockchainID).
					Scan(&absent).Error; err != nil || absent && proof != protocol {
					t.Errorf("the %s proof calls a payout with a %s intent alone absent: %v (%v)", proof, protocol, absent, err)
				}
			}
			mustExec(t, tx, `ROLLBACK TO SAVEPOINT stored`)
		})
	}
}
