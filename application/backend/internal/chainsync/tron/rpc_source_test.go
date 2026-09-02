package tron

import (
	"context"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"

	api "fiatless/pkg/proto/tron/api"
	core "fiatless/pkg/proto/tron/core"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
)

type fakeTronRPC struct {
	now    *api.BlockExtention
	blocks map[int64]*api.BlockExtention
	infos  map[int64][]*core.TransactionInfo
	err    error
}

func (r *fakeTronRPC) GetNowBlock(context.Context) (*api.BlockExtention, error) {
	return r.now, r.err
}

func (r *fakeTronRPC) GetBlockByNum(_ context.Context, number int64) (*api.BlockExtention, error) {
	if r.err != nil {
		return nil, r.err
	}
	block, ok := r.blocks[number]
	if !ok {
		return nil, errors.New("no such block")
	}
	return block, nil
}

func (r *fakeTronRPC) GetTransactionInfoByBlockNum(
	_ context.Context, number int64,
) ([]*core.TransactionInfo, error) {
	if r.err != nil {
		return nil, r.err
	}
	return r.infos[number], nil
}

func rawHash(seed byte) []byte {
	raw := make([]byte, 32)
	raw[31] = seed
	return raw
}

func rawAddress(seed byte) []byte {
	raw := make([]byte, 21)
	raw[0] = 0x41
	raw[20] = seed
	return raw
}

func testBlock(number int64, id, parent byte, transactions ...*api.TransactionExtention) *api.BlockExtention {
	return &api.BlockExtention{
		Blockid: rawHash(id),
		BlockHeader: &core.BlockHeader{
			RawData: &core.BlockHeaderRaw{
				Number: number, ParentHash: rawHash(parent),
				Timestamp: time.Date(2026, 7, 26, 0, 0, 0, 0, time.UTC).UnixMilli(),
			},
		},
		Transactions: transactions,
	}
}

func transferTransaction(t *testing.T, txID byte, from, to byte, amount int64) *api.TransactionExtention {
	t.Helper()
	body, err := proto.Marshal(&core.TransferContract{
		OwnerAddress: rawAddress(from), ToAddress: rawAddress(to), Amount: amount,
	})
	if err != nil {
		t.Fatal(err)
	}
	return &api.TransactionExtention{
		Txid: rawHash(txID),
		Transaction: &core.Transaction{
			RawData: &core.TransactionRaw{Contract: []*core.Transaction_Contract{{
				Type:      core.Transaction_Contract_TransferContract,
				Parameter: &anypb.Any{Value: body},
			}}},
			Ret: []*core.Transaction_Result{{ContractRet: core.Transaction_Result_SUCCESS}},
		},
	}
}

func successInfo(txID byte, fee int64) *core.TransactionInfo {
	return &core.TransactionInfo{
		Id: rawHash(txID), Fee: fee, Result: core.TransactionInfo_SUCESS,
	}
}

func newTestSource(t *testing.T, rpc *fakeTronRPC) *RPCSource {
	t.Helper()
	source, err := NewRPCSource(rpc, RPCSourceConfig{
		Clock: func() time.Time { return time.Date(2026, 7, 26, 0, 0, 0, 0, time.UTC) },
	})
	if err != nil {
		t.Fatal(err)
	}
	return source
}

// TestSourceBuildsCompleteObservations proves the source joins a block with its
// transaction-info list and emits observations the decoder accepts unchanged.
func TestSourceBuildsCompleteObservations(t *testing.T) {
	rpc := &fakeTronRPC{
		blocks: map[int64]*api.BlockExtention{
			7: testBlock(7, 7, 6, transferTransaction(t, 0x31, 0x11, 0x22, 2_500_000)),
		},
		infos: map[int64][]*core.TransactionInfo{
			7: {successInfo(0x31, 1100)},
		},
	}
	envelope, err := newTestSource(t, rpc).Block(context.Background(), 7)
	if err != nil {
		t.Fatalf("read Tron block: %v", err)
	}
	if envelope.Position != 7 || envelope.Hash != "0x"+hex.EncodeToString(rawHash(7)) {
		t.Fatalf("block identity = %d / %s", envelope.Position, envelope.Hash)
	}
	if len(envelope.Observations) != 1 {
		t.Fatalf("observations = %d, want 1", len(envelope.Observations))
	}
	observation := envelope.Observations[0]
	if observation.ContractType != ContractTypeTransfer ||
		observation.ValueSun != "2500000" || observation.FeeSun != "1100" ||
		!observation.Succeeded {
		t.Fatalf("observation = %#v", observation)
	}

	// The decoder must accept what the source produces; that agreement is the
	// whole contract between the two halves of a chain adapter.
	decoder, err := NewDecoder(Asset{ChainAssetID: uuid.New(), Decimals: 6}, nil)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := decoder.Decode(observation)
	if err != nil {
		t.Fatalf("decoder rejected a source observation: %v", err)
	}
	if len(decoded.Events) != 2 {
		t.Fatalf("decoded events = %d, want transfer + fee", len(decoded.Events))
	}
}

// TestSourceRefusesBlockWithMissingTransactionInfo proves a partially readable
// block is refused rather than committed with a silently absent fee.
func TestSourceRefusesBlockWithMissingTransactionInfo(t *testing.T) {
	rpc := &fakeTronRPC{
		blocks: map[int64]*api.BlockExtention{
			8: testBlock(8, 8, 7, transferTransaction(t, 0x41, 0x11, 0x22, 1)),
		},
		infos: map[int64][]*core.TransactionInfo{8: {}},
	}
	if _, err := newTestSource(t, rpc).Block(context.Background(), 8); err == nil ||
		!strings.Contains(err.Error(), "no transaction info") {
		t.Fatalf("missing transaction info error = %v", err)
	}
}

// TestSourceRefusesPositionMismatch proves a node answering with the wrong
// block cannot advance the cursor.
func TestSourceRefusesPositionMismatch(t *testing.T) {
	rpc := &fakeTronRPC{
		blocks: map[int64]*api.BlockExtention{9: testBlock(11, 11, 10)},
		infos:  map[int64][]*core.TransactionInfo{9: {}},
	}
	if _, err := newTestSource(t, rpc).Block(context.Background(), 9); err == nil ||
		!strings.Contains(err.Error(), "returned block 11 for position 9") {
		t.Fatalf("position mismatch error = %v", err)
	}
}

// TestSourceAttributesFeesOfUnmodelledContracts proves Tron's long tail of
// contract types still charges the right payer: owner_address is read straight
// off the wire so a fee is never posted to nobody.
func TestSourceAttributesFeesOfUnmodelledContracts(t *testing.T) {
	// A freeze-balance contract: not modelled, but it costs bandwidth.
	body, err := proto.Marshal(&core.FreezeBalanceContract{
		OwnerAddress: rawAddress(0x11), FrozenBalance: 1_000_000, FrozenDuration: 3,
	})
	if err != nil {
		t.Fatal(err)
	}
	charged := &api.TransactionExtention{
		Txid: rawHash(0x51),
		Transaction: &core.Transaction{
			RawData: &core.TransactionRaw{Contract: []*core.Transaction_Contract{{
				Type:      core.Transaction_Contract_FreezeBalanceContract,
				Parameter: &anypb.Any{Value: body},
			}}},
			Ret: []*core.Transaction_Result{{ContractRet: core.Transaction_Result_SUCCESS}},
		},
	}
	rpc := &fakeTronRPC{
		blocks: map[int64]*api.BlockExtention{10: testBlock(10, 10, 9, charged)},
		infos:  map[int64][]*core.TransactionInfo{10: {successInfo(0x51, 280000)}},
	}
	envelope, err := newTestSource(t, rpc).Block(context.Background(), 10)
	if err != nil {
		t.Fatalf("read unmodelled contract block: %v", err)
	}
	if len(envelope.Observations) != 1 {
		t.Fatalf("observations = %d, want the charged transaction", len(envelope.Observations))
	}
	expected, err := NormalizeAddress(hex.EncodeToString(rawAddress(0x11)))
	if err != nil {
		t.Fatal(err)
	}
	if envelope.Observations[0].From != expected ||
		envelope.Observations[0].FeeSun != "280000" {
		t.Fatalf("fee attribution = %#v", envelope.Observations[0])
	}

	// A charge whose payer cannot be read is refused outright: posting a fee to
	// nobody would leave the ledger short with no account to explain it.
	opaque := &api.TransactionExtention{
		Txid: rawHash(0x52),
		Transaction: &core.Transaction{
			RawData: &core.TransactionRaw{Contract: []*core.Transaction_Contract{{
				Type:      core.Transaction_Contract_FreezeBalanceContract,
				Parameter: &anypb.Any{Value: nil},
			}}},
			Ret: []*core.Transaction_Result{{ContractRet: core.Transaction_Result_SUCCESS}},
		},
	}
	unreadable := &fakeTronRPC{
		blocks: map[int64]*api.BlockExtention{11: testBlock(11, 11, 10, opaque)},
		infos:  map[int64][]*core.TransactionInfo{11: {successInfo(0x52, 100)}},
	}
	if _, err := newTestSource(t, unreadable).Block(context.Background(), 11); err == nil ||
		!strings.Contains(err.Error(), "no readable payer") {
		t.Fatalf("unattributable fee error = %v", err)
	}

	// The same unreadable contract costing nothing and emitting no logs moves
	// nothing the ledger tracks, so it is dropped rather than failing the block.
	free := &fakeTronRPC{
		blocks: map[int64]*api.BlockExtention{12: testBlock(12, 12, 11, opaque)},
		infos:  map[int64][]*core.TransactionInfo{12: {successInfo(0x52, 0)}},
	}
	quiet, err := newTestSource(t, free).Block(context.Background(), 12)
	if err != nil {
		t.Fatalf("read free unreadable contract block: %v", err)
	}
	if len(quiet.Observations) != 0 {
		t.Fatalf("free unreadable contract produced %d observations", len(quiet.Observations))
	}
}

// TestSourceTreatsRevertedContractCallAsFailure proves the case Tron gets wrong
// by default: the transaction itself succeeds while the contract reverted.
// Treating that as success would credit value that never moved.
func TestSourceTreatsRevertedContractCallAsFailure(t *testing.T) {
	body, err := proto.Marshal(&core.TriggerSmartContract{
		OwnerAddress: rawAddress(0x11), ContractAddress: rawAddress(0xaa),
	})
	if err != nil {
		t.Fatal(err)
	}
	call := &api.TransactionExtention{
		Txid: rawHash(0x61),
		Transaction: &core.Transaction{
			RawData: &core.TransactionRaw{Contract: []*core.Transaction_Contract{{
				Type:      core.Transaction_Contract_TriggerSmartContract,
				Parameter: &anypb.Any{Value: body},
			}}},
			Ret: []*core.Transaction_Result{{ContractRet: core.Transaction_Result_SUCCESS}},
		},
	}
	info := successInfo(0x61, 5000)
	info.Receipt = &core.ResourceReceipt{Result: core.Transaction_Result_REVERT}

	rpc := &fakeTronRPC{
		blocks: map[int64]*api.BlockExtention{13: testBlock(13, 13, 12, call)},
		infos:  map[int64][]*core.TransactionInfo{13: {info}},
	}
	envelope, err := newTestSource(t, rpc).Block(context.Background(), 13)
	if err != nil {
		t.Fatalf("read reverted call block: %v", err)
	}
	if len(envelope.Observations) != 1 || envelope.Observations[0].Succeeded {
		t.Fatalf("reverted contract call reported success: %#v", envelope.Observations)
	}
}

// TestSourceReportsObservedHeadOnly pins the deliberate absence of safe and
// finalized tags: Tron's wallet service exposes neither, and claiming one would
// let bootstrap anchor to a forkable block.
func TestSourceReportsObservedHeadOnly(t *testing.T) {
	rpc := &fakeTronRPC{now: testBlock(42, 42, 41)}
	heads, err := newTestSource(t, rpc).Heads(context.Background())
	if err != nil {
		t.Fatalf("read Tron heads: %v", err)
	}
	if heads.Observed.Position != 42 || heads.Safe != nil || heads.Finalized != nil {
		t.Fatalf("heads = %#v", heads)
	}
	if heads.ObservedAt.IsZero() {
		t.Fatal("heads carry no observation time")
	}
}

// TestTheFeePayerIsReadByNameNotByFieldNumber pins the fix for a defect that
// stalled an entire chain.
//
// ownerAddressOf used to scan the wire format for field NUMBER 1, on the stated
// assumption that Tron puts owner_address first in every contract body.
// TransferAssetContract -- an ordinary TRC-10 transfer -- puts asset_name there
// and owner_address at field 2, so the scan returned the asset id. Observed on
// Nile: transaction 7d1d0c55... in block 70185733 carries asset_name "1005416",
// seven ASCII bytes, which failed the 20-or-21-byte address check and stalled
// the live scanner for the whole chain while it advanced 94 blocks.
//
// The asset name here is DELIBERATELY 21 bytes rather than the 7 seen on Nile.
// Seven bytes fails the length check by accident; twenty-one bytes PARSES, and
// the old code would have returned it as a perfectly well-formed address that
// never paid the fee. A fixture using the real 7-byte name would pass against a
// silent misattribution, which is the more dangerous half of this defect.
func TestTheFeePayerIsReadByNameNotByFieldNumber(t *testing.T) {
	owner := make([]byte, 21)
	owner[0] = 0x41
	for i := 1; i < len(owner); i++ {
		owner[i] = byte(i)
	}
	decoyAssetName := make([]byte, 21)
	decoyAssetName[0] = 0x41
	for i := 1; i < len(decoyAssetName); i++ {
		decoyAssetName[i] = byte(0xF0 - i)
	}

	body, err := anypb.New(&core.TransferAssetContract{
		AssetName:    decoyAssetName,
		OwnerAddress: owner,
		ToAddress:    owner,
		Amount:       1,
	})
	if err != nil {
		t.Fatalf("build contract body: %v", err)
	}

	got, err := ownerAddressOf(&core.Transaction_Contract{
		Type:      core.Transaction_Contract_TransferAssetContract,
		Parameter: body,
	})
	if err != nil {
		t.Fatalf("ownerAddressOf on a TRC-10 transfer: %v", err)
	}

	want, err := NormalizeAddress(hex.EncodeToString(owner))
	if err != nil {
		t.Fatalf("normalize expected owner: %v", err)
	}
	if got != want {
		decoy, _ := NormalizeAddress(hex.EncodeToString(decoyAssetName))
		if got == decoy {
			t.Fatalf("fee payer was read from asset_name (field 1), not owner_address: "+
				"got %s, want %s -- this is the silent misattribution the fix removes", got, want)
		}
		t.Fatalf("fee payer = %s, want %s", got, want)
	}
}

// TestSourceReadsATransferToTheBurnAddress pins the live path that froze Nile:
// a TransferContract whose recipient is the all-zero account is an ordinary TRX
// burn, and refusing it fails the whole block, which stops the chain.
func TestSourceReadsATransferToTheBurnAddress(t *testing.T) {
	rpc := &fakeTronRPC{
		blocks: map[int64]*api.BlockExtention{
			7: testBlock(7, 7, 6, transferTransaction(t, 0x31, 0x11, 0x00, 1_000_000)),
		},
		infos: map[int64][]*core.TransactionInfo{7: {successInfo(0x31, 1_000_000)}},
	}
	envelope, err := newTestSource(t, rpc).Block(context.Background(), 7)
	if err != nil {
		t.Fatalf("a burn in the block failed the whole block: %v", err)
	}
	if len(envelope.Observations) != 1 || envelope.Observations[0].To == nil ||
		*envelope.Observations[0].To != ZeroAddress {
		t.Fatalf("observations = %#v", envelope.Observations)
	}
}
