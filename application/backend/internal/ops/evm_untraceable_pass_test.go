package ops

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
	"gorm.io/gorm"

	chainevm "github.com/devforth/fiatless/application/backend/internal/chainsync/evm"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	eth_client "github.com/devforth/fiatless/application/backend/pkg/blockchains/ethereum/utils/client"
)

const passPosition = reanchorTip + 1

// Block 11 after the re-anchor fixture's last block: a call whose contract pays the deposit wallet 42 wei, then the
// transaction no node traces. The configured node traces each transaction alone with callTracer; the archive
// replays one with prestateTracer, its answer set per test.
type untraceableBlock struct {
	t                              *testing.T
	paying, untraceable            common.Hash
	payingFrom, untraceableFrom    common.Address
	contract, deposit              common.Address
	configuredURL, archiveURL      string
	mu                             sync.Mutex
	header, archiveHeader          *types.Header
	untraceableValue               int64
	untraceableTraces, payingFails bool
	archiveRefusesReplay           bool
	replay                         map[common.Address][2]int64
	onReplay                       func()
	// Block 12, once withNext sets it: one more transaction of the same sender that no node traces.
	next, archiveNext *types.Header
	untraceableNext   common.Hash
}

func (b *untraceableBlock) withNext() {
	b.next = &types.Header{ParentHash: b.header.Hash(), Number: big.NewInt(passPosition + 1), Difficulty: new(big.Int),
		GasLimit: 60_000_000, Time: 1_700_000_112, Extra: []byte{}}
	b.archiveNext, b.untraceableNext = b.next, crypto.Keccak256Hash([]byte("untraceable next"))
}

func newUntraceableBlock(t *testing.T, f *reanchorFixture) *untraceableBlock {
	t.Helper()
	header := &types.Header{ParentHash: f.chain.Hash(reanchorTip), Number: big.NewInt(passPosition),
		Difficulty: new(big.Int), GasLimit: 60_000_000, Time: 1_700_000_100, Extra: []byte{}}
	b := &untraceableBlock{
		t: t, deposit: f.deposit, header: header, archiveHeader: header,
		paying:          crypto.Keccak256Hash([]byte("paying")),
		untraceable:     crypto.Keccak256Hash([]byte("untraceable")),
		payingFrom:      common.HexToAddress("0x7000000000000000000000000000000000000007"),
		untraceableFrom: common.HexToAddress("0x5000000000000000000000000000000000000005"),
		contract:        common.HexToAddress("0x6000000000000000000000000000000000000006"),
		replay:          map[common.Address][2]int64{},
	}
	b.configuredURL, b.archiveURL = b.serve(false), b.serve(true)
	testutil.MustExec(t, f.db, `UPDATE chain_sync_checkpoints SET last_error = ? WHERE id = ?`,
		chainevm.NodeTraceFailed, f.checkpoint)
	testutil.MustExec(t, f.db, `
		UPDATE chain_blocks SET metadata = jsonb_set(metadata, '{trace_method}', '"debug_traceBlockByNumber"')
		 WHERE blockchain_id = ? AND position = ?`, f.network, reanchorTip)
	return b
}

func (b *untraceableBlock) set(change func(*untraceableBlock)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	change(b)
}

func (b *untraceableBlock) serve(archive bool) string {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var call struct {
			ID     json.RawMessage   `json:"id"`
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &call); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		result, failure := b.answer(archive, call.Method, call.Params)
		answer := map[string]any{"jsonrpc": "2.0", "id": call.ID, "result": result}
		if failure != nil {
			answer = map[string]any{"jsonrpc": "2.0", "id": call.ID, "error": failure}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(answer)
	}))
	b.t.Cleanup(server.Close)
	return server.URL
}

func (b *untraceableBlock) answer(archive bool, method string, params []json.RawMessage) (any, map[string]any) {
	b.mu.Lock()
	hook := b.onReplay
	b.mu.Unlock()
	if hook != nil && archive && method == "debug_traceTransaction" {
		hook()
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	refuse := func(code int, message string) (any, map[string]any) {
		return nil, map[string]any{"code": code, "message": message}
	}
	header, next := b.header, b.next
	if archive {
		header, next = b.archiveHeader, b.archiveNext
	}
	var subject string
	if len(params) > 0 {
		_ = json.Unmarshal(params[0], &subject)
	}
	switch method {
	case "eth_chainId":
		return hexutil.EncodeUint64(reanchorChainID), nil
	case "eth_getCode":
		return "0x", nil
	case "eth_getBlockByNumber":
		switch {
		case subject == hexutil.EncodeUint64(passPosition):
			return b.block(header, b.transactions()), nil
		case next != nil && subject == hexutil.EncodeUint64(passPosition+1):
			return b.block(next, b.nextTransactions()), nil
		}
		return nil, nil
	case "eth_getBlockReceipts":
		switch {
		case subject == header.Hash().Hex():
			return b.receipts(header, b.transactions()), nil
		case next != nil && subject == next.Hash().Hex():
			return b.receipts(next, b.nextTransactions()), nil
		}
		return nil, nil
	case "debug_traceTransaction":
		var config struct{ Tracer string }
		_ = json.Unmarshal(params[1], &config)
		switch {
		case archive && config.Tracer == "prestateTracer" && !b.archiveRefusesReplay:
			pre, post := map[string]any{}, map[string]any{}
			for account, ends := range b.replay {
				pre[account.Hex()] = map[string]any{"balance": hexutil.EncodeBig(big.NewInt(ends[0]))}
				post[account.Hex()] = map[string]any{"balance": hexutil.EncodeBig(big.NewInt(ends[1]))}
			}
			return map[string]any{"pre": pre, "post": post}, nil
		case archive:
			return refuse(-32601, "the method debug_traceTransaction does not exist/is not available")
		case subject == b.paying.Hex() && !b.payingFails:
			return map[string]any{"type": "CALL", "from": b.payingFrom, "to": b.contract, "value": "0x0",
				"calls": []any{map[string]any{"type": "CALL", "from": b.contract, "to": b.deposit, "value": "0x2a"}}}, nil
		case subject == b.untraceable.Hex() && b.untraceableTraces:
			return map[string]any{"type": "CALL", "from": b.untraceableFrom, "to": b.contract, "value": "0x0"}, nil
		}
		return refuse(-32000, "execution timeout")
	}
	return refuse(-32601, "the method "+method+" does not exist/is not available")
}

type blockTransaction struct {
	hash     common.Hash
	from, to common.Address
	value    int64
}

func (b *untraceableBlock) transactions() []blockTransaction {
	return []blockTransaction{
		{b.paying, b.payingFrom, b.contract, 0}, {b.untraceable, b.untraceableFrom, b.contract, b.untraceableValue},
	}
}

func (b *untraceableBlock) nextTransactions() []blockTransaction {
	return []blockTransaction{{b.untraceableNext, b.untraceableFrom, b.contract, b.untraceableValue}}
}

func (b *untraceableBlock) block(header *types.Header, of []blockTransaction) map[string]any {
	encoded, err := json.Marshal(header)
	if err != nil {
		b.t.Error(err)
	}
	var block map[string]any
	if err := json.Unmarshal(encoded, &block); err != nil {
		b.t.Error(err)
	}
	var transactions []any
	for index, transaction := range of {
		transactions = append(transactions, map[string]any{
			"hash": transaction.hash, "from": transaction.from, "to": transaction.to,
			"value": hexutil.EncodeBig(big.NewInt(transaction.value)), "input": "0x", "type": "0x0", "gas": "0xf42400",
			"gasPrice": "0x3", "nonce": "0x0", "v": hexutil.EncodeUint64(reanchorChainID*2 + 35), "r": "0x1", "s": "0x1",
			"blockHash": header.Hash(), "blockNumber": hexutil.EncodeBig(header.Number),
			"transactionIndex": hexutil.EncodeUint64(uint64(index)),
		})
	}
	block["transactions"], block["uncles"] = transactions, []any{}
	return block
}

// 50,000 gas at 3 wei: each transaction's fee is 150,000 wei.
func (b *untraceableBlock) receipts(header *types.Header, of []blockTransaction) []*types.Receipt {
	var receipts []*types.Receipt
	for index, transaction := range of {
		receipts = append(receipts, &types.Receipt{
			Type: types.LegacyTxType, Status: types.ReceiptStatusSuccessful, CumulativeGasUsed: 100_000,
			GasUsed: 50_000, EffectiveGasPrice: big.NewInt(3), TxHash: transaction.hash, BlockHash: header.Hash(),
			BlockNumber: header.Number, TransactionIndex: uint(index), Logs: []*types.Log{},
		})
	}
	return receipts
}

// With block 12 set, a run of both blocks, each one's untraced transaction named.
func (b *untraceableBlock) pass(db *gorm.DB, f *reanchorFixture, uncredited string) (UntraceablePassResult, error) {
	untraced, blocks := []string{b.untraceable.Hex()}, 1
	if b.next != nil {
		untraced, blocks = append(untraced, b.untraceableNext.Hex()), 2
	}
	return PassUntraceable(context.Background(), db, f.nodes(b.configuredURL), UntraceablePassRequest{
		BlockchainID: f.network, Blocks: blocks, Untraced: untraced, ArchiveURL: b.archiveURL,
		Uncredited: uncredited, Operator: "cli:oncall@example.com", Reason: "a call loop no node traces",
	})
}

type passState struct {
	Version   int64   `gorm:"column:version"`
	Next      int64   `gorm:"column:next_position"`
	LastError *string `gorm:"column:last_error"`
	Pass      *string `gorm:"column:pass"`
	Run       *string `gorm:"column:run"`
	Audits    int64   `gorm:"column:audits"`
}

func passStateOf(t *testing.T, f *reanchorFixture) passState {
	t.Helper()
	var state passState
	if err := f.db.Raw(`
		SELECT checkpoint.version, checkpoint.next_position, checkpoint.last_error,
		       (block.metadata->?)::text AS pass, (block.metadata->?)::text AS run,
		       (SELECT count(*) FROM audit_events WHERE action = 'chain_sync_checkpoint.pass_untraceable') AS audits
		  FROM chain_sync_checkpoints AS checkpoint JOIN chain_blocks AS block ON block.id = checkpoint.last_block_id
		 WHERE checkpoint.id = ?`, chainevm.UntraceablePassKey, chainevm.UntraceableRunKey, f.checkpoint).
		Scan(&state).Error; err != nil {
		t.Fatal(err)
	}
	return state
}

func requireNothingPassed(t *testing.T, f *reanchorFixture) {
	t.Helper()
	if state := passStateOf(t, f); state.Version != 7 || state.Next != passPosition || state.Pass != nil ||
		state.Run != nil || state.Audits != 0 {
		t.Fatalf("a refusal wrote something: %+v", state)
	}
}

// R25-SCALE-1: the scanner's next block holds a call no node traces; the door leaves the pass the scanner reads the
// block by: every other transaction's transfers, traced alone, and none of the untraced one's.
func TestThePassCarriesEveryOtherTransactionsTransfersAndNoneOfTheUntraced(t *testing.T) {
	f := seedReanchor(t)
	b := newUntraceableBlock(t, f)
	// The attacker pays its own fee; the replay names no tracked address.
	b.replay[b.untraceableFrom] = [2]int64{1_000_000, 850_000}
	var result UntraceablePassResult
	var err error
	// The CLI's database role: it must hold every grant the write needs.
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		result, err = b.pass(runtime, f, "")
	})
	if err != nil {
		t.Fatalf("pass: %v", err)
	}
	state := passStateOf(t, f)
	if state.Version != 7 || state.Next != passPosition || state.LastError == nil ||
		*state.LastError != chainevm.NodeTraceFailed || state.Pass == nil || state.Audits != 1 {
		t.Fatalf("state after the pass = %+v; want the checkpoint as it was and the pass on its last block", state)
	}
	var pass chainevm.UntraceablePass
	if err := json.Unmarshal([]byte(*state.Pass), &pass); err != nil {
		t.Fatal(err)
	}
	want := []chainevm.PassedTransaction{
		{Hash: b.paying.Hex(), Transfers: []chainevm.InternalTransfer{{TracePath: "0",
			From: strings.ToLower(b.contract.Hex()), To: strings.ToLower(b.deposit.Hex()), ValueAtomic: "42"}}},
		{Hash: b.untraceable.Hex(), Failure: "debug_traceTransaction: execution timeout"},
	}
	if pass.BlockHash != b.header.Hash().Hex() || pass.TraceMethod != "debug_traceBlockByNumber" ||
		!reflect.DeepEqual(pass.Transactions, want) {
		t.Fatalf("pass = %+v, want %+v", pass, want)
	}
	if result.Traced != 1 || len(result.Untraced) != 1 || result.Tracked != 2 || len(result.Uncredited) != 0 ||
		result.ArchiveHost != "127.0.0.1" {
		t.Fatalf("result = %+v", result)
	}
	var audited int64
	if err := f.db.Raw(`
		SELECT count(*) FROM audit_events
		 WHERE id = ? AND actor_id = 'cli:oncall@example.com' AND target_id = ?
		   AND before_state->>'last_error' = ? AND (metadata->>'block_position')::bigint = ?
		   AND metadata->>'block_hash' = ? AND (metadata->>'traced')::int = 1
		   AND metadata->'untraced'->0->>'transaction' = ? AND metadata->'untraced'->0->>'failure' LIKE '%execution timeout'
		   AND metadata->>'uncredited_total' = '0' AND metadata->>'archive_host' = '127.0.0.1'
		   AND metadata->>'reason' = 'a call loop no node traces'`,
		result.AuditEventID, f.checkpoint.String(), chainevm.NodeTraceFailed, passPosition, b.header.Hash().Hex(),
		b.untraceable.Hex()).Scan(&audited).Error; err != nil {
		t.Fatal(err)
	}
	if audited != 1 {
		t.Fatalf("no audit row names the pass and its proof (result %+v)", result)
	}
}

// R26-SCALE-TRACE-OPERATOR: one door run passes a run of blocks no node traces, each proven as a single block is, and
// what every untraced transaction of the run paid tracked addresses is named and accepted as one sum.
func TestOnePassCoversARunOfUntraceableBlocks(t *testing.T) {
	f := seedReanchor(t)
	b := newUntraceableBlock(t, f)
	b.set(func(b *untraceableBlock) {
		b.withNext()
		// Each untraced transaction pays the deposit wallet 1 wei by a call.
		b.replay[f.deposit] = [2]int64{0, 1}
	})
	if _, err := b.pass(f.db, f, "1"); !errors.Is(err, ErrUntraceableMovesTracked) ||
		!strings.Contains(err.Error(), b.untraceableNext.Hex()+" paid "+f.deposit.Hex()+" 1 wei") ||
		!strings.Contains(err.Error(), "give -uncredited 2") {
		t.Fatalf("error = %v, want both blocks' wei named and summed", err)
	}
	requireNothingPassed(t, f)
	var result UntraceablePassResult
	var err error
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		result, err = b.pass(runtime, f, "2")
	})
	if err != nil {
		t.Fatalf("pass the run: %v", err)
	}
	if !reflect.DeepEqual(result.Hashes, []string{b.header.Hash().Hex(), b.next.Hash().Hex()}) ||
		result.BlockHash != b.header.Hash().Hex() || result.Traced != 1 || len(result.Untraced) != 2 ||
		result.UncreditedTotal.String() != "2" {
		t.Fatalf("result = %+v", result)
	}
	state := passStateOf(t, f)
	var first chainevm.UntraceablePass
	var run []chainevm.UntraceablePass
	if state.Pass == nil || state.Run == nil || json.Unmarshal([]byte(*state.Pass), &first) != nil ||
		json.Unmarshal([]byte(*state.Run), &run) != nil {
		t.Fatalf("state after the run's pass = %+v", state)
	}
	want := []chainevm.UntraceablePass{{BlockHash: b.next.Hash().Hex(), TraceMethod: "debug_traceBlockByNumber",
		Transactions: []chainevm.PassedTransaction{{Hash: b.untraceableNext.Hex(),
			Failure: "debug_traceTransaction: execution timeout"}}}}
	if first.BlockHash != b.header.Hash().Hex() || len(first.Transactions) != 2 || !reflect.DeepEqual(run, want) ||
		state.Next != passPosition || state.Version != 7 {
		t.Fatalf("passes = %+v then %+v, checkpoint %+v; want block 11's, then block 12's beside it", first, run, state)
	}
	var audited int64
	if err := f.db.Raw(`
		SELECT count(*) FROM audit_events WHERE id = ? AND (metadata->>'blocks')::int = 2
		   AND metadata->'block_hashes'->>1 = ? AND metadata->'untraced'->1->>'transaction' = ?
		   AND metadata->>'uncredited_total' = '2'`,
		result.AuditEventID, b.next.Hash().Hex(), b.untraceableNext.Hex()).Scan(&audited).Error; err != nil ||
		audited != 1 {
		t.Fatalf("no audit row names the run (%v)", err)
	}

	// A later pass of the first block alone replaces the run.
	b.set(func(b *untraceableBlock) { b.next = nil })
	if _, err := b.pass(f.db, f, "1"); err != nil {
		t.Fatalf("the first block alone: %v", err)
	}
	if state := passStateOf(t, f); state.Pass == nil || state.Run != nil {
		t.Fatalf("after a pass of one block the run is still stored: %+v", state)
	}
}

// A call no node traces is not credited: what it paid tracked addresses is named, and passed only once the operator
// gives that sum back; a tracked sender's own value and fee are not counted as paid.
func TestWhatTheUntracedPaidThisDeploymentIsNamedAndPassedOnlyWhenAccepted(t *testing.T) {
	f := seedReanchor(t)
	b := newUntraceableBlock(t, f)
	b.set(func(b *untraceableBlock) {
		b.untraceableFrom, b.untraceableValue = f.treasury, 5
		// The treasury sends it, paying 5 wei of value and 150,000 of fee; the deposit wallet gets 1 wei by a call.
		b.replay[f.treasury] = [2]int64{1_000_000, 1_000_000 - 5 - 150_000}
		b.replay[f.deposit] = [2]int64{0, 1}
	})
	_, err := b.pass(f.db, f, "")
	if !errors.Is(err, ErrUntraceableMovesTracked) || !strings.Contains(err.Error(), b.untraceable.Hex()+" paid "+
		f.deposit.Hex()+" 1 wei") || !strings.Contains(err.Error(), "give -uncredited 1") ||
		strings.Contains(err.Error(), f.treasury.Hex()) || !strings.Contains(err.Error(), "nothing was written") {
		t.Fatalf("error = %v, want the deposit wallet's wei named and the treasury's own spend not", err)
	}
	requireNothingPassed(t, f)
	if _, err := b.pass(f.db, f, "2"); !errors.Is(err, ErrUntraceableMovesTracked) {
		t.Fatalf("another sum: %v", err)
	}
	requireNothingPassed(t, f)

	result, err := b.pass(f.db, f, "1")
	if err != nil {
		t.Fatalf("pass with the sum accepted: %v", err)
	}
	want := []UncreditedReceipt{{Transaction: b.untraceable.Hex(), Address: f.deposit.Hex(), Amount: "1"}}
	if !reflect.DeepEqual(result.Uncredited, want) || result.UncreditedTotal.String() != "1" {
		t.Fatalf("uncredited = %+v (%s)", result.Uncredited, result.UncreditedTotal)
	}
	var named int64
	if err := f.db.Raw(`
		SELECT count(*) FROM audit_events WHERE id = ? AND metadata->>'uncredited_total' = '1'
		   AND metadata->'uncredited'->0->>'address' = ? AND metadata->'uncredited'->0->>'amount' = '1'`,
		result.AuditEventID, f.deposit.Hex()).Scan(&named).Error; err != nil || named != 1 {
		t.Fatalf("the audit row does not name what was left uncredited (%v)", err)
	}
}

func TestThePassRefusesAndWritesNothing(t *testing.T) {
	for name, scenario := range map[string]struct {
		prepare func(t *testing.T, f *reanchorFixture, b *untraceableBlock)
		want    error
		names   string
	}{
		"a scanner failing on something else": {
			prepare: func(t *testing.T, f *reanchorFixture, _ *untraceableBlock) {
				testutil.MustExec(t, f.db, `UPDATE chain_sync_checkpoints SET last_error = 'read_block_failed' WHERE id = ?`,
					f.checkpoint)
			},
			want: ErrNotWedged, names: `last recorded "read_block_failed", not evm_node_trace_failed`,
		},
		"another transaction does not trace alone": {
			prepare: func(_ *testing.T, _ *reanchorFixture, b *untraceableBlock) { b.payingFails = true },
			want:    ErrUntraceableTraces, names: "trace transaction 0 " + crypto.Keccak256Hash([]byte("paying")).Hex(),
		},
		"the untraced one traces alone": {
			prepare: func(_ *testing.T, _ *reanchorFixture, b *untraceableBlock) { b.untraceableTraces = true },
			want:    ErrUntraceableTraces, names: "traces alone",
		},
		"an archive of another block": {
			prepare: func(_ *testing.T, _ *reanchorFixture, b *untraceableBlock) {
				other := types.CopyHeader(b.header)
				other.Extra = []byte("fork")
				b.archiveHeader = other
			},
			want: ErrArchiveDisagrees, names: "check that -archive serves this network's chain",
		},
		"an archive of another block later in the run": {
			prepare: func(_ *testing.T, _ *reanchorFixture, b *untraceableBlock) {
				b.withNext()
				other := types.CopyHeader(b.next)
				other.Extra = []byte("fork")
				b.archiveNext = other
			},
			want: ErrArchiveDisagrees, names: "it has block 12 as",
		},
		"a block that follows another parent": {
			prepare: func(_ *testing.T, _ *reanchorFixture, b *untraceableBlock) {
				moved := types.CopyHeader(b.header)
				moved.ParentHash = common.HexToHash("0xabab")
				b.header, b.archiveHeader = moved, moved
			},
			want: ErrArchiveDisagrees, names: "let the scanner follow the reorg first",
		},
		"an archive that does not replay": {
			prepare: func(_ *testing.T, _ *reanchorFixture, b *untraceableBlock) { b.archiveRefusesReplay = true },
			want:    ErrUntraceableTraces, names: "answers debug_traceTransaction with prestateTracer",
		},
		"a replay that takes from a tracked address": {
			prepare: func(_ *testing.T, f *reanchorFixture, b *untraceableBlock) {
				b.replay[f.deposit] = [2]int64{10, 3}
			},
			want: ErrArchiveDisagrees, names: "takes 7 wei from " + "0x2D23690a2960674D90E421DC123ed6FF022d5102",
		},
		"an accepted sum it did not pay": {
			prepare: func(_ *testing.T, _ *reanchorFixture, _ *untraceableBlock) {},
			want:    ErrUntraceableMovesTracked, names: "0 wei in all, -uncredited says 1",
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := seedReanchor(t)
			b := newUntraceableBlock(t, f)
			b.set(func(b *untraceableBlock) { scenario.prepare(t, f, b) })
			uncredited := ""
			if name == "an accepted sum it did not pay" {
				uncredited = "1"
			}
			_, err := b.pass(f.db, f, uncredited)
			if !errors.Is(err, scenario.want) || !strings.Contains(err.Error(), scenario.names) ||
				(scenario.want != ErrNotWedged && !strings.Contains(err.Error(), "nothing was written")) {
				t.Fatalf("error = %v, want %v naming %q and that nothing was written", err, scenario.want, scenario.names)
			}
			requireNothingPassed(t, f)
		})
	}
}

// A malformed transaction or sum is refused before any node or row is read.
func TestThePassRefusesWhatItCannotRead(t *testing.T) {
	f := seedReanchor(t)
	b := newUntraceableBlock(t, f)
	for name, request := range map[string]UntraceablePassRequest{
		"a short hash":              {Untraced: []string{"0xabcd"}, Uncredited: ""},
		"a hash with no 0x":         {Untraced: []string{strings.Repeat("ab", 32)}},
		"a negative sum":            {Untraced: []string{b.untraceable.Hex()}, Uncredited: "-1"},
		"a sum that is not a whole": {Untraced: []string{b.untraceable.Hex()}, Uncredited: "1.5"},
		"a run past the most":       {Untraced: []string{b.untraceable.Hex()}, Blocks: chainevm.MaximumUntraceableRun + 1},
		"a negative run":            {Untraced: []string{b.untraceable.Hex()}, Blocks: -1},
	} {
		request.BlockchainID, request.ArchiveURL = f.network, b.archiveURL
		request.Operator, request.Reason = "cli:oncall@example.com", "a call loop no node traces"
		opened := false
		_, err := PassUntraceable(context.Background(), f.db, func(ctx context.Context, network uuid.UUID, archive string) (
			*eth_client.EthereumClient, *eth_client.EthereumClient, error,
		) {
			opened = true
			return f.nodes(b.configuredURL)(ctx, network, archive)
		}, request)
		if err == nil || opened || !(strings.Contains(err.Error(), "-tx") || strings.Contains(err.Error(), "-uncredited") ||
			strings.Contains(err.Error(), "-blocks")) {
			t.Fatalf("%s: error = %v, node opened %v; want it refused by its flag before any node", name, err, opened)
		}
	}
	requireNothingPassed(t, f)
}

// What changes while the proof runs is found under the checkpoint's lock, before anything is written.
func TestThePassRefusesWhatChangedWhileTheProofRan(t *testing.T) {
	for name, scenario := range map[string]struct {
		change func(t *testing.T, f *reanchorFixture)
		want   error
	}{
		"the scanner read its block after all": {
			change: func(t *testing.T, f *reanchorFixture) {
				testutil.MustExec(t, f.db, `UPDATE chain_sync_checkpoints SET version = version + 1 WHERE id = ?`,
					f.checkpoint)
			},
			want: ErrReanchorStateMoved,
		},
		"a deposit address was issued": {
			change: func(t *testing.T, f *reanchorFixture) {
				testutil.MustExec(t, f.db, `
					INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path, created_at, updated_at)
					SELECT ?, '0x981c49419303C13fAEc9bcaB36146071eDAaD891', id, 2, 'm/44h/60h/0h/0/2', now(), now()
					  FROM wallet_meta WHERE blockchain_id = ?`, uuid.New(), f.network)
			},
			want: ErrTrackedAddressesMoved,
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := seedReanchor(t)
			b := newUntraceableBlock(t, f)
			var once sync.Once
			b.set(func(b *untraceableBlock) { b.onReplay = func() { once.Do(func() { scenario.change(t, f) }) } })
			_, err := b.pass(f.db, f, "")
			if !errors.Is(err, scenario.want) || !strings.Contains(err.Error(), "nothing was written") {
				t.Fatalf("error = %v, want %v", err, scenario.want)
			}
			if state := passStateOf(t, f); state.Pass != nil || state.Audits != 0 {
				t.Fatalf("a refused pass wrote %+v", state)
			}
		})
	}
}

// The terminal door names what it did, and the operator is recorded as the terminal's.
func TestTheUntraceablePassCommandNamesWhatItDid(t *testing.T) {
	f := seedReanchor(t)
	b := newUntraceableBlock(t, f)
	deps := Dependencies{ReanchorNodes: f.nodes(b.configuredURL)}
	var out strings.Builder
	err := Run(context.Background(), f.db, deps, &out, []string{"evm-untraceable-pass", "-network", f.network.String(),
		"-tx", " " + b.untraceable.Hex() + " ,", "-archive", b.archiveURL + "/v1/secret-provider-key",
		"-operator", "oncall@example.com", "-reason", "a call loop no node traces"})
	if err != nil {
		t.Fatalf("evm-untraceable-pass: %v\n%s", err, out.String())
	}
	for _, want := range []string{
		"passed block 11 " + b.header.Hash().Hex(),
		"waited on:     evm_node_trace_failed",
		"traced alone:  1 transaction(s) with debug_traceTransaction on the configured node",
		"untraced:      " + b.untraceable.Hex() + ", whose own trace failed: debug_traceTransaction: execution timeout",
		"proof:         127.0.0.1 replayed each untraced transaction for 2 tracked address(es)",
		"The scanner reads block 11 from the pass at its next cycle",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output does not name %q:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "secret-provider-key") {
		t.Fatalf("the output printed the archive URL's key:\n%s", out.String())
	}
	var actor string
	if err := f.db.Raw(`SELECT actor_id FROM audit_events WHERE action = 'chain_sync_checkpoint.pass_untraceable'`).
		Scan(&actor).Error; err != nil || actor != "cli:oncall@example.com" {
		t.Fatalf("audit actor = %q (%v)", actor, err)
	}

	b.set(func(b *untraceableBlock) { b.withNext() })
	out.Reset()
	if err := Run(context.Background(), f.db, deps, &out, []string{"evm-untraceable-pass", "-network", f.network.String(),
		"-blocks", "2", "-tx", b.untraceable.Hex() + "," + b.untraceableNext.Hex(), "-archive", b.archiveURL,
		"-operator", "oncall@example.com", "-reason", "a run of call loops no node traces"}); err != nil {
		t.Fatalf("evm-untraceable-pass -blocks 2: %v\n%s", err, out.String())
	}
	for _, want := range []string{
		"passed block 11 " + b.header.Hash().Hex(), "  and block 12:  " + b.next.Hash().Hex(),
		"untraced:      " + b.untraceableNext.Hex(), "The scanner reads blocks 11 to 12 from the pass at its next cycle",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output does not name %q:\n%s", want, out.String())
		}
	}
	out.Reset()
	if err := Run(context.Background(), f.db, deps, &out, []string{"evm-untraceable-pass", "-network", f.network.String(),
		"-blocks", "0", "-archive", b.archiveURL, "-operator", "oncall@example.com", "-reason", "none"}); err == nil ||
		!strings.Contains(err.Error(), "-blocks 0") {
		t.Fatalf("-blocks 0: %v", err)
	}
}
