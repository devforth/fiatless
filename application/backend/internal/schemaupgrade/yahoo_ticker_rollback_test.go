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

// Frozen: the coins that had a ticker when version 16 dropped it; later coins never had one.
var yahooSeedCodes = []string{"bnb", "btc", "eth", "sol", "trx", "usdc", "usdt", "xrp"}

// Checked as text: prove-reversible re-applies the up before diffing, and the fence hides the values.
func TestVersionSixteensDownRestoresBothYahooColumnsWithTheirValues(t *testing.T) {
	const (
		baseline = "1_networks_assets_projects_wallets.up.sql"
		up       = "16_assets_drop_the_unread_yahoo_ticker.up.sql"
		down     = "16_assets_drop_the_unread_yahoo_ticker.down.sql"
	)
	upBody, downBody := migrationText(t, up), migrationText(t, down)

	for _, table := range []string{"coins", "tokens"} {
		dropped := regexp.MustCompile(
			`ALTER TABLE\s+public\.` + table + `\s+DROP COLUMN\s+yahoo_symbol\s*;`)
		if !dropped.MatchString(upBody) {
			t.Errorf("%s does not drop public.%s.yahoo_symbol; the down below restores "+
				"a column nothing removed", up, table)
		}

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

	tokenSeed := regexp.MustCompile(`(?is)UPDATE\s+public\.tokens\s+AS\s+t\s+` +
		`SET\s+yahoo_symbol\s*=\s*c\.yahoo_symbol\s+` +
		`FROM\s+public\.coins\s+AS\s+c\s+WHERE\s+c\.id\s*=\s*t\.coin_id\s*;`)
	if !tokenSeed.MatchString(downBody) {
		t.Errorf("%s does not re-seed tokens.yahoo_symbol from its coin; every token "+
			"carried a denormalised copy, and a rollback that restores the column "+
			"without it brings the tokens back NULL", down)
	}
}

func migrationText(t *testing.T, name string) string {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(testutil.MigrationsDir(t), name))
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	return string(body)
}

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
