package repositories_test

import (
	"strings"
	"testing"

	"github.com/google/uuid"
)

// A second revision, activated, as an admission publishes it.
func (f spendGateFixture) publishSecondRevision(t *testing.T) {
	t.Helper()
	f.exec(t, `
		INSERT INTO asset_allowlist_revisions (
			blockchain_id, revision, manifest, asset_count, content_hash, created_by, activated_at, created_at)
		VALUES (?, 2, '[]'::jsonb, 0, ?, 'spend-gate-test', now(), now())`,
		f.blockchainID, "sha256:spend-gate-revision-2-"+f.blockchainID.String())
}

// An admission moved the checkpoint on; the payout keeps the revision it was created under.
func TestSpendGateAdmitsAPayoutFromBeforeTheCheckpointsRevision(t *testing.T) {
	t.Parallel()
	fixture := seedSpendGateFixture(t)
	fixture.publishSecondRevision(t)
	fixture.exec(t, `UPDATE chain_sync_checkpoints SET allowlist_revision = 2 WHERE blockchain_id = ?`,
		fixture.blockchainID)
	fixture.exec(t, `UPDATE chain_asset_states SET allowlist_revision = 2 WHERE blockchain_id = ?`,
		fixture.blockchainID)

	// Past the gate, the fixture's queued payout meets the next guard: no signing lease holds it.
	err := fixture.reserve()
	if err == nil || !strings.Contains(err.Error(), "non-signing worker") {
		t.Fatalf("a payout pinned to the revision before the checkpoint's = %v, want past the gate", err)
	}
	if got := fixture.waitingReason(t); got == "network_unavailable" {
		t.Fatalf("a payout the gate admits waits as %q", got)
	}
}

// The scanner has not adopted the revision the payout was created under, so it cannot see its asset.
func TestSpendGateRefusesAPayoutFromAfterTheCheckpointsRevision(t *testing.T) {
	t.Parallel()
	fixture := seedSpendGateFixture(t)
	fixture.publishSecondRevision(t)
	fixture.exec(t, `UPDATE chain_asset_states SET allowlist_revision = 2 WHERE blockchain_id = ?`,
		fixture.blockchainID)
	fixture.withdrawalID = uuid.New()
	fixture.exec(t, `
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id, allowlist_revision,
			amount, raw_amount, destination_type, destination_address,
			fee_policy, status, requested_by, created_at, updated_at, external_id
		) VALUES (?, ?, ?, 2, 1, '1', 'address', 'destination-address',
			'normal', 'queued', 'spend-gate-test', now(), now(), gen_random_uuid()::text)`,
		fixture.withdrawalID, fixture.blockchainID, fixture.assetID)

	err := fixture.reserve()
	if err == nil || !strings.Contains(err.Error(), spendGateCheckpointError) {
		t.Fatalf("a payout pinned past the checkpoint's revision = %v, want the checkpoint refusal", err)
	}
	// It waits for the network, not silently.
	if got := fixture.waitingReason(t); got != "network_unavailable" {
		t.Fatalf("a payout the gate refuses waits as %q, want network_unavailable", got)
	}
}
