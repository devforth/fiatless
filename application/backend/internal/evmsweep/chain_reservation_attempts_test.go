package evmsweep

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	"fiatless/internal/evmoutbound"
	"fiatless/internal/quarantine"
	"fiatless/internal/solanaoutbound"
	"fiatless/internal/testutil"
	"fiatless/internal/treasurycustody"
	"fiatless/internal/tronoutbound"
	api_tronpb "fiatless/pkg/proto/tron/api"
	core_tronpb "fiatless/pkg/proto/tron/core"

	"github.com/gagliardetto/solana-go"
	"github.com/gagliardetto/solana-go/programs/token"
	solanarpc "github.com/gagliardetto/solana-go/rpc"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A TRC-20 holder the issuer froze (USDT's blacklist): its transfer simulation reverts, answered as java-tron does;
// the treasury may still send.
type frozenTRC20HolderNode struct {
	*tronLedgerNode
	javaTron  *TronSweepNode
	holder    string
	estimates int
}

func (n *frozenTRC20HolderNode) EstimateEnergyAtHead(
	ctx context.Context, owner, contract string, data []byte,
) (tronoutbound.Energy, error) {
	if owner != n.holder {
		return n.tronLedgerNode.EstimateEnergyAtHead(ctx, owner, contract, data)
	}
	n.estimates++
	return n.javaTron.EstimateEnergyAtHead(ctx, owner, contract, data)
}

// Mainnet java-tron's answer to a transfer from a holder Tether blacklisted, whatever transfer is asked.
type blacklistedHolderWallet struct {
	api_tronpb.UnimplementedWalletServer
	answer *api_tronpb.TransactionExtention
}

func (w blacklistedHolderWallet) TriggerConstantContract(
	context.Context, *core_tronpb.TriggerSmartContract,
) (*api_tronpb.TransactionExtention, error) {
	return w.answer, nil
}

// A node that does not answer at all.
type unansweringTronNode struct{ *tronLedgerNode }

func (n *unansweringTronNode) TRC20BalanceAtHead(context.Context, string, string) (*big.Int, error) {
	return nil, &TronSweepRPCError{Cause: errors.New("dial tcp: connection refused")}
}

// Opens and plans both Tron sessions; returns the token item.
func planTronTokenItem(t *testing.T, f *tronTRC20SweepFixture) uuid.UUID {
	t.Helper()
	ctx := context.Background()
	if err := f.worker.QueueSessions(ctx); err != nil {
		t.Fatalf("queue the Tron sessions: %v", err)
	}
	for planned := 0; planned < 2; planned++ {
		lease, err := f.store.ClaimPlanningForNetworks(
			ctx, "tron-planner", time.Minute, []uuid.UUID{f.blockchainID},
		)
		if err != nil || lease == nil {
			t.Fatalf("claim planning round %d: lease=%v err=%v", planned, lease, err)
		}
		if _, err := f.store.AdvancePlanningPage(ctx, *lease, 50); err != nil {
			t.Fatalf("advance planning round %d: %v", planned, err)
		}
	}
	return uuid.MustParse(f.text(t, `
		SELECT id::text FROM evm_sweep_items WHERE blockchain_id = ? AND chain_asset_id = ?
	`, f.blockchainID, f.tokenAsset))
}

type chargedItem struct {
	Status       string `gorm:"column:status"`
	AttemptCount int64  `gorm:"column:attempt_count"`
	FailureCode  string `gorm:"column:failure_code"`
	SkipReason   string `gorm:"column:skip_reason"`
}

func readChargedItem(t *testing.T, core *consolidationCore, item uuid.UUID) chargedItem {
	t.Helper()
	var row chargedItem
	if err := core.db.Raw(`
		SELECT status, attempt_count, COALESCE(failure_code, '') AS failure_code,
		       COALESCE(skip_reason_code, '') AS skip_reason
		  FROM evm_sweep_items WHERE id = ?
	`, item).Scan(&row).Error; err != nil {
		t.Fatal(err)
	}
	return row
}

// Ages the item and its attempt together (the evidence check refuses the attempt alone) past one node timeout.
func retryItemNow(t *testing.T, core *consolidationCore, item uuid.UUID, nodeTimeout time.Duration) {
	t.Helper()
	testutil.WithTriggersDisabled(t, core.db, "evm_sweep_items", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			UPDATE evm_sweep_items AS item SET created_at = aged.at, last_attempt_at = aged.at
			  FROM (SELECT LEAST(created_at, clock_timestamp() - CAST(? AS INTERVAL) - interval '50 milliseconds') AS at
			          FROM evm_sweep_items WHERE id = ?) AS aged
			 WHERE item.id = ? AND item.status = 'queued' AND item.last_attempt_at IS NOT NULL`,
			fmt.Sprintf("%d microseconds", nodeTimeout.Microseconds()), item, item)
	})
}

// A queued item keeps its session open, and no later deposit of the asset is enrolled until it leaves. Each attempt
// names the token's refusal, and the last sets the wallet aside under that name for an operator.
func TestATronItemThatCanNeverBeReservedLeavesItsSession(t *testing.T) {
	t.Parallel()
	f := newTronTRC20SweepFixture(t)
	blacklisted := testutil.RecordedTronSimulation(t, "tron-mainnet-usdt-transfer-from-blacklisted.json").Answer
	frozen := &frozenTRC20HolderNode{tronLedgerNode: f.node, holder: f.deposit.Address(),
		javaTron: serveTronNode(t, blacklistedHolderWallet{answer: blacklisted})}
	f.worker.planning.node = frozen
	item := planTronTokenItem(t, f)
	ctx := context.Background()
	maxAttempts := f.scalar(t, `SELECT max_attempts FROM evm_sweep_items WHERE id = ?`, item)
	if maxAttempts <= 1 {
		t.Fatalf("the item carries an attempt budget of %d; the test needs a queued step", maxAttempts)
	}
	f.worker.nodeTimeout = 5 * time.Second

	for attempt := int64(1); attempt <= maxAttempts; attempt++ {
		if err := f.worker.ReserveNext(ctx); err == nil || !strings.Contains(err.Error(), "REVERT opcode executed") {
			t.Fatalf("attempt %d on a frozen holder returned %v, want the transfer's revert", attempt, err)
		}
		got := readChargedItem(t, f.consolidationCore, item)
		if got.AttemptCount != attempt {
			t.Fatalf("after %d failed ticks the item records %d attempts: a failure that leaves "+
				"no trace is retried forever and holds its session open", attempt, got.AttemptCount)
		}
		if got.FailureCode != treasurycustody.TokenRefusesTransfer {
			t.Fatalf("a charged attempt recorded %q, want the token's refusal by name", got.FailureCode)
		}
		if frozen.estimates != int(attempt) {
			t.Fatalf("%d charged ticks simulated the transfer %d times: an attempt was spent on something else",
				attempt, frozen.estimates)
		}
		want := "queued"
		if attempt == maxAttempts {
			want = "skipped"
		}
		if got.Status != want {
			t.Fatalf("after attempt %d/%d the item is %s, want %s", attempt, maxAttempts, got.Status, want)
		}
		retryItemNow(t, f.consolidationCore, item, f.worker.nodeTimeout)
	}
	if got := readChargedItem(t, f.consolidationCore, item); got.SkipReason != sweepItemMaxAttemptsReason {
		t.Fatalf("the exhausted item left with %q, want %q", got.SkipReason, sweepItemMaxAttemptsReason)
	}
	if got, want := testutil.SetAsideState(t, f.db, quarantine.SweepItem, f.depositID),
		fmt.Sprintf("operator_attention/%d/%s", quarantine.Threshold, treasurycustody.TokenRefusesTransfer); got != want {
		t.Fatalf("the frozen wallet's case is %s, want %s", got, want)
	}
	if held := f.scalar(t, `SELECT count(*) FROM treasury_transfer_refusals WHERE chain_asset_id = ?`,
		f.tokenAsset); held != 0 {
		t.Fatal("one holder's freeze held the whole token, though the treasury may send")
	}
	simulated := frozen.estimates
	if err := f.worker.ReserveNext(ctx); err != nil || frozen.estimates != simulated {
		t.Fatalf("a tick after exhaustion returned %v and simulated again: the item was picked again", err)
	}

	if err := f.worker.QueueSessions(ctx); err != nil {
		t.Fatalf("queue sessions after the item left: %v", err)
	}
	if got := f.scalar(t, `
		SELECT count(*) FROM evm_sweep_sessions
		 WHERE id = (SELECT session_id FROM evm_sweep_items WHERE id = ?) AND completed_at IS NOT NULL
	`, item); got != 1 {
		t.Fatal("the session still holds the exhausted item open")
	}
	if got := f.scalar(t, `
		SELECT count(*) FROM evm_sweep_sessions WHERE blockchain_id = ? AND chain_asset_id = ?
	`, f.blockchainID, f.tokenAsset); got != 2 {
		t.Fatalf("%d token sessions ever opened, want a second one for later deposits", got)
	}
}

// The node or the scanner failing says nothing about the item, so it spends no attempt.
func TestBackPressureSpendsNoTronReservationAttempt(t *testing.T) {
	t.Parallel()
	f := newTronTRC20SweepFixture(t)
	item := planTronTokenItem(t, f)
	ctx := context.Background()

	healthy := f.worker.observation.node
	f.worker.observation.node = &unansweringTronNode{tronLedgerNode: f.node}
	for tick := 0; tick < 3; tick++ {
		var unanswered *TronSweepRPCError
		if err := f.worker.ReserveNext(ctx); !errors.As(err, &unanswered) {
			t.Fatalf("tick %d over a silent node returned %v, want the node's failure", tick, err)
		}
	}
	f.worker.observation.node = healthy

	// Past the count of confirmations the item is not even tried.
	testutil.MustExec(t, f.db, `
		UPDATE chain_sync_checkpoints SET scanner_lag = 5 WHERE blockchain_id = ?`, f.blockchainID)
	for tick := 0; tick < 3; tick++ {
		if err := f.worker.ReserveNext(ctx); err != nil {
			t.Fatalf("tick %d behind the scanner returned %v, want no work", tick, err)
		}
	}
	if got := readChargedItem(t, f.consolidationCore, item); got.Status != "queued" || got.AttemptCount != 0 {
		t.Fatalf("back-pressure left the item %s with %d attempts spent, want queued with none",
			got.Status, got.AttemptCount)
	}

	testutil.MustExec(t, f.db, `
		UPDATE chain_sync_checkpoints SET scanner_lag = 0 WHERE blockchain_id = ?`, f.blockchainID)
	if err := f.worker.ReserveNext(ctx); err != nil {
		t.Fatalf("the recovered lane could not reserve: %v", err)
	}
	if got := readChargedItem(t, f.consolidationCore, item); got.Status != "reserved" {
		t.Fatalf("the item is %s after the node and scanner recovered, want reserved", got.Status)
	}
}

// A deposit confirmed while the wallet's token balance is read moves the observation's evidence: back-pressure, so the
// item spends no attempt, and the next tick observes the new balance and reserves.
func TestADepositConfirmedMidObservationSpendsNoTronReservationAttempt(t *testing.T) {
	f := newTronTRC20SweepFixture(t)
	item := planTronTokenItem(t, f)
	ctx := context.Background()

	healthy := f.worker.observation.node
	f.worker.observation.node = &fencingTronNode{tronLedgerNode: f.node, fence: func() {
		f.creditDeposit(t, f.tokenAsset, "5")
		f.node.token[f.deposit.Address()] = big.NewInt(105_000_000)
	}}
	logs := captureWorkerLog(t)
	err := f.worker.ReserveNext(ctx)
	f.worker.observation.node = healthy
	// SHARED-FAIL-CLOSED-LIST (3): named, not a task failure; three in a row took the replica out of readiness.
	if named := `msg="sweep reservation waits for the scanner; the next tick reserves" namespace=tron`; err != nil ||
		!strings.Contains(logs.String(), named) {
		t.Fatalf("an observation a confirmation moved returned %v, want nil and %q:\n%s", err, named, logs.String())
	}
	if got := readChargedItem(t, f.consolidationCore, item); got.Status != "queued" || got.AttemptCount != 0 {
		t.Fatalf("the confirmation left the item %s with %d attempts spent, want queued with none",
			got.Status, got.AttemptCount)
	}
	if err := f.worker.ReserveNext(ctx); err != nil {
		t.Fatalf("reserve on the next look: %v", err)
	}
	if got := readChargedItem(t, f.consolidationCore, item); got.Status != "reserved" || got.AttemptCount != 0 {
		t.Fatalf("the item is %s with %d attempts spent, want reserved with none", got.Status, got.AttemptCount)
	}
}

// Answers, but slower than a fee quote may live.
type slowEstimateTronNode struct {
	*tronLedgerNode
	delay time.Duration
}

func (n *slowEstimateTronNode) EstimateEnergyAtHead(
	ctx context.Context, owner, contract string, data []byte,
) (tronoutbound.Energy, error) {
	time.Sleep(n.delay)
	return n.tronLedgerNode.EstimateEnergyAtHead(ctx, owner, contract, data)
}

// A quote the node took too long to give expires within the tick, which says nothing about the item.
func TestAQuoteOutlivedByASlowNodeSpendsNoTronReservationAttempt(t *testing.T) {
	f := newTronTRC20SweepFixture(t)
	policies := tronFixturePolicies("0")
	for index := range policies {
		policies[index].ProviderQuoteMaxAge = time.Second
	}
	worker := restartTronLane(t, f, policies)
	ctx := context.Background()
	if err := worker.QueueSessions(ctx); err != nil {
		t.Fatal(err)
	}
	for planned := 0; planned < 2; planned++ {
		if err := worker.PlanNext(ctx); err != nil {
			t.Fatal(err)
		}
	}
	item := uuid.MustParse(f.text(t, `
		SELECT id::text FROM evm_sweep_items WHERE blockchain_id = ? AND chain_asset_id = ?
	`, f.blockchainID, f.tokenAsset))

	healthy := worker.planning.node
	worker.planning.node = &slowEstimateTronNode{tronLedgerNode: f.node, delay: 1500 * time.Millisecond}
	for tick := 0; tick < 2; tick++ {
		if err := worker.ReserveNext(ctx); !errors.Is(err, ErrPlanningEvidenceExpired) {
			t.Fatalf("tick %d over a slow node returned %v, want %v", tick, err, ErrPlanningEvidenceExpired)
		}
	}
	if got := readChargedItem(t, f.consolidationCore, item); got.Status != "queued" || got.AttemptCount != 0 {
		t.Fatalf("a slow node left the item %s with %d attempts spent, want queued with none",
			got.Status, got.AttemptCount)
	}
	worker.planning.node = healthy
	err := worker.ReserveNext(ctx)
	// A loaded host can outlive a one-second quote too; that retry is free as well.
	for retry := 0; retry < 3 && errors.Is(err, ErrPlanningEvidenceExpired); retry++ {
		err = worker.ReserveNext(ctx)
	}
	if err != nil {
		t.Fatalf("the lane could not reserve once the node answered in time: %v", err)
	}
	if got := readChargedItem(t, f.consolidationCore, item); got.Status != "reserved" {
		t.Fatalf("the item is %s after the node answered in time, want reserved", got.Status)
	}
}

func TestSweepBackPressureIsTheNodeOrTheScannerNeverTheItem(t *testing.T) {
	t.Parallel()
	live := context.Background()
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	for _, test := range []struct {
		name string
		ctx  context.Context
		err  error
		want bool
	}{
		{"tron node", live, fmt.Errorf("observe: %w", &TronSweepRPCError{Cause: errors.New("unavailable")}), true},
		{"solana node", live, fmt.Errorf("observe: %w", &SolanaSweepRPCError{cause: errors.New("429")}), true},
		{"xrpl node", live, fmt.Errorf("observe: %w", &XRPLSweepRPCError{cause: errors.New("tooBusy")}), true},
		{"scanner behind", live, fmt.Errorf("lock: %w", ErrCheckpointUnavailable), true},
		{"tick ended", ended, errors.New("the observation transaction was rolled back"), true},
		{"quote outlived by a slow node", live, fmt.Errorf("%w: %w", ErrReservationStale, ErrPlanningEvidenceExpired), true},
		{"plan re-read differs", live, fmt.Errorf("%w: %w", ErrReservationStale, ErrNativePlanStale), false},
		{"the project cannot hold the fee", live, fmt.Errorf("reserve: %w", evmoutbound.ErrInsufficientBalance), true},
		{"transfer reverts", live, errors.New("Tron constant call reverted: REVERT opcode executed"), false},
		{"ledger ahead of the node", live, ErrTronBalanceBehindLedger, false},
		{"policy changed", live, ErrPolicyUnavailable, false},
		{"step outlived its node budget", live, fmt.Errorf("persist the plan: %w", context.DeadlineExceeded), true},
	} {
		if got := sweepBackPressure(test.ctx, test.err); got != test.want {
			t.Errorf("%s: back-pressure = %v, want %v", test.name, got, test.want)
		}
	}
}

type accountInfoRPC struct {
	solanaoutbound.RPC
	account *solanarpc.Account
	err     error
}

func (r accountInfoRPC) GetAccountInfoWithOpts(
	context.Context, solana.PublicKey, *solanarpc.GetAccountInfoOpts,
) (*solanarpc.GetAccountInfoResult, error) {
	if r.err != nil {
		return nil, r.err
	}
	return &solanarpc.GetAccountInfoResult{Value: r.account}, nil
}

// SPL token account layout: mint, owner, amount, delegate option, state at byte 108.
func solanaTokenAccount(mint, owner solana.PublicKey, state token.AccountState) *solanarpc.Account {
	raw := make([]byte, 165)
	copy(raw[0:32], mint[:])
	copy(raw[32:64], owner[:])
	binary.LittleEndian.PutUint64(raw[64:72], 1_000_000)
	raw[108] = byte(state)
	return &solanarpc.Account{Owner: solana.TokenProgramID, Data: solanarpc.DataBytesOrJSONFromBytes(raw)}
}

// Solana account reads: a failed read is the node's fault, a frozen token account the item's.
func TestASolanaAccountReadFailureIsBackPressureButAFrozenAccountIsNot(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	owner, mint := solana.NewWallet().PublicKey(), solana.NewWallet().PublicKey()
	node := func(rpc accountInfoRPC) *SolanaSweepNode {
		outbound, err := solanaoutbound.NewNodeRPC(rpc, "")
		if err != nil {
			t.Fatal(err)
		}
		return &SolanaSweepNode{outbound: outbound}
	}

	rateLimited := node(accountInfoRPC{err: errors.New("429 Too Many Requests")})
	if _, err := rateLimited.SPLBalanceAtHead(ctx, owner.String(), mint.String()); !sweepBackPressure(ctx, err) {
		t.Errorf("a rate-limited deposit token account read spends an attempt: %v", err)
	}
	if _, err := rateLimited.TokenAccountRentLamports(ctx, owner.String(), mint.String()); !sweepBackPressure(ctx, err) {
		t.Errorf("a rate-limited treasury token account read spends an attempt: %v", err)
	}

	frozen := node(accountInfoRPC{account: solanaTokenAccount(mint, owner, token.Frozen)})
	_, err := frozen.SPLBalanceAtHead(ctx, owner.String(), mint.String())
	if !errors.Is(err, solanaoutbound.ErrDestinationAccountUnusable) || sweepBackPressure(ctx, err) {
		t.Errorf("a frozen deposit token account is not charged, so it would hold its session open: %v", err)
	}
}
