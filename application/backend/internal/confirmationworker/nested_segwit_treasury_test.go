package confirmationworker

import "testing"

// Own Bitcoin addresses are P2TR and P2WPKH only (owner, 11-22): a P2SH treasury is off the branch even when its
// signer is bound under BIP49, as an unbound one is, so its outside credits never post.
func TestABIP49TreasuryStaysOffTheBranch(t *testing.T) {
	t.Parallel()
	f := seedTreasuryNetwork(t, nestedSegwitTreasury)
	mustExec(t, f.db, `
		INSERT INTO chain_signer_bindings (
			blockchain_id, signer_profile, derivation_scheme, coin_type, main_address,
			main_derivation_path, activated_at, created_by, change_reason
		) VALUES (?, 'local', 'bip49', 1, ?, 'm/49h/1h/0h/0/0', now(), 'test', 'fixture')`,
		f.blockchainID, f.network.treasury)
	credit, _ := f.record(t, treasuryTransaction{position: 10, effects: []treasuryEffect{
		{address: f.network.treasury, amount: "1"},
	}})
	f.completeHistory(t, 1, f.assetID)
	f.drain(t)
	f.record(t, treasuryTransaction{position: 20, pending: true, effects: []treasuryEffect{
		{address: f.network.treasury, amount: "-0.5"},
	}})
	f.drain(t)
	f.requireReason(t, f.assetID, "family_off")
	if _, opened := f.gate(t, f.assetID); opened || len(f.posted(t, credit)) != 0 || len(f.incidents(t)) != 0 ||
		!f.balance(t, f.assetID).IsZero() {
		t.Fatalf("gate %t, credit posted %d time(s), %d incident(s), balance %s; want the branch off", opened,
			len(f.posted(t, credit)), len(f.incidents(t)), f.balance(t, f.assetID))
	}
}
