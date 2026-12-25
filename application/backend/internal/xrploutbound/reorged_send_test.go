package xrploutbound

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	xrplruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/xrpl/runtime"
	"github.com/devforth/fiatless/application/backend/internal/ops"

	"github.com/google/uuid"
)

// A reorg can take back the ledger that held a payout; its chain row then reads 'reverted'.
// Nothing adopts a reverted row, so once the lane has read past the window the proof must call it absent.

// Every signing is at sequence 7: a tem refusal consumes no sequence, so a re-sign reuses it.
var reorgedSignings = []struct {
	name   string
	resign bool
	// Which generation's hash lands and is reorged away.
	landed int
	// The last window among the withdrawal's signings; the proof waits for it.
	lastLedger int64
}{
	{"first signing", false, 1, 1020},
	{"second signing", true, 2, 1025},
	{"superseded first signing", true, 1, 1025},
}

// signings refuses every signing but the last, which ends with the outcome given.
func (f *fixture) signings(t *testing.T, resign bool, last SendOutcome) []PreparedTransaction {
	t.Helper()
	ledgers := []uint32{1000}
	if resign {
		ledgers = append(ledgers, 1005)
	}
	var signed []PreparedTransaction
	for index, ledger := range ledgers {
		execution := f.claim(t)
		prepared, err := f.store.PrepareSignedTransaction(
			context.Background(), execution.Lease, f.signer, f.request(7, ledger))
		if err != nil {
			t.Fatalf("sign generation %d: %v", index+1, err)
		}
		outcome := SendRejected
		if index == len(ledgers)-1 {
			outcome = last
		}
		if _, err := f.store.Broadcast(context.Background(), prepared, 0,
			func(context.Context, string) (SendOutcome, string, error) {
				return outcome, "", errors.New("temMALFORMED or no answer")
			}); err != nil {
			t.Fatalf("broadcast generation %d: %v", index+1, err)
		}
		signed = append(signed, prepared)
	}
	return signed
}

// What the scanner's rewind leaves: no inclusion and no confirmations.
func (f *fixture) revert(t *testing.T, txHash string) {
	t.Helper()
	mustExec(t, f.db, `
		UPDATE chain_transactions
		   SET state = 'reverted', reverted_at = now(),
		       inclusion_block_id = NULL, inclusion_position = NULL,
		       inclusion_block_hash = NULL,
		       current_confirmation_count = 0,
		       remaining_confirmation_count = required_confirmation_count,
		       progress_percent = 0, confirmation_calculated_at = now(),
		       updated_at = now()
		 WHERE blockchain_id = ? AND tx_hash = ?`,
		f.blockchainID, txHash)
	mustExec(t, f.db, `
		UPDATE chain_events SET status = 'orphaned', finality = 'provisional', updated_at = now()
		 WHERE blockchain_id = ? AND tx_id = ?`, f.blockchainID, txHash)
}

// The same row, included again in a new canonical ledger inside the window.
func (f *fixture) reappear(t *testing.T, txHash string, position int64) {
	t.Helper()
	blockID := uuid.New()
	blockHash := strings.Repeat("7C", 28) + fmt.Sprintf("%08X", position)
	mustExec(t, f.db, `
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, now(), 'canonical', now(), now())`,
		blockID, f.blockchainID, position, blockHash, strings.Repeat("7D", 32))
	mustExec(t, f.db, `
		UPDATE chain_transactions
		   SET state = 'confirmed', reverted_at = NULL, confirmed_at = now(),
		       inclusion_block_id = ?, inclusion_position = ?, inclusion_block_hash = ?,
		       current_confirmation_count = required_confirmation_count,
		       remaining_confirmation_count = 0,
		       progress_percent = 100, confirmation_calculated_at = now(),
		       updated_at = now()
		 WHERE blockchain_id = ? AND tx_hash = ? AND state = 'reverted'`,
		blockID, position, blockHash, f.blockchainID, txHash)
	mustExec(t, f.db, `
		UPDATE chain_events
		   SET status = 'canonical', finality = 'finalized', block_id = ?, block_position = ?, block_hash = ?,
		       updated_at = now()
		 WHERE blockchain_id = ? AND tx_id = ?`, blockID, position, blockHash, f.blockchainID, txHash)
}

// The scanner may still rewind this many of the last ledgers it read.
const rewindDepth = int64(xrplruntime.MaxReorgDepth)

// closedAfter is the ledger whose ingestion proves a window over: its last ledger plus the rewind depth.
func closedAfter(lastLedger int64) int64 { return lastLedger + rewindDepth }

func (f *fixture) provablyAbsent(t *testing.T) string {
	t.Helper()
	return f.scalar(t, `SELECT signed_sends_are_provably_absent(?, ?)::text`,
		f.withdrawalID, f.blockchainID)
}

func TestAPayoutReorgedAwayIsReleasedOnceItsWindowCloses(t *testing.T) {
	t.Parallel()
	for _, signing := range reorgedSignings {
		t.Run(signing.name, func(t *testing.T) {
			f := newFixture(t)
			signed := f.signings(t, signing.resign, SendAmbiguous)
			reorged := signed[signing.landed-1].TxHash
			f.observeOutcomeAt(t, reorged, 12, true, 1008)
			f.revert(t, reorged)

			// The window's last ledger is read, but the scanner may still rewind it and read the payout in it.
			f.ingestThrough(t, closedAfter(signing.lastLedger)-1)
			if got := f.provablyAbsent(t); got != "false" {
				t.Fatalf("absence proven while the window's end can still be rewound: %s", got)
			}
			if err := f.recover(t); !errors.Is(err, ErrNothingToRecover) {
				t.Fatalf("recovery one ledger short = %v, want ErrNothingToRecover", err)
			}
			if got := f.activeHolds(t); got != "2" {
				t.Fatalf("active holds = %s while the payout can still land, want 2", got)
			}

			f.ingestThrough(t, closedAfter(signing.lastLedger))
			if got := f.provablyAbsent(t); got != "true" {
				t.Fatalf("a payout reorged away and never seen again is not provably "+
					"absent after its window: %s", got)
			}
			if err := f.recover(t); err != nil {
				t.Fatalf("release the reorged-away payout: %v", err)
			}
			if got := f.status(t); got != "queued" {
				t.Fatalf("withdrawal is %s, want requeued", got)
			}
			if got := f.activeHolds(t); got != "0" {
				t.Fatalf("active holds = %s after release, want none", got)
			}
			if got := f.scalar(t, `SELECT coalesce(tx_hash, '') FROM withdrawals WHERE id = ?`,
				f.withdrawalID); got != "" {
				t.Fatalf("the requeued withdrawal still carries tx_hash %q", got)
			}
		})
	}
}

func TestAPayoutThatReappearsAfterAReorgIsAdopted(t *testing.T) {
	t.Parallel()
	for _, signing := range reorgedSignings {
		t.Run(signing.name, func(t *testing.T) {
			f := newFixture(t)
			signed := f.signings(t, signing.resign, SendRejected)
			reappeared := signed[signing.landed-1].TxHash
			f.observeOutcomeAt(t, reappeared, 12, true, 1008)
			f.revert(t, reappeared)
			f.reappear(t, reappeared, 1012)
			f.ingestThrough(t, closedAfter(signing.lastLedger))

			if got := f.provablyAbsent(t); got != "false" {
				t.Fatalf("a payout back on chain is provably absent: %s", got)
			}
			if err := f.recover(t); err != nil {
				t.Fatalf("adopt the reappeared payout: %v", err)
			}
			if got := f.status(t); got != "broadcast" {
				t.Fatalf("withdrawal is %s, want adopted into broadcast", got)
			}
			if got := f.scalar(t, `SELECT tx_hash FROM withdrawals WHERE id = ?`,
				f.withdrawalID); got != reappeared {
				t.Fatalf("adopted %q, want the reappeared %q", got, reappeared)
			}
			if err := f.store.SettleNext(context.Background(), "settler-1"); err != nil {
				t.Fatalf("settle the adopted payout: %v", err)
			}
			if got := f.status(t); got != "confirmed" {
				t.Fatalf("withdrawal is %s, want confirmed", got)
			}
		})
	}
}

// Adoption skips a broadcast row, so only the proof keeps a reappeared payout from being released.
func TestAParkedPayoutThatReappearsIsSettledNotReleased(t *testing.T) {
	t.Parallel()
	for _, signing := range reorgedSignings {
		// A parked row follows only its live hash, the last one signed.
		if signing.name == "superseded first signing" {
			continue
		}
		t.Run(signing.name, func(t *testing.T) {
			f := newFixture(t)
			signed := f.signings(t, signing.resign, SendAmbiguous)
			reappeared := signed[signing.landed-1].TxHash
			f.observeOutcomeAt(t, reappeared, 12, true, 1008)
			f.revert(t, reappeared)
			f.reappear(t, reappeared, 1012)
			f.ingestThrough(t, closedAfter(signing.lastLedger))

			if got := f.provablyAbsent(t); got != "false" {
				t.Fatalf("a parked payout back on chain is provably absent: %s", got)
			}
			if err := f.recover(t); !errors.Is(err, ErrNothingToRecover) {
				t.Fatalf("recovery of a landed parked payout = %v, want ErrNothingToRecover", err)
			}
			if got := f.activeHolds(t); got != "2" {
				t.Fatalf("active holds = %s for a payout on chain, want 2", got)
			}
			if err := f.store.SettleNext(context.Background(), "settler-1"); err != nil {
				t.Fatalf("settle the reappeared payout: %v", err)
			}
			if got := f.status(t); got != "confirmed" {
				t.Fatalf("withdrawal is %s, want confirmed", got)
			}
		})
	}
}

// A one-ledger rewind of the window's last ledger brings the payout back: it must settle, not be released and hang.
func TestAPayoutRewoundAtItsWindowsLastLedgerSettles(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	hash := f.signings(t, false, SendAmbiguous)[0].TxHash
	f.observeOutcomeAt(t, hash, 12, true, 1008)
	f.revert(t, hash)
	f.ingestThrough(t, 1020)
	if got := f.provablyAbsent(t); got != "false" {
		t.Fatalf("absent while ledger 1020 can still be rewound: %s", got)
	}
	if err := f.recover(t); !errors.Is(err, ErrNothingToRecover) {
		t.Fatalf("recovery at the window's last ledger = %v, want ErrNothingToRecover", err)
	}
	if got := f.activeHolds(t); got != "2" {
		t.Fatalf("active holds = %s, want both kept", got)
	}

	f.reappear(t, hash, 1020)
	if err := f.store.SettleNext(context.Background(), "settler-1"); err != nil {
		t.Fatalf("settle the payout the rewind brought back: %v", err)
	}
	if got := f.status(t); got != "confirmed" {
		t.Fatalf("withdrawal is %s, want confirmed", got)
	}
	if got := f.scalar(t, `
		SELECT count(*)::text FROM ledger_postings
		 WHERE withdrawal_id = ? AND role = 'principal' AND amount = 12.5`, f.withdrawalID); got != "1" {
		t.Fatalf("principal postings = %s, want the one payment that left the treasury", got)
	}
}

// Released at its window's last ledger, the payout could be re-signed at the next sequence and both signings land.
func TestAPayoutRewoundAtItsWindowsLastLedgerIsNeverSignedTwice(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	first := f.signings(t, false, SendAmbiguous)[0]
	f.observeOutcomeAt(t, first.TxHash, 12, true, 1008)
	f.revert(t, first.TxHash)
	f.ingestThrough(t, 1020)
	if err := f.recover(t); !errors.Is(err, ErrNothingToRecover) {
		t.Fatalf("recovery at the window's last ledger = %v, want ErrNothingToRecover", err)
	}
	if _, err := f.store.Claim(context.Background(), "worker-2",
		[]uuid.UUID{f.blockchainID}, 5*time.Minute); !errors.Is(err, ErrNoWork) {
		t.Fatalf("a second signing could be claimed: %v", err)
	}

	f.reappear(t, first.TxHash, 1020)
	f.ingestThrough(t, 1030)
	if err := f.store.SettleNext(context.Background(), "settler-1"); err != nil {
		t.Fatalf("settle the first signing: %v", err)
	}
	if got := f.status(t); got != "confirmed" {
		t.Fatalf("withdrawal is %s, want confirmed", got)
	}
	if got := f.scalar(t, `
		SELECT count(*)::text FROM signed_transaction_intents WHERE withdrawal_id = ?`, f.withdrawalID); got != "1" {
		t.Fatalf("signings = %s, want only the one that landed", got)
	}
	if got := f.scalar(t, `
		SELECT count(*)::text FROM ledger_postings
		 WHERE withdrawal_id = ? AND role = 'principal' AND amount = 12.5`, f.withdrawalID); got != "1" {
		t.Fatalf("principal postings = %s, want the one payment", got)
	}
}

// A settled XRPL payout stands on a validated ledger: out of the chain, it is an operator's case, and neither the reorg
// door nor the schema gives its money back, though its window is closed and its charge reversed.
func TestASettledXRPLPayoutOffTheChainIsNotFailedOnItsClosedWindow(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	prepared := f.broadcastAccepted(t)
	f.observeOutcomeAt(t, prepared.TxHash, 12, true, 1008)
	f.drainSettlement(t)
	f.revert(t, prepared.TxHash)
	f.ingestThrough(t, closedAfter(1020))
	if got := f.status(t) + " absent=" + f.provablyAbsent(t); got != "confirmed absent=true" {
		t.Fatalf("setup: the payout is %s, want confirmed and proven absent", got)
	}

	if _, err := ops.FailReorgedPayout(t.Context(), f.db, ops.FailReorgedPayoutRequest{
		WithdrawalID: f.withdrawalID, Operator: "owner@example.test", Reason: "checked on an explorer",
	}); !errors.Is(err, ops.ErrReorgedPayoutMayLand) {
		t.Fatalf("the door = %v, want ErrReorgedPayoutMayLand", err)
	}
	audit := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, occurred_at)
		VALUES (?, 'system', 'by hand', 'withdrawal.failed_after_reorg', 'withdrawal', ?, clock_timestamp())`,
		audit, f.withdrawalID.String())
	mustExec(t, f.db, `
		INSERT INTO ledger_postings (
			id, ledger_account_id, blockchain_id, chain_asset_id, direction, amount, role, source_type, audit_event_id,
			reverses_posting_id, created_by, effective_at
		) SELECT gen_random_uuid(), ledger_account_id, blockchain_id, chain_asset_id, 'credit', amount, 'reversal',
		         'reversal', ?, id, 'by hand', clock_timestamp()
		    FROM ledger_postings WHERE withdrawal_id = ? AND direction = 'debit'`, audit, f.withdrawalID)
	assertPostgresRefusal(t, f.db.Exec(`
		UPDATE withdrawals
		   SET status = 'failed', failure_code = 'failed_by_operator', failure_message = 'by hand',
		       completed_at = clock_timestamp(), updated_at = clock_timestamp()
		 WHERE id = ?`, f.withdrawalID).Error, "55000", "terminal withdrawal is immutable")
}
