package confirmationworker_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/confirmationworker"
	"github.com/devforth/fiatless/application/backend/internal/evmoutbound"
	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/reqctx"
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

// A settled payout whose reorg put its bytes back with the other outcome froze its network for good.
// Now the payout takes that outcome, the ledger charges what it did, and the network's payouts go on.
func TestAnEVMPayoutReincludedWithTheOtherOutcomeTakesIt(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name      string
		succeeded bool
		charged   string
		after     string
		end       string
	}{
		{"succeeded, then reverted", true, "0.000021",
			"failed/protocol_execution_failed cases=1/1 frozen=0 confirmed=1 failed=1", "payout.failed/failed"},
		{"reverted, then succeeded", false, "2.500021",
			"confirmed/- cases=1/1 frozen=0 confirmed=1 failed=1", "payout.confirmed/confirmed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			payout := settleAnEIP1559PayoutAs(t, test.succeeded)
			payout.reorg(t, 1)
			payout.remineAs(t, !test.succeeded)
			if failures := payout.drain(t, 4, "canonical-evm-live", "canonical-evm-confirmation"); len(failures) != 0 {
				t.Fatalf("the lanes failed on the re-inclusion: %q", failures)
			}
			db := payout.db
			if got := confirmationworker.FlippedPayout(t, db, payout.lane.withdrawalID); got != test.after {
				t.Fatalf("the re-included payout is %q, want %q", got, test.after)
			}
			if charged := confirmationworker.PayoutCharged(t, db, payout.lane.withdrawalID,
				payout.lane.transactionID); charged != test.charged {
				t.Fatalf("the re-included payout charges %s, want %s", charged, test.charged)
			}
			// payouts.md: by occurred_at alone, past the reorg_detected that carries a generation.
			if got := testutil.MerchantEndStates(t, db, "withdrawal", payout.lane.withdrawalID.String()); !slices.Equal(
				got, []string{test.end}) {
				t.Fatalf("a merchant applying payouts.md's rule ends at %v, want only %s", got, test.end)
			}

			later := seedEVMWithdrawal(t, db, payout.lane.blockchainID, payout.lane.assetID)
			store, err := evmoutbound.NewStore(db)
			if err != nil {
				t.Fatal(err)
			}
			execution, err := store.ClaimForNetworks(t.Context(), "evm-worker-2", time.Minute,
				[]uuid.UUID{payout.lane.blockchainID})
			if err != nil || execution == nil || execution.Lease.WithdrawalID != later {
				t.Fatalf("a later payout on the network: claimed %+v, %v; want it claimed", execution, err)
			}
		})
	}
}

// Where the lane cannot end such a case, the operator's door does: the payout keeps what it settled, re-debited, and
// the network thaws; the transaction then confirms on its own with no case left to end.
func TestTheReorgCaseDoorEndsAChangedOutcomesCaseWithItsSettlementRestored(t *testing.T) {
	t.Parallel()
	payout := settleAnEIP1559Payout(t)
	payout.reorg(t, 1)
	payout.remineAs(t, false)
	if failures := payout.drain(t, 2, "canonical-evm-live"); len(failures) != 0 {
		t.Fatalf("the live scanner failed on the re-inclusion: %q", failures)
	}
	db := payout.db
	var state string
	if err := db.Raw(`SELECT state || '/' || succeeded::text FROM chain_transactions WHERE id = ?`,
		payout.lane.transactionID).Row().Scan(&state); err != nil || state != "detected/false" {
		t.Fatalf("premise: the re-included transaction is %q (%v), want detected as failed", state, err)
	}
	var caseID uuid.UUID
	if err := db.Raw(`SELECT id FROM outbound_canonical_reorg_cases WHERE withdrawal_id = ? AND status = 'open'`,
		payout.lane.withdrawalID).Row().Scan(&caseID); err != nil {
		t.Fatal(err)
	}

	var ended ops.SupersededReorgCase
	var doorErr error
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		ended, doorErr = ops.SupersedeReorgCase(reqctx.WithRequestID(t.Context(), "door-request-1"), runtime,
			ops.SupersedeReorgCaseRequest{
				CaseID: caseID, Operator: "owner@example.test", Reason: "re-included as failed; checked on an explorer",
			})
	})
	if doorErr != nil || ended.CaseID != caseID {
		t.Fatalf("the door on a changed outcome's case = %+v, %v; want it ended", ended, doorErr)
	}
	var recorded string
	if err := db.Raw(`SELECT string_agg(action || ' ' || COALESCE(request_id, '-'), ', ' ORDER BY action)
		  FROM audit_events WHERE target_id = ? AND actor_type = 'admin_user'`, payout.lane.withdrawalID.String()).
		Row().Scan(&recorded); err != nil || recorded != "withdrawal.canonical_reorg_settlement_restored door-request-1, "+
		"withdrawal.canonical_reorg_superseded door-request-1" {
		t.Fatalf("the door recorded %q (%v), want both of its rows naming the request", recorded, err)
	}
	const kept = "confirmed/- cases=1/1 frozen=0 confirmed=1 failed=0"
	if got := confirmationworker.FlippedPayout(t, db, payout.lane.withdrawalID); got != kept {
		t.Fatalf("after the door the payout is %q, want %q", got, kept)
	}
	if charged := confirmationworker.PayoutCharged(t, db, payout.lane.withdrawalID,
		payout.lane.transactionID); charged != "2.500021" {
		t.Fatalf("after the door the payout charges %s, want its settled 2.500021", charged)
	}
	// payouts.md's exception: the door sends no event, so the merchant reads getPayout after reorg_detected.
	if got := testutil.MerchantEndStates(t, db, "withdrawal", payout.lane.withdrawalID.String()); !slices.Equal(
		got, []string{"payout.reorg_detected/reorged"}) {
		t.Fatalf("after the door a merchant applying payouts.md's rule ends at %v, want only reorg_detected", got)
	}

	if failures := payout.drain(t, 2, "canonical-evm-live", "canonical-evm-confirmation"); len(failures) != 0 {
		t.Fatalf("the lanes failed after the door: %q", failures)
	}
	if err := db.Raw(`SELECT state || '/' || succeeded::text FROM chain_transactions WHERE id = ?`,
		payout.lane.transactionID).Row().Scan(&state); err != nil || state != "confirmed/false" {
		t.Fatalf("the transaction is %q (%v), want confirmed as failed", state, err)
	}
	if got := confirmationworker.FlippedPayout(t, db, payout.lane.withdrawalID); got != kept {
		t.Fatalf("once its transaction confirmed the payout is %q, want %q", got, kept)
	}
	// Its case ended by hand, nothing gives it the other outcome afterwards: the settlement it kept would disagree.
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		err := runtime.Exec(`
			UPDATE withdrawals
			   SET status = 'failed', failure_code = 'protocol_execution_failed', failure_message = 'late',
			       completed_at = clock_timestamp(), updated_at = clock_timestamp()
			 WHERE id = ?`, payout.lane.withdrawalID).Error
		testutil.RequireRefusal(t, err, "55000", "terminal withdrawal is immutable",
			"fail a payout whose changed outcome's case the door ended")
	})
}
