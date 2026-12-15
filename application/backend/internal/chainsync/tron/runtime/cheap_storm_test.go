package runtime_test

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	chaintron "github.com/devforth/fiatless/application/backend/internal/chainsync/tron"
	tronruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/tron/runtime"
	"github.com/devforth/fiatless/application/backend/internal/tasks"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/pkg/blockchains/tron/client/credits"
	"github.com/devforth/fiatless/application/backend/pkg/blockchains/tron/client/jsonrpc"
	api "github.com/devforth/fiatless/application/backend/pkg/proto/tron/api"
	core "github.com/devforth/fiatless/application/backend/pkg/proto/tron/core"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
)

// A node behind a free plan: every call waits on the pacer first, as the gRPC interceptor makes it.
type pacedNode struct {
	pacer  *credits.Pacer
	mu     sync.Mutex
	head   int64
	blocks map[int64]*api.BlockExtention
	byID   map[string]*core.TransactionInfo
	calls  map[string]int
}

func (n *pacedNode) paid(ctx context.Context, method string) error {
	if err := n.pacer.Wait(ctx, method); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	n.mu.Lock()
	n.calls[method]++
	n.mu.Unlock()
	return nil
}

func (n *pacedNode) count(method string) int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.calls[method]
}

func (n *pacedNode) GetNowBlock(ctx context.Context) (*api.BlockExtention, error) {
	if err := n.paid(ctx, credits.HeadMethod); err != nil {
		return nil, err
	}
	return n.blocks[n.head], nil
}

func (n *pacedNode) GetBlockByNum(ctx context.Context, number int64) (*api.BlockExtention, error) {
	if err := n.paid(ctx, credits.BlockMethod); err != nil {
		return nil, err
	}
	if block, ok := n.blocks[number]; ok {
		return block, nil
	}
	return nil, fmt.Errorf("no Tron block %d", number)
}

func (n *pacedNode) GetTransactionInfoByBlockNum(ctx context.Context, _ int64) ([]*core.TransactionInfo, error) {
	return nil, n.paid(ctx, credits.BlockInfosMethod)
}

func (n *pacedNode) GetBlockRange(ctx context.Context, from, to int64) ([]*api.BlockExtention, error) {
	if err := n.paid(ctx, credits.BlockRangeMethod); err != nil {
		return nil, err
	}
	var blocks []*api.BlockExtention
	for number := from; number < to && number <= n.head; number++ {
		blocks = append(blocks, n.blocks[number])
	}
	return blocks, nil
}

func (n *pacedNode) GetTransactionInfoByID(ctx context.Context, id []byte) (*core.TransactionInfo, error) {
	if err := n.paid(ctx, credits.InfoByIDMethod); err != nil {
		return nil, err
	}
	if info, ok := n.byID[hex.EncodeToString(id)]; ok {
		return info, nil
	}
	return &core.TransactionInfo{}, nil
}

// No TRC-20 is listed, so the logs node is never asked.
func (n *pacedNode) Head(context.Context) (uint64, error) { return 0, fmt.Errorf("no logs node") }

func (n *pacedNode) Logs(context.Context, uint64, uint64, []string, string) ([]jsonrpc.Log, error) {
	return nil, fmt.Errorf("no logs node")
}

func (n *pacedNode) BlockHash(context.Context, uint64) (string, error) {
	return "", fmt.Errorf("no logs node")
}

// The pacer passes five 80-credit infos a 1.2 s window, about 354 inside the live scanner's 85 s read.
const stormTransfers = 400

// One block holding more one-sun transfers to a deposit address than a free plan's credits read inside the live
// scanner's 85 s is read over runs that each go on past the infos the last got, and each info is paid once.
func TestACheapBlockPastWhatOneReadHoldsIsReadOverReadsThatEachAdvance(t *testing.T) {
	testutil.Budget(t)
	t.Run("in the first range a run reads: the cut is named", func(t *testing.T) {
		const storm = 3
		node, run, checkpoint := stormNetwork(t, storm)
		took, infos, err := run()
		next, lastError, rows := checkpoint()
		t.Logf("first run: %s, %d infos, next_position %d, err %.200v", took.Round(time.Millisecond), infos, next, err)
		if err == nil || !strings.Contains(err.Error(), chaintron.NodeSlowerThanLease) || lastError == nil ||
			*lastError != chaintron.NodeSlowerThanLease || next > storm || rows != 0 || infos == 0 ||
			infos >= stormTransfers {
			t.Fatalf("the first run took %s and got %d infos: next_position %d, last_error %v, %d rows, err %v; want "+
				"it cut at the lease, named %s, the block neither skipped nor written", took, infos, next, lastError,
				rows, err, chaintron.NodeSlowerThanLease)
		}
		took, infos, err = run()
		next, lastError, rows = checkpoint()
		t.Logf("second run: %s, %d infos, next_position %d, err %v", took.Round(time.Millisecond), infos, next, err)
		if err != nil || lastError != nil || next <= storm || rows != stormTransfers {
			t.Fatalf("the second run: next_position %d, last_error %v, %d of %d transfers written, err %v", next,
				lastError, rows, stormTransfers, err)
		}
		requireEachInfoPaidOnce(t, node)
	})
	// Prefetches read the ranges past the scanner's block on their own; their reads must count for the scanner's.
	t.Run("past a range, with prefetches reading ahead", func(t *testing.T) {
		const storm = 25
		node, run, checkpoint := stormNetwork(t, storm)
		for attempt := 1; attempt <= 3; attempt++ {
			took, infos, err := run()
			next, lastError, rows := checkpoint()
			t.Logf("run %d: %s, %d infos, next_position %d, last_error %v, err %.200v", attempt,
				took.Round(time.Millisecond), infos, next, lastError, err)
			if next > storm && rows == stormTransfers {
				requireEachInfoPaidOnce(t, node)
				return
			}
		}
		t.Fatalf("block %d was not read in three runs", storm)
	})
	// A range is read again from its first block after each cut: one whose transfers span its blocks and take longer
	// than the infos' 10 minutes to pay for must still go on past the last read, with the day's burst left or spent.
	const within, infosKeptFor = 30 * time.Minute, 10 * time.Minute
	for _, shape := range []struct {
		name              string
		transfers, blocks int
		dayTokens         float64
		listed            bool
	}{
		{"1,500 over 10 blocks, the day's burst left", 1500, 10, 100_000, false},
		{"1,600 over 2 blocks, the day's burst left", 1600, 2, 100_000, false},
		{"250 over 10 blocks, the day's burst spent", 250, 10, 0, false},
		{"200 over 10 blocks beside a listed token, the burst spent", 200, 10, 0, true},
	} {
		t.Run(shape.name+", on a virtual clock", func(t *testing.T) {
			const first, last = 7, 16
			clock, node, source := virtualNetwork(t, shape.dayTokens, shape.listed, func(number int64) int {
				if offset := int(number - first); offset >= 0 && offset < shape.blocks {
					return shape.transfers/shape.blocks + min(1, max(0, shape.transfers%shape.blocks-offset))
				}
				return 0
			})
			node.head = func() int64 { return last }
			start, reads := clock.now, 0
			var envelope scan.BlockEnvelope[chaintron.Observation]
			for err := error(nil); reads == 0 || err != nil; reads++ {
				if clock.now.Sub(start) > within {
					t.Fatalf("not read in %s: %d reads, %d infos paid for %d transfers (last %v)", within, reads,
						node.calls[credits.InfoByIDMethod], shape.transfers, err)
				}
				envelope, err = clock.run(func(ctx context.Context) (scan.BlockEnvelope[chaintron.Observation], error) {
					if _, err := source.Heads(ctx); err != nil {
						return scan.BlockEnvelope[chaintron.Observation]{}, err
					}
					return source.Block(ctx, first)
				})
				if err != nil && !errors.Is(err, context.DeadlineExceeded) {
					t.Fatal(err)
				}
				clock.now = clock.now.Add(3 * time.Second)
			}
			took, observed := clock.now.Sub(start), len(envelope.Observations)
			for position := uint64(first + 1); position <= last; position++ {
				envelope, err := source.Block(context.Background(), position)
				if err != nil {
					t.Fatalf("block %d of the range read: %v", position, err)
				}
				observed += len(envelope.Observations)
			}
			t.Logf("read in %d reads over %s, %d infos paid for %d transfers, calls %v", reads, took.Round(time.Second),
				node.calls[credits.InfoByIDMethod], shape.transfers, node.calls)
			if observed != shape.transfers || node.calls[credits.InfoByIDMethod] != shape.transfers {
				t.Fatalf("%d transfers observed and %d infos paid, want each of the %d once", observed,
					node.calls[credits.InfoByIDMethod], shape.transfers)
			}
			if took < infosKeptFor {
				t.Fatalf("read in %s: the shape never outlived the infos' %s", took, infosKeptFor)
			}
		})
	}
	// The documented volume fits the deposit side's day with the head still read once a range, about every 30 s:
	// 13,000 transactions where a listed token moves in every block, 10,500 where each range also reads its last block.
	for _, shape := range []struct {
		name   string
		perDay float64
		moves  bool
	}{
		{"13,000 transactions a day, a listed token moving in every block", 13_000, true},
		{"10,500 transactions a day, a listed token moving rarely", 10_500, false},
	} {
		t.Run(shape.name+", on a virtual clock", func(t *testing.T) {
			clock, node, source := virtualNetwork(t, 0, true, nil)
			node.moves = shape.moves
			start := clock.now
			node.head = func() int64 { return 1_000 + int64(clock.now.Sub(start)/(3*time.Second)) }
			node.watched = func(number int64) int {
				return int(float64(number+1)*shape.perDay*3/86_400) - int(float64(number)*shape.perDay*3/86_400)
			}
			next, worst := node.head(), int64(0)
			for clock.now.Sub(start) < 48*time.Hour {
				_, err := clock.run(func(ctx context.Context) (scan.BlockEnvelope[chaintron.Observation], error) {
					heads, err := source.Heads(ctx)
					for steps := 0; err == nil && steps < 60 && uint64(next) <= heads.Observed.Position; steps++ { //nolint:gosec // G115: positive
						if _, err = source.Block(ctx, uint64(next)); err == nil { //nolint:gosec // G115: positive
							next++
						}
					}
					return scan.BlockEnvelope[chaintron.Observation]{}, err
				})
				if err != nil && !errors.Is(err, context.DeadlineExceeded) {
					t.Fatal(err)
				}
				worst = max(worst, node.head()-next+1)
				clock.now = clock.now.Add(3 * time.Second)
			}
			t.Logf("48 h at %.0f a day: worst %d blocks behind, %d head reads, %d ranges, calls %v", shape.perDay, worst,
				node.calls[credits.HeadMethod], node.calls[credits.BlockRangeMethod], node.calls)
			if worst > chaintron.RangeBlocks+1 {
				t.Fatalf("the scanner fell %d blocks behind the head at %.0f a day: its head read less than once a range",
					worst, shape.perDay)
			}
		})
	}
}

// A clock budget tests move by hand: the pacer's waits and each call's round trip advance it, and a read's own bound
// cuts a wait that would pass it, as the scanner's context does.
type virtualClock struct{ now, deadline time.Time }

func (c *virtualClock) wait(_ context.Context, d time.Duration) error {
	// A real timer fires late: on time to the nanosecond, the pacer's day can land a hair under a call's cost.
	d += 100 * time.Microsecond
	if !c.deadline.IsZero() && c.now.Add(d).After(c.deadline) {
		c.now = c.deadline
		return context.DeadlineExceeded
	}
	c.now = c.now.Add(d)
	return nil
}

// One live run's reads, inside the scanner's 85 s.
func (c *virtualClock) run(
	read func(context.Context) (scan.BlockEnvelope[chaintron.Observation], error),
) (scan.BlockEnvelope[chaintron.Observation], error) {
	c.deadline = c.now.Add(85 * time.Second)
	defer func() { c.deadline = time.Time{} }()
	return read(context.Background())
}

// A free plan's node on a virtual clock, each call waiting on the plan's pacer, then a 150 ms round trip. Block n holds
// watched(n) one-sun transfers to the deposit address, and with moves a listed token's transfer between two others.
type virtualNode struct {
	clock   *virtualClock
	pacer   *credits.Pacer
	head    func() int64
	watched func(number int64) int
	moves   bool
	calls   map[string]int
}

const virtualToken byte = 0xaa

func virtualNetwork(t *testing.T, dayTokens float64, listed bool, watched func(int64) int) (
	*virtualClock, *virtualNode, *chaintron.RPCSource) {
	t.Helper()
	clock := &virtualClock{now: time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)}
	pacer := credits.NewPacerOn(func() time.Time { return clock.now }, clock.wait, dayTokens)
	pacer.SetPlan(true, credits.DefaultPerSecond)
	node := &virtualNode{clock: clock, pacer: pacer, watched: watched, calls: map[string]int{}}
	set := chaintron.Watched{Addresses: map[string]struct{}{tronTestAddress(0x22): {}}}
	if listed {
		set.Contracts = []string{tronTestAddress(virtualToken)}
	}
	source, err := chaintron.NewRPCSource(node, chaintron.RPCSourceConfig{Clock: func() time.Time { return clock.now },
		Cheap: &chaintron.CheapReads{Cheap: func() bool { return true }, Ranges: node, Logs: node,
			LogsSetting: "TRON_NODE_HTTP_URL", Watched: func(context.Context) (chaintron.Watched, error) { return set, nil }}})
	if err != nil {
		t.Fatal(err)
	}
	return clock, node, source
}

func (n *virtualNode) paid(ctx context.Context, method string) error {
	if err := n.pacer.Wait(ctx, method); err != nil {
		return err
	}
	n.calls[method]++
	n.clock.now = n.clock.now.Add(150 * time.Millisecond)
	return nil
}

// Ids carry their block's number, so an info is answered from its id alone.
func virtualID(kind byte, number int64, index int) []byte {
	id := make([]byte, 32)
	id[0] = kind
	binary.BigEndian.PutUint64(id[8:], uint64(number)) //nolint:gosec // G115: positive
	binary.BigEndian.PutUint32(id[28:], uint32(index)) //nolint:gosec // G115: positive
	return id
}

func (n *virtualNode) block(number int64) *api.BlockExtention {
	var txs []*api.TransactionExtention
	contract := func(id []byte, kind core.Transaction_Contract_ContractType, body proto.Message) *api.TransactionExtention {
		value, _ := proto.Marshal(body)
		return &api.TransactionExtention{Txid: id, Transaction: &core.Transaction{
			RawData: &core.TransactionRaw{Contract: []*core.Transaction_Contract{{Type: kind,
				Parameter: &anypb.Any{Value: value}}}},
			Ret: []*core.Transaction_Result{{ContractRet: core.Transaction_Result_SUCCESS}}}}
	}
	for i := range n.watched(number) {
		txs = append(txs, contract(virtualID(0xd1, number, i), core.Transaction_Contract_TransferContract,
			&core.TransferContract{OwnerAddress: addressBytes(byte(0x40 + i%100)), ToAddress: addressBytes(0x22), Amount: 1}))
	}
	if n.moves {
		txs = append(txs, contract(virtualID(0xd2, number, 0), core.Transaction_Contract_TriggerSmartContract,
			&core.TriggerSmartContract{OwnerAddress: addressBytes(0x33), ContractAddress: addressBytes(virtualToken)}))
	}
	var root []byte
	if len(txs) > 0 {
		root = hash(0x7e)
	}
	return &api.BlockExtention{Blockid: virtualID(0xb0, number, 0), Transactions: txs,
		BlockHeader: &core.BlockHeader{RawData: &core.BlockHeaderRaw{Number: number,
			ParentHash: virtualID(0xb0, number-1, 0), TxTrieRoot: root,
			Timestamp: time.Now().UTC().Add(-time.Minute).UnixMilli()}}}
}

func (n *virtualNode) GetNowBlock(ctx context.Context) (*api.BlockExtention, error) {
	if err := n.paid(ctx, credits.HeadMethod); err != nil {
		return nil, err
	}
	return n.block(n.head()), nil
}

func (n *virtualNode) GetBlockByNum(ctx context.Context, number int64) (*api.BlockExtention, error) {
	if err := n.paid(ctx, credits.BlockMethod); err != nil {
		return nil, err
	}
	return n.block(number), nil
}

func (n *virtualNode) GetTransactionInfoByBlockNum(ctx context.Context, _ int64) ([]*core.TransactionInfo, error) {
	return nil, n.paid(ctx, credits.BlockInfosMethod)
}

func (n *virtualNode) GetBlockRange(ctx context.Context, from, to int64) ([]*api.BlockExtention, error) {
	if err := n.paid(ctx, credits.BlockRangeMethod); err != nil {
		return nil, err
	}
	var blocks []*api.BlockExtention
	for number := from; number < to && number <= n.head(); number++ {
		blocks = append(blocks, n.block(number))
	}
	return blocks, nil
}

func (n *virtualNode) GetTransactionInfoByID(ctx context.Context, id []byte) (*core.TransactionInfo, error) {
	if err := n.paid(ctx, credits.InfoByIDMethod); err != nil {
		return nil, err
	}
	return &core.TransactionInfo{Id: id, BlockNumber: int64(binary.BigEndian.Uint64(id[8:16])), Fee: 266_000, //nolint:gosec // G115: virtualID's
		Result: core.TransactionInfo_SUCESS}, nil
}

func (n *virtualNode) Head(ctx context.Context) (uint64, error) {
	if err := n.paid(ctx, credits.BlockNumberMethod); err != nil {
		return 0, err
	}
	return uint64(n.head()), nil //nolint:gosec // G115: positive
}

// The listed token's transfers, one a block where it moves.
func (n *virtualNode) Logs(ctx context.Context, from, to uint64, _ []string, _ string) ([]jsonrpc.Log, error) {
	if err := n.paid(ctx, credits.LogsMethod); err != nil {
		return nil, err
	}
	var logs []jsonrpc.Log
	for number := int64(from); n.moves && number <= int64(to) && number <= n.head(); number++ { //nolint:gosec // G115: a range's
		word := "0x" + strings.Repeat("0", 64)
		logs = append(logs, jsonrpc.Log{Address: "0x" + hex.EncodeToString(addressBytes(virtualToken)[1:]),
			Topics: []string{chaintron.TRC20TransferTopic, word, word}, Data: word,
			BlockNumber: fmt.Sprintf("0x%x", number), BlockHash: "0x" + hex.EncodeToString(virtualID(0xb0, number, 0)),
			TransactionHash: "0x" + hex.EncodeToString(virtualID(0xd2, number, 0))})
	}
	return logs, nil
}

func (n *virtualNode) BlockHash(ctx context.Context, number uint64) (string, error) {
	if err := n.paid(ctx, credits.BlockByNumberMethod); err != nil {
		return "", err
	}
	if int64(number) > n.head() { //nolint:gosec // G115: a range's
		return "", fmt.Errorf("Tron JSON-RPC eth_getBlockByNumber %w", jsonrpc.ErrNoResult)
	}
	return "0x" + hex.EncodeToString(virtualID(0xb0, int64(number), 0)), nil //nolint:gosec // G115: a range's
}

func requireEachInfoPaidOnce(t *testing.T, node *pacedNode) {
	t.Helper()
	if read := node.count(credits.InfoByIDMethod); read != stormTransfers {
		t.Fatalf("%d infos read for %d transfers: a cut read's credits were spent again", read, stormTransfers)
	}
	t.Logf("the block's infos took %d credits of the deposit side's %d a day",
		stormTransfers*credits.Cost(credits.InfoByIDMethod), credits.DayCredits-credits.ReserveCredits)
}

// A network of blocks 0 to 30 read cheaply on a free plan, block storm holding stormTransfers to one deposit
// address; run is one live run as the task loop gives it, the cycle's delay before it.
func stormNetwork(t *testing.T, storm int64) (*pacedNode, func() (time.Duration, int, error),
	func() (int64, *string, int64)) {
	t.Helper()
	const head, transfers = 30, stormTransfers
	pacer := credits.NewPacer()
	pacer.SetPlan(true, credits.DefaultPerSecond)
	node := &pacedNode{pacer: pacer, head: head, blocks: nileChain(t), byID: map[string]*core.TransactionInfo{},
		calls: map[string]int{}}
	watched := tronTestAddress(0x22)
	for number := int64(2); number <= head; number++ {
		var txs []*api.TransactionExtention
		for i := 0; number == storm && i < transfers; i++ {
			body, err := proto.Marshal(&core.TransferContract{OwnerAddress: addressBytes(byte(0x40 + i%100)),
				ToAddress: addressBytes(0x22), Amount: 1})
			if err != nil {
				t.Fatal(err)
			}
			id := make([]byte, 32)
			id[0] = 0xd5
			binary.BigEndian.PutUint32(id[28:], uint32(i)) //nolint:gosec // G115: below transfers
			txs = append(txs, &api.TransactionExtention{Txid: id, Transaction: &core.Transaction{
				RawData: &core.TransactionRaw{Contract: []*core.Transaction_Contract{{
					Type: core.Transaction_Contract_TransferContract, Parameter: &anypb.Any{Value: body}}}},
				Ret: []*core.Transaction_Result{{ContractRet: core.Transaction_Result_SUCCESS}},
			}})
			node.byID[hex.EncodeToString(id)] = &core.TransactionInfo{Id: id, BlockNumber: number, Fee: 266_000,
				Result: core.TransactionInfo_SUCESS}
		}
		node.blocks[number] = block(number, byte(number), byte(number-1), txs...)
	}

	db := testutil.NewPostgresDB(t)
	blockchainID := seedNetwork(t, db)
	metaID := uuid.New()
	testutil.MustExec(t, db, `INSERT INTO wallet_meta (id, blockchain_id) VALUES (?, ?)`, metaID, blockchainID)
	testutil.MustExec(t, db, `INSERT INTO wallets (id, address, derivation_index, derivation_path, meta_id, created_at,
		updated_at) VALUES (?, ?, 1, 'm/test/1', ?, now(), now())`, uuid.New(), watched, metaID)
	bundle, err := tronruntime.New(db, node, tronruntime.Network{BlockchainID: blockchainID,
		Reference: tronruntime.NileReference, Cheap: &chaintron.CheapReads{Cheap: func() bool { return true },
			Ranges: node, Logs: node, LogsSetting: "TRON_NODE_HTTP_URL"}},
		tronruntime.Config{Owner: "tron-cheap-storm-test", RequiredConfirmations: 25, MaxReorgDepth: 64})
	if err != nil {
		t.Fatal(err)
	}
	if err := bundle.Provision(context.Background()); err != nil {
		t.Fatalf("provision: %v", err)
	}
	var live tasks.Task
	for _, task := range bundle.Tasks() {
		if strings.HasPrefix(task.Name, "canonical-tron-live-") {
			live = task
		}
	}
	ran := false
	run := func() (time.Duration, int, error) {
		if ran {
			time.Sleep(*live.CycleDelay)
		}
		ran = true
		before := node.count(credits.InfoByIDMethod)
		ctx, cancel := tasks.RunContext(context.Background(), live.Timeout)
		defer cancel()
		started := time.Now()
		err := live.Do(ctx)
		return time.Since(started), node.count(credits.InfoByIDMethod) - before, err
	}
	checkpoint := func() (next int64, lastError *string, rows int64) {
		if err := db.Raw(`SELECT next_position, last_error FROM chain_sync_checkpoints WHERE blockchain_id = ?`,
			blockchainID).Row().Scan(&next, &lastError); err != nil {
			t.Fatal(err)
		}
		if err := db.Raw(`SELECT count(*) FROM chain_transactions WHERE blockchain_id = ? AND inclusion_position = ?`,
			blockchainID, storm).Scan(&rows).Error; err != nil {
			t.Fatal(err)
		}
		return next, lastError, rows
	}
	return node, run, checkpoint
}
