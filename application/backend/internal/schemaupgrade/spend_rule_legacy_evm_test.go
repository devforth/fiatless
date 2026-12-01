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

// A payout spends only on a network one healthy lane scans: whatever its chain code says, one nothing scans is
// refused, and so is one with two lanes.
func TestTheSpendRuleRefusesANetworkNothingScans(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	network := func(code string) uuid.UUID {
		coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
		mustExec(t, db, `INSERT INTO coins (id, code, name, symbol) VALUES (?, ?, 'Rule Coin', 'RC')`,
			coinID, "rc-"+blockchainID.String()[:8])
		mustExec(t, db, `INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
			VALUES (?, ?, 'Rule Chain', 'RC', ?, true)`, chainID, code, coinID)
		mustExec(t, db, `INSERT INTO blockchains (id, chain_id, name, symbol, network)
			VALUES (?, ?, 'Rule network', 'RC', 'testnet')`, blockchainID, chainID)
		mustExec(t, db, `INSERT INTO asset_allowlist_revisions (blockchain_id, revision, manifest, asset_count,
			content_hash, created_by, activated_at) VALUES (?, 1, '[]', 0, ?, 'spend-rule-test', now())`,
			blockchainID, "sha256:rule-"+blockchainID.String())
		return blockchainID
	}
	lane := func(blockchainID uuid.UUID, stream string) {
		blockID, hash := uuid.New(), "0x"+strings.Repeat("1", 64)
		mustExec(t, db, `INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, status, finality)
			VALUES (?, ?, 100, ?, 'canonical', 'confirmed')
			ON CONFLICT DO NOTHING`, blockID, blockchainID, hash)
		mustExec(t, db, `
			INSERT INTO chain_sync_checkpoints (
				id, blockchain_id, stream, next_position, last_block_id, last_block_hash, allowlist_revision,
				version, observed_position, observed_hash, node_heads_observed_at, last_successful_scan_at,
				scanner_stale, scanner_lag
			) SELECT ?, ?, ?, 101, block.id, block.block_hash, 1, 1, 100, block.block_hash, clock_timestamp(),
			         clock_timestamp(), false, 0
			    FROM chain_blocks AS block WHERE block.blockchain_id = ? AND block.position = 100`,
			uuid.New(), blockchainID, stream, blockchainID)
	}
	scanned, twice := network("rule-"+uuid.NewString()[:8]), network("rule-"+uuid.NewString()[:8])
	lane(scanned, "live:evm:canonical:v1")
	lane(twice, "live:evm:canonical:v1")
	lane(twice, "live:tron:canonical:v1")
	for _, tc := range []struct {
		name    string
		network uuid.UUID
		admits  bool
	}{
		{"an EVM chain code nothing scans", network("evm-" + strconv.Itoa(1_000_000+int(uuid.New().ID()%1_000_000))), false},
		{"another chain code nothing scans", network("rule-" + uuid.NewString()[:8]), false},
		{"one healthy lane", scanned, true},
		{"two lanes", twice, false},
	} {
		var admits bool
		if err := db.Raw(`SELECT public.canonical_checkpoint_admits_spend(?, 1)`, tc.network).Row().
			Scan(&admits); err != nil {
			t.Fatal(err)
		}
		if admits != tc.admits {
			t.Errorf("%s: the spend rule admits %t, want %t", tc.name, admits, tc.admits)
		}
	}
}

// An account nonce is kept for an EVM network, named by the network's runtime identity: never by a chain code, and
// never for a network without one.
func TestAnAccountNonceStateNeedsAnEVMIdentity(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	network := func(code, namespace string) uuid.UUID {
		coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
		mustExec(t, db, `INSERT INTO coins (id, code, name, symbol) VALUES (?, ?, 'Nonce Coin', 'NC')`,
			coinID, "nc-"+blockchainID.String()[:8])
		mustExec(t, db, `INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
			VALUES (?, ?, 'Nonce Chain', 'NC', ?, true)`, chainID, code, coinID)
		mustExec(t, db, `INSERT INTO blockchains (id, chain_id, name, symbol, network)
			VALUES (?, ?, 'Nonce network', 'NC', 'testnet')`, blockchainID, chainID)
		if namespace != "" {
			mustExec(t, db, `INSERT INTO chain_runtime_identities (blockchain_id, namespace, reference, activated_at,
				created_by, change_reason, created_at) VALUES (?, ?, ?, now(), 'nonce-rule-test', 'fixture', now())`,
				blockchainID, namespace, blockchainID.String()[:8])
		}
		return blockchainID
	}
	nonce := func(blockchainID uuid.UUID) error {
		return db.Exec(`INSERT INTO evm_account_nonce_states (id, blockchain_id, address, next_nonce)
			VALUES (?, ?, '0x52908400098527886e0f7030069857d2e4169ee7', 0)`,
			uuid.New(), blockchainID).Error
	}
	suffix := func() string { return uuid.NewString()[:8] }
	// The account-chain nonce ceremony left with the old sweep engine: only an EVM network keeps a nonce cursor.
	for _, refused := range []struct{ what, code, namespace string }{
		{"an EVM chain code without an identity", "evm-" + strconv.Itoa(1_000_000+int(uuid.New().ID()%1_000_000)), ""},
		{"a Bitcoin identity", "nonce-" + suffix(), "bip122"},
		{"a Tron identity", "nonce-" + suffix(), "tron"},
		{"a Solana identity", "nonce-" + suffix(), "solana"},
		{"an XRPL identity", "nonce-" + suffix(), "xrpl"},
	} {
		testutil.RequireRefusal(t, nonce(network(refused.code, refused.namespace)), "23514",
			"account nonce state requires an EVM network", refused.what)
	}
	if err := nonce(network("nonce-"+suffix(), "eip155")); err != nil {
		t.Errorf("an EVM identity under a chain code that names no family: %v", err)
	}
}
