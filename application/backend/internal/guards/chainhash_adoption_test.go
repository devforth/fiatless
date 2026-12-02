package guards

import (
	"regexp"
	"testing"

	"fiatless/internal/testutil"
	"fiatless/pkg/chainhash"

	"gorm.io/gorm"
)

// The CHECKs that pin one family's hash spelling, each to pkg/chainhash's pattern for it: every family stores that
// spelling. Tron, Solana and XRPL send through signed_transaction_intents, which checks no spelling of theirs since the
// old sweep engine's intent tables left (migration 184); EVM's is the shared intent guard's, read below.
var chainhashPins = []struct {
	protocol   chainhash.Protocol
	constraint string
}{
	{chainhash.Bitcoin, "bitcoin_transaction_intents_txid_check"},
	{chainhash.Bitcoin, "bitcoin_sweep_intents_txid_check"},
	{chainhash.Bitcoin, "bitcoin_sweep_transaction_links_tx_hash_check"},
	{chainhash.Bitcoin, "ck_bitcoin_utxos_txid"},
	{chainhash.Bitcoin, "ck_bitcoin_utxos_spent_txid"},
}

func TestChainhashAdoptionIsExactlyWhatTheSchemaEnforces(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	for _, pin := range chainhashPins {
		declared, ok := chainhash.TransactionPattern(pin.protocol)
		if !ok {
			t.Fatalf("pkg/chainhash no longer declares a pattern for %s", pin.protocol)
		}
		if enforced := constraintRegexes(t, db, pin.constraint); len(enforced) != 1 || enforced[0] != declared {
			t.Errorf("%s enforces %v, want chainhash's %s spelling %q alone", pin.constraint, enforced, pin.protocol,
				declared)
		}
	}

	declared, ok := chainhash.TransactionPattern(chainhash.EVM)
	if !ok {
		t.Fatal("pkg/chainhash no longer declares an EVM pattern")
	}
	var guard string
	if err := db.Raw(`SELECT prosrc FROM pg_proc WHERE proname = 'validate_signed_transaction_intent'`).
		Scan(&guard).Error; err != nil || guard == "" {
		t.Fatalf("read validate_signed_transaction_intent: %q, %v", guard, err)
	}
	var evmArm []string
	for _, match := range regexp.MustCompile(`'(\^[^']*\$)'`).FindAllStringSubmatch(guard, -1) {
		evmArm = append(evmArm, match[1])
	}
	if !contains(evmArm, declared) {
		t.Errorf("the shared intent guard enforces %v, which does not include chainhash's "+
			"EVM pattern %q -- the EVM payout's and sweep's only format guard drifted", evmArm, declared)
	}
}

func constraintRegexes(t *testing.T, db *gorm.DB, constraint string) []string {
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
	var found []string
	for _, match := range regexp.MustCompile(`'(\^[^']*\$)'`).FindAllStringSubmatch(definition, -1) {
		found = append(found, match[1])
	}
	return found
}

func contains(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
