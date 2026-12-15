package runtime_test

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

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
		const storm = 15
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
