package evmsweep

import (
	"fmt"
	"strings"
	"testing"

	"fiatless/internal/testutil"

	"gorm.io/gorm"
)

// Literals on purpose: these are protocol constants (the all-zero pubkey, the incinerator).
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
	// Legal on some family and never under test, so it can fill a sibling column.
	solanaSchemaOtherAddress = "0x00000000000000000000000000000000000000ff"
)

type addressUnionConstraint struct {
	Table      string `gorm:"column:table_name"`
	Constraint string `gorm:"column:constraint_name"`
	Definition string `gorm:"column:definition"`
	Columns    string `gorm:"column:columns"`
}

// The CHECKs are discovered, not listed, and each is evaluated rather than string-matched.
func TestEveryMultiChainAddressCheckAdmitsSolana(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	constraints := multiChainAddressChecks(t, db)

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
		// Tron is exactly 34 characters and Solana starts at 35; a Solana floor of 32 would admit this.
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

// Losing `destination_address <> source_address` lets a sweep pay a fee to move nothing.
func TestSelfTransferBranchSurvivedTheSolanaWidening(t *testing.T) {
	t.Parallel()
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
		// Valid on both sides, so only the self-transfer clause can refuse it.
		if evaluateCheck(
			t, db, constraint, column, solanaSchemaTestPubkey, solanaSchemaTestPubkey,
		) {
			t.Errorf("%s.%s admits a Solana transfer from an address to itself; the "+
				"`%s <> source_address` clause was eaten by the widening",
				constraint.Table, constraint.Constraint, column)
		}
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

// Keyed on the Tron burn address, not a table-name pattern, which would miss evm_account_nonce_states.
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
	return rows
}

// Read from the definition, not the name: Postgres truncates identifiers at 63 characters.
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

// evaluateCheck runs the live expression over a one-row subquery; a sibling column gets `sibling`.
// NULL counts as accepted, as it does for a CHECK.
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
