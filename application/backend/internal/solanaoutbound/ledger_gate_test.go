package solanaoutbound

import (
	"context"
	"errors"
	"testing"
	"time"

	"fiatless/internal/testutil"

	"github.com/gagliardetto/solana-go"
	"github.com/gagliardetto/solana-go/programs/token"
	solanarpc "github.com/gagliardetto/solana-go/rpc"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

type unreachableRPC struct{ RPC }

func (unreachableRPC) GetAccountInfoWithOpts(
	context.Context, solana.PublicKey, *solanarpc.GetAccountInfoOpts,
) (*solanarpc.GetAccountInfoResult, error) {
	return nil, errors.New("429 Too Many Requests")
}

// Only the treasury's own usable account for the mint can pay; a read that fails is never a zero.
func TestTheTreasuryTokenBalanceIsWhatItsOwnAccountCanPay(t *testing.T) {
	owner, mint, stranger := solana.NewWallet().PublicKey(), solana.NewWallet().PublicKey(),
		solana.NewWallet().PublicKey()
	for name, testCase := range map[string]struct {
		rpc  RPC
		want uint64
	}{
		"its own account": {rpc: &fakeRPC{account: accountAt(solana.TokenProgramID,
			tokenAccountData(mint, owner, token.Initialized))}, want: 1_000_000},
		"no account yet":  {rpc: &fakeRPC{notFound: true}},
		"frozen":          {rpc: &fakeRPC{account: accountAt(solana.TokenProgramID, tokenAccountData(mint, owner, token.Frozen))}},
		"another mint":    {rpc: &fakeRPC{account: accountAt(solana.TokenProgramID, tokenAccountData(stranger, owner, token.Initialized))}},
		"another program": {rpc: &fakeRPC{account: accountAt(solana.MustPublicKeyFromBase58("TokenzQdBNbLqP5VEhdkAS6EPFLC1PHnBqCXEpPxuEb"), tokenAccountData(mint, owner, token.Initialized))}},
	} {
		t.Run(name, func(t *testing.T) {
			node, err := NewNodeRPC(testCase.rpc, solanarpc.CommitmentFinalized)
			if err != nil {
				t.Fatal(err)
			}
			balance, err := node.TokenBalance(context.Background(), owner.String(), mint.String())
			if err != nil || balance != testCase.want {
				t.Fatalf("TokenBalance = %d, %v, want %d", balance, err, testCase.want)
			}
		})
	}
	node, err := NewNodeRPC(unreachableRPC{}, solanarpc.CommitmentFinalized)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := node.TokenBalance(context.Background(), owner.String(), mint.String()); err == nil {
		t.Fatal("a failed read reported a balance")
	}
}

// An operator adjustment: postings never look at holds, so the ledger can fall below them.
func (f *fixture) adjust(t *testing.T, assetID uuid.UUID, direction, amount string) {
	t.Helper()
	mustExec(t, f.db, `
		WITH audit AS (
		    INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata, occurred_at)
		    VALUES (gen_random_uuid(), 'admin_user', 'operator@example.test', 'outbound.balance.adjustment',
		            'project_asset_account', gen_random_uuid()::text, '{"safe":true}'::jsonb, now())
		    RETURNING id)
		INSERT INTO project_asset_postings (
			id, project_asset_account_id, blockchain_id, chain_asset_id, direction, amount, raw_amount,
			role, source_type, audit_event_id, created_by, effective_at)
		SELECT gen_random_uuid(), account.id, account.blockchain_id, account.chain_asset_id, ?, ?::numeric, ?,
		       'adjustment', 'operator_adjustment', audit.id, 'operator@example.test', now()
		  FROM project_asset_accounts AS account, audit
		 WHERE account.blockchain_id = ? AND account.chain_asset_id = ?`,
		direction, amount, amount, f.blockchainID, assetID)
}

// status/attempts/failure/last_error/active holds/intents
func (f *fixture) outcome(t *testing.T, withdrawalID uuid.UUID) string {
	t.Helper()
	return f.scalar(t, `
		SELECT status || '/' || attempt_count || '/' || COALESCE(failure_code, '-') || '/' ||
		       COALESCE(last_error, '-') || '/' ||
		       (SELECT count(*) FROM withdrawal_reservations WHERE withdrawal_id = w.id AND status = 'active') || '/' ||
		       (SELECT count(*) FROM signed_transaction_intents WHERE withdrawal_id = w.id)
		  FROM withdrawals AS w WHERE id = ?`, withdrawalID)
}

// Solana holds a failed send in signing; a lane that requeues with its holds leaves this state.
func (f *fixture) requeueWithHolds(t *testing.T) {
	t.Helper()
	mustExec(t, f.db, `
		UPDATE withdrawals SET status = 'queued', next_attempt_at = clock_timestamp(),
		       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
		       updated_at = clock_timestamp()
		 WHERE id = ?`, f.withdrawalID)
}

func TestASolanaPayoutKeepsAnEarlierSendsHoldsUntilItIsProvablyAbsent(t *testing.T) {
	f := newFixture(t)
	f.held(t, 100_000, 100_100)
	f.requeueWithHolds(t)
	// 100 SOL less 99: the 2.500005 still held is more than the ledger has.
	f.adjust(t, f.assetID, "debit", "99")

	node := &treasuryNode{treasury: fundedTreasury}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("a re-sign the ledger cannot cover: %v", err)
		}
		// Ingestion has not read past the blockhash's last valid height: the send could still land.
		if got := f.outcome(t, f.withdrawalID); got != "queued/2/-/insufficient_balance/2/1" {
			t.Fatalf("while the send could land = %s, want queued/2/-/insufficient_balance/2/1", got)
		}

		mustExec(t, f.db, `
			UPDATE chain_blocks SET metadata = metadata || jsonb_build_object('block_height', 100100)
			 WHERE id = (SELECT last_block_id FROM chain_sync_checkpoints
			              WHERE blockchain_id = ? AND stream = 'live:solana:canonical:v1')`, f.blockchainID)
		f.makeClaimable(t)
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("a re-sign once the send is provably absent: %v", err)
		}
	})
	if got := f.outcome(t, f.withdrawalID); got != "failed/3/insufficient_balance/insufficient_balance/0/1" {
		t.Fatalf("once the send is provably absent = %s, want failed/3/insufficient_balance/insufficient_balance/0/1", got)
	}
	if node.sent != 0 || f.signer.seq != 1 {
		t.Fatalf("signed %d and sent %d times, want only the first signing", f.signer.seq, node.sent)
	}
}

// Held back means waiting for the treasury; a payout the ledger cannot cover waits for nothing.
func TestASOLPayoutTheLedgerCannotCoverFailsAtOnceBelowTheRentFloor(t *testing.T) {
	for name, debit := range map[string]string{
		// 100 SOL less 98: short of the 2.5 payout.
		"short of the principal": "98",
		// The fee holds the same account: one lamport short of 2.5 SOL and its 5000-lamport fee.
		"a lamport short of its fee": "97.499995001",
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.adjust(t, f.assetID, "debit", debit)
			treasury := fundedTreasury
			treasury.Lamports = payoutLamports + testFee + treasuryRentExemptLamports - 1
			node := &treasuryNode{treasury: treasury}
			f.asRuntime(t, node, func(_ *Store, worker *Worker) {
				for cycle := 0; cycle < 2; cycle++ {
					if err := worker.ProcessNext(context.Background()); err != nil {
						t.Fatalf("cycle %d: %v", cycle, err)
					}
				}
			})
			if got := f.outcome(t, f.withdrawalID); got != "failed/1/insufficient_balance/insufficient_balance/0/0" {
				t.Fatalf("outcome = %s, want failed/1/insufficient_balance/insufficient_balance/0/0", got)
			}
			if f.signer.seq != 0 || node.sent != 0 {
				t.Fatalf("signed %d and sent %d for a payout the ledger cannot cover", f.signer.seq, node.sent)
			}
		})
	}
}

// Never stricter than the reservation: exactly the principal and its fee is covered, so it waits for the treasury.
func TestASOLLedgerHoldingExactlyThePayoutAndItsFeeWaitsForTheTreasury(t *testing.T) {
	f := newFixture(t)
	// 100 SOL less 97.499995: 2.5 and the 5000-lamport fee, nothing more.
	f.adjust(t, f.assetID, "debit", "97.499995")
	treasury := fundedTreasury
	treasury.Lamports = payoutLamports + testFee + treasuryRentExemptLamports - 1
	f.waitsThenPays(t, &treasuryNode{treasury: treasury})
}

// The label names the gate's wait; a payout a lamport short of its fee is not waiting for the treasury, whenever it is due.
func TestASOLPayoutShortOfItsFeeIsNeverMarkedAsWaitingForTheTreasury(t *testing.T) {
	f := newFixture(t)
	// 100 SOL less 97.499995001: a lamport short of the fixture's 2.5 and its fee, plenty for 1 SOL and its fee.
	f.adjust(t, f.assetID, "debit", "97.499995001")
	mustExec(t, f.db, `UPDATE withdrawals SET next_attempt_at = clock_timestamp() + interval '1 hour'
		WHERE id = ?`, f.withdrawalID)
	small := f.seedWithdrawalOf(t, f.assetID, 1, destinationPubkey, "1", "address")
	treasury := fundedTreasury
	treasury.Lamports = 1_000_000_000 + testFee + treasuryRentExemptLamports - 1
	f.asRuntime(t, &treasuryNode{treasury: treasury}, func(_ *Store, worker *Worker) {
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("a held-back cycle: %v", err)
		}
	})
	f.assertWaiting(t, small)
	if got := f.outcome(t, f.withdrawalID); got != "queued/0/-/-/0/0" {
		t.Fatalf("the payout short of its fee = %s, want queued/0/-/-/0/0", got)
	}
}

// Freezes a payout's own account inside its claim, as a fence landing just after the claim would.
func freezeOnClaim(t *testing.T, db *gorm.DB) (stop func()) {
	t.Helper()
	mustExec(t, db, `
		CREATE FUNCTION test_freeze_on_claim() RETURNS trigger
		LANGUAGE plpgsql SECURITY DEFINER SET search_path = public AS $$
		BEGIN
			UPDATE project_asset_accounts
			   SET status = 'frozen', status_reason_code = 'operator_frozen',
			       lock_version = lock_version + 1, updated_at = clock_timestamp()
			 WHERE chain_asset_id = NEW.chain_asset_id AND status = 'active';
			RETURN NULL;
		END $$`)
	mustExec(t, db, `
		CREATE TRIGGER test_freeze_on_claim AFTER UPDATE ON withdrawals FOR EACH ROW
		WHEN (OLD.status = 'queued' AND NEW.status = 'signing') EXECUTE FUNCTION test_freeze_on_claim()`)
	return func() { mustExec(t, db, `DROP TRIGGER test_freeze_on_claim ON withdrawals`) }
}

// A freeze after the claim is released, not failed: the claim's attempt is gone, the next one waits for the thaw.
func TestASolanaPayoutFrozenAfterItsClaimIsReleasedAndWaits(t *testing.T) {
	f := newFixture(t)
	stop := freezeOnClaim(t, f.db)
	node := &treasuryNode{treasury: fundedTreasury}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		// The release reports the freeze; the row is what must say it waits.
		_ = worker.ProcessNext(context.Background())
		stop()
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("a cycle while frozen: %v", err)
		}
		if got := f.outcome(t, f.withdrawalID); got != "queued/1/-/project_account_frozen/0/0" {
			t.Fatalf("while frozen = %s, want queued/1/-/project_account_frozen/0/0", got)
		}
		mustExec(t, f.db, `
			UPDATE project_asset_accounts SET status = 'active', status_reason_code = NULL,
			       lock_version = lock_version + 1, updated_at = clock_timestamp()
			 WHERE chain_asset_id = ?`, f.assetID)
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("once thawed: %v", err)
		}
	})
	if got := f.scalar(t, `SELECT status || '/' || attempt_count FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "broadcast/2" {
		t.Fatalf("once thawed = %s, want broadcast/2", got)
	}
	if node.sent != 1 {
		t.Fatalf("sent %d times, want once, after the thaw", node.sent)
	}
}

// A scanner fallen behind between the claim's gate and the reservation guard is back-pressure: refunded, paid later.
func TestASolanaPayoutTheReservationGuardRefusesAfterItsClaimSpendsNoAttempt(t *testing.T) {
	f := newFixture(t)
	stop := testutil.FallBehindAtReservation(t, f.db)
	node := &treasuryNode{treasury: fundedTreasury}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		for cycle := 0; cycle < 3; cycle++ {
			// The deferral reports the refusal; the row is what must say it waits.
			_ = worker.ProcessNext(context.Background())
			if got := f.outcome(t, f.withdrawalID); got != "queued/0/-/canonical_checkpoint_unavailable/0/0" {
				t.Fatalf("cycle %d = %s, want queued/0/-/canonical_checkpoint_unavailable/0/0", cycle, got)
			}
		}
		stop()
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("once the guard admits it: %v", err)
		}
	})
	if got := f.scalar(t, `SELECT status || '/' || attempt_count FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "broadcast/1" {
		t.Fatalf("once the guard admits it = %s, want broadcast/1", got)
	}
	if node.sent != 1 {
		t.Fatalf("sent %d times, want once", node.sent)
	}
}

// The treasury's token account is the mint's money it can pay: short of it, a payout waits unclaimed and named.
func TestAnSPLPayoutTheTreasuryTokenBalanceCannotCoverWaitsWithoutSpendingAnAttempt(t *testing.T) {
	f := newSPLFixture(t)
	// 2.5 tokens at 6 decimals, one unit short.
	node := &treasuryNode{treasury: fundedTreasury, tokens: 2_499_999, rent: destinationRentLamports}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		for cycle := 0; cycle < 3; cycle++ {
			if err := worker.ProcessNext(context.Background()); err != nil {
				t.Fatalf("an SPL payout waiting on the treasury's tokens failed cycle %d: %v", cycle, err)
			}
		}
		if got := f.outcome(t, f.withdrawalID); got != "queued/0/-/treasury_funds_insufficient/0/0" {
			t.Fatalf("outcome = %s, want queued/0/-/treasury_funds_insufficient/0/0", got)
		}
		if node.sent != 0 || f.signer.seq != 0 {
			t.Fatalf("signed %d and sent %d while the treasury could not fund it", f.signer.seq, node.sent)
		}

		// One unit more is exactly enough: the bound is inclusive.
		node.tokens++
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("a funded token account: %v", err)
		}
	})
	if got := f.scalar(t, `SELECT status || '/' || attempt_count FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "broadcast/1" {
		t.Fatalf("status/attempts after funding = %s, want broadcast/1", got)
	}
}

// Another in-flight SPL payout's principal is money the token account still shows but will not have.
func TestAnotherSPLPayoutsHoldComesOffTheTreasuryTokenBalance(t *testing.T) {
	f := newSPLFixture(t)
	first := f.withdrawalID
	execution := f.claim(t)
	if _, err := f.store.PrepareSignedTransaction(context.Background(), execution.Lease, f.signer,
		f.splRequest(100_000, 100_100, destinationRentLamports)); err != nil {
		t.Fatalf("prepare the first SPL payout: %v", err)
	}
	second := f.seedWithdrawal(t, f.assetID, 2, destinationPubkey)
	// Either payout fits in 4 tokens, both do not.
	node := &treasuryNode{treasury: fundedTreasury, tokens: 4_000_000, rent: destinationRentLamports}
	f.asRuntime(t, node, func(store *Store, worker *Worker) {
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("a payout behind another's hold: %v", err)
		}
		if got := f.outcome(t, second); got != "queued/0/-/treasury_funds_insufficient/0/0" {
			t.Fatalf("the second payout = %s, want queued/0/-/treasury_funds_insufficient/0/0", got)
		}

		// The fence: a replica whose gate raced the first signing claims it anyway.
		execution, err := store.Claim(context.Background(), "other-replica",
			[]uuid.UUID{f.blockchainID}, time.Minute)
		if err != nil || execution.Lease.WithdrawalID != second {
			t.Fatalf("claim ungated = %v, %v, want the waiting payout", execution, err)
		}
		treasury := fundedTreasury
		treasury.Tokens = map[uuid.UUID]uint64{f.assetID: node.tokens}
		request := f.splRequest(100_000, 100_100, destinationRentLamports)
		request.Treasury = &treasury
		signings := f.signer.seq
		if _, err := store.PrepareSignedTransaction(context.Background(), execution.Lease, f.signer,
			request); !errors.Is(err, ErrTreasuryTokensShort) {
			t.Fatalf("prepare = %v, want ErrTreasuryTokensShort", err)
		}
		if f.signer.seq != signings {
			t.Fatal("the key signed a payout the token account cannot fund")
		}
	})
	if got := f.outcome(t, first); got != "signing/1/-/-/3/1" {
		t.Fatalf("the first payout = %s, want signing/1/-/-/3/1", got)
	}
}
