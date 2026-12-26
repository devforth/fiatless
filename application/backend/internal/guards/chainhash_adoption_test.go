package guards

import (
	"fmt"
	"regexp"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/chainhash"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"gorm.io/gorm"
)

// The CHECKs that pin Bitcoin's hash spelling, each in full to internal/chainhash's pattern for it: every family stores
// its own. What every family signs is signed_transaction_intents' to pin, one arm a protocol, read below.
var bitcoinHashChecks = map[string]string{
	"ck_bitcoin_transaction_intents_txid_format":        `CHECK ((txid ~ '%s'::text))`,
	"ck_bitcoin_sweep_intents_txid_format":              `CHECK ((txid ~ '%s'::text))`,
	"ck_bitcoin_sweep_transaction_links_tx_hash_format": `CHECK ((tx_hash ~ '%s'::text))`,
	// The zero hash is what a coinbase names as its input: no transaction has it.
	"ck_bitcoin_utxos_txid":       `CHECK (((txid ~ '%s'::text) AND (txid <> repeat('0'::text, 64))))`,
	"ck_bitcoin_utxos_spent_txid": `CHECK (((spent_by_txid IS NULL) OR (spent_by_txid ~ '%s'::text)))`,
}

func TestChainhashAdoptionIsExactlyWhatTheSchemaEnforces(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	declared, ok := chainhash.TransactionPattern(chainhash.Bitcoin)
	if !ok {
		t.Fatal("internal/chainhash no longer declares a pattern for Bitcoin")
	}
	for constraint, definition := range bitcoinHashChecks {
		want := fmt.Sprintf(definition, declared)
		if enforced := constraintDefinition(t, db, constraint); enforced != want {
			t.Errorf("%s is %s, want chainhash's spelling alone: %s", constraint, enforced, want)
		}
	}

	const signed = "ck_signed_transaction_intents_tx_hash_format"
	arms := map[chainhash.Protocol]string{}
	for _, arm := range regexp.MustCompile(`WHEN '(\w+)'::text THEN \(?tx_hash ~ '(\^[^']*\$)'`).
		FindAllStringSubmatch(constraintDefinition(t, db, signed), -1) {
		arms[chainhash.Protocol(arm[1])] = arm[2]
	}
	for _, protocol := range chainhash.Protocols {
		if declared, _ := chainhash.TransactionPattern(protocol); declared == "" || arms[protocol] != declared {
			t.Errorf("%s enforces %q for %s, want chainhash's spelling %q: a signing spelled another way never joins its "+
				"transaction, and the payout could be paid twice", signed, arms[protocol], protocol, declared)
		}
	}
	if len(arms) != len(chainhash.Protocols) {
		t.Errorf("%s has arms for %v, want one a protocol of %v", signed, arms, chainhash.Protocols)
	}
}

func constraintDefinition(t *testing.T, db *gorm.DB, constraint string) string {
	t.Helper()
	var definition string
	if err := db.Raw(`
		SELECT pg_get_constraintdef(oid) FROM pg_constraint
		 WHERE conname = ? AND contype = 'c'
	`, constraint).Scan(&definition).Error; err != nil {
		t.Fatalf("read %s: %v", constraint, err)
	}
	if definition == "" {
		t.Fatalf("%s does not exist", constraint)
	}
	return definition
}
