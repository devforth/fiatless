package evmoutbound

import (
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/withdrawalreaper"

	"github.com/ethereum/go-ethereum/common"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

const (
	// testOutboundPolicy's MaximumTotalFeeAtomic: no fee the lane signs can hold more.
	feeCeilingWei = 100_000_000_000_000_000
	oneEther      = 1_000_000_000_000_000_000
	// 1.25 tokens of six decimals.
	tokenPayoutAtomic = 1_250_000
	// seedHealthyEVMCheckpoint's last block.
	checkpointBlock = "0x1111111111111111111111111111111111111111111111111111111111111111"
)

// Runs the lane as the role it has in production; the fixture was seeded as the owner.
func asRuntime(
	t *testing.T, fixture preparationFixture, nodes map[uuid.UUID]NodeRPC, run func(*Worker),
) {
	t.Helper()
	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store, err := NewStore(runtime)
		if err != nil {
			t.Fatalf("build the runtime store: %v", err)
		}
		networks := make(map[uuid.UUID]Network, len(nodes))
		for networkID, node := range nodes {
			network := Network{
				Provider: preparationProviderID, Node: node,
				Signer: testWallet(t, strings.Repeat("1", 64)), Policy: testOutboundPolicy(),
			}
			if networkID == fixture.blockchainID {
				network.DepositKeys = fixture.keys
			}
			networks[networkID] = network
		}
		worker, err := newWorker(store, "evm-treasury-worker", 2*time.Minute, time.Second, networks)
		if err != nil {
			t.Fatalf("build the worker: %v", err)
		}
		run(worker)
	})
}

func cycle(t *testing.T, worker *Worker, cycles int) {
	t.Helper()
	for index := range cycles {
		if err := worker.ProcessNext(t.Context()); err != nil {
			t.Fatalf("cycle %d: %v", index, err)
		}
	}
}

func payoutState(t *testing.T, fixture preparationFixture, withdrawalID uuid.UUID) string {
	t.Helper()
	var state string
	if err := fixture.db.Raw(`
		SELECT status || '/' || attempt_count || '/' || COALESCE(last_error, '-') || '/' ||
		       (SELECT count(*) FROM signed_transaction_intents WHERE withdrawal_id = w.id) || '/' ||
		       (SELECT count(*) FROM withdrawal_reservations WHERE withdrawal_id = w.id)
		  FROM withdrawals AS w WHERE id = ?`, withdrawalID).Scan(&state).Error; err != nil {
		t.Fatal(err)
	}
	return state
}

// payoutState with a wait for treasury funds named first, as the merchant API and the console read it.
func waitState(t *testing.T, fixture preparationFixture, withdrawalID uuid.UUID) string {
	t.Helper()
	var state string
	if err := fixture.db.Raw(`
		SELECT status || '/' || attempt_count || '/' ||
		       CASE WHEN `+sqlfrag.TreasuryShort("w")+` THEN 'treasury_short' ELSE COALESCE(last_error, '-') END || '/' ||
		       (SELECT count(*) FROM signed_transaction_intents WHERE withdrawal_id = w.id) || '/' ||
		       (SELECT count(*) FROM withdrawal_reservations WHERE withdrawal_id = w.id)
		  FROM withdrawals AS w WHERE id = ?`, withdrawalID).Scan(&state).Error; err != nil {
		t.Fatal(err)
	}
	return state
}

// The payout's waiting_reason as the public API reads it, as the runtime role; "" for null.
func apiWaitingReason(t *testing.T, db *gorm.DB, blockchainID, withdrawalID uuid.UUID) string {
	t.Helper()
	var reason string
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store, err := repositories.NewSQLExternalAPIStore(runtime, []uuid.UUID{blockchainID},
			nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		record, err := store.GetWithdrawal(t.Context(), withdrawalID)
		if err != nil {
			t.Fatal(err)
		}
		if record.WaitingReason != nil {
			reason = string(*record.WaitingReason)
		}
	})
	return reason
}

// An EVM treasury sends one transaction at a time: the payout behind one in flight waits, and the API says why.
func TestAPayoutBehindAnotherInFlightWaitsOnTheBusyTreasury(t *testing.T) {
	t.Parallel()
	fixture := seedPreparationFixture(t)
	first := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "1.0")
	second := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "1.0")
	fundPreparationAccount(t, fixture, fixture.nativeAssetID, "5")
	node := &fakeOutboundNode{gasPrice: big.NewInt(1_000_000_000)}
	asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node}, func(worker *Worker) {
		cycle(t, worker, 2)
	})
	if got := payoutState(t, fixture, first); !strings.HasPrefix(got, "broadcast/1/") || len(node.sent) != 1 {
		t.Fatalf("the first payout is %s after %d sends, want broadcast once", got, len(node.sent))
	}
	if got := payoutState(t, fixture, second); got != "queued/0/-/0/0" {
		t.Fatalf("the second payout is %s, want queued and unclaimed", got)
	}
	if reason := apiWaitingReason(t, fixture.db, fixture.blockchainID, second); reason != "treasury_busy" {
		t.Fatalf("the payout behind one in flight waits for %q, want treasury_busy", reason)
	}
	if reason := apiWaitingReason(t, fixture.db, fixture.blockchainID, first); reason != "" {
		t.Fatalf("the payout in flight waits for %q, want none", reason)
	}
}

// Behind a payout in flight, one the treasury cannot fund waits for funds: the first confirming frees none.
func TestAnUnfundablePayoutBehindAnotherInFlightWaitsOnTheTreasury(t *testing.T) {
	t.Parallel()
	fixture := seedPreparationFixture(t)
	first := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "1.0")
	second := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "2.0")
	fundPreparationAccount(t, fixture, fixture.nativeAssetID, "5")
	// The first payout and its fee ceiling, not the second.
	node := &fakeOutboundNode{gasPrice: big.NewInt(1_000_000_000), native: big.NewInt(1_500_000_000_000_000_000)}
	asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node}, func(worker *Worker) {
		cycle(t, worker, 2)
	})
	if got := payoutState(t, fixture, first); !strings.HasPrefix(got, "broadcast/1/") {
		t.Fatalf("the first payout is %s, want broadcast", got)
	}
	if got := waitState(t, fixture, second); got != "queued/0/treasury_short/0/0" {
		t.Fatalf("the second payout is %s, want held back unclaimed", got)
	}
	if reason := apiWaitingReason(t, fixture.db, fixture.blockchainID, second); reason != "treasury_underfunded" {
		t.Fatalf("the unfundable payout behind one in flight waits for %q, want treasury_underfunded", reason)
	}
}

func assertWaiting(t *testing.T, fixture preparationFixture, withdrawalID uuid.UUID) {
	t.Helper()
	if got, want := waitState(t, fixture, withdrawalID), "queued/0/treasury_short/0/0"; got != want {
		t.Fatalf("status/attempts/wait/intents/holds = %s, want %s", got, want)
	}
}

func parkPayout(t *testing.T, fixture preparationFixture, withdrawalID uuid.UUID) {
	t.Helper()
	if err := fixture.db.Exec(`
		UPDATE withdrawals SET next_attempt_at = clock_timestamp() + interval '1 hour'
		 WHERE id = ?`, withdrawalID).Error; err != nil {
		t.Fatal(err)
	}
}

// Waits while one unit short, pays at exactly enough: the bound is inclusive.
func waitsThenPays(
	t *testing.T, fixture preparationFixture, withdrawalID uuid.UUID, node *fakeOutboundNode, fund func(),
) {
	t.Helper()
	asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node}, func(worker *Worker) {
		cycle(t, worker, 3)
		assertWaiting(t, fixture, withdrawalID)
		if len(node.sent) != 0 {
			t.Fatalf("sent %d times while the treasury could not fund it", len(node.sent))
		}
		fund()
		cycle(t, worker, 1)
	})
	if got := payoutState(t, fixture, withdrawalID); !strings.HasPrefix(got, "broadcast/1/") {
		t.Fatalf("status/attempts once fundable = %s, want broadcast/1", got)
	}
	if len(node.sent) != 1 {
		t.Fatalf("sent %d times once fundable, want 1", len(node.sent))
	}
}

// Every read is the treasury's, at the scanner's newest block; contract is the token read's.
func assertTreasuryReads(t *testing.T, fixture preparationFixture, node *fakeOutboundNode, contract string) {
	t.Helper()
	tokenReads := 0
	for _, read := range node.balanceReads {
		if read.account != common.HexToAddress(fixture.signerAddress) ||
			read.block != common.HexToHash(checkpointBlock) {
			t.Fatalf("read %+v, want the treasury %s at block %s", read, fixture.signerAddress, checkpointBlock)
		}
		if read.contract != (common.Address{}) {
			tokenReads++
			if read.contract != common.HexToAddress(contract) {
				t.Fatalf("token read at %s, want the payout's contract %s", read.contract.Hex(), contract)
			}
		}
	}
	if (contract != "") != (tokenReads > 0) {
		t.Fatalf("%d token reads, want them exactly when a token payout is due", tokenReads)
	}
}

func fund(balance *big.Int) func() {
	return func() { balance.Add(balance, big.NewInt(1)) }
}

func TestANativePayoutTheTreasuryCannotFundWaitsWithoutSpendingAnAttempt(t *testing.T) {
	t.Parallel()
	fixture := seedPreparationFixture(t)
	withdrawalID := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "1.0")
	fundPreparationAccount(t, fixture, fixture.nativeAssetID, "5")
	// Covered but not due, so unread: it must not be marked as waiting on the treasury.
	parked := createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "1.25")
	fundPreparationAccount(t, fixture, fixture.tokenAssetID, "100")
	parkPayout(t, fixture, parked)
	node := &fakeOutboundNode{gasPrice: big.NewInt(1_000_000_000),
		native: big.NewInt(oneEther + feeCeilingWei - 1)}
	waitsThenPays(t, fixture, withdrawalID, node, fund(node.native))
	assertTreasuryReads(t, fixture, node, "")
	if got := payoutState(t, fixture, parked); got != "queued/0/-/0/0" {
		t.Fatalf("a payout whose asset was never read is %s, want queued/0/-/0/0", got)
	}
}

func TestAnERC20PayoutTheTreasuryCannotFundWaitsWithoutSpendingAnAttempt(t *testing.T) {
	t.Parallel()
	fixture := seedPreparationFixture(t)
	withdrawalID := createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "1.25")
	fundPreparationAccount(t, fixture, fixture.tokenAssetID, "100")
	fundPreparationAccount(t, fixture, fixture.nativeAssetID, "1")
	node := &fakeOutboundNode{gasPrice: big.NewInt(1_000_000_000),
		tokens: big.NewInt(tokenPayoutAtomic - 1)}
	waitsThenPays(t, fixture, withdrawalID, node, fund(node.tokens))
	assertTreasuryReads(t, fixture, node, storeContract)
}

// The treasury pays the fee in the native asset, up to the network's fee ceiling.
func TestAnERC20PayoutWaitsUntilTheTreasuryCanPayItsFee(t *testing.T) {
	t.Parallel()
	fixture := seedPreparationFixture(t)
	withdrawalID := createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "1.25")
	fundPreparationAccount(t, fixture, fixture.tokenAssetID, "100")
	fundPreparationAccount(t, fixture, fixture.nativeAssetID, "1")
	node := &fakeOutboundNode{gasPrice: big.NewInt(1_000_000_000),
		tokens: big.NewInt(tokenPayoutAtomic), native: big.NewInt(feeCeilingWei - 1)}
	waitsThenPays(t, fixture, withdrawalID, node, fund(node.native))
}

// Not held back; claimed and failed on its first attempt with nothing signed.
func TestAnEVMPayoutTheLedgerCannotCoverFailsAtOnceEvenWhenTheTreasuryCannotFundIt(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name           string
		token          bool
		amount, ledger string
		// An ERC-20 payout's fee ledger; empty leaves the network with no native account.
		native string
	}{
		{"short of the principal", false, "1.0", "0.5", ""},
		{"ERC-20 short of the principal", true, "1.25", "1.0", "1"},
		// The fee holds at least one wei, so nothing left after the principal certainly cannot pay it.
		{"nothing left for the fee", false, "1.0", "1.0", ""},
		// A missing account is a shortfall, not a fence.
		{"ERC-20 with no native account for its fee", true, "1.25", "100", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := seedPreparationFixture(t)
			asset := fixture.nativeAssetID
			if test.token {
				asset = fixture.tokenAssetID
				if test.native != "" {
					fundPreparationAccount(t, fixture, fixture.nativeAssetID, test.native)
				}
			}
			withdrawalID := createPreparationWithdrawal(t, fixture, asset, test.amount)
			fundPreparationAccount(t, fixture, asset, test.ledger)
			node := &fakeOutboundNode{gasPrice: big.NewInt(1_000_000_000),
				native: big.NewInt(0), tokens: big.NewInt(0)}
			asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node},
				func(worker *Worker) { cycle(t, worker, 1) })
			var got string
			if err := fixture.db.Raw(`
				SELECT status || '/' || attempt_count || '/' || COALESCE(failure_code, '-') || '/' ||
				       (SELECT count(*) FROM signed_transaction_intents WHERE withdrawal_id = w.id)
				  FROM withdrawals AS w WHERE id = ?`, withdrawalID).Scan(&got).Error; err != nil {
				t.Fatal(err)
			}
			if want := "failed/1/insufficient_balance/0"; got != want {
				t.Fatalf("status/attempts/failure/intents = %s, want %s", got, want)
			}
			if len(node.calls) != 0 {
				t.Fatalf("asked the node to estimate %d times for a payout the ledger cannot cover", len(node.calls))
			}
		})
	}
}

// A transfer the node refuses spends its attempt; the lane requeues the last one and the reaper fails it as
// attempts_exhausted, as on every lane, keeping why that attempt ended.
func TestAnEVMPayoutOutOfAttemptsBeforeSigningEndsAttemptsExhausted(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		node *fakeOutboundNode
	}{
		{"the transfer reverts", &fakeOutboundNode{gasPrice: big.NewInt(1_000_000_000), estimateErr: revertedCall{}}},
		// 500,000 at the 1.2 headroom is past testOutboundPolicy's 500,000 gas ceiling.
		{"its gas is past the ceiling", &fakeOutboundNode{gasPrice: big.NewInt(1_000_000_000), gasLimit: 500_000}},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := seedPreparationFixture(t)
			withdrawalID := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "1.0")
			fundPreparationAccount(t, fixture, fixture.nativeAssetID, "2")
			if err := fixture.db.Exec(`UPDATE withdrawals SET max_attempts = 1 WHERE id = ?`, withdrawalID).Error; err != nil {
				t.Fatal(err)
			}
			asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: test.node},
				func(worker *Worker) { cycle(t, worker, 1) })

			outcome := func() string {
				var got string
				if err := fixture.db.Raw(`
					SELECT status || '/' || COALESCE(failure_code, '-') || '/' || COALESCE(last_error, '-')
					  FROM withdrawals WHERE id = ?`, withdrawalID).Scan(&got).Error; err != nil {
					t.Fatal(err)
				}
				return got
			}
			if got, want := outcome(), "queued/-/rpc_estimate_refused"; got != want {
				t.Fatalf("after the lane: status/failure/last error = %s, want %s", got, want)
			}
			testutil.MustExec(t, fixture.db, `UPDATE withdrawals SET next_attempt_at = clock_timestamp() WHERE id = ?`,
				withdrawalID)
			reaper, err := withdrawalreaper.NewStore(fixture.db)
			if err != nil {
				t.Fatal(err)
			}
			if failed, err := reaper.FailExhausted(t.Context(), []uuid.UUID{fixture.blockchainID}, 10); err != nil ||
				failed != 1 {
				t.Fatalf("the reaper failed %d (%v), want the spent payout", failed, err)
			}
			if got, want := outcome(), "failed/attempts_exhausted/rpc_estimate_refused"; got != want {
				t.Fatalf("status/failure/last error = %s, want %s", got, want)
			}
			var events []string
			if err := fixture.db.Raw(`
				SELECT event_type || '/' || COALESCE(payload->'failure'->>'code', '-') FROM outbox_events
				 WHERE aggregate_id = ? AND event_type = 'payout.failed'`, withdrawalID.String()).
				Scan(&events).Error; err != nil {
				t.Fatal(err)
			}
			if len(events) != 1 || events[0] != "payout.failed/attempts_exhausted" {
				t.Fatalf("terminal events = %v, want exactly one payout.failed with attempts_exhausted", events)
			}
		})
	}
}

// An unanswered estimate is back-pressure: at a one-attempt budget's edge, cycle after cycle, nothing is spent.
func TestARateLimitedEstimateSpendsNoAttempt(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		node *fakeOutboundNode
	}{
		{"the estimate is rate-limited", &fakeOutboundNode{gasPrice: big.NewInt(1_000_000_000),
			estimateErr: gethrpc.HTTPError{StatusCode: 429, Status: "429 Too Many Requests"}}},
		{"the head read times out", &fakeOutboundNode{gasPrice: big.NewInt(1_000_000_000),
			headerErr: errors.New("context deadline exceeded")}},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := seedPreparationFixture(t)
			withdrawalID := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "1.0")
			fundPreparationAccount(t, fixture, fixture.nativeAssetID, "2")
			if err := fixture.db.Exec(`UPDATE withdrawals SET max_attempts = 1 WHERE id = ?`, withdrawalID).Error; err != nil {
				t.Fatal(err)
			}
			asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: test.node}, func(worker *Worker) {
				worker.retryDelay = 0
				cycle(t, worker, 12)
				if got, want := payoutState(t, fixture, withdrawalID), "queued/0/rpc_estimate_failed/0/0"; got != want {
					t.Fatalf("after 12 unanswered estimates the payout is %s, want %s", got, want)
				}
				test.node.estimateErr, test.node.headerErr = nil, nil
				cycle(t, worker, 1)
			})
			if got := payoutState(t, fixture, withdrawalID); !strings.HasPrefix(got, "broadcast/1/") {
				t.Fatalf("status/attempts once the node answers = %s, want broadcast/1", got)
			}
		})
	}
}

// A ledger the reservation would accept is covered: a stricter gate would release it to be signed.
func TestTheEVMGateIsNeverStricterThanTheReservation(t *testing.T) {
	t.Parallel()
	t.Run("ERC-20: a ledger holding exactly the amount", func(t *testing.T) {
		fixture := seedPreparationFixture(t)
		withdrawalID := createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "1.25")
		fundPreparationAccount(t, fixture, fixture.tokenAssetID, "1.25")
		fundPreparationAccount(t, fixture, fixture.nativeAssetID, "1")
		node := &fakeOutboundNode{gasPrice: big.NewInt(1_000_000_000), tokens: big.NewInt(0)}
		asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node},
			func(worker *Worker) { cycle(t, worker, 2) })
		assertWaiting(t, fixture, withdrawalID)
	})
	t.Run("native: a fee's worth left after the principal", func(t *testing.T) {
		fixture := seedPreparationFixture(t)
		withdrawalID := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "1.0")
		fundPreparationAccount(t, fixture, fixture.nativeAssetID, "1.01")
		node := &fakeOutboundNode{gasPrice: big.NewInt(1_000_000_000), native: big.NewInt(0)}
		asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node},
			func(worker *Worker) { cycle(t, worker, 2) })
		assertWaiting(t, fixture, withdrawalID)
	})
}

// A claim spends an attempt; a node that cannot answer is not a delivery, so the payout waits unclaimed.
func TestATreasuryTheEVMNodeCannotReadWaitsWithoutSpendingAnAttempt(t *testing.T) {
	t.Parallel()
	fixture := seedPreparationFixture(t)
	covered := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "1.0")
	fundPreparationAccount(t, fixture, fixture.nativeAssetID, "5")
	// Readable, but its fee is native: it waits too, and is not marked as a treasury hold.
	token := createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "1.25")
	fundPreparationAccount(t, fixture, fixture.tokenAssetID, "100")
	// The ledger cannot cover it, yet nothing is claimed while the treasury is unread.
	uncovered := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "50")
	node := &fakeOutboundNode{gasPrice: big.NewInt(1_000_000_000),
		nativeErr: errors.New("429 Too Many Requests")}
	asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node}, func(worker *Worker) {
		// More cycles than max_attempts.
		for index := range 12 {
			err := worker.ProcessNext(t.Context())
			if err == nil || !strings.Contains(err.Error(), "429 Too Many Requests") {
				t.Fatalf("cycle %d = %v, want the node's error", index, err)
			}
		}
		for _, id := range []uuid.UUID{covered, token, uncovered} {
			if got := payoutState(t, fixture, id); got != "queued/0/-/0/0" {
				t.Fatalf("status/attempts/last_error/intents/holds = %s, want queued/0/-/0/0: nothing may be claimed", got)
			}
		}
		node.nativeErr = nil
		cycle(t, worker, 1)
	})
	if got := payoutState(t, fixture, covered); !strings.HasPrefix(got, "broadcast/1/") {
		t.Fatalf("the covered payout once the node answers is %s, want broadcast/1", got)
	}
}

// A contract whose balanceOf fails holds back its own payouts, not the native ones.
func TestATokenTheEVMNodeCannotReadHoldsBackOnlyItsOwnPayouts(t *testing.T) {
	t.Parallel()
	fixture := seedPreparationFixture(t)
	native := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "1.0")
	fundPreparationAccount(t, fixture, fixture.nativeAssetID, "5")
	token := createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "1.25")
	fundPreparationAccount(t, fixture, fixture.tokenAssetID, "100")
	node := &fakeOutboundNode{gasPrice: big.NewInt(1_000_000_000),
		tokenErr: errors.New("execution reverted")}
	asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node}, func(worker *Worker) {
		for index := range 2 {
			err := worker.ProcessNext(t.Context())
			if err == nil || !strings.Contains(err.Error(), "execution reverted") {
				t.Fatalf("cycle %d = %v, want the token read's error", index, err)
			}
		}
	})
	if got := payoutState(t, fixture, native); !strings.HasPrefix(got, "broadcast/1/") {
		t.Fatalf("the native payout is %s, want broadcast/1", got)
	}
	if got := payoutState(t, fixture, token); got != "queued/0/-/0/0" {
		t.Fatalf("the unread token's payout is %s, want queued/0/-/0/0 (unclaimed, not marked)", got)
	}
}

func TestAnIdleEVMCycleAsksTheNodeNothing(t *testing.T) {
	t.Parallel()
	fixture := seedPreparationFixture(t)
	withdrawalID := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "1.0")
	fundPreparationAccount(t, fixture, fixture.nativeAssetID, "5")
	parkPayout(t, fixture, withdrawalID)
	node := &fakeOutboundNode{gasPrice: big.NewInt(1_000_000_000)}
	asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node},
		func(worker *Worker) { cycle(t, worker, 1) })
	if len(node.balanceReads) != 0 {
		t.Fatalf("an idle cycle read the treasury %d times", len(node.balanceReads))
	}
}

// One worker serves every EVM network: a node outage on one must not stall the others' payouts.
func TestOneEVMNetworkWhoseTreasuryCannotBeReadDoesNotStallAnother(t *testing.T) {
	t.Parallel()
	down := seedPreparationFixture(t)
	up := seedPreparationNetwork(t, down.db, "8454")
	stalled := createPreparationWithdrawal(t, down, down.nativeAssetID, "1.0")
	fundPreparationAccount(t, down, down.nativeAssetID, "5")
	uncovered := createPreparationWithdrawal(t, down, down.nativeAssetID, "50")
	paid := createPreparationWithdrawal(t, up, up.nativeAssetID, "1.0")
	fundPreparationAccount(t, up, up.nativeAssetID, "5")
	downNode := &fakeOutboundNode{gasPrice: big.NewInt(1_000_000_000),
		nativeErr: errors.New("503 Service Unavailable")}
	upNode := &fakeOutboundNode{gasPrice: big.NewInt(1_000_000_000)}
	asRuntime(t, down, map[uuid.UUID]NodeRPC{down.blockchainID: downNode, up.blockchainID: upNode},
		func(worker *Worker) {
			err := worker.ProcessNext(t.Context())
			if err == nil || !strings.Contains(err.Error(), "503 Service Unavailable") {
				t.Fatalf("the cycle = %v, want the unread network's error", err)
			}
		})
	for _, id := range []uuid.UUID{stalled, uncovered} {
		if got := payoutState(t, down, id); got != "queued/0/-/0/0" {
			t.Fatalf("a payout on the unread network is %s, want queued/0/-/0/0", got)
		}
	}
	if got := payoutState(t, up, paid); !strings.HasPrefix(got, "broadcast/1/") {
		t.Fatalf("the readable network's payout is %s, want broadcast/1", got)
	}
}

// Held back is not head of line: a younger payout the treasury can fund goes first.
func TestAPayoutTheEVMTreasuryCannotFundDoesNotBlockOneItCan(t *testing.T) {
	t.Parallel()
	fixture := seedPreparationFixture(t)
	large := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "1.0")
	small := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "0.2")
	fundPreparationAccount(t, fixture, fixture.nativeAssetID, "5")
	// 0.2 ETH and the fee ceiling fit; the older 1.0 ETH and the ceiling do not.
	node := &fakeOutboundNode{gasPrice: big.NewInt(1_000_000_000),
		native: big.NewInt(600_000_000_000_000_000)}
	asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node},
		func(worker *Worker) { cycle(t, worker, 2) })
	assertWaiting(t, fixture, large)
	if got := payoutState(t, fixture, small); !strings.HasPrefix(got, "broadcast/1/") {
		t.Fatalf("the younger payout is %s, want broadcast/1", got)
	}
}

// The fence: the lane claims nothing while a payout is in flight, even when a stale balance covers it.
func TestTwoEVMPayoutsThatFitAloneButNotTogetherAreNeverBothSigned(t *testing.T) {
	t.Parallel()
	fixture := seedPreparationFixture(t)
	first := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "1.0")
	second := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "1.0")
	fundPreparationAccount(t, fixture, fixture.nativeAssetID, "5")
	// Either fits alone; the first is not yet on chain, so the node still shows its amount.
	node := &fakeOutboundNode{gasPrice: big.NewInt(1_000_000_000),
		native: big.NewInt(2*(oneEther+feeCeilingWei) - 1)}
	asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node},
		func(worker *Worker) { cycle(t, worker, 3) })
	if got := payoutState(t, fixture, first); !strings.HasPrefix(got, "broadcast/1/") {
		t.Fatalf("the first payout is %s, want broadcast/1", got)
	}
	if got := payoutState(t, fixture, second); got != "queued/0/-/0/0" {
		t.Fatalf("the second payout is %s while the first is in flight, want queued/0/-/0/0", got)
	}
	if len(node.sent) != 1 {
		t.Fatalf("sent %d times, want only the first payout", len(node.sent))
	}
}

func setFrozen(t *testing.T, fixture preparationFixture, assetID uuid.UUID, frozen bool) {
	t.Helper()
	status, reason := "active", any(nil)
	if frozen {
		status, reason = "frozen", "operator_frozen"
	}
	if err := fixture.db.Exec(`
		UPDATE ledger_accounts SET status = ?, status_reason_code = ?,
		       lock_version = lock_version + 1, updated_at = clock_timestamp()
		 WHERE blockchain_id = ? AND chain_asset_id = ?`,
		status, reason, fixture.blockchainID, assetID).Error; err != nil {
		t.Fatal(err)
	}
}

// Freezes a payout's own account inside its claim, as a fence landing just after the claim would.
func freezeOnClaim(t *testing.T, fixture preparationFixture) (stop func()) {
	t.Helper()
	for _, statement := range []string{`
		CREATE FUNCTION test_freeze_on_claim() RETURNS trigger
		LANGUAGE plpgsql SECURITY DEFINER SET search_path = public AS $$
		BEGIN
			UPDATE ledger_accounts
			   SET status = 'frozen', status_reason_code = 'operator_frozen',
			       lock_version = lock_version + 1, updated_at = clock_timestamp()
			 WHERE chain_asset_id = NEW.chain_asset_id AND status = 'active';
			RETURN NULL;
		END $$`, `
		CREATE TRIGGER test_freeze_on_claim AFTER UPDATE ON withdrawals FOR EACH ROW
		WHEN (OLD.status = 'queued' AND NEW.status = 'signing') EXECUTE FUNCTION test_freeze_on_claim()`,
	} {
		if err := fixture.db.Exec(statement).Error; err != nil {
			t.Fatal(err)
		}
	}
	return func() {
		if err := fixture.db.Exec(`DROP TRIGGER test_freeze_on_claim ON withdrawals`).Error; err != nil {
			t.Fatal(err)
		}
	}
}

// A reorg fence freezes an account and lifts: the payout waits unclaimed through it and pays once it thaws.
func TestAnEVMPayoutWhoseAccountIsFrozenWaitsUnclaimedAndPaysOnceItThaws(t *testing.T) {
	t.Parallel()
	fixture := seedPreparationFixture(t)
	withdrawalID := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "1.0")
	fundPreparationAccount(t, fixture, fixture.nativeAssetID, "5")
	setFrozen(t, fixture, fixture.nativeAssetID, true)
	node := &fakeOutboundNode{gasPrice: big.NewInt(1_000_000_000)}
	asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node}, func(worker *Worker) {
		cycle(t, worker, 2)
		if got := payoutState(t, fixture, withdrawalID); got != "queued/0/-/0/0" {
			t.Fatalf("while frozen = %s, want queued/0/-/0/0", got)
		}
		setFrozen(t, fixture, fixture.nativeAssetID, false)
		cycle(t, worker, 1)
	})
	if got := payoutState(t, fixture, withdrawalID); !strings.HasPrefix(got, "broadcast/1/") {
		t.Fatalf("once thawed = %s, want broadcast/1", got)
	}
}

// A freeze after the claim is back-pressure: requeued with its attempt refunded, the next claim waits for the thaw.
func TestAnEVMPayoutFrozenAfterItsClaimIsRequeuedAndWaits(t *testing.T) {
	t.Parallel()
	fixture := seedPreparationFixture(t)
	withdrawalID := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "1.0")
	fundPreparationAccount(t, fixture, fixture.nativeAssetID, "5")
	stop := freezeOnClaim(t, fixture)
	due := func() {
		if err := fixture.db.Exec(`UPDATE withdrawals SET next_attempt_at = clock_timestamp() WHERE id = ?`,
			withdrawalID).Error; err != nil {
			t.Fatal(err)
		}
	}
	node := &fakeOutboundNode{gasPrice: big.NewInt(1_000_000_000)}
	asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node}, func(worker *Worker) {
		cycle(t, worker, 1)
		stop()
		for _, when := range []string{"requeued", "while frozen"} {
			if got := payoutState(t, fixture, withdrawalID); got != "queued/0/ledger_account_frozen/0/0" {
				t.Fatalf("%s = %s, want queued/0/ledger_account_frozen/0/0", when, got)
			}
			due()
			cycle(t, worker, 1)
		}
		setFrozen(t, fixture, fixture.nativeAssetID, false)
		due()
		cycle(t, worker, 1)
	})
	if got := payoutState(t, fixture, withdrawalID); !strings.HasPrefix(got, "broadcast/1/") {
		t.Fatalf("once thawed = %s, want broadcast/1", got)
	}
	if len(node.sent) != 1 {
		t.Fatalf("sent %d times, want once, after the thaw", len(node.sent))
	}
}

// The overview's payable holds back what preparation can: each network's fee ceiling, on the treasury and the ledger.
func TestThePayoutCeilingIsEachNetworksFeeCeiling(t *testing.T) {
	t.Parallel()
	networkID := uuid.New()
	ceilings := (&Worker{networks: map[uuid.UUID]Network{networkID: {
		Policy: NetworkPolicy{MaximumTotalFeeAtomic: big.NewInt(feeCeilingWei)},
	}}}).PayoutCeilings()
	ceiling, ok := ceilings[networkID]
	if !ok || len(ceilings) != 1 || ceiling.Fee.String() != "100000000000000000" ||
		ceiling.TokenFee.String() != "100000000000000000" || ceiling.LedgerFee.String() != "100000000000000000" {
		t.Fatalf("ceilings = %+v, want the network's fee ceiling everywhere", ceilings)
	}
	if (*Worker)(nil).PayoutCeilings() != nil {
		t.Fatal("a network without the lane has a ceiling")
	}
}
