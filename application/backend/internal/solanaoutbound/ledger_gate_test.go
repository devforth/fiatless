package solanaoutbound

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/gagliardetto/solana-go"
	"github.com/gagliardetto/solana-go/programs/token"
	solanarpc "github.com/gagliardetto/solana-go/rpc"
	"github.com/google/uuid"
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
	f := newFixture(t)
	// 100 SOL less 98: short of the 2.5 payout.
	f.adjust(t, f.assetID, "debit", "98")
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
