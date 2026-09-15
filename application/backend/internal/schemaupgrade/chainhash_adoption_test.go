package schemaupgrade

import (
	"regexp"
	"sort"
	"strings"
	"testing"

	"fiatless/internal/testutil"
	"fiatless/pkg/chainhash"

	"gorm.io/gorm"
)

// chainhashAdoption is how far pkg/chainhash has actually been adopted, family
// by family, and it is the list a reviewer maintains.
//
// The package declares a native spelling for all five families. Version 18
// delivered Tron's, and the direction is right: a stored hash an operator can
// paste into Tronscan costs nothing at every other boundary. But the other
// three families never converted, and for a while a migration header said they
// had ("pkg/chainhash is now that writer for every family"). Believing it broke
// the Solana sweep lane inside one editing session: a hash validator rewritten
// as a loop over chainhash.Protocols started refusing the 0x-hex signature
// Solana actually stores.
//
// `stored` is what the database enforces today. Where it differs from
// chainhash.TransactionPattern, the family has not converted, and converting it
// means: change the entry in pkg/chainhash, change this table, change that
// family's CHECK, and purge-and-rescan the rows whose event and observation
// keys embed the old spelling -- the recipe version 18 followed.
var chainhashAdoption = []struct {
	protocol chainhash.Protocol
	// The table and constraint that name exactly this family, which is where
	// version 18 decided a strict per-family regex belongs.
	table, constraint string
	// The regex the database enforces, as a literal. Equal to
	// chainhash.TransactionPattern(protocol) exactly when the family has
	// converted.
	stored string
	// Why it has not converted, for the three that have not. Empty when the
	// family is converted and `stored` therefore matches the package.
	why string
}{
	{
		protocol:   chainhash.Tron,
		table:      "tron_sweep_transaction_intents",
		constraint: "tron_sweep_transaction_intents_transaction_hash_check",
		stored:     `^[0-9a-f]{64}$`,
	},
	{
		protocol:   chainhash.Solana,
		table:      "solana_sweep_transaction_intents",
		constraint: "solana_sweep_transaction_intents_transaction_hash_check",
		stored:     `^0x[0-9a-f]{128}$`,
		why: "internal/solanaoutbound/sweep_builder.go emits \"0x\" + hex(signature); " +
			"chainhash declares base58, which is what a Solana RPC returns",
	},
	{
		protocol:   chainhash.XRPL,
		table:      "xrpl_sweep_transaction_intents",
		constraint: "xrpl_sweep_transaction_intents_transaction_hash_check",
		stored:     `^0x[0-9a-f]{64}$`,
		why: "internal/xrploutbound/node.go NormalizeHash emits \"0x\" + lowercase; " +
			"chainhash declares bare uppercase, which is what rippled returns",
	},
	{
		protocol:   chainhash.Bitcoin,
		table:      "bitcoin_transaction_intents",
		constraint: "bitcoin_transaction_intents_txid_check",
		stored:     `^0x[0-9a-f]{64}$`,
		why: "internal/historybackfill/bitcoin/adapter.go bareHash() says outright that " +
			"\"the canonical scanner stores 0x-prefixed hashes on every chain\"",
	},
	// EVM has no per-family intent table -- evm_sweep_signed_transaction_intents
	// IS the EVM one, by name and history -- so its anchor is the EVM arm of
	// that shared table's CHECK, which version 20 wrote. It is asserted
	// separately below because the constraint text carries the other families'
	// fallback as well.
}

// TestChainhashAdoptionIsExactlyWhatTheSchemaEnforces.
//
// Two directions, and the second is the one that matters. Forwards: a family
// listed as converted must have a CHECK that agrees with pkg/chainhash, so the
// two cannot drift apart silently. Backwards: a family listed as NOT converted
// must still disagree -- because the day somebody converts one, this test fails
// and tells them to move it, which is the only way a half-finished conversion
// stops being invisible.
func TestChainhashAdoptionIsExactlyWhatTheSchemaEnforces(t *testing.T) {
	t.Cleanup(startPostgres(t))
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
	if got, want := strings.Join(converted, ","), "tron"; got != want {
		t.Errorf("converted families = %q, want %q -- if a family just converted, "+
			"move it and update this expectation; if one regressed, that is a bug",
			got, want)
	}
	if got, want := strings.Join(pending, ","), "bitcoin,solana,xrpl"; got != want {
		t.Errorf("unconverted families = %q, want %q", got, want)
	}

	// EVM's anchor is the arm version 20 wrote on the shared intent table. It
	// must be chainhash's EVM pattern, because that arm is the only format
	// guard the EVM sweep has.
	declared, ok := chainhash.TransactionPattern(chainhash.EVM)
	if !ok {
		t.Fatal("pkg/chainhash no longer declares an EVM pattern")
	}
	evmArm := constraintRegexes(t, db, "evm_sweep_signed_transaction_intents_tx_hash_check")
	if !contains(evmArm, declared) {
		t.Errorf("the shared intent CHECK enforces %v, which does not include chainhash's "+
			"EVM pattern %q -- the EVM sweep's only format guard drifted", evmArm, declared)
	}
}

// constraintRegexes returns every regex literal a CHECK compares against, read
// from the live catalog rather than from the migration text that was supposed to
// produce it.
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
