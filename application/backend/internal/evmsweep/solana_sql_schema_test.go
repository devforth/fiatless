package evmsweep

import (
	"fmt"
	"strings"
	"testing"

	"fiatless/internal/testutil"

	"gorm.io/gorm"
)

// The four addresses no sweep row may ever name, and the two shapes that are
// legal on the other two families. They are literals rather than derived values
// because they are protocol constants: the all-zero pubkey is what an
// uninitialised Solana Pubkey serialises to, and the incinerator is where funds
// go to be provably unrecoverable.
const (
	solanaSchemaTestPubkey     = "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v"
	solanaSchemaTestProgram    = "TokenkegQfeZyiNwAJbNbGKPFXCWuBvf9Ss623VQ5DA"
	solanaSchemaSystemProgram  = "11111111111111111111111111111111"
	solanaSchemaIncinerator    = "1nc1nerator11111111111111111111111111111111"
	solanaSchemaEVMAddress     = "0x52908400098527886e0f7030069857d2e4169ee7"
	solanaSchemaEVMBurn        = "0x0000000000000000000000000000000000000000"
	solanaSchemaTronAddress    = "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"
	solanaSchemaTronBurn       = "T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb"
	solanaSchemaTronShapedB58  = "aR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"
	solanaSchemaChecksummedEVM = "0x52908400098527886E0F7030069857D2E4169EE7"
	// A value that is a legal address on some family and is never one of the
	// values under test, so it can stand in for a sibling column.
	solanaSchemaOtherAddress = "0x00000000000000000000000000000000000000ff"
)

// addressUnionConstraint is one CHECK that speaks the multi-chain address union.
type addressUnionConstraint struct {
	Table      string `gorm:"column:table_name"`
	Constraint string `gorm:"column:constraint_name"`
	Definition string `gorm:"column:definition"`
	Columns    string `gorm:"column:columns"`
}

// TestEveryMultiChainAddressCheckAdmitsSolana is the coverage guard the first
// attempt at this lane failed.
//
// That attempt widened nineteen CHECKs and tested sixteen, and the three it
// missed were exactly the ones carrying an extra branch -- the
// `destination_address <> source_address` clause a regex widening eats. The fix
// is not a longer list. A list is the thing that goes stale.
//
// So the set under test is DISCOVERED, and it is discovered by the property that
// actually matters rather than by a name pattern: every CHECK anywhere in this
// schema that excludes the Tron burn address is a constraint that speaks the
// multi-chain address union, and no such constraint may admit Tron while
// refusing Solana. A migration that adds a twenty-first fails here on the day it
// lands, and a migration that quietly drops an arm from an existing one fails
// here too.
//
// Each constraint is EVALUATED, not string-matched. pg_get_constraintdef returns
// the live expression; running it over a one-row subquery asks the database the
// same question an INSERT would, for every value, without needing twenty tables
// of valid parent rows -- which is what made the shortcut of testing sixteen
// tempting in the first place.
func TestEveryMultiChainAddressCheckAdmitsSolana(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	constraints := multiChainAddressChecks(t, db)

	// Twenty is what migration 86 widened: nineteen under evm_sweep% plus
	// evm_account_nonce_states, which is the parent upsertPreparationNonceState
	// writes first on the signing path and the one a name-pattern search misses.
	if len(constraints) < 20 {
		t.Fatalf(
			"only %d multi-chain address CHECKs found; migration 86 widened 20, so "+
				"this test is no longer covering what it claims", len(constraints))
	}
	sawNonceStates := false
	for _, constraint := range constraints {
		if constraint.Table == "evm_account_nonce_states" {
			sawNonceStates = true
		}
	}
	if !sawNonceStates {
		t.Fatal(
			"evm_account_nonce_states carries no multi-chain address CHECK. That table " +
				"is written FIRST on the signing path, so a Solana sweep would die there " +
				"inside the transaction that had already resolved a signing key")
	}

	accepted := map[string]string{
		"a Solana pubkey":            solanaSchemaTestPubkey,
		"a Solana program address":   solanaSchemaTestProgram,
		"a canonical EVM address":    solanaSchemaEVMAddress,
		"a Tron base58check address": solanaSchemaTronAddress,
	}
	refused := map[string]string{
		"the EVM burn address":      solanaSchemaEVMBurn,
		"the Tron burn address":     solanaSchemaTronBurn,
		"the Solana system program": solanaSchemaSystemProgram,
		"the Solana incinerator":    solanaSchemaIncinerator,
		"a checksummed EVM address": solanaSchemaChecksummedEVM,
		"an empty address":          "",
		// 34 base58 characters without Tron's T prefix. The Tron arm is exactly 34
		// and the Solana arm starts at 35, so the two length bands do not overlap
		// and a malformed Tron address cannot enter through the Solana door. If
		// the Solana floor is ever relaxed to base58's mathematical minimum of 32,
		// this is the case that catches it.
		"a Tron-length base58 string": solanaSchemaTronShapedB58,
	}

	for _, constraint := range constraints {
		column := addressColumnOf(t, constraint)
		for name, address := range accepted {
			if !evaluateCheck(t, db, constraint, column, address, solanaSchemaOtherAddress) {
				t.Errorf("%s.%s refuses %s (%q)",
					constraint.Table, constraint.Constraint, name, address)
			}
		}
		for name, address := range refused {
			if evaluateCheck(t, db, constraint, column, address, solanaSchemaOtherAddress) {
				t.Errorf("%s.%s admits %s (%q)",
					constraint.Table, constraint.Constraint, name, address)
			}
		}
	}
}

// TestSelfTransferBranchSurvivedTheSolanaWidening covers the exact clause the
// first attempt's schema test dropped.
//
// Three of these constraints carry `destination_address <> source_address`
// alongside the shapes, in ONE expression -- which is why a regex widening eats
// it and why nothing else notices. Losing it lets a sweep plan a transfer from
// an address to itself: the fee is spent and nothing moves.
//
// The subtest is separate because it needs the two columns to hold the SAME
// value, which is the one input the coverage test above deliberately never
// produces.
func TestSelfTransferBranchSurvivedTheSolanaWidening(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	checked := 0
	for _, constraint := range multiChainAddressChecks(t, db) {
		if !strings.Contains(constraint.Definition, "<> source_address") {
			continue
		}
		checked++
		column := addressColumnOf(t, constraint)
		if column == "source_address" {
			t.Fatalf("%s.%s compares source_address against itself",
				constraint.Table, constraint.Constraint)
		}
		// A perfectly good Solana address on both sides. The shapes pass; only
		// the self-transfer clause can refuse it.
		if evaluateCheck(
			t, db, constraint, column, solanaSchemaTestPubkey, solanaSchemaTestPubkey,
		) {
			t.Errorf("%s.%s admits a Solana transfer from an address to itself; the "+
				"`%s <> source_address` clause was eaten by the widening",
				constraint.Table, constraint.Constraint, column)
		}
		// And it still admits a real pair, so the clause did not become a blanket
		// refusal.
		if !evaluateCheck(
			t, db, constraint, column, solanaSchemaTestPubkey, solanaSchemaTestProgram,
		) {
			t.Errorf("%s.%s refuses two DIFFERENT Solana addresses",
				constraint.Table, constraint.Constraint)
		}
	}
	if checked != 3 {
		t.Fatalf("found %d self-transfer clauses, want 3 (leg executions, "+
			"transaction links, canonical reorg cases); a missing one is a lost guard",
			checked)
	}
}

// multiChainAddressChecks discovers every CHECK in the schema that speaks the
// multi-chain address union, and asserts each one carries the Solana arm.
//
// Keying on the Tron burn address rather than on a table-name pattern is what
// makes this complete: `evm_account_nonce_states` does not start with
// `evm_sweep`, and it is the one whose omission would have made every Solana
// signature fail.
func multiChainAddressChecks(t *testing.T, db *gorm.DB) []addressUnionConstraint {
	t.Helper()
	var rows []addressUnionConstraint
	if err := db.Raw(`
		SELECT relation.relname AS table_name,
		       constraint_row.conname AS constraint_name,
		       pg_get_constraintdef(constraint_row.oid) AS definition,
		       (
		           SELECT string_agg(attribute.attname, ',' ORDER BY attribute.attname)
		             FROM unnest(constraint_row.conkey) AS key(attnum)
		             JOIN pg_attribute AS attribute
		               ON attribute.attrelid = constraint_row.conrelid
		              AND attribute.attnum = key.attnum
		       ) AS columns
		  FROM pg_constraint AS constraint_row
		  JOIN pg_class AS relation ON relation.oid = constraint_row.conrelid
		  JOIN pg_namespace AS schema_row ON schema_row.oid = relation.relnamespace
		 WHERE schema_row.nspname = 'public'
		   AND constraint_row.contype = 'c'
		   AND pg_get_constraintdef(constraint_row.oid)
		       LIKE '%T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb%'
		 ORDER BY relation.relname, constraint_row.conname
	`).Scan(&rows).Error; err != nil {
		t.Fatalf("discover the multi-chain address CHECKs: %v", err)
	}
	if len(rows) == 0 {
		t.Fatal("no CHECK excludes the Tron burn address; this test would pass vacuously")
	}
	for _, row := range rows {
		if !strings.Contains(row.Definition, "[1-9A-HJ-NP-Za-km-z]{35,44}") {
			t.Errorf("%s.%s admits Tron but not Solana: %s",
				row.Table, row.Constraint, row.Definition)
		}
	}
	return rows
}

// addressColumnOf reads the constrained column out of the DEFINITION, the same
// way migration 86 does.
//
// Not out of the constraint NAME: one of these names is truncated at Postgres's
// 63-character identifier limit
// (ck_evm_sweep_erc20_balance_observations_token_contract_address_), and
// reconstructing a column from a truncated identifier silently yields the wrong
// column -- and a test that then evaluated a different column would pass while
// proving nothing.
func addressColumnOf(t *testing.T, constraint addressUnionConstraint) string {
	t.Helper()
	const marker = " ~ '^0x[0-9a-f]{40}$'"
	index := strings.Index(constraint.Definition, marker)
	if index < 0 {
		t.Fatalf("%s.%s carries no EVM shape clause to read a column from: %s",
			constraint.Table, constraint.Constraint, constraint.Definition)
	}
	prefix := constraint.Definition[:index]
	start := strings.LastIndexAny(prefix, "( ") + 1
	column := prefix[start:]
	if column == "" {
		t.Fatalf("%s.%s: could not read the address column from %q",
			constraint.Table, constraint.Constraint, constraint.Definition)
	}
	return column
}

// evaluateCheck asks the database whether the live constraint expression is true
// for one candidate value.
//
// The expression is run over a one-row subquery that supplies every column the
// constraint references: the column under test gets `value`, and any sibling
// column -- in practice only `source_address` -- gets `sibling`. That is what
// lets a constraint carrying two columns be evaluated at all, and it is the
// difference between covering sixteen of nineteen and covering all of them.
//
// A NULL result is reported as accepted, deliberately: a CHECK admits NULL, and
// a test that silently read NULL as "refused" would report a pass for a
// constraint whose column name it had got wrong.
func evaluateCheck(
	t *testing.T,
	db *gorm.DB,
	constraint addressUnionConstraint,
	column, value, sibling string,
) bool {
	t.Helper()
	expression := strings.TrimSpace(strings.TrimPrefix(constraint.Definition, "CHECK "))

	assignments := []string{fmt.Sprintf("?::text AS %s", column)}
	arguments := []any{value}
	for _, referenced := range strings.Split(constraint.Columns, ",") {
		referenced = strings.TrimSpace(referenced)
		if referenced == "" || referenced == column {
			continue
		}
		assignments = append(assignments, fmt.Sprintf("?::text AS %s", referenced))
		arguments = append(arguments, sibling)
	}

	query := fmt.Sprintf(
		"SELECT %s AS verdict FROM (SELECT %s) AS candidate",
		expression, strings.Join(assignments, ", "))
	var verdict *bool
	if err := db.Raw(query, arguments...).Scan(&verdict).Error; err != nil {
		t.Fatalf("evaluate %s.%s for %q: %v\n%s",
			constraint.Table, constraint.Constraint, value, err, query)
	}
	return verdict == nil || *verdict
}
