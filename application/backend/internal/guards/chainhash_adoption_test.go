package guards

import (
	"regexp"
	"sort"
	"strings"
	"testing"

	"fiatless/internal/testutil"
	"fiatless/pkg/chainhash"

	"gorm.io/gorm"
)

// Which families store pkg/chainhash's spelling. Converting one means changing pkg/chainhash, this
// table and the family's CHECK, then purging and rescanning rows whose keys embed the old spelling. Tron, Solana and
// XRPL send through signed_transaction_intents, which checks no spelling of theirs since the old sweep engine's intent
// tables left (migration 184).
var chainhashAdoption = []struct {
	protocol          chainhash.Protocol
	table, constraint string
	stored            string
	why               string
}{
	{
		protocol:   chainhash.Bitcoin,
		table:      "bitcoin_transaction_intents",
		constraint: "bitcoin_transaction_intents_txid_check",
		stored:     `^0x[0-9a-f]{64}$`,
		why: "internal/historybackfill/bitcoin/adapter.go bareHash() says outright that " +
			"\"the canonical scanner stores 0x-prefixed hashes on every chain\"",
	},
	// EVM is checked below: its CHECK on the shared intent table also carries other families' arms.
}

// Both ways: a converted family must match pkg/chainhash, and an unconverted one must still differ.
func TestChainhashAdoptionIsExactlyWhatTheSchemaEnforces(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	var converted, pending []string
	for _, family := range chainhashAdoption {
		declared, ok := chainhash.TransactionPattern(family.protocol)
		if !ok {
			t.Fatalf("pkg/chainhash no longer declares a pattern for %s", family.protocol)
		}

		enforced := constraintRegexes(t, db, family.constraint)
		if len(enforced) == 0 {
			t.Fatalf("%s.%s enforces no regex at all", family.table, family.constraint)
		}
		if !contains(enforced, family.stored) {
			t.Fatalf("%s enforces %v, but this table says it stores %q; "+
				"the schema moved and this list did not",
				family.constraint, enforced, family.stored)
		}

		if family.stored == declared {
			converted = append(converted, string(family.protocol))
			if family.why != "" {
				t.Errorf("%s is converted -- %s enforces chainhash's own pattern %q -- "+
					"but this list still explains why it is not: %q",
					family.protocol, family.constraint, declared, family.why)
			}
			continue
		}
		pending = append(pending, string(family.protocol))
		if family.why == "" {
			t.Errorf("%s stores %q where chainhash declares %q and no reason is recorded",
				family.protocol, family.stored, declared)
		}
	}

	sort.Strings(converted)
	sort.Strings(pending)
	if got, want := strings.Join(converted, ","), ""; got != want {
		t.Errorf("converted families = %q, want %q -- if a family just converted, "+
			"move it and update this expectation; if one regressed, that is a bug",
			got, want)
	}
	if got, want := strings.Join(pending, ","), "bitcoin"; got != want {
		t.Errorf("unconverted families = %q, want %q", got, want)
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
