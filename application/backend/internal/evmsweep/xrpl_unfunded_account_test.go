package evmsweep

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	historyxrpl "fiatless/internal/historybackfill/xrpl"
	"fiatless/internal/testutil"
	"fiatless/internal/xrploutbound"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// rippled answers actNotFound for an account never funded, as xrploutbound.NodeRPC maps it.
type unfundedXRPLNode struct {
	*stubXRPLNode
	unfunded string
}

func (n *unfundedXRPLNode) AccountAtValidatedLedger(ctx context.Context, address string) (XRPLAccountReading, error) {
	if address == n.unfunded {
		return XRPLAccountReading{}, &XRPLSweepRPCError{cause: fmt.Errorf(
			"%w: XRPL account_info failed: actNotFound (Account not found.)", xrploutbound.ErrAccountNotFound)}
	}
	return n.stubXRPLNode.AccountAtValidatedLedger(ctx, address)
}

// A deposit address handed out for an invoice nobody paid yet: no account exists on the ledger for it.
func addUnpaidXRPLDeposit(t *testing.T, f *xrplSweepFixture) (address string, depositID uuid.UUID) {
	t.Helper()
	unpaid := newXRPLSweepKey(t)
	walletRow := uuid.New()
	depositID = uuid.New()
	testutil.MustExec(t, f.db, `
		INSERT INTO wallets (id, address, meta_id, "index", derivation_path, created_at, updated_at)
		VALUES (?, ?, ?, 2, 'm/44''/144''/0''/0/2', now(), now())`, walletRow, unpaid.address, f.metaID)
	testutil.MustExec(t, f.db, `
		INSERT INTO deposit_wallets (
			id, blockchain_id, wallet_id, external_id, requested_address_type, actual_address_type, address, status,
			history_sync_status, history_sync_completed_at, max_attempts, next_attempt_at, requested_by,
			completed_at, created_at, updated_at
		) VALUES (?, ?, ?, ?, 'xrpl_classic', 'xrpl_classic', ?, 'active', 'completed',
			now() - interval '2 minutes', 10, NULL, ?, now() - interval '2 minutes',
			now() - interval '3 minutes', now() - interval '2 minutes')`,
		depositID, f.blockchainID, walletRow, "xrpl-unpaid-"+f.suffix, unpaid.address, f.seed.owner)
	testutil.MustExec(t, f.db, `
		INSERT INTO deposit_wallet_requested_assets (
			deposit_wallet_id, blockchain_id, chain_asset_id, allowlist_revision, created_at
		) VALUES (?, ?, ?, 1, now() - interval '3 minutes')`, depositID, f.blockchainID, f.nativeAsset)
	return unpaid.address, depositID
}

type xrplTwoRounds struct {
	unpaidItems        int64
	unpaidStatus       string
	unpaidSkip         string
	unpaidAttempts     int64
	firstSessionClosed bool
	sessions           int64
	signedSweeps       int64
}

// Sweeps and settles round one, lands a second deposit on the funded wallet, then runs every lane loop 30 times.
func runXRPLTwoRounds(t *testing.T, withUnpaid bool) xrplTwoRounds {
	t.Helper()
	f := newXRPLSweepFixture(t)
	var unpaidDeposit uuid.UUID
	if withUnpaid {
		var unpaid string
		unpaid, unpaidDeposit = addUnpaidXRPLDeposit(t, f)
		f.worker.observation.node = &unfundedXRPLNode{stubXRPLNode: f.node, unfunded: unpaid}
	}
	ctx := context.Background()
	if err := f.worker.QueueSessions(ctx); err != nil {
		t.Fatalf("queue the first round: %v", err)
	}
	for planned := 0; planned < 4; planned++ {
		if err := f.worker.PlanNext(ctx); err != nil {
			t.Fatalf("plan the first round: %v", err)
		}
	}
	for tick := 0; tick < 60 && f.scalar(t, `SELECT count(*) FROM evm_sweep_fee_reservations
		WHERE blockchain_id = ? AND status = 'active'`, f.blockchainID) == 0; tick++ {
		_ = f.worker.ReserveNext(ctx)
	}
	if err := f.worker.ProcessNext(ctx); err != nil {
		t.Fatalf("broadcast the first round: %v", err)
	}
	hash := f.text(t, `
		SELECT intent.tx_hash
		  FROM evm_sweep_signed_transaction_intents AS intent
		  JOIN evm_sweep_leg_executions AS execution ON execution.id = intent.evm_sweep_leg_execution_id
		 WHERE execution.blockchain_id = ? AND execution.status = 'broadcast'`, f.blockchainID)
	first := uuid.MustParse(f.text(t, `SELECT id::text FROM evm_sweep_sessions WHERE blockchain_id = ?`,
		f.blockchainID))
	f.observeOutcome(t, hash, xrplSweepFeeDrops, true)
	f.settle(t)
	f.secondDeposit(t)

	for tick := 0; tick < 30; tick++ {
		_ = f.worker.QueueSessions(ctx)
		_ = f.worker.PlanNext(ctx)
		_ = f.worker.ReserveNext(ctx)
		_ = f.worker.ProcessNext(ctx)
	}
	got := xrplTwoRounds{
		firstSessionClosed: f.scalar(t, `SELECT count(*) FROM evm_sweep_sessions
			WHERE id = ? AND completed_at IS NOT NULL`, first) == 1,
		sessions: f.scalar(t, `SELECT count(*) FROM evm_sweep_sessions WHERE blockchain_id = ?`, f.blockchainID),
		signedSweeps: f.scalar(t, `SELECT count(DISTINCT tx_hash) FROM evm_sweep_signed_transaction_intents
			WHERE blockchain_id = ?`, f.blockchainID),
	}
	if withUnpaid {
		got.unpaidItems = f.scalar(t, `SELECT count(*) FROM evm_sweep_items WHERE deposit_wallet_id = ?`,
			unpaidDeposit)
		got.unpaidStatus = f.text(t, `SELECT status FROM evm_sweep_items
			WHERE deposit_wallet_id = ? AND session_id = ?`, unpaidDeposit, first)
		got.unpaidSkip = f.text(t, `SELECT COALESCE(skip_reason_code, '') FROM evm_sweep_items
			WHERE deposit_wallet_id = ? AND session_id = ?`, unpaidDeposit, first)
		got.unpaidAttempts = f.scalar(t, `SELECT attempt_count FROM evm_sweep_items
			WHERE deposit_wallet_id = ? AND session_id = ?`, unpaidDeposit, first)
	}
	return got
}

// An address nobody paid yet must not hold the XRP session open, or no later deposit is ever swept.
func TestAnUnpaidXRPLDepositAddressDoesNotStopXRPSweeping(t *testing.T) {
	t.Parallel()
	got := runXRPLTwoRounds(t, true)
	if !got.firstSessionClosed || got.sessions != 2 || got.signedSweeps != 2 {
		t.Fatalf("one unpaid address stopped XRP sweeping: first session closed=%v, %d session(s), "+
			"%d sweep(s) signed, want the second deposit swept in a second session",
			got.firstSessionClosed, got.sessions, got.signedSweeps)
	}
	if got.unpaidStatus != "skipped" || got.unpaidSkip != "zero_balance" || got.unpaidAttempts != 0 {
		t.Fatalf("the unpaid address's item is %s/%q with %d attempts, want a zero_balance skip that spent none",
			got.unpaidStatus, got.unpaidSkip, got.unpaidAttempts)
	}
	// A balance skip waits for a new effect; any other reason would enrol it again every session.
	if got.unpaidItems != 1 {
		t.Fatalf("the unpaid address was enrolled %d times, want once until money arrives", got.unpaidItems)
	}
}

func TestTwoXRPRoundsWithoutAnUnpaidAddressSweepTheSecondDeposit(t *testing.T) {
	t.Parallel()
	if got := runXRPLTwoRounds(t, false); !got.firstSessionClosed || got.signedSweeps != 2 {
		t.Fatalf("the harness itself does not sweep twice: %+v", got)
	}
}

// rippled's recorded answers for a never-funded testnet address.
const (
	liveUnfundedXRPLAddress = "rJRq6CtSg2nroQYHJPneyvYz2n4NwySS3K"
	liveAccountInfoNotFound = `{"result":{"account":"rJRq6CtSg2nroQYHJPneyvYz2n4NwySS3K","error":"actNotFound","error_code":19,"error_message":"Account not found.","ledger_hash":"F188C4FAAB72073FB398E2BAEE7BA67875E3E06DC029868107D352C68AA7038F","ledger_index":21075466,"request":{"account":"rJRq6CtSg2nroQYHJPneyvYz2n4NwySS3K","command":"account_info","ledger_index":"validated"},"status":"error","validated":true}}`
	liveAccountTxEmpty      = `{"result":{"account":"rJRq6CtSg2nroQYHJPneyvYz2n4NwySS3K","ledger_index_max":21075000,"ledger_index_min":13075065,"limit":10,"status":"success","transactions":[],"validated":true}}`
)

func replayRippled(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch {
		case strings.Contains(string(body), `"account_info"`):
			_, _ = io.WriteString(w, liveAccountInfoNotFound)
		case strings.Contains(string(body), `"account_tx"`):
			_, _ = io.WriteString(w, liveAccountTxEmpty)
		default:
			http.Error(w, "unexpected method", http.StatusBadRequest)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

// The production account read over rippled's recorded answers; the network identity is the fixture's.
type replayedXRPLAccountNode struct{ *XRPLSweepNode }

func (replayedXRPLAccountNode) NetworkReference(context.Context) (string, error) {
	return xrplSweepFixtureReference, nil
}

// History completes an unfunded address, so it is enrolled; the sweep's own read must then skip it, not fail.
func TestTheProductionXRPLNodeLayersSkipAnUnfundedAddress(t *testing.T) {
	t.Parallel()
	server := replayRippled(t)
	ctx := context.Background()

	discovery, err := historyxrpl.NewNodeDiscovery(server.URL, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	page, err := discovery.LedgersForAccount(ctx, liveUnfundedXRPLAddress, 13075065, 21075000, nil, 10)
	if err != nil || len(page.Ledgers) != 0 {
		t.Fatalf("history of an unfunded address: %d ledgers, err %v; want an empty success", len(page.Ledgers), err)
	}
	rpc, err := xrploutbound.NewNodeRPC(server.URL, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	node := replayedXRPLAccountNode{&XRPLSweepNode{account: rpc}}
	if _, err := node.AccountAtValidatedLedger(ctx, liveUnfundedXRPLAddress); !errors.Is(err, xrploutbound.ErrAccountNotFound) {
		t.Fatalf("the sweep node reported %v for rippled's actNotFound, want it identifiable", err)
	}

	f := newXRPLSweepFixture(t)
	_, unpaidDeposit := addUnpaidXRPLDeposit(t, f)
	if err := f.worker.QueueSessions(ctx); err != nil {
		t.Fatal(err)
	}
	for planned := 0; planned < 4; planned++ {
		if err := f.worker.PlanNext(ctx); err != nil {
			t.Fatal(err)
		}
	}
	item := uuid.MustParse(f.text(t, `SELECT id::text FROM evm_sweep_items WHERE deposit_wallet_id = ?`,
		unpaidDeposit))
	network, err := NewXRPLObservationNetwork(f.blockchainID, xrplSweepFixtureReference, xrplSweepFixtureProvider, node)
	if err != nil {
		t.Fatal(err)
	}
	// As the role the lane connects with: the skip is a write of its own.
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store, err := NewStore(runtime, f.store.policies)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.ObserveXRPLNativeBalance(ctx, item, network); !errors.Is(err, ErrNoReservablePlan) {
			t.Fatalf("observing the unfunded address returned %v, want it skipped as nothing to sweep", err)
		}
	})
	got := readChargedItem(t, f.consolidationCore, item)
	if got.Status != "skipped" || got.SkipReason != "zero_balance" || got.AttemptCount != 0 {
		t.Fatalf("the unfunded address's item is %s/%q with %d attempts, want a zero_balance skip",
			got.Status, got.SkipReason, got.AttemptCount)
	}
}

// Money our ledger confirmed cannot sit in an account the node says does not exist: refuse, never read it as zero.
func TestAnUnfundedAnswerForAnAddressTheLedgerCreditedIsNotAZeroBalance(t *testing.T) {
	t.Parallel()
	f := newXRPLSweepFixture(t)
	f.enrol(t)
	f.worker.observation.node = &unfundedXRPLNode{stubXRPLNode: f.node, unfunded: f.deposit.address}
	ctx := context.Background()

	if _, err := f.store.ObserveXRPLNativeBalance(ctx, f.itemID, f.worker.observation); !errors.Is(err, ErrXRPLBalanceBehindLedger) {
		t.Fatalf("an actNotFound for a credited address returned %v, want %v", err, ErrXRPLBalanceBehindLedger)
	}
	if err := f.worker.ReserveNext(ctx); !errors.Is(err, ErrXRPLBalanceBehindLedger) {
		t.Fatalf("the lane's tick returned %v, want %v", err, ErrXRPLBalanceBehindLedger)
	}
	// Charged like any refusal about the item: bounded, and never a durable zero.
	if got := readChargedItem(t, f.consolidationCore, f.itemID); got.Status != "queued" || got.AttemptCount != 1 {
		t.Fatalf("the credited address's item is %s with %d attempts, want queued with one charged",
			got.Status, got.AttemptCount)
	}
}
