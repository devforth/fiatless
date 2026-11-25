package confirmationworker

import (
	"fmt"
	"strings"
	"testing"

	"fiatless/internal/routes/publicapi"
	"fiatless/internal/testutil"
	"fiatless/internal/treasurycustody"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

// Moves the network to a count policy of required confirmations, or to finalized_tag at zero; transactions recorded
// afterwards carry it.
func (f *treasuryFixture) requireConfirmations(t *testing.T, required int) {
	t.Helper()
	policyID := uuid.New()
	mode, count, phase := "count", any(required), any(nil)
	if required == 0 {
		mode, count, phase = "finalized_tag", nil, "finalized"
	}
	mustExec(t, f.db, `
		INSERT INTO confirmation_policies (
			id, blockchain_id, version, mode, required_confirmation_count, target_phase, created_by, change_reason,
			activated_at
		) VALUES (?, ?, ?, ?, ?, ?, 'treasury-funding-test', 'the runtime default', now())`,
		policyID, f.blockchainID, f.policyVersion+1, mode, count, phase)
	mustExec(t, f.db, `UPDATE confirmation_policy_heads SET policy_id = ?, policy_version = ? WHERE blockchain_id = ?`,
		policyID, f.policyVersion+1, f.blockchainID)
	f.policyID, f.policyVersion, f.required = policyID, f.policyVersion+1, required
}

// No count, no confirmed depth: the reading is withheld rather than taken where a reorg may reach.
func TestABitcoinReadingNeedsACountPolicy(t *testing.T) {
	t.Parallel()
	f := seedTreasuryNetwork(t, segwitTreasury)
	f.record(t, treasuryTransaction{position: 900, effects: []treasuryEffect{{address: f.network.treasury, amount: "1"}}})
	f.record(t, treasuryTransaction{position: 990, stalled: true, effects: []treasuryEffect{
		{address: f.network.treasury, amount: "2"},
	}})
	f.block(t, 989)
	f.completeHistory(t, 1, f.assetID)
	f.requireConfirmations(t, 0)
	f.evaluate(t)
	var readings int64
	if err := f.db.Raw(`SELECT count(*) FROM treasury_custody WHERE blockchain_id = ?`, f.blockchainID).
		Row().Scan(&readings); err != nil || readings != 0 {
		t.Fatalf("%d readings under a policy with no count (%v), want none", readings, err)
	}
	f.requireConfirmations(t, 1)
	f.evaluate(t)
	if position, balance, _ := f.custodyRow(t, f.assetID); position != 989 || balance != "1" {
		t.Fatalf("control: custody = %s at %d under a count policy, want 1 at 989", balance, position)
	}
}

// A stranger's credit to the treasury in the named block, unconfirmed, as the scanner writes it.
func (f *treasuryFixture) recordPendingInBlock(t *testing.T, position int64, blockHash, amount string) uuid.UUID {
	t.Helper()
	hash := strings.ReplaceAll(uuid.NewString()+uuid.NewString(), "-", "")
	txID, eventID := uuid.New(), uuid.New()
	mustExec(t, f.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash,
			state, succeeded, effective_policy_id, effective_policy_version, confirmation_mode,
			required_confirmation_count, current_confirmation_count, remaining_confirmation_count,
			progress_percent, confirmation_calculated_at, scanner_stale, processed_position, scanner_lag,
			created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, 'detected', true, ?, ?, 'count', ?, 0, ?, 0, now(),
			false, NULL, 0, now(), now())`,
		txID, f.blockchainID, hash, f.blocks[position], position, blockHash,
		f.policyID, f.policyVersion, f.required, f.required)
	mustExec(t, f.db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id,
			event_key, tx_id, event_kind, source, status, finality, allowlist_revision, event_time
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'treasury_fixture_transfer', 'node', 'observed', 'provisional', 1, now())`,
		eventID, f.blockchainID, f.blocks[position], position, blockHash, txID, "fixture:"+hash, hash)
	for index, effect := range []treasuryEffect{
		{address: f.network.treasury, amount: amount}, {address: f.network.foreign, amount: "-" + amount},
	} {
		mustExec(t, f.db, `
			INSERT INTO chain_effects (
				id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
				wallet_id, address, amount, raw_amount, kind
			) VALUES (?, ?, ?, ?, ?, ?, NULL, ?, ?::numeric, ?, 'balance_delta')`,
			uuid.New(), f.blockchainID, eventID, effect.address, index, f.assetID, effect.address,
			effect.amount, effect.amount)
	}
	return txID
}

// A Count pins its reading's block, and the branch never posts at or below a pin: a Bitcoin reading must sit where
// no reorg the runtime follows reaches, or a credit the replacing block carries is never counted by anything.
func TestABitcoinCountPinsOnlyABlockNoReorgCanReplace(t *testing.T) {
	// The runtime default: six confirmations.
	requireAPinNoReorgReaches(t, 6)
}

// The off-mainnet policy door sets any count, and an env depth raised after provisioning passes the policy it wrote.
func TestABitcoinCountUnderAPolicyAtTheReorgDepthPinsOnlyABlockNoReorgCanReplace(t *testing.T) {
	requireAPinNoReorgReaches(t, 1)
}

// Under a count policy of required confirmations, with the runtime following reorgs five blocks deep.
func requireAPinNoReorgReaches(t *testing.T, required int) {
	t.Helper()
	f := seedTreasuryNetwork(t, segwitTreasury)
	f.requireConfirmations(t, required)
	f.processor.FollowReorgsTo(5)
	f.record(t, treasuryTransaction{position: 900, effects: []treasuryEffect{
		{address: f.network.treasury, amount: "1"}, {address: f.network.foreign, amount: "-1"},
	}})
	f.completeHistory(t, 1, f.assetID)
	confirmed := int64(treasuryProcessedPosition - 5)
	// The scanner stores every block it passes.
	for position := confirmed - 5; position < treasuryProcessedPosition; position++ {
		f.block(t, position)
	}
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		if err := treasurycustody.EvaluateDue(
			t.Context(), runtime, f.blockchainID, PostingPaths(), f.processor.reorgDepth); err != nil {
			t.Fatalf("record the custody as the runtime: %v", err)
		}
	})
	// A backlog over the catch-up's bound, so the operator counts it.
	limit := treasuryCatchUpLimit
	treasuryCatchUpLimit = 0
	f.requireIdle(t)
	treasuryCatchUpLimit = limit
	f.requireReason(t, f.assetID, "over_the_cap")

	position, balance, _ := f.custodyRow(t, f.assetID)
	if position != confirmed || balance != "1" {
		t.Errorf("custody = %s at %d, want 1 at %d, the newest block six below the scanner's next", balance, position,
			confirmed)
	}
	if _, err := f.countTreasury(t, f.assetID, position, "1"); err != nil {
		t.Fatalf("count: %v", err)
	}

	// The deepest reorg the runtime follows replaces the five blocks above the confirmed one; the first pays 0.5.
	parent := f.blockHash(confirmed)
	for replaced := confirmed + 1; replaced <= treasuryProcessedPosition; replaced++ {
		mustExec(t, f.db, `UPDATE chain_blocks SET status = 'orphaned' WHERE blockchain_id = ? AND position = ?`,
			f.blockchainID, replaced)
		hash, id := fmt.Sprintf("%s-block-%d-replaced", f.blockchainID, replaced), uuid.New()
		mustExec(t, f.db, `
			INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status, finality)
			VALUES (?, ?, ?, ?, ?, now(), 'canonical', 'finalized')`, id, f.blockchainID, replaced, hash, parent)
		f.blocks[replaced], parent = id, hash
	}
	credit := f.recordPendingInBlock(t, confirmed+1,
		fmt.Sprintf("%s-block-%d-replaced", f.blockchainID, confirmed+1), "0.5")
	for grown := int64(treasuryProcessedPosition + 1); grown <= treasuryProcessedPosition+7; grown++ {
		f.block(t, grown)
	}
	mustExec(t, f.db, `
		UPDATE chain_sync_checkpoints SET next_position = ?, last_block_id = ?, last_block_hash = ?,
		       observed_position = ?, observed_hash = ?
		 WHERE blockchain_id = ? AND stream = ?`,
		treasuryProcessedPosition+8, f.blocks[treasuryProcessedPosition+7], f.blockHash(treasuryProcessedPosition+7),
		treasuryProcessedPosition+7, f.blockHash(treasuryProcessedPosition+7), f.blockchainID, f.stream)
	// Control: the same credit above the reorg.
	above, _ := f.record(t, treasuryTransaction{position: treasuryProcessedPosition + 2, pending: true,
		effects: []treasuryEffect{{address: f.network.treasury, amount: "0.25"}, {address: f.network.foreign, amount: "-0.25"}}})

	f.drain(t)
	f.requireIdle(t)
	var states []string
	if err := f.db.Raw(`SELECT state FROM chain_transactions WHERE id IN (?, ?) ORDER BY inclusion_position`,
		credit, above).Scan(&states).Error; err != nil {
		t.Fatal(err)
	}
	if len(states) != 2 || states[0] != "confirmed" || states[1] != "confirmed" {
		t.Fatalf("premise: both credits must confirm, got %v", states)
	}
	if got := f.posted(t, above); len(got) != 1 {
		t.Fatalf("control: the credit above the reorg was posted %q, want once", got)
	}
	if got := f.posted(t, credit); len(got) != 1 || !strings.HasSuffix(got[0], "credit 0.5") {
		t.Errorf("the 0.5 a reorg put just above the counted block is posted %q, want once", got)
	}
	if want := decimal.RequireFromString("1.75"); !f.balance(t, f.assetID).Equal(want) {
		t.Errorf("ledger = %s, want 1 counted + 0.5 + 0.25 = %s", f.balance(t, f.assetID), want)
	}
	mustExec(t, f.db, `UPDATE treasury_custody SET read_at = read_at - interval '1 minute' WHERE blockchain_id = ?`,
		f.blockchainID)
	f.evaluate(t)
	overview := overviewAsset(t, publicapi.NewTreasuryHandler(f.db, nil, PostingPaths()), f.assetID)
	if overview.GapState != "none" {
		t.Errorf("Home's gap is %s, want none: the ledger counts every credit the chain holds", overview.GapState)
	}
}
