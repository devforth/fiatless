package xrploutbound

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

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
}

// The same row, included again in a new canonical ledger inside the window.
func (f *fixture) reappear(t *testing.T, txHash string, position int64) {
	t.Helper()
	blockID := uuid.New()
	blockHash := "0x" + strings.Repeat("7c", 28) + fmt.Sprintf("%08x", position)
	mustExec(t, f.db, `
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, finality, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, now(), 'canonical', 'finalized', now(), now())`,
		blockID, f.blockchainID, position, blockHash, "0x"+strings.Repeat("7d", 32))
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
}

func (f *fixture) provablyAbsent(t *testing.T) string {
	t.Helper()
	return f.scalar(t, `SELECT xrpl_signed_send_is_provably_absent(?, ?)::text`,
		f.withdrawalID, f.blockchainID)
}

func TestAPayoutReorgedAwayIsReleasedOnceItsWindowCloses(t *testing.T) {
	for _, signing := range reorgedSignings {
		t.Run(signing.name, func(t *testing.T) {
			f := newFixture(t)
			signed := f.signings(t, signing.resign, SendAmbiguous)
			reorged := signed[signing.landed-1].TxHash
			f.observeOutcomeAt(t, reorged, 12, true, 1008)
			f.revert(t, reorged)

			// A reverted payout can still reappear inside its window: nothing may move yet.
			f.ingestThrough(t, signing.lastLedger-1)
			if got := f.provablyAbsent(t); got != "false" {
				t.Fatalf("absence proven with a window still open: %s", got)
			}
			if err := f.recover(t); !errors.Is(err, ErrNothingToRecover) {
				t.Fatalf("recovery one ledger short = %v, want ErrNothingToRecover", err)
			}
			if got := f.activeHolds(t); got != "2" {
				t.Fatalf("active holds = %s while the payout can still land, want 2", got)
			}

			f.ingestThrough(t, signing.lastLedger)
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
	for _, signing := range reorgedSignings {
		t.Run(signing.name, func(t *testing.T) {
			f := newFixture(t)
			signed := f.signings(t, signing.resign, SendRejected)
			reappeared := signed[signing.landed-1].TxHash
			f.observeOutcomeAt(t, reappeared, 12, true, 1008)
			f.revert(t, reappeared)
			f.reappear(t, reappeared, 1012)
			f.ingestThrough(t, signing.lastLedger)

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
			f.ingestThrough(t, signing.lastLedger)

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
