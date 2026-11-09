package schemaupgrade

import (
	"encoding/json"
	"strings"
	"testing"
)

// The console's wallet views (and customer_payments) meet each effect at its own wallet, not at every wallet of the
// network; EVM wallets keep EIP-55 while their effects are lowercase.
func TestTheWalletViewsMeetEachEffectOnceNotOncePerWallet(t *testing.T) {
	t.Cleanup(startPostgres(t))
	const wallets, effects = 200, 2000
	for _, family := range []struct{ namespace, reference, treasury, address string }{
		{"eip155", "11155111", "0xAbC0000000000000000000000000000000000999", `'0xAB' || lpad(to_hex(n), 38, '0')`},
		{"tron", "2b6653dc", "TWalletViewScaleTreasury0000000000", `'TWalletViewScale' || lpad(n::text, 18, '0')`},
	} {
		t.Run(family.namespace, func(t *testing.T) {
			f := seedBalanceFixture(t, family.namespace, family.reference, family.treasury)
			mustExec(t, f.db, `
				INSERT INTO wallets (id, address, meta_id, index, derivation_path)
				SELECT gen_random_uuid(), `+family.address+`, meta.id, n, 'm/44h/0h/0h/0/' || n
				  FROM wallet_meta AS meta CROSS JOIN generate_series(1, ?) AS n
				 WHERE meta.blockchain_id = ?`, wallets, f.blockchainID)
			mustExec(t, f.db, `
				INSERT INTO chain_transactions (
					id, blockchain_id, tx_hash, inclusion_position, state,
					effective_policy_id, effective_policy_version, confirmation_mode,
					required_confirmation_count, current_confirmation_count,
					remaining_confirmation_count, progress_percent, required_position,
					confirmed_at, confirmation_calculated_at, scanner_stale
				) SELECT gen_random_uuid(), ?, 'scale' || n, 100, 'confirmed', ?, ?, 'count', ?, ?, 0, 100, 101,
				         now(), now(), false
				    FROM generate_series(1, ?) AS n`,
				f.blockchainID, f.policyID, f.policyVersion, requiredConfirmations, requiredConfirmations, effects)
			mustExec(t, f.db, `
				INSERT INTO chain_events (
					id, blockchain_id, chain_transaction_id, event_key, tx_id, event_kind,
					source, status, finality, allowlist_revision, event_time
				) SELECT gen_random_uuid(), ?, id, tx_hash, tx_hash, 'transfer', 'indexer', 'canonical', 'confirmed',
				         ?, now()
				    FROM chain_transactions WHERE blockchain_id = ? AND tx_hash LIKE 'scale%'`,
				f.blockchainID, f.revision, f.blockchainID)
			// Round robin over the new wallets, each effect spelled as the family's writer stores it.
			mustExec(t, f.db, `
				INSERT INTO chain_effects (
					id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
					wallet_id, address, amount, raw_amount, kind
				) SELECT gen_random_uuid(), ?, event.id, event.event_key, 0, ?, NULL,
				         CASE WHEN ? = 'eip155' THEN lower(wallet.address) ELSE wallet.address END, 1, '1',
				         'balance_delta'
				    FROM (SELECT id, event_key, row_number() OVER (ORDER BY id) % ? + 1 AS slot
				            FROM chain_events WHERE blockchain_id = ? AND event_key LIKE 'scale%') AS event
				    JOIN wallets AS wallet ON wallet.index = event.slot
				    JOIN wallet_meta AS meta ON meta.id = wallet.meta_id AND meta.blockchain_id = ?`,
				f.blockchainID, f.assetID, family.namespace, wallets, f.blockchainID, f.blockchainID)
			mustExec(t, f.db, `ANALYZE`)

			var listed, paid int64
			if err := f.db.Raw(`
				SELECT count(*), COALESCE(sum(confirmed_amount), 0)::bigint FROM wallet_asset_balances
				 WHERE blockchain_id = ?`, f.blockchainID).Row().Scan(&listed, &paid); err != nil {
				t.Fatal(err)
			}
			if listed != wallets || paid != effects {
				t.Fatalf("wallet_asset_balances lists %d wallets holding %d, want %d holding %d", listed, paid,
					wallets, effects)
			}
			for name, query := range map[string]string{
				"the asset list":   `SELECT DISTINCT chain_asset_id, symbol FROM wallet_asset_balances`,
				"the transactions": `SELECT count(*) FROM wallet_transactions`,
			} {
				var plan string
				if err := f.db.Raw("EXPLAIN (ANALYZE, FORMAT JSON) " + query).Scan(&plan).Error; err != nil {
					t.Fatal(err)
				}
				var explained []struct {
					Plan map[string]any `json:"Plan"`
				}
				if err := json.Unmarshal([]byte(plan), &explained); err != nil || len(explained) != 1 {
					t.Fatalf("decode EXPLAIN output: %v\n%s", err, plan)
				}
				// EXPLAIN reports removed rows per loop.
				discarded := 0.0
				var walk func(node map[string]any)
				walk = func(node map[string]any) {
					loops, _ := node["Actual Loops"].(float64)
					for _, key := range []string{"Rows Removed by Join Filter", "Rows Removed by Filter"} {
						removed, _ := node[key].(float64)
						discarded += removed * max(loops, 1)
					}
					children, _ := node["Plans"].([]any)
					for _, child := range children {
						if childNode, ok := child.(map[string]any); ok {
							walk(childNode)
						}
					}
				}
				walk(explained[0].Plan)
				if discarded > 4*(wallets+effects) {
					t.Fatalf("%s discarded %.0f rows over %d wallets and %d effects, want at most %d: it compared "+
						"every effect with every wallet\n%s", name, discarded, wallets, effects,
						4*(wallets+effects), strings.TrimSpace(plan))
				}
			}
		})
	}
}
