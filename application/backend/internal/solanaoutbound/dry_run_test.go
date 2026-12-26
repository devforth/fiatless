package solanaoutbound

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/treasurycustody"

	"github.com/gagliardetto/solana-go"
	solanarpc "github.com/gagliardetto/solana-go/rpc"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A TransactionError as solana-go decodes the node's JSON.
func txError(t *testing.T, answer string) any {
	t.Helper()
	var decoded any
	if err := json.Unmarshal([]byte(answer), &decoded); err != nil {
		t.Fatal(err)
	}
	return decoded
}

// The treasury's custody of the asset, as the custody task reads it.
func (f *fixture) custody(t *testing.T, assetID uuid.UUID, balance string) {
	t.Helper()
	if err := treasurycustody.Record(context.Background(), f.db, treasurycustody.Reading{
		BlockchainID: f.blockchainID, ChainAssetID: assetID, Position: 1,
		Source: treasurycustody.SourceNode, TreasuryBalance: balance,
	}); err != nil {
		t.Fatalf("record custody: %v", err)
	}
}

func (f *fixture) refused(t *testing.T, assetID uuid.UUID) bool {
	t.Helper()
	return f.scalar(t, `SELECT EXISTS (SELECT 1 FROM treasury_transfer_refusals
		 WHERE blockchain_id = ? AND chain_asset_id = ?)::text`, f.blockchainID, assetID) == "true"
}

// status/attempts/failure code or last error/intents, then the sends.
func (f *fixture) dryRunOutcome(t *testing.T, id uuid.UUID, node *treasuryNode) string {
	t.Helper()
	return f.scalar(t, `
		SELECT status || '/' || attempt_count || '/' || COALESCE(failure_code, last_error, '-') || '/' ||
		       (SELECT count(*) FROM signed_transaction_intents WHERE withdrawal_id = w.id)
		  FROM withdrawals AS w WHERE id = ?`, id) + fmt.Sprintf("/%d", node.sent)
}

// The fixture's payout is not due again for half a minute at least.
func (f *fixture) letsOthersPass(t *testing.T) bool {
	t.Helper()
	return f.scalar(t, `SELECT (next_attempt_at > clock_timestamp() + interval '30 seconds')::text FROM withdrawals
		WHERE id = ?`, f.withdrawalID) == "true"
}

// A refusal fails by name, unsigned, asset unpayable; "not now" and no answer wait unspent; a short treasury waits unspent.
func TestTheNodesDryRunDecidesEverySolanaPayoutBeforeItIsSigned(t *testing.T) {
	const refused = "failed/1/" + treasurycustody.NodeRefusesTransfer + "/0/0"
	const waits = "queued/0/rpc_estimate_failed/0/0"
	for _, tc := range []struct {
		name    string
		fixture func(*testing.T) *fixture
		rent    int64
		answer  string
		noReply bool
		want    string
	}{
		{name: "it passes", fixture: newFixture, want: "broadcast/1/-/1/1"},
		{name: "a new account it would leave below rent", fixture: newFixture,
			answer: `{"InsufficientFundsForRent":{"account_index":1}}`, want: refused},
		{name: "a token account the mint froze", fixture: newSPLFixture,
			answer: `{"InstructionError":[0,{"Custom":17}]}`, want: refused},
		{name: "the cluster is full", fixture: newFixture, answer: `"WouldExceedMaxBlockCostLimit"`, want: waits},
		{name: "the node's program cache is full", fixture: newFixture, answer: `"ProgramCacheHitMaxLimit"`, want: waits},
		{name: "a program restricted for now", fixture: newFixture,
			answer: `{"ProgramExecutionTemporarilyRestricted":{"account_index":2}}`, want: waits},
		{name: "no answer", fixture: newFixture, noReply: true, want: waits},
		{name: "a spend took the SOL", fixture: newFixture, answer: `{"InstructionError":[0,{"Custom":1}]}`,
			want: "queued/0/" + treasuryHeldBackCode + "/0/0"},
		{name: "the fee payer is short", fixture: newFixture, answer: `"InsufficientFundsForFee"`,
			want: "queued/0/" + treasuryHeldBackCode + "/0/0"},
		{name: "the treasury would fall below its rent floor", fixture: newFixture,
			answer: `{"InsufficientFundsForRent":{"account_index":0}}`, want: "queued/0/" + treasuryHeldBackCode + "/0/0"},
		{name: "creating the account is short of SOL", fixture: newSPLFixture, rent: destinationRentLamports,
			answer: `{"InstructionError":[0,{"Custom":1}]}`, want: "queued/0/" + treasuryHeldBackCode + "/0/0"},
		{name: "the token account is short", fixture: newSPLFixture, rent: destinationRentLamports,
			answer: `{"InstructionError":[1,{"Custom":1}]}`, want: "queued/0/" + fundsHeldBackCode + "/0/0"},
		{name: "the token account is short, with no account to create", fixture: newSPLFixture,
			answer: `{"InstructionError":[0,{"Custom":1}]}`, want: "queued/0/" + fundsHeldBackCode + "/0/0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := tc.fixture(t)
			node := &treasuryNode{treasury: fundedTreasury, rent: tc.rent, tokens: 2_500_000}
			if tc.answer != "" {
				node.dryRun = txError(t, tc.answer)
			}
			if tc.noReply {
				node.dryRunErr = errors.New("429 Too Many Requests")
			}

			var cycleErr error
			f.asRuntime(t, node, func(_ *Store, worker *Worker) { cycleErr = worker.ProcessNext(context.Background()) })

			if got := f.dryRunOutcome(t, f.withdrawalID, node); got != tc.want || len(node.dryRuns) != 1 {
				t.Fatalf("payout/sends %s after %d dry run(s) (the cycle answered %v), want %s after one",
					got, len(node.dryRuns), cycleErr, tc.want)
			}
			if marked := f.refused(t, f.assetID); marked != (tc.want == refused) {
				t.Fatalf("asset marked refused %v, want %v", marked, tc.want == refused)
			}
			// The merchant reads the failure message; the node's answer goes to the log.
			if message := f.scalar(t, `SELECT COALESCE(failure_message, '-') FROM withdrawals WHERE id = ?`,
				f.withdrawalID); tc.want == refused && message != treasurycustody.NodeRefusesTransferMessage {
				t.Fatalf("failure message %q, want the fixed one", message)
			}
			// "Not now" and a short treasury wait long enough for the payouts behind it to be claimed meanwhile.
			if strings.HasPrefix(tc.want, "queued/") && !tc.noReply && !f.letsOthersPass(t) {
				t.Fatal("a payout the node takes only later is due again at once")
			}
		})
	}
}

// A passing dry run lifts a refusal recorded before it, never one another worker recorded while it ran.
func TestAPassingSolanaDryRunLiftsOnlyARefusalRecordedBeforeIt(t *testing.T) {
	for _, during := range []bool{false, true} {
		t.Run(fmt.Sprintf("recorded during it %t", during), func(t *testing.T) {
			f := newFixture(t)
			refuse := func() {
				if err := treasurycustody.RecordTransferRefusal(context.Background(), f.db, f.blockchainID,
					f.assetID); err != nil {
					t.Error(err)
				}
			}
			refuse()
			node := &treasuryNode{treasury: fundedTreasury}
			if during {
				node.meanwhile = refuse
			}
			var cycleErr error
			f.asRuntime(t, node, func(_ *Store, worker *Worker) { cycleErr = worker.ProcessNext(context.Background()) })
			if got := f.dryRunOutcome(t, f.withdrawalID, node); got != "broadcast/1/-/1/1" || len(node.dryRuns) != 1 {
				t.Fatalf("premise: payout %s after %d dry run(s) (the cycle answered %v), want sent after one", got,
					len(node.dryRuns), cycleErr)
			}
			if f.refused(t, f.assetID) != during {
				t.Fatalf("asset marked refused %t after a passing dry run, want %t", !during, during)
			}
		})
	}
}

// What Home's "Ready to pay out" shows for the asset, read as the runtime role.
func (f *fixture) payableOf(t *testing.T, assetID uuid.UUID) string {
	t.Helper()
	payable := "not listed"
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		ceilings := (&Worker{config: WorkerConfig{NetworkIDs: []uuid.UUID{f.blockchainID}, FeeLamports: testFee}}).
			PayoutCeilings()
		networks, err := treasurycustody.Overview(context.Background(), runtime, ceilings)
		if err != nil {
			t.Fatalf("overview: %v", err)
		}
		for _, network := range networks {
			for _, asset := range network.Assets {
				if asset.AssetID == assetID {
					payable = asset.Payable
				}
			}
		}
	})
	return payable
}

// A refusal leaves its asset unpayable only until a payout of it passes the dry run.
func TestASolanaAssetTheNodeRefusedIsPayableAgainOnceAPayoutOfItPasses(t *testing.T) {
	f := newFixture(t)
	metaID := uuid.New()
	testutil.SeedCustodyRoot(t, f.db, metaID, f.blockchainID, sourcePubkey)
	mustExec(t, f.db, `
		INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path, created_at, updated_at)
		VALUES (?, ?, ?, 0, 'm/44h/501h/0h', now(), now())`, uuid.New(), sourcePubkey, metaID)
	f.custody(t, f.nativeAssetID, "50")
	if got := f.payableOf(t, f.nativeAssetID); got != "49.99909412" {
		t.Fatalf("premise: SOL payable %s, want the 50 less the floor, a consolidation's fee and a fee", got)
	}

	node := &treasuryNode{treasury: fundedTreasury, dryRun: txError(t, `{"InsufficientFundsForRent":{"account_index":1}}`)}
	run := func() {
		f.asRuntime(t, node, func(_ *Store, worker *Worker) {
			if err := worker.ProcessNext(context.Background()); err != nil {
				t.Fatalf("cycle: %v", err)
			}
		})
	}
	run()
	if got := f.dryRunOutcome(t, f.withdrawalID, node); got != "failed/1/"+treasurycustody.NodeRefusesTransfer+"/0/0" {
		t.Fatalf("the refused payout is %s, want failed by name, unsigned", got)
	}
	if got := f.payableOf(t, f.nativeAssetID); got != "0" {
		t.Fatalf("SOL payable %s after the node refused a payout of it, want 0", got)
	}

	// A node that will not run the dry run sends the next payout unchecked, which proves nothing about the refusal.
	node.dryRun, node.dryRunErr = nil, fmt.Errorf("%w: rpc error -32601", errNoDryRun)
	f.withdrawalID = f.seedWithdrawal(t, f.assetID, destinationPubkey)
	run()
	if got := f.dryRunOutcome(t, f.withdrawalID, node); got != "broadcast/1/-/1/1" {
		t.Fatalf("the payout past a node that will not run the dry run is %s, want sent", got)
	}
	if got := f.payableOf(t, f.nativeAssetID); got != "0" {
		t.Fatalf("SOL payable %s after an unchecked payout, want 0 until one passes", got)
	}

	node.dryRunErr = nil
	f.withdrawalID = f.seedWithdrawal(t, f.assetID, destinationPubkey)
	run()
	if got := f.dryRunOutcome(t, f.withdrawalID, node); got != "broadcast/1/-/1/2" {
		t.Fatalf("the next payout is %s, want sent", got)
	}
	if got := f.payableOf(t, f.nativeAssetID); got != "44.99908412" {
		t.Fatalf("SOL payable %s once a payout passed, want the 50 less two 2.500005 in flight, the floor, a "+
			"consolidation's fee and a fee", got)
	}
}

// The node runs the transfer the lane then signs; only the blockhash, which the node replaces, differs.
func TestTheSolanaDryRunIsTheTransferTheLaneSigns(t *testing.T) {
	for _, tc := range []struct {
		name    string
		fixture func(*testing.T) *fixture
		rent    int64
		program solana.PublicKey
	}{
		{"SOL", newFixture, 0, solana.SystemProgramID},
		{"a token, creating the destination's account", newSPLFixture, destinationRentLamports, solana.TokenProgramID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := tc.fixture(t)
			node := &treasuryNode{treasury: fundedTreasury, rent: tc.rent, tokens: 2_500_000}
			f.asRuntime(t, node, func(_ *Store, worker *Worker) {
				if err := worker.ProcessNext(context.Background()); err != nil {
					t.Fatalf("cycle: %v", err)
				}
			})
			if len(node.dryRuns) != 1 || node.sent != 1 {
				t.Fatalf("%d dry run(s) and %d send(s), want one of each", len(node.dryRuns), node.sent)
			}
			dry, err := solana.TransactionFromBytes(node.dryRuns[0])
			if err != nil {
				t.Fatalf("the dry run is not a transaction: %v", err)
			}
			signed, err := transferTransaction(f.signer.seen)
			if err != nil {
				t.Fatal(err)
			}
			signed.Message.RecentBlockhash = dry.Message.RecentBlockhash
			want, _ := signed.Message.MarshalBinary()
			got, _ := dry.Message.MarshalBinary()
			if !bytes.Equal(got, want) {
				t.Fatalf("the node ran %x, the lane signed %x", got, want)
			}
			last := dry.Message.Instructions[len(dry.Message.Instructions)-1]
			if program, _ := dry.Message.Program(last.ProgramIDIndex); program != tc.program ||
				len(dry.Message.Instructions) != map[bool]int{false: 1, true: 2}[tc.rent > 0] {
				t.Fatalf("the dry run sends through %v in %d instruction(s)", program, len(dry.Message.Instructions))
			}
			if len(dry.Signatures) != 1 || !dry.Signatures[0].IsZero() {
				t.Fatalf("the dry run carries signatures %v, want the treasury's slot left empty", dry.Signatures)
			}
		})
	}
}

// Under the latest blockhash, unverified; a refused request or a withheld method will not run it, else no answer.
func TestTheSolanaDryRunAsksTheNodeToRunTheTransferUnderAFreshBlockhash(t *testing.T) {
	transfer := []byte{1, 2, 3, 4}
	for _, tc := range []struct {
		name, reply string
		status      int
		failure     string
		unanswered  string
		noDryRun    bool
	}{
		{name: "it would fail", status: 200,
			reply: `{"jsonrpc":"2.0","id":1,"result":{"context":{"slot":9},` +
				`"value":{"err":{"InstructionError":[1,{"Custom":1}]},"logs":[]}}}`,
			failure: `{"InstructionError":[1,{"Custom":1}]}`},
		{name: "it passes", status: 200,
			reply:   `{"jsonrpc":"2.0","id":1,"result":{"context":{"slot":9},"value":{"err":null,"logs":[]}}}`,
			failure: `null`},
		{name: "a node without the method", status: 200,
			reply:    `{"jsonrpc":"2.0","id":1,"error":{"code":-32601,"message":"Method not found"}}`,
			noDryRun: true},
		{name: "a transfer the node will not take", status: 200,
			reply:    `{"jsonrpc":"2.0","id":1,"error":{"code":-32602,"message":"invalid transaction"}}`,
			noDryRun: true},
		{name: "a proxy that withholds the method", status: 403, reply: `Forbidden`, noDryRun: true},
		{name: "an unhealthy node", status: 200,
			reply:      `{"jsonrpc":"2.0","id":1,"error":{"code":-32005,"message":"Node is unhealthy"}}`,
			unanswered: "Node is unhealthy"},
		{name: "rate limited", status: 429, reply: `Too Many Requests`, unanswered: "429"},
		{name: "no result", status: 200,
			reply: `{"jsonrpc":"2.0","id":1,"result":{"context":{"slot":9},"value":null}}`, unanswered: "no result"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var asked struct {
				Method string            `json:"method"`
				Params []json.RawMessage `json:"params"`
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				_ = json.Unmarshal(body, &asked)
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.reply)
			}))
			t.Cleanup(server.Close)
			node, err := NewNodeRPC(solanarpc.New(server.URL), solanarpc.CommitmentFinalized)
			if err != nil {
				t.Fatal(err)
			}

			failure, err := node.Simulate(context.Background(), transfer)

			var options map[string]any
			if len(asked.Params) != 2 || json.Unmarshal(asked.Params[1], &options) != nil ||
				asked.Method != "simulateTransaction" || string(asked.Params[0]) != `"`+base64.StdEncoding.EncodeToString(transfer)+`"` ||
				!reflect.DeepEqual(options, map[string]any{
					"encoding": "base64", "commitment": "finalized", "replaceRecentBlockhash": true,
				}) {
				t.Fatalf("asked %s %s, want simulateTransaction of the base64 transfer under a fresh blockhash",
					asked.Method, asked.Params)
			}
			if tc.unanswered != "" {
				if err == nil || errors.Is(err, errNoDryRun) || !strings.Contains(err.Error(), tc.unanswered) {
					t.Fatalf("Simulate = %v, %v; want no answer naming %q", failure, err, tc.unanswered)
				}
				return
			}
			if tc.noDryRun {
				if !errors.Is(err, errNoDryRun) || failure != nil {
					t.Fatalf("Simulate = %v, %v; want a node that will not run it", failure, err)
				}
				return
			}
			if answer, _ := json.Marshal(failure); err != nil || string(answer) != tc.failure {
				t.Fatalf("Simulate = %s, %v; want %s", answer, err, tc.failure)
			}
		})
	}
}

// The gate's server still shows the treasury's SOL and the dry run's has it spent, for more cycles than a payout has
// attempts: it only waits, so it never fails for them.
func TestASolanaPayoutThatWaitsForTheTreasuryKeepsItsAttempts(t *testing.T) {
	f := newFixture(t)
	node := &treasuryNode{treasury: fundedTreasury, dryRun: txError(t, `"InsufficientFundsForFee"`)}
	const cycles = 11 // withdrawals.max_attempts and one more
	for range cycles {
		mustExec(t, f.db, `UPDATE withdrawals SET next_attempt_at = clock_timestamp() WHERE id = ?`, f.withdrawalID)
		f.asRuntime(t, node, func(_ *Store, worker *Worker) { _ = worker.ProcessNext(context.Background()) })
	}
	if got, want := f.dryRunOutcome(t, f.withdrawalID, node), "queued/0/"+treasuryHeldBackCode+"/0/0"; got != want ||
		len(node.dryRuns) != cycles {
		t.Fatalf("the payout is %s after %d dry runs, want %s after %d", got, len(node.dryRuns), want, cycles)
	}
}

// Another replica's payout signs between the claim's gate and the fence: the later one waits, its attempt unspent.
func TestASolanaPayoutTheFenceRefusesKeepsItsAttempt(t *testing.T) {
	for name, tc := range map[string]struct {
		fixture func(*testing.T) *fixture
		code    string
	}{
		"SOL": {newFixture, treasuryHeldBackCode},
		"SPL": {newSPLFixture, fundsHeldBackCode},
	} {
		t.Run(name, func(t *testing.T) {
			f := tc.fixture(t)
			node := &treasuryNode{treasury: fundedTreasury, tokens: 2_500_000}
			node.treasury.Lamports = payoutLamports + testFee + treasuryKeeps
			node.meanwhile = func() { f.copies(t, f.withdrawalID, 1, "0.000001") }
			var cycleErr error
			f.asRuntime(t, node, func(_ *Store, worker *Worker) { cycleErr = worker.ProcessNext(context.Background()) })
			if got, want := f.dryRunOutcome(t, f.withdrawalID, node), "queued/0/"+tc.code+"/0/0"; got != want ||
				len(node.dryRuns) != 1 {
				t.Fatalf("the payout is %s after %d dry run(s) (the cycle answered %v), want %s after one", got,
					len(node.dryRuns), cycleErr, want)
			}
			if !f.letsOthersPass(t) {
				t.Fatal("a payout the fence refused is due again at once")
			}
		})
	}
}

// Two payouts the dry run finds the treasury short for wait past the lane's next cycles, 5 seconds apart, so the one
// behind them that it can pay goes out in the third.
func TestShortSolanaPayoutsLetTheOneBehindThemOut(t *testing.T) {
	f := newFixture(t)
	f.copies(t, f.withdrawalID, 1, "")
	behind := f.seedWithdrawalOf(t, f.assetID, destinationPubkey, "0.1", "address")
	node := &treasuryNode{treasury: fundedTreasury}
	short := txError(t, `{"InstructionError":[0,{"Custom":1}]}`)
	node.meanwhile = func() {
		node.dryRun = short
		if f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`, behind) != "queued" {
			node.dryRun = nil
		}
	}
	for range 3 {
		f.asRuntime(t, node, func(_ *Store, worker *Worker) { _ = worker.ProcessNext(context.Background()) })
		mustExec(t, f.db, `UPDATE withdrawals SET next_attempt_at = next_attempt_at - interval '5 seconds'`)
	}
	if got := f.dryRunOutcome(t, behind, node); got != "broadcast/1/-/1/1" {
		t.Fatalf("the payout behind two short ones is %s after three cycles, want it sent", got)
	}
}
