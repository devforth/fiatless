package confirmationworker_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/confirmationworker"
	"github.com/devforth/fiatless/application/backend/internal/evmoutbound"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// observeEVMInclusion's payout, landed reverted: no value moved, so its only event is the fee.
func observeRevertedEVMInclusion(
	t *testing.T, db *gorm.DB, node *evmForkNode,
	blockchainID, assetID uuid.UUID, prepared evmoutbound.PreparedSignedAttempt,
	sender string,
) uuid.UUID {
	t.Helper()
	position, blockHash, parentHash := node.landing()
	blockID := uuid.New()
	confirmationworker.MustExec(t, db, `
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, now(), 'canonical', now(), now())`,
		blockID, blockchainID, position, blockHash, parentHash)
	policyID, required, version := confirmationworker.ConfirmationPolicyHead(t, db, blockchainID)
	txID, feeEventID := uuid.New(), uuid.New()
	confirmationworker.MustExec(t, db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position,
			inclusion_block_hash, state, succeeded, sender_address, recipient_address,
			fee, raw_fee, effective_policy_id, effective_policy_version, required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent, confirmed_at,
			confirmation_calculated_at, scanner_stale, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, 'confirmed', false, ?, ?, 0.000021, '21000000000000',
			?, ?, ?, ?, 0, 100, now(), now(), false, now(), now())`,
		txID, blockchainID, prepared.TxHash, blockID, position, blockHash,
		sender, evmLaneDestination, policyID, version, required, required)
	confirmationworker.MustExec(t, db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash,
			chain_transaction_id, event_key, tx_id, event_kind, source, status,
			finality, allowlist_revision, event_time, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'evm_transaction_fee', 'node', 'canonical',
			'finalized', 1, now(), now(), now())`,
		feeEventID, blockchainID, blockID, position, blockHash, txID,
		"evm:"+prepared.TxHash+":fee", prepared.TxHash)
	confirmationworker.MustExec(t, db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
			address, amount, raw_amount, kind
		) VALUES (?, ?, ?, ?, 0, ?, ?, -0.000021, '-21000000000000', 'fee')`,
		uuid.New(), blockchainID, feeEventID, "payer:"+sender, assetID, sender)
	return txID
}

// Runs the named runtime tasks rounds times; returns each distinct failure's first line.
func (p evmPayoutReinclusion) drain(t *testing.T, rounds int, prefixes ...string) []string {
	t.Helper()
	seen := map[string]bool{}
	var failures []string
	for range rounds {
		for _, task := range p.bundle.Tasks() {
			for _, prefix := range prefixes {
				if !strings.HasPrefix(task.Name, prefix) {
					continue
				}
				if err := task.Do(t.Context()); err != nil {
					line := task.Name + ": " + strings.SplitN(err.Error(), "\n", 2)[0]
					if !seen[line] {
						seen[line] = true
						failures = append(failures, line)
					}
				}
			}
		}
	}
	return failures
}

// The node re-mines the payout's exact bytes above its head, where they fare as succeeded says.
func (p evmPayoutReinclusion) remineAs(t *testing.T, succeeded bool) {
	t.Helper()
	p.node.reappear(t, p.signed, evmLaneConfirmations)
	if !succeeded {
		p.node.mutex.Lock()
		p.node.receipt.Status = types.ReceiptStatusFailed
		p.node.mutex.Unlock()
	}
}

// A settled payout whose bytes a reorg put back with the other outcome keeps the one its merchant was told, and the
// network's payouts go on, off chain and after.
func TestAnEVMPayoutThatLandsOtherwiseKeepsItsOutcome(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name      string
		succeeded bool
		charged   string
		after     string
		end       string
	}{
		{"succeeded, then reverted", true, "2.500021",
			"confirmed/- off_chain=false confirmed=1 failed=0 incidents=confirmed_payout_failed:2.5",
			"payout.confirmed/confirmed"},
		{"reverted, then succeeded", false, "0.000021",
			"failed/protocol_execution_failed off_chain=false confirmed=0 failed=1 incidents=failed_payout_landed:-2.5",
			"payout.failed/failed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			payout := settleAnEIP1559PayoutAs(t, test.succeeded)
			db := payout.db
			confirmationworker.SeedTreasuryWalletOf(t, db, payout.lane.transactionID, "m/44h/60h/0h/0/0")
			store, err := evmoutbound.NewStore(db)
			if err != nil {
				t.Fatal(err)
			}
			paysAnother := func(when string) {
				t.Helper()
				// Of another amount: an equal one waits while the first may still pay.
				later := uuid.New()
				confirmationworker.MustExec(t, db, `
					INSERT INTO withdrawals (id, blockchain_id, chain_asset_id, amount, destination_type, destination_address,
						fee_policy, status, next_attempt_at, requested_by, external_id)
					SELECT ?, blockchain_id, chain_asset_id, 1.5, destination_type, destination_address, fee_policy, 'queued',
					       now(), requested_by, gen_random_uuid()::text FROM withdrawals WHERE id = ?`, later,
					payout.lane.withdrawalID)
				execution, err := store.ClaimForNetworks(t.Context(), "evm-worker-2", time.Minute,
					[]uuid.UUID{payout.lane.blockchainID})
				if err != nil || execution == nil || execution.Lease.WithdrawalID != later {
					t.Fatalf("another payout %s: claimed %+v, %v; want it claimed", when, execution, err)
				}
			}
			payout.reorg(t, 1)
			paysAnother("while the first is off chain")
			payout.remineAs(t, !test.succeeded)
			if failures := payout.drain(t, 4, "canonical-evm-live", "canonical-evm-confirmation"); len(failures) != 0 {
				t.Fatalf("the lanes failed on the re-inclusion: %q", failures)
			}
			if got := confirmationworker.PayoutState(t, db, payout.lane.withdrawalID); got != test.after {
				t.Fatalf("the re-included payout is %q, want %q", got, test.after)
			}
			if charged := confirmationworker.PayoutCharged(t, db, payout.lane.withdrawalID,
				payout.lane.transactionID); charged != test.charged {
				t.Fatalf("the re-included payout charges %s, want %s", charged, test.charged)
			}
			if got := testutil.MerchantEndStates(t, db, "withdrawal", payout.lane.withdrawalID.String()); !slices.Equal(
				got, []string{test.end}) {
				t.Fatalf("a merchant applying payouts.md's rule ends at %v, want only %s", got, test.end)
			}
		})
	}
}
