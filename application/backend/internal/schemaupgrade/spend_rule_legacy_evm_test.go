package schemaupgrade

import (
	"strconv"
	"strings"
	"testing"

	"fiatless/internal/testutil"

	"github.com/google/uuid"
)

const spendRuleLegacyEVMSlug = "_the_shared_spend_rule_names_the_legacy_evm_networks"

// prove-reversible cannot see this: its up-one re-applies the named arm before the dump.
func TestTheSpendRuleRollbackSpellsTheLegacyEVMNetworksAgain(t *testing.T) {
	requireTheRollbackRestores(t, spendRuleLegacyEVMSlug, "canonical_checkpoint_admits_spend")
	down := migrationText(t, migrationBySlug(t, spendRuleLegacyEVMSlug, "down"))
	if !strings.Contains(down, "\nDROP FUNCTION public.evm_network_predates_identities(uuid);\n") {
		t.Error("the rollback leaves the legacy EVM arm's function behind")
	}
}

// The arm moved, not changed: an EVM network that predates runtime identities still waits for a healthy lane, and a
// network with neither an identity, a typed lane nor an EVM chain code is not gated.
func TestTheSpendRuleGatesALegacyEVMNetworkByName(t *testing.T) {
	t.Cleanup(startPostgres(t))
	db := testutil.NewPostgresDB(t)
	network := func(code string) uuid.UUID {
		coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
		mustExec(t, db, `INSERT INTO coins (id, code, name, symbol, is_active) VALUES (?, ?, 'Rule Coin', 'RC', true)`,
			coinID, "rc-"+blockchainID.String()[:8])
		mustExec(t, db, `INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
			VALUES (?, ?, 'Rule Chain', 'RC', ?, true)`, chainID, code, coinID)
		mustExec(t, db, `INSERT INTO blockchains (id, chain_id, name, symbol, network)
			VALUES (?, ?, 'Rule network', 'RC', 'testnet')`, blockchainID, chainID)
		return blockchainID
	}
	legacy := network("evm-" + strconv.Itoa(1_000_000+int(uuid.New().ID()%1_000_000)))
	other := network("rule-" + uuid.NewString()[:8])
	var legacyNamed, legacyAdmitted, otherNamed, otherAdmitted bool
	if err := db.Raw(`SELECT public.evm_network_predates_identities(?), public.canonical_checkpoint_admits_spend(?, 1),
		public.evm_network_predates_identities(?), public.canonical_checkpoint_admits_spend(?, 1)`,
		legacy, legacy, other, other).Row().Scan(&legacyNamed, &legacyAdmitted, &otherNamed, &otherAdmitted); err != nil {
		t.Fatal(err)
	}
	if !legacyNamed || legacyAdmitted || otherNamed || !otherAdmitted {
		t.Fatalf("legacy EVM named %t admitted %t; other named %t admitted %t: want the EVM one gated, the other not",
			legacyNamed, legacyAdmitted, otherNamed, otherAdmitted)
	}
}
