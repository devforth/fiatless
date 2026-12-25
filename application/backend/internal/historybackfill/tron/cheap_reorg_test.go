package tron

// TRX a contract sends, which only full reads see, through the real node source: full reads, cheap ones, a reorg, a walk.

import (
	"context"
	"encoding/hex"
	"fmt"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"

	tronaddress "github.com/devforth/fiatless/application/backend/internal/blockchains/tron/address"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	chaintron "github.com/devforth/fiatless/application/backend/internal/chainsync/tron"
	api "github.com/devforth/fiatless/application/backend/internal/proto/tron/api"
	core "github.com/devforth/fiatless/application/backend/internal/proto/tron/core"
)

// A stranger's call in block 2 of forks A and B has a contract send the wallet 5 TRX; fork C, off block 1, lacks it.
type contractPaysRPC struct {
	mu    sync.Mutex
	fork  string
	tip   int64
	fee   map[string]int64
	base  time.Time
	cheap atomic.Bool
	// Past the last head read, so a cheap read asks for the head again.
	ahead time.Duration
}

func (r *contractPaysRPC) switchTo(fork string, tip int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.fork, r.tip, r.ahead = fork, tip, r.ahead+chaintron.CheapHeadsEvery
}

func (r *contractPaysRPC) clock() time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return time.Now().Add(r.ahead)
}

func rawTron(base58 string) []byte {
	address, err := tronaddress.NewTronAddressFromBase58(base58)
	if err != nil {
		panic(err)
	}
	return address.Bytes()
}

func (r *contractPaysRPC) at(number int64) (*api.BlockExtention, []*core.TransactionInfo, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if number > r.tip {
		return nil, nil, fmt.Errorf("no block %d yet", number)
	}
	hash := func(position int64) []byte {
		raw, _ := hex.DecodeString(raceHash(r.fork, uint64(max(position, 0))))
		return raw
	}
	stamp := r.base.Add(time.Duration(number) * 3 * time.Second).UnixMilli()
	header := &core.BlockHeaderRaw{Number: number, ParentHash: hash(number - 1), TxTrieRoot: make([]byte, 32),
		Timestamp: stamp}
	block := &api.BlockExtention{Blockid: hash(number), BlockHeader: &core.BlockHeader{RawData: header}}
	if number != 2 || r.fork == "C" {
		return block, nil, nil
	}
	call, err := proto.Marshal(&core.TriggerSmartContract{
		OwnerAddress: rawTron(thirdAddress), ContractAddress: rawTron(usdtContract)})
	if err != nil {
		return nil, nil, err
	}
	id, _ := hex.DecodeString(raceDepositTx)
	header.TxTrieRoot = hash(number)
	block.Transactions = []*api.TransactionExtention{{Txid: id, Transaction: &core.Transaction{
		RawData: &core.TransactionRaw{Contract: []*core.Transaction_Contract{{
			Type: core.Transaction_Contract_TriggerSmartContract, Parameter: &anypb.Any{Value: call}}}},
		Ret: []*core.Transaction_Result{{ContractRet: core.Transaction_Result_SUCCESS}},
	}}}
	return block, []*core.TransactionInfo{{Id: id, Fee: r.fee[r.fork], BlockNumber: number, BlockTimeStamp: stamp,
		Receipt: &core.ResourceReceipt{Result: core.Transaction_Result_SUCCESS},
		InternalTransactions: []*core.InternalTransaction{{
			CallerAddress: rawTron(usdtContract), TransferToAddress: rawTron(walletAddress), Note: []byte("call"),
			CallValueInfo: []*core.InternalTransaction_CallValueInfo{{CallValue: 5_000_000}}}},
	}}, nil
}

func (r *contractPaysRPC) GetNowBlock(ctx context.Context) (*api.BlockExtention, error) {
	r.mu.Lock()
	tip := r.tip
	r.mu.Unlock()
	return r.GetBlockByNum(ctx, tip)
}

func (r *contractPaysRPC) GetBlockByNum(_ context.Context, number int64) (*api.BlockExtention, error) {
	block, _, err := r.at(number)
	return block, err
}

func (r *contractPaysRPC) GetTransactionInfoByBlockNum(_ context.Context, number int64) ([]*core.TransactionInfo, error) {
	_, infos, err := r.at(number)
	return infos, err
}

func (r *contractPaysRPC) GetBlockRange(_ context.Context, from, to int64) ([]*api.BlockExtention, error) {
	var blocks []*api.BlockExtention
	for number := from; number < to; number++ {
		if block, _, err := r.at(number); err == nil {
			blocks = append(blocks, block)
		}
	}
	return blocks, nil
}

func (r *contractPaysRPC) GetTransactionInfoByID(context.Context, []byte) (*core.TransactionInfo, error) {
	_, infos, err := r.at(2)
	return infos[0], err
}

// Full reads credit the TRX; the plan falls to cheap reads, which miss it, and a reorg puts the call in another block;
// full reads return, and a walk of that block has it credited again. The next reorg takes it back.
func TestTRXAContractSentIsCreditedByAWalkAfterACheaplyReadReorg(t *testing.T) {
	for name, feeB := range map[string]int64{"the same fee": 345_000, "another fee": 500_000} {
		t.Run(name, func(t *testing.T) {
			node := &contractPaysRPC{fork: "A", tip: 1, fee: map[string]int64{"A": 345_000, "B": feeB},
				base: time.Now().UTC().Add(-time.Hour).Truncate(time.Second)}
			var lane *raceLane
			source, err := chaintron.NewRPCSource(node, chaintron.RPCSourceConfig{Clock: node.clock,
				Cheap: &chaintron.CheapReads{Cheap: node.cheap.Load, Ranges: node,
					Watched: func(ctx context.Context) (chaintron.Watched, error) {
						watched := chaintron.Watched{Addresses: map[string]struct{}{}}
						addresses, err := scan.TrackedAddresses(lane.runtime.WithContext(ctx), lane.networkID)
						for _, address := range addresses {
							watched.Addresses[address] = struct{}{}
						}
						return watched, err
					}}})
			if err != nil {
				t.Fatal(err)
			}
			lane = newRaceLaneOn(t, 1, source)
			lane.walletID = seedTronWallet(t, lane.db, lane.networkID)
			want := func(step string, want raceLedger) {
				t.Helper()
				lane.drain(t)
				if got := lane.ledger(t); !reflect.DeepEqual(got, want) {
					t.Fatalf("%s: %+v, want %+v", step, got, want)
				}
			}
			node.switchTo("A", 3)
			lane.scanTo(t, 4)
			want("full reads", raceLedger{"confirmed", raceHash("A", 2), "5", 1, "5"})

			node.cheap.Store(true)
			node.switchTo("B", 5)
			lane.scanTo(t, 6)
			want("cheap reads of the new fork", raceLedger{"reverted", "", "0", 1, "0"})

			node.cheap.Store(false)
			lane.enroll(t)
			lane.runHistory(t, lane.historyWorker(t, source.History()))
			want("the walk", raceLedger{"confirmed", raceHash("B", 2), "5", 2, "5"})
			var fee int64
			if err := lane.db.Raw(`SELECT raw_fee::bigint FROM chain_transactions WHERE tx_hash = ?`, raceDepositTx).
				Row().Scan(&fee); err != nil || fee != feeB {
				t.Fatalf("the transaction's fee is %d (%v), want block B2's %d", fee, err, feeB)
			}

			node.switchTo("C", 6)
			lane.scanTo(t, 7)
			want("a fork without the call", raceLedger{"reverted", "", "0", 2, "0"})
		})
	}
}
