package confirmationworker

import "testing"

// Round 30 merge [8]: only bech32 and taproot Bitcoin treasuries were in the branch, so a p2sh install posted no outside
// credit and its treasury read family_off. A BIP49 one nests P2WPKH, whose spends nobody alters in flight (BIP141 asks
// its scriptSig be exactly one push), so it is in the branch as they are; an unbound P2SH address still is not.
func TestABIP49TreasuryPostsItsOutsideCreditsAsSegwitDoes(t *testing.T) {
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
	// In the branch, so it waits on its walk, not as a family the Count cannot open.
	f.requireReason(t, f.assetID, "history_incomplete")
	f.completeHistory(t, 1, f.assetID)
	f.drain(t)
	f.record(t, treasuryTransaction{position: 20, pending: true, effects: []treasuryEffect{
		{address: f.network.treasury, amount: "-0.5"},
	}})
	f.drain(t)
	_, opened := f.gate(t, f.assetID)
	if status := f.status(t, f.assetID); !opened || len(f.posted(t, credit)) != 1 || len(f.incidents(t)) != 1 ||
		!status.Counted || status.Reason != nil {
		t.Fatalf("gate %t, credit posted %d time(s), %d incident(s), counted %t; want the branch on", opened,
			len(f.posted(t, credit)), len(f.incidents(t)), status.Counted)
	}
}
