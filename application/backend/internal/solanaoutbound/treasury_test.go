package solanaoutbound

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

// The cluster's rent-exempt minimum for a data-less system account.
const treasuryRentExemptLamports = 890_880

const (
	payoutLamports = 2_500_000_000
	testFee        = 5000
	// What a payout leaves on the treasury: the rent floor and the next consolidation's two-signature fee.
	treasuryKeeps = treasuryRentExemptLamports + 2*testFee
)

var fundedTreasury = TreasuryBalance{
	Lamports:                 1_000_000_000_000,
	RentExemptLamports:       treasuryRentExemptLamports,
	TokenAccountRentLamports: uint64(destinationRentLamports),
}

type treasuryNode struct {
	treasury TreasuryBalance
	readErr  error
	rent     int64
	// Missing at no rent: an outsider funded the account's address to the minimum.
	missing bool
	// The treasury's balance of every mint, atomic, but a mint whose read fails.
	tokens    uint64
	tokenErrs map[string]error
	reads     int
	sent      int
	// A read after the claim that the node does not answer.
	rentErr error
	// The answers for another owner than the treasury: its token account, and whether it is a wallet.
	shop tokenAccountAnswer
	// The dry run's TransactionError, or no answer.
	dryRun    any
	dryRunErr error
	dryRuns   [][]byte
	// What another worker does while the node runs it.
	meanwhile func()
}

func (n *treasuryNode) Simulate(_ context.Context, transaction []byte) (any, error) {
	n.dryRuns = append(n.dryRuns, transaction)
	if n.meanwhile != nil {
		n.meanwhile()
	}
	return n.dryRun, n.dryRunErr
}

func (n *treasuryNode) Treasury(context.Context, string) (TreasuryBalance, error) {
	n.reads++
	return n.treasury, n.readErr
}

func (n *treasuryNode) TokenBalance(_ context.Context, _ string, mint string) (uint64, error) {
	if err := n.tokenErrs[mint]; err != nil {
		return 0, err
	}
	return n.tokens, nil
}

func (n *treasuryNode) Send(context.Context, string) (SendOutcome, string, error) {
	n.sent++
	return SendAccepted, "sig", nil
}

type tokenAccountAnswer struct {
	owner, notAWallet string
	rent              int64
	missing           bool
	err               error
}

func (n *treasuryNode) DestinationAccountRent(_ context.Context, owner, _ string) (int64, bool, error) {
	if n.shop.owner == owner {
		return n.shop.rent, n.shop.missing, n.shop.err
	}
	return n.rent, n.rent > 0 || n.missing, n.rentErr
}

func (n *treasuryNode) DestinationOwner(_ context.Context, owner string) error {
	if n.shop.notAWallet == owner {
		return fmt.Errorf("%w: it is an account, not a wallet", ErrDestinationAccountUnusable)
	}
	return nil
}

// Runs the lane as the role it has in production; the fixture was seeded as the owner.
func (f *fixture) asRuntime(t *testing.T, node Node, run func(store *Store, worker *Worker)) {
	t.Helper()
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store, err := NewStore(runtime)
		if err != nil {
			t.Fatalf("build the runtime store: %v", err)
		}
		worker, err := NewWorker(store, node, f.signer, WorkerConfig{
			Owner: "solana-treasury", NetworkIDs: []uuid.UUID{f.blockchainID},
			LeaseDuration: time.Minute, FeeLamports: testFee, ProviderID: "solana-rpc",
		})
		if err != nil {
			t.Fatalf("build the worker: %v", err)
		}
		run(store, worker)
	})
}

func (f *fixture) assertWaiting(t *testing.T, withdrawalID uuid.UUID) {
	t.Helper()
	got := f.scalar(t, `
		SELECT status || '/' || attempt_count || '/' || COALESCE(last_error, '-') || '/' ||
		       (SELECT count(*) FROM signed_transaction_intents WHERE withdrawal_id = w.id) || '/' ||
		       (SELECT count(*) FROM withdrawal_reservations WHERE withdrawal_id = w.id)
		  FROM withdrawals AS w WHERE id = ?`, withdrawalID)
	if want := "queued/0/" + treasuryHeldBackCode + "/0/0"; got != want {
		t.Fatalf("status/attempts/last_error/intents/holds = %s, want %s", got, want)
	}
}

func (f *fixture) waitsThenPays(t *testing.T, node *treasuryNode) {
	t.Helper()
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		for range 3 {
			if err := worker.ProcessNext(context.Background()); err != nil {
				t.Fatalf("a payout waiting on the treasury failed the cycle: %v", err)
			}
		}
		f.assertWaiting(t, f.withdrawalID)
		if node.sent != 0 || f.signer.seq != 0 {
			t.Fatalf("signed %d and sent %d while the treasury could not fund it",
				f.signer.seq, node.sent)
		}

		// One lamport more is exactly enough: the bound is inclusive.
		node.treasury.Lamports++
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("a funded payout: %v", err)
		}
	})
	if got := f.scalar(t, `SELECT status || '/' || attempt_count FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "broadcast/1" {
		t.Fatalf("status/attempts after funding = %s, want broadcast/1", got)
	}
	if node.sent != 1 {
		t.Fatalf("sent %d times after funding, want 1", node.sent)
	}
}

func TestASOLPayoutBelowTheRentExemptMinimumWaitsWithoutSpendingAnAttempt(t *testing.T) {
	f := newFixture(t)
	treasury := fundedTreasury
	treasury.Lamports = payoutLamports + testFee + treasuryKeeps - 1
	f.waitsThenPays(t, &treasuryNode{treasury: treasury})
}

// Only fee and rent are SOL here, and the rent is charged even if the account exists.
func TestATokenPayoutWaitsUntilTheTreasuryCanPayTheFeeAndTheAccountRent(t *testing.T) {
	f := newSPLFixture(t)
	treasury := fundedTreasury
	treasury.Lamports = uint64(testFee+treasuryKeeps+destinationRentLamports) - 1
	// Exactly the 2.5 tokens at 6 decimals: only the SOL is short.
	f.waitsThenPays(t, &treasuryNode{treasury: treasury, rent: destinationRentLamports, tokens: 2_500_000})
}

// Another payout's holds are lamports the balance still shows but will not have.
func TestAnotherPayoutsHoldsComeOffTheTreasuryHeadroom(t *testing.T) {
	f := newFixture(t)
	first := f.withdrawalID
	second := f.seedWithdrawal(t, f.assetID, destinationPubkey)
	treasury := fundedTreasury
	treasury.Lamports = 2*(payoutLamports+testFee) + treasuryKeeps - 1
	node := &treasuryNode{treasury: treasury}
	f.asRuntime(t, node, func(store *Store, worker *Worker) {
		for cycle := range 2 {
			if err := worker.ProcessNext(context.Background()); err != nil {
				t.Fatalf("cycle %d: %v", cycle, err)
			}
		}
		if got := f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`, first); got != "broadcast" {
			t.Fatalf("the first payout is %s, want broadcast", got)
		}
		f.assertWaiting(t, second)

		// The fence: a replica whose gate raced the first signing claims it anyway.
		execution, err := store.Claim(context.Background(), "other-replica",
			[]uuid.UUID{f.blockchainID}, time.Minute)
		if err != nil {
			t.Fatalf("claim ungated: %v", err)
		}
		if execution.Lease.WithdrawalID != second {
			t.Fatalf("claimed %s, want the waiting payout %s", execution.Lease.WithdrawalID, second)
		}
		signings := f.signer.seq
		request := f.request(100_000, 100_100)
		request.Treasury = &treasury
		_, err = store.PrepareSignedTransaction(context.Background(), execution.Lease, f.signer, request)
		if !errors.Is(err, ErrTreasuryRentFloor) ||
			!strings.Contains(err.Error(), "890880-lamport minimum") {
			t.Fatalf("prepare = %v, want ErrTreasuryRentFloor naming the minimum", err)
		}
		if f.signer.seq != signings {
			t.Fatal("the key signed a payout the treasury cannot fund")
		}
	})
	if got := f.scalar(t, `SELECT count(*)::text FROM signed_transaction_intents WHERE withdrawal_id = ?`,
		second); got != "0" {
		t.Fatalf("the refused payout has %s signed intents, want 0", got)
	}
}

// Once for the treasury figure's rent minimums, then nothing.
func TestAnIdleSolanaCycleAsksTheNodeNothing(t *testing.T) {
	f := newFixture(t)
	mustExec(t, f.db, `
		UPDATE withdrawals SET next_attempt_at = clock_timestamp() + interval '1 hour' WHERE id = ?`,
		f.withdrawalID)
	node := &treasuryNode{treasury: fundedTreasury}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		for cycle := range 3 {
			if err := worker.ProcessNext(context.Background()); err != nil {
				t.Fatalf("idle cycle %d reported %v", cycle, err)
			}
		}
	})
	if node.reads != 1 {
		t.Fatalf("three idle cycles read the treasury %d times, want once for the rent minimums", node.reads)
	}
}

// The rent minimums were read only with a payout due, so an idle lane held mainnet's in the treasury
// figure for its whole uptime. Its first cycle reads them, a payout due or not.
func TestAnIdleLaneTakesTheRentMinimumsTheNodeAnswers(t *testing.T) {
	f := newNetworkFixture(t)
	treasury := fundedTreasury
	treasury.RentExemptLamports, treasury.TokenAccountRentLamports = 650_240, 1_488_440
	f.asRuntime(t, &treasuryNode{treasury: treasury}, func(_ *Store, worker *Worker) {
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("an idle cycle: %v", err)
		}
		ceiling := worker.PayoutCeilings()[f.blockchainID]
		if ceiling.Floor.String() != "660240" || ceiling.TokenFee.String() != "1493440" {
			t.Fatalf("with no payout due the floor is %s and the token fee %s; want the node's 650240 plus a "+
				"consolidation's fee, and the fee plus its 1488440", ceiling.Floor, ceiling.TokenFee)
		}
	})
}

// A claim spends an attempt; a node that cannot answer is not a delivery, so the payout waits unclaimed.
func TestATreasuryTheSolanaNodeCannotReadWaitsWithoutSpendingAnAttempt(t *testing.T) {
	f := newFixture(t)
	node := &treasuryNode{treasury: fundedTreasury, readErr: errors.New("429 Too Many Requests")}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		// More cycles than max_attempts.
		for cycle := range 12 {
			err := worker.ProcessNext(context.Background())
			if err == nil || !strings.Contains(err.Error(), "429 Too Many Requests") {
				t.Fatalf("cycle %d = %v, want the node's error", cycle, err)
			}
		}
		if got := f.scalar(t, `
			SELECT status || '/' || attempt_count || '/' || lease_fencing_token FROM withdrawals WHERE id = ?`,
			f.withdrawalID); got != "queued/0/0" {
			t.Fatalf("status/attempts/fence = %s, want queued/0/0: nothing may be claimed", got)
		}

		node.readErr = nil
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("the node answers again: %v", err)
		}
	})
	if got := f.scalar(t, `SELECT status || '/' || attempt_count FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "broadcast/1" {
		t.Fatalf("status/attempts after the node recovered = %s, want broadcast/1", got)
	}
	if node.sent != 1 {
		t.Fatalf("sent %d times, want 1", node.sent)
	}
}

// An unanswered read after the claim is back-pressure: at a one-attempt budget's edge nothing is spent. As runtime.
func TestASolanaReadUnansweredAfterTheClaimSpendsNoAttempt(t *testing.T) {
	unanswered := errors.New("429 Too Many Requests")
	for _, test := range []struct {
		name, code, err string
		fixture         func(*testing.T) *fixture
		node            *treasuryNode
		// The scanner's newest block has no height yet: no blockhash of ours to sign under.
		unscanned bool
		// An earlier fence's dead intent must not refuse this fence's refund.
		recovered bool
	}{
		// The scanner's wait, which clears by itself: the cycle reports no failure.
		{name: "the blockhash", code: "blockhash_unavailable", fixture: newFixture,
			node: &treasuryNode{treasury: fundedTreasury}, unscanned: true},
		{name: "the destination token account", code: "destination_token_account_unknown", err: unanswered.Error(),
			fixture: newSPLFixture, node: &treasuryNode{treasury: fundedTreasury, rent: destinationRentLamports,
				tokens: 2_500_000, rentErr: unanswered}},
		{name: "the blockhash, after a recovered episode", code: "blockhash_unavailable",
			fixture: newFixture, node: &treasuryNode{treasury: fundedTreasury},
			unscanned: true, recovered: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := test.fixture(t)
			attempts := 0
			if test.recovered {
				f.held(t, 100_000, 100_100)
				if err := f.recover(t, pastExpiry, pastExpiry); err != nil {
					t.Fatalf("recover the first episode: %v", err)
				}
				f.makeClaimable(t)
				attempts = 1
			}
			if test.unscanned {
				f.recordNoHeight(t)
			}
			mustExec(t, f.db, `UPDATE withdrawals SET max_attempts = attempt_count + 1 WHERE id = ?`, f.withdrawalID)
			f.asRuntime(t, test.node, func(_ *Store, worker *Worker) {
				for cycle := range 12 {
					err := worker.ProcessNext(context.Background())
					if test.err == "" && err != nil || test.err != "" && (err == nil ||
						!strings.Contains(err.Error(), test.err)) {
						t.Fatalf("cycle %d = %v, want %q", cycle, err, test.err)
					}
				}
				if got, want := f.scalar(t, `
					SELECT status || '/' || attempt_count || '/' || last_error FROM withdrawals WHERE id = ?`,
					f.withdrawalID), fmt.Sprintf("queued/%d/%s", attempts, test.code); got != want {
					t.Fatalf("after 12 unanswered reads the payout is %s, want %s", got, want)
				}
				if test.recovered {
					// A retry signs past the first episode's window, which this node's blockhash is not.
					return
				}
				test.node.rentErr = nil
				if test.unscanned {
					f.recordIngestedHeight(t, scannedHeight)
				}
				if err := worker.ProcessNext(context.Background()); err != nil {
					t.Fatalf("the node answers again: %v", err)
				}
				if got := f.scalar(t, `SELECT status || '/' || attempt_count FROM withdrawals WHERE id = ?`,
					f.withdrawalID); got != "broadcast/1" {
					t.Fatalf("status/attempts once the node answers = %s, want broadcast/1", got)
				}
			})
		})
	}
}

// A sweep of this network in flight, holding the fee and rent the treasury pays as its fee payer.
func (f *fixture) holdSweepFee(t *testing.T, lamports int64) {
	t.Helper()
	wallet := testutil.SeedDepositWallet(t, f.db, f.blockchainID, "solana-sweep-holder")
	sweep := uuid.New()
	testutil.WithTriggersDisabled(t, f.db, "withdrawals", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO withdrawals (
				id, blockchain_id, chain_asset_id, kind, source_wallet_id, source_address,
				max_fee_atomic, amount, destination_type, destination_address, fee_policy, status,
				next_attempt_at, requested_by)
			SELECT ?, wallet.blockchain_id, ?, 'sweep', wallet.id, wallet.address, ?, 1, 'address',
			       signer.main_address, 'normal', 'queued', clock_timestamp() + interval '1 hour', 'solana-sweep-test'
			  FROM deposit_wallets AS wallet
			  JOIN chain_signer_bindings AS signer ON signer.blockchain_id = wallet.blockchain_id
			 WHERE wallet.id = ?`, sweep, f.nativeAssetID, lamports, wallet)
	})
	amount := decimal.NewFromInt(lamports).Shift(-lamportDecimals).String()
	testutil.WithTriggersDisabled(t, f.db, "withdrawal_reservations", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO withdrawal_reservations (
				id, withdrawal_id, ledger_account_id, blockchain_id, chain_asset_id, purpose, generation,
				amount, status, withdrawal_fencing_token, reservation_token, reserved_by)
			SELECT gen_random_uuid(), ?, account.id, account.blockchain_id, account.chain_asset_id, 'network_fee', 1,
			       ?::numeric, 'active', 1, gen_random_uuid(), 'solana-sweep-test'
			  FROM ledger_accounts AS account WHERE account.blockchain_id = ? AND account.chain_asset_id = ?`,
			sweep, amount, f.blockchainID, f.nativeAssetID)
	})
}

// The treasury pays every sweep's fee, and the first SPL sweep of a mint its own token account.
func TestASweepsFeeHoldComesOffTheTreasuryHeadroom(t *testing.T) {
	f := newFixture(t)
	const sweepFee = destinationRentLamports + 2*testFee
	f.holdSweepFee(t, sweepFee)

	treasury := fundedTreasury
	treasury.Lamports = uint64(payoutLamports + testFee + treasuryKeeps + sweepFee - 1)
	f.waitsThenPays(t, &treasuryNode{treasury: treasury})
}

// The overview's payable holds back what this gate does: the fee, the rent floor with a consolidation's fee, and a
// token account's rent.
func TestThePayoutCeilingIsTheConfiguredFeeAndTheRentFloor(t *testing.T) {
	networkID := uuid.New()
	ceilings := (&Worker{config: WorkerConfig{NetworkIDs: []uuid.UUID{networkID}, FeeLamports: testFee}}).PayoutCeilings()
	ceiling, ok := ceilings[networkID]
	if !ok || len(ceilings) != 1 || ceiling.Fee.String() != "5000" || ceiling.TokenFee.String() != "2044280" ||
		ceiling.LedgerFee.String() != "5000" || ceiling.Floor.String() != "900880" {
		t.Fatalf("ceilings = %+v, want the fee, the fee plus a token account's rent, and the rent floor with a "+
			"consolidation's fee", ceilings)
	}
	if (*Worker)(nil).PayoutCeilings() != nil {
		t.Fatal("a network without the lane has a ceiling")
	}
}

// No fee setting: the shipped payout lane holds Solana's base fee, the constant the sweep lane prices with too.
func TestBothLanesPayTheSolanaBaseFee(t *testing.T) {
	if fee := (TaskConfig{}).WorkerConfig(uuid.New()).FeeLamports; fee != 5000 || LamportsPerSignature != 5000 {
		t.Fatalf("the payout lane holds %d lamports a signature and the shared constant is %d, want Solana's 5000",
			fee, LamportsPerSignature)
	}
}

// Devnet's minimums fell to 650,240 and 1,488,440; the payable figure takes the node's answer.
func TestThePayoutCeilingTakesTheRentMinimumsTheNodeLastAnswered(t *testing.T) {
	f := newFixture(t)
	treasury := fundedTreasury
	treasury.RentExemptLamports, treasury.TokenAccountRentLamports = 650_240, 1_488_440
	f.asRuntime(t, &treasuryNode{treasury: treasury}, func(_ *Store, worker *Worker) {
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("the payout's cycle: %v", err)
		}
		ceiling := worker.PayoutCeilings()[f.blockchainID]
		if ceiling.Floor.String() != "660240" || ceiling.TokenFee.String() != "1493440" {
			t.Fatalf("floor %s, token fee %s; want the node's 650240 plus a consolidation's fee, and the fee plus "+
				"its 1488440", ceiling.Floor, ceiling.TokenFee)
		}
	})
}

// The node is read for a token payout only while the claim would take it: a waiting or spent one leaves the lane idle.
func TestOnlyADueSolanaPayoutIsReadFor(t *testing.T) {
	f := newSPLFixture(t)
	read := func() (due bool, tokens int) {
		t.Helper()
		networks := []uuid.UUID{f.blockchainID}
		due, err := f.store.hasDueWithdrawal(t.Context(), networks, false)
		if err != nil {
			t.Fatal(err)
		}
		assets, err := f.store.dueSPLAssets(t.Context(), networks, false)
		if err != nil {
			t.Fatal(err)
		}
		return due, len(assets)
	}
	if due, tokens := read(); !due || tokens != 1 {
		t.Fatalf("a due token payout: due %v and %d tokens to read, want true and 1", due, tokens)
	}
	for name, set := range map[string]string{
		"waiting": `next_attempt_at = clock_timestamp() + interval '1 hour', attempt_count = 0`,
		"spent":   `next_attempt_at = clock_timestamp(), attempt_count = max_attempts`,
	} {
		testutil.WithTriggersDisabled(t, f.db, "withdrawals", func(tx *gorm.DB) {
			mustExec(t, tx, `UPDATE withdrawals SET last_attempt_at = clock_timestamp(), `+set)
		})
		if due, tokens := read(); due || tokens != 0 {
			t.Fatalf("a %s token payout: due %v and %d tokens to read, want none", name, due, tokens)
		}
	}
}
