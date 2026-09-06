package schemaupgrade

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"fiatless/internal/testutil"
)

// yahooSeedCodes are the coins that carried a yahoo_symbol when version 16
// dropped the column, copied from internal/constants/coins.go in the commit
// that deleted the field. Every one of the eight values was upper(code)-USD,
// which is the rule asserted below rather than eight transcribed strings.
//
// The list is deliberately frozen. Version 16's down restores the registry
// version 16 removed, not whatever constants.Coins holds later: a coin added
// after this version never had a ticker, and demanding one here would make this
// test wrong the first time the registry grows.
var yahooSeedCodes = []string{"bnb", "btc", "eth", "sol", "trx", "usdc", "usdt", "xrp"}

// TestVersionSixteensDownRestoresBothYahooColumnsWithTheirValues.
//
// prove-reversible.sh cannot see this, for the same reason it cannot see the
// view body version 15's down restores: its phase 4 runs `down 1` then `up 1`,
// and `up 1` is version 16, which drops both columns again before the dump it
// diffs is taken. All the script proves is that the down executes and that the
// re-applied up produces the phase-1 schema.
//
// The values are invisible to a live test as well, and not by omission: the
// emptiness fence the head's down carries refuses any rollback that finds rows,
// so a permitted rollback always runs the re-seed against an empty coins table.
// The re-seed is still what makes the rollback honest -- a column restored NULL
// is the right shape saying nothing -- and this file is now the only place
// those values exist. So it is checked as text, like version 15's view.
func TestVersionSixteensDownRestoresBothYahooColumnsWithTheirValues(t *testing.T) {
	const (
		baseline = "1_networks_assets_projects_wallets.up.sql"
		up       = "16_assets_drop_the_unread_yahoo_ticker.up.sql"
		down     = "16_assets_drop_the_unread_yahoo_ticker.down.sql"
	)
	upBody, downBody := migrationText(t, up), migrationText(t, down)

	// A down that "restores" a column its up never removed proves nothing, so
	// the pair is asserted together.
	for _, table := range []string{"coins", "tokens"} {
		dropped := regexp.MustCompile(
			`ALTER TABLE\s+public\.` + table + `\s+DROP COLUMN\s+yahoo_symbol\s*;`)
		if !dropped.MatchString(upBody) {
			t.Errorf("%s does not drop public.%s.yahoo_symbol; the down below restores "+
				"a column nothing removed", up, table)
		}

		// The declaration has to match version 1's, not merely exist: a column
		// restored as text or NOT NULL is a different column wearing the name.
		want := columnDeclaration(t, baseline, table, "yahoo_symbol")
		added := regexp.MustCompile(
			`ALTER TABLE\s+public\.` + table + `\s+ADD COLUMN\s+yahoo_symbol\s+([^;]+);`)
		match := added.FindStringSubmatch(downBody)
		if match == nil {
			t.Fatalf("%s does not add public.%s.yahoo_symbol back; version 1 declared it "+
				"as %q and the rollback has to reinstate it", down, table, want)
		}
		if got := collapseSpace(match[1]); got != want {
			t.Errorf("%s restores public.%s.yahoo_symbol as %q, but version 1 declared %q",
				down, table, got, want)
		}
	}

	// The coins re-seed, read back out of the VALUES list.
	seedRow := regexp.MustCompile(`\('([a-z0-9]+)',\s*'([^']+)'\)`)
	restored := make(map[string]string)
	for _, row := range seedRow.FindAllStringSubmatch(downBody, -1) {
		if previous, seen := restored[row[1]]; seen {
			t.Errorf("%s seeds %q twice (%q and %q)", down, row[1], previous, row[2])
		}
		restored[row[1]] = row[2]
	}
	codes := make([]string, 0, len(restored))
	for code := range restored {
		codes = append(codes, code)
	}
	sort.Strings(codes)
	if strings.Join(codes, ",") != strings.Join(yahooSeedCodes, ",") {
		t.Fatalf("%s re-seeds coins %v, want %v: a rollback that restores the column "+
			"and not its values leaves every coin NULL, which is not the registry "+
			"version 16 removed", down, codes, yahooSeedCodes)
	}
	for _, code := range yahooSeedCodes {
		if want := strings.ToUpper(code) + "-USD"; restored[code] != want {
			t.Errorf("%s restores coins.yahoo_symbol = %q for %q, want %q",
				down, restored[code], code, want)
		}
	}

	// Tokens held a denormalised copy of their coin's ticker, written by the
	// console hook and by the seeder. Restoring them from the coin is that same
	// rule; a token re-seeded any other way can come back holding a ticker its
	// coin does not have, and one not re-seeded at all comes back NULL.
	tokenSeed := regexp.MustCompile(`(?is)UPDATE\s+public\.tokens\s+AS\s+t\s+` +
		`SET\s+yahoo_symbol\s*=\s*c\.yahoo_symbol\s+` +
		`FROM\s+public\.coins\s+AS\s+c\s+WHERE\s+c\.id\s*=\s*t\.coin_id\s*;`)
	if !tokenSeed.MatchString(downBody) {
		t.Errorf("%s does not re-seed tokens.yahoo_symbol from its coin; every token "+
			"carried a denormalised copy, and a rollback that restores the column "+
			"without it brings the tokens back NULL", down)
	}
}

// migrationText is one migration file's body.
func migrationText(t *testing.T, name string) string {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(testutil.MigrationsDir(t), name))
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	return string(body)
}

// columnDeclaration is one column's type text as a migration's CREATE TABLE
// declares it, with the trailing comma and surrounding whitespace removed:
// "character varying(50)", "boolean DEFAULT true NOT NULL".
func columnDeclaration(t *testing.T, migration, table, column string) string {
	t.Helper()
	body := migrationText(t, migration)
	open := strings.Index(body, "CREATE TABLE public."+table+" (")
	if open < 0 {
		t.Fatalf("%s does not create public.%s", migration, table)
	}
	close := strings.Index(body[open:], "\n);")
	if close < 0 {
		t.Fatalf("%s: public.%s has no closing paren", migration, table)
	}
	for _, line := range strings.Split(body[open:open+close], "\n") {
		line = strings.TrimSpace(line)
		rest, found := strings.CutPrefix(line, column+" ")
		if !found {
			continue
		}
		return collapseSpace(strings.TrimSuffix(strings.TrimSpace(rest), ","))
	}
	t.Fatalf("%s: public.%s has no column %s", migration, table, column)
	return ""
}

var runsOfSpace = regexp.MustCompile(`\s+`)

func collapseSpace(s string) string {
	return runsOfSpace.ReplaceAllString(strings.TrimSpace(s), " ")
}
