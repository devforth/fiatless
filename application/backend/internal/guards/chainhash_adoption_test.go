package guards

import (
	"regexp"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/chainhash"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"gorm.io/gorm"
)

// The CHECKs that pin Bitcoin's hash spelling, each to internal/chainhash's pattern for it: every family stores its
// own. What every family signs is signed_transaction_intents' to pin, one arm a protocol, read below.
var chainhashPins = []struct {
	protocol   chainhash.Protocol
	constraint string
}{
	{chainhash.Bitcoin, "ck_bitcoin_transaction_intents_txid_format"},
	{chainhash.Bitcoin, "ck_bitcoin_sweep_intents_txid_format"},
	{chainhash.Bitcoin, "ck_bitcoin_sweep_transaction_links_tx_hash_format"},
	{chainhash.Bitcoin, "ck_bitcoin_utxos_txid"},
	{chainhash.Bitcoin, "ck_bitcoin_utxos_spent_txid"},
}

func TestChainhashAdoptionIsExactlyWhatTheSchemaEnforces(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	for _, pin := range chainhashPins {
		declared, ok := chainhash.TransactionPattern(pin.protocol)
		if !ok {
			t.Fatalf("internal/chainhash no longer declares a pattern for %s", pin.protocol)
		}
		if enforced := constraintRegexes(t, db, pin.constraint); len(enforced) != 1 || enforced[0] != declared {
			t.Errorf("%s enforces %v, want chainhash's %s spelling %q alone", pin.constraint, enforced, pin.protocol,
				declared)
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

func constraintRegexes(t *testing.T, db *gorm.DB, constraint string) []string {
	t.Helper()
	var found []string
	for _, match := range regexp.MustCompile(`'(\^[^']*\$)'`).
		FindAllStringSubmatch(constraintDefinition(t, db, constraint), -1) {
		found = append(found, match[1])
	}
	return found
}
