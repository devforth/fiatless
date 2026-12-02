package schemaupgrade

import (
	"regexp"
	"strings"
	"testing"
)

const allAssetsSlug = "_a_customer_address_may_accept_every_asset_its_network_takes."

// The text's last CREATE VIEW of the name, through its closing semicolon.
func viewDefinition(text, name string) string {
	locations := regexp.MustCompile(`(?m)^CREATE (OR REPLACE )?VIEW public\.`+name+` AS\n`).FindAllStringIndex(text, -1)
	if len(locations) == 0 {
		return ""
	}
	body := text[locations[len(locations)-1][0]:]
	end := strings.Index(body, ";\n")
	if end < 0 {
		return ""
	}
	return strings.Replace(body[:end+1], "CREATE VIEW", "CREATE OR REPLACE VIEW", 1)
}

// prove-reversible cannot see this: its up-one re-applies the version before the dump.
func TestTheAllAssetsRollbackRestoresEachPriorDefinition(t *testing.T) {
	up, version := migrationFileBySlug(t, allAssetsSlug, "up")
	down, _ := migrationFileBySlug(t, allAssetsSlug, "down")
	upText, downText := migrationText(t, up), migrationText(t, down)
	for name, find := range map[string]func(string) string{
		"protect_deposit_wallet_identity": func(text string) string {
			return functionDefinition(t, text, "protect_deposit_wallet_identity")
		},
		"name_requested_effect_at_insert": func(text string) string {
			return functionDefinition(t, text, "name_requested_effect_at_insert")
		},
		"customer_payments": func(text string) string { return viewDefinition(text, "customer_payments") },
	} {
		before := priorDefinition(t, version, find)
		if before == "" || find(upText) == before || find(downText) != before {
			t.Errorf("the rollback does not restore public.%s as it was before version %d", name, version)
		}
	}
	for _, drop := range []string{"DROP VIEW public.deposit_wallet_accepted_assets;",
		"DROP INDEX public.idx_deposit_wallets_all_assets;",
		"ALTER TABLE public.deposit_wallets DROP COLUMN accepts_all_assets;"} {
		if !strings.Contains(downText, drop) {
			t.Errorf("the rollback leaves out %q", drop)
		}
	}
}
