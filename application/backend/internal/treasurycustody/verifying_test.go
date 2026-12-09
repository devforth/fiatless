package treasurycustody

import (
	"context"
	"fmt"
	"testing"

	"github.com/google/uuid"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// TREASURY-LIVE-BALANCE (owner 11-24): a deposit confirmed above the reading shows at once, marked verifying, and never
// the older reading's figure; the reading, its gap and the Count keep the verified figure alone. Only our addresses'
// confirmed, canonical movements count, in the stored spelling (EVM effects are lowercase, our wallets EIP-55).
func TestAMovementConfirmedAboveTheReadingShowsAsVerifying(t *testing.T) {
	t.Parallel()
	treasury, deposit := "0xAbC0000000000000000000000000000000000f01", "0xAbC0000000000000000000000000000000000f02"
	n := seedTotalsNetwork(t, "eip155", treasury, []string{deposit}, "0xabc0000000000000000000000000000000000f03", 5)
	if err := Record(context.Background(), n.db, Reading{
		BlockchainID: n.network, ChainAssetID: n.native, Position: 10, Source: SourceNode, TreasuryBalance: "5",
	}); err != nil {
		t.Fatal(err)
	}
	if custody := n.custody(t); custody.Amount != "5" || custody.Verifying != nil {
		t.Fatalf("with nothing moved the treasury reads %+v, want 5 and nothing verifying", custody)
	}
	n.effectAt(t, 12, "canonical", "confirmed", treasury, "100")
	n.effectAt(t, 13, "canonical", "finalized", deposit, "7")
	n.effectAt(t, 14, "canonical", "confirmed", treasury, "-0.5")
	// None of these: not ours, not confirmed, off the chain, or at the reading's own position.
	n.effectAt(t, 12, "canonical", "confirmed", "0xabc0000000000000000000000000000000000f03", "1000")
	n.effectAt(t, 12, "canonical", "provisional", treasury, "50")
	n.effectAt(t, 12, "orphaned", "confirmed", treasury, "60")
	n.effectAt(t, 10, "canonical", "confirmed", treasury, "70")
	custody := n.custody(t)
	if custody.Amount != "5" || custody.Verifying == nil || *custody.Verifying != "111.5" {
		t.Fatalf("after a confirmed deposit above the reading the treasury reads %+v, want 5 and 111.5 verifying",
			custody)
	}
	// A reading at or after the movements lands: nothing is left to verify.
	if err := Record(context.Background(), n.db, Reading{
		BlockchainID: n.network, ChainAssetID: n.native, Position: 14, Source: SourceNode, TreasuryBalance: "104.5",
	}); err != nil {
		t.Fatal(err)
	}
	if custody := n.custody(t); custody.Verifying != nil {
		t.Fatalf("with a reading past every movement the treasury still verifies %s", *custody.Verifying)
	}
}

// The native asset's custody on the treasury page.
func (n *totalsNetwork) custody(t *testing.T) Custody {
	t.Helper()
	networks, err := Overview(context.Background(), n.db, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, network := range networks {
		for _, asset := range network.Assets {
			if asset.AssetID == n.native && asset.Custody != nil {
				return *asset.Custody
			}
		}
	}
	t.Fatal("the treasury page reads no custody of the native asset")
	return Custody{}
}

// One effect of the native asset at address, in a transaction of the block at position.
func (n *totalsNetwork) effectAt(t *testing.T, position int64, status, finality, address, amount string) {
	t.Helper()
	n.seq++
	txID, eventID := uuid.New(), uuid.New()
	txHash := fmt.Sprintf("%064x", 0xbe1f0000+n.seq)
	testutil.MustExec(t, n.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash, state, succeeded,
			effective_policy_id, effective_policy_version, required_confirmation_count,
			current_confirmation_count, remaining_confirmation_count, progress_percent, required_position, confirmed_at,
			confirmation_calculated_at, scanner_stale)
		VALUES (?, ?, ?, ?, ?, ?, 'confirmed', true, ?, ?, 1, 1, 0, 100, ?, now(), now(), false)`,
		txID, n.network, txHash, n.blocks[position], position, n.hash(position), n.policyID, n.policyVersion, position)
	testutil.MustExec(t, n.db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_position, block_hash, chain_transaction_id, event_key, tx_id, event_kind, source,
			status, finality, allowlist_revision, event_time)
		VALUES (?, ?, ?, ?, ?, ?, ?, 'transfer', 'indexer', ?, ?, 1, now())`,
		eventID, n.network, position, n.hash(position), txID, "verifying:"+txHash, txHash, status, finality)
	testutil.MustExec(t, n.db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address, amount, raw_amount, kind)
		VALUES (?, ?, ?, 'verifying:0', 0, ?, ?, ?::numeric, 'raw', 'balance_delta')`,
		uuid.New(), n.network, eventID, n.native, n.spelled(address), amount)
}
