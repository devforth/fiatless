package solana

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan/scantest"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/solana/solanatest"
	solanaclient "github.com/devforth/fiatless/application/backend/pkg/blockchains/solana/client"

	solanago "github.com/gagliardetto/solana-go"
	solanarpc "github.com/gagliardetto/solana-go/rpc"
	"github.com/gagliardetto/solana-go/rpc/jsonrpc"
)

type fakeRPC struct {
	slot     uint64
	blocks   map[uint64]*solanarpc.GetBlockResult
	fetchErr map[uint64]error
	listErr  error
	// Like the node: a transaction read declaring less than this is refused; header reads are exempt.
	newestTransactionVersion uint64
	// Like a pruned or snapshot-restarted Agave node: its block store starts here.
	firstAvailable uint64
	// Answered instead of the nearest produced slot below.
	parentSlot map[uint64]uint64
}

func (f *fakeRPC) GetLatestBlockhash(
	ctx context.Context, _ solanarpc.CommitmentType,
) (*solanarpc.GetLatestBlockhashResult, error) {
	return solanatest.LatestBlockhash(ctx, f.slot, f.GetBlockWithOpts)
}

func (f *fakeRPC) GetBlocks(
	_ context.Context, start uint64, end *uint64, _ solanarpc.CommitmentType,
) (solanarpc.BlocksResult, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	last := f.slot
	if end != nil {
		last = *end
	}
	slots := solanarpc.BlocksResult{}
	for slot := range f.blocks {
		if slot >= start && slot >= f.firstAvailable && slot <= last {
			slots = append(slots, slot)
		}
	}
	sort.Slice(slots, func(i, j int) bool { return slots[i] < slots[j] })
	return slots, nil
}

func (f *fakeRPC) GetBlockWithOpts(
	_ context.Context, slot uint64, opts *solanarpc.GetBlockOpts,
) (*solanarpc.GetBlockResult, error) {
	if err, failed := f.fetchErr[slot]; failed {
		return nil, err
	}
	if slot < f.firstAvailable {
		return nil, &jsonrpc.RPCError{Code: -32001, Message: fmt.Sprintf(
			"Block %d cleaned up, does not exist on node. First available block: %d", slot, f.firstAvailable)}
	}
	block, produced := f.blocks[slot]
	if !produced {
		return nil, solanarpc.ErrNotConfirmed
	}
	// Transactions are served only in the validator's own rendering, the one the source must ask for.
	if opts != nil && opts.TransactionDetails != solanarpc.TransactionDetailsNone &&
		(opts.Encoding != solanago.EncodingJSON || opts.TransactionDetails != solanarpc.TransactionDetailsAccounts) {
		return nil, fmt.Errorf("the fake node renders transactions only as json accounts, asked %q %q",
			opts.Encoding, opts.TransactionDetails)
	}
	served := *block
	served.ParentSlot = 0
	for candidate := range f.blocks {
		if candidate < slot && candidate > served.ParentSlot {
			served.ParentSlot = candidate
		}
	}
	if parent, overridden := f.parentSlot[slot]; overridden {
		served.ParentSlot = parent
	}
	block = &served
	if opts != nil && opts.TransactionDetails != solanarpc.TransactionDetailsNone &&
		(opts.MaxSupportedTransactionVersion == nil ||
			*opts.MaxSupportedTransactionVersion < f.newestTransactionVersion) {
		// The node's exact refusal, code and text.
		return nil, &jsonrpc.RPCError{Code: -32015, Message: fmt.Sprintf(
			"Transaction version (%d) is not supported by the requesting client. "+
				"Please try the request again with the following configuration parameter: "+
				"\"maxSupportedTransactionVersion\": %d",
			f.newestTransactionVersion, f.newestTransactionVersion)}
	}
	return block, nil
}

func (f *fakeRPC) RPCCallWithCallback(
	ctx context.Context, method string, params []any, callback func(*http.Request, *http.Response) error,
) error {
	return solanatest.Serve(ctx, method, params, callback, f.GetBlockWithOpts)
}

func testBlock(seed, parentSeed byte) *solanarpc.GetBlockResult {
	blockTime := solanago.UnixTimeSeconds(1_700_000_000)
	block := &solanarpc.GetBlockResult{BlockTime: &blockTime}
	copy(block.Blockhash[:], fill(32, seed))
	copy(block.PreviousBlockhash[:], fill(32, parentSeed))
	return block
}

func testSource(t *testing.T, rpc RPC) *RPCSource {
	t.Helper()
	source, err := NewRPCSource(rpc, RPCSourceConfig{})
	if err != nil {
		t.Fatalf("new Solana source: %v", err)
	}
	return source
}

func TestSkippedSlotIsNotANodeFailure(t *testing.T) {
	unreachable := errors.New("connection reset")
	rpc := &fakeRPC{
		slot: 102,
		blocks: map[uint64]*solanarpc.GetBlockResult{
			100: testBlock(0x10, 0x0f),
			102: testBlock(0x12, 0x10),
		},
	}
	source := testSource(t, rpc)
	ctx := context.Background()

	if _, err := source.Header(ctx, 101); !errors.Is(err, ErrSlotSkipped) {
		t.Fatalf("empty slot error = %v, want ErrSlotSkipped", err)
	}
	// Another source: one that proved the slot empty keeps that finalized fact and asks no more.
	rpc.fetchErr = map[uint64]error{102: unreachable}
	source = testSource(t, rpc)
	if _, err := source.Header(ctx, 101); errors.Is(err, ErrSlotSkipped) || !errors.Is(err, unreachable) {
		t.Fatalf("an empty slot proven without its next block = %v, want the read of that block's failure", err)
	}
	err := func() error {
		_, err := source.Header(ctx, 102)
		return err
	}()
	if errors.Is(err, ErrSlotSkipped) {
		t.Fatal("a failed fetch of a produced block was reported as a skipped slot")
	}
	if !errors.Is(err, unreachable) {
		t.Fatalf("failed fetch error = %v, want the transport error", err)
	}

	rpc.listErr = unreachable
	if _, err := source.Header(ctx, 101); errors.Is(err, ErrSlotSkipped) {
		t.Fatal("a slot was declared empty without confirming it")
	}
}

func TestALaggingBackendIsNotAnEmptySlot(t *testing.T) {
	behind := errors.New("Block not available for slot 105")
	source := testSource(t, &fakeRPC{
		slot:     105,
		blocks:   map[uint64]*solanarpc.GetBlockResult{100: testBlock(0x10, 0x0f)},
		fetchErr: map[uint64]error{105: behind},
	})
	_, err := source.Header(context.Background(), 105)
	if errors.Is(err, ErrSlotSkipped) {
		t.Fatal("a backend that had not reached the slot declared it permanently empty")
	}
	if !errors.Is(err, behind) {
		t.Fatalf("error = %v, want the retryable node error", err)
	}
}

// Agave lists getBlocks from its first available block, so a node pruned past a slot that holds a
// block lists the later ones exactly as if the slot were empty; only the next block's parent tells.
func TestASlotIsSkippedOnlyWhenTheNextBlocksParentIsBelowIt(t *testing.T) {
	rpc := &fakeRPC{
		slot: 110,
		blocks: map[uint64]*solanarpc.GetBlockResult{
			100: testBlock(0x10, 0x0f), 103: testBlock(0x13, 0x10),
			106: testBlock(0x16, 0x13), 107: testBlock(0x17, 0x16), 108: testBlock(0x18, 0x17),
		},
	}
	source := testSource(t, rpc)
	ctx := context.Background()
	for _, slot := range []uint64{101, 102, 104, 105} {
		if _, err := source.Header(ctx, slot); !errors.Is(err, ErrSlotSkipped) {
			t.Fatalf("slot %d, empty below a block whose parent precedes it: %v, want ErrSlotSkipped", slot, err)
		}
	}

	// Other sources: each node state is asked afresh, never answered from what another proved.
	rpc.firstAvailable = 108
	source = testSource(t, rpc)
	for _, slot := range []uint64{104, 106, 107} {
		_, err := source.Header(ctx, slot)
		var named *scan.ReadFailure
		if errors.Is(err, ErrSlotSkipped) || !errors.As(err, &named) || named.Reason != NodeHistoryUnavailable ||
			!strings.Contains(err.Error(), "SOLANA_NODE_URL") || !strings.Contains(err.Error(), "cleaned up") {
			t.Fatalf("slot %d on a node pruned to 108 = %v, want the named wait with the node's answer", slot, err)
		}
	}

	rpc.firstAvailable = 0
	rpc.parentSlot = map[uint64]uint64{103: 0}
	if _, err := testSource(t, rpc).Header(ctx, 101); errors.Is(err, ErrSlotSkipped) {
		t.Fatal("a next block reporting no parent slot proved an empty slot")
	}
}

// The client refuses a body past its ceiling as ErrResponseTooLarge; the source names it at once.
func TestAnAnswerTooLargeToReadIsNamedNotSkipped(t *testing.T) {
	refused := fmt.Errorf("rpc call getBlock(): %w", solanaclient.ErrResponseTooLarge)
	rpc := &fakeRPC{
		slot: 102,
		blocks: map[uint64]*solanarpc.GetBlockResult{
			100: testBlock(0x10, 0x0f), 101: testBlock(0x11, 0x10), 102: testBlock(0x12, 0x11),
		},
		fetchErr: map[uint64]error{101: refused},
	}
	_, err := scantest.Collect[Observation](context.Background(), testSource(t, rpc), 101)
	var named *scan.ReadFailure
	if errors.Is(err, ErrSlotSkipped) || !errors.As(err, &named) || named.Reason != NodeResponseTooLarge ||
		!strings.Contains(err.Error(), "SOLANA_NODE_URL") {
		t.Fatalf("an answer too large to read = %v, want the named wait", err)
	}
}

// Counts every call but the head's own.
type headCountingRPC struct {
	*fakeRPC
	other int
}

func (r *headCountingRPC) GetBlocks(
	ctx context.Context, start uint64, end *uint64, commitment solanarpc.CommitmentType,
) (solanarpc.BlocksResult, error) {
	r.other++
	return r.fakeRPC.GetBlocks(ctx, start, end, commitment)
}

func (r *headCountingRPC) GetBlockWithOpts(
	ctx context.Context, slot uint64, opts *solanarpc.GetBlockOpts,
) (*solanarpc.GetBlockResult, error) {
	r.other++
	return r.fakeRPC.GetBlockWithOpts(ctx, slot, opts)
}

// D-SOL-1: the head is the latest blockhash's block, one call that spends nothing of a provider's getBlock cap.
func TestHeadsAreTheLatestBlockhashsBlockInOneCall(t *testing.T) {
	rpc := &headCountingRPC{fakeRPC: &fakeRPC{
		slot: 105,
		blocks: map[uint64]*solanarpc.GetBlockResult{
			100: testBlock(0x10, 0x0f),
		},
	}}
	source := testSource(t, rpc)
	heads, err := source.Heads(context.Background())
	if err != nil {
		t.Fatalf("read heads: %v", err)
	}
	if rpc.other != 0 {
		t.Fatalf("the head read made %d getBlock or getBlocks calls, want none", rpc.other)
	}
	if heads.Observed.Position != 100 {
		t.Fatalf("observed head = %d, want the newest slot with a block", heads.Observed.Position)
	}
	expected := solanago.HashFromBytes(fill(32, 0x10)).String()
	if heads.Observed.Hash != expected {
		t.Fatalf("observed hash = %q, want %q", heads.Observed.Hash, expected)
	}
	if heads.Finalized == nil || heads.Finalized.Position != 100 {
		t.Fatalf("finalized head = %v", heads.Finalized)
	}
	if heads.Safe != nil {
		t.Fatal("Solana has no safe tag between confirmed and finalized")
	}
	if heads.ObservedAt.IsZero() {
		t.Fatal("heads carry no observation time")
	}
}

func TestBlockRefusesAPrunedParent(t *testing.T) {
	pruned := testBlock(0x10, 0x00)
	pruned.PreviousBlockhash = solanago.Hash{}
	source := testSource(t, &fakeRPC{
		slot:   100,
		blocks: map[uint64]*solanarpc.GetBlockResult{100: pruned},
	})
	if _, err := scantest.Collect[Observation](context.Background(), source, 100); err == nil {
		t.Fatal("a block whose parent was pruned was accepted")
	}
}

func TestNewRPCSourceRejectsProcessedCommitment(t *testing.T) {
	if _, err := NewRPCSource(&fakeRPC{}, RPCSourceConfig{
		Commitment: solanarpc.CommitmentProcessed,
	}); err == nil {
		t.Fatal("the processed commitment was accepted")
	}
	if _, err := NewRPCSource(nil, RPCSourceConfig{}); err == nil {
		t.Fatal("a nil RPC was accepted")
	}
}

func TestABlockCarriesTheClusterBlockHeight(t *testing.T) {
	with := testBlock(0x05, 0x04)
	height := uint64(42)
	with.BlockHeight = &height
	rpc := &fakeRPC{slot: 6, blocks: map[uint64]*solanarpc.GetBlockResult{
		4: testBlock(0x04, 0x03), 5: with, 6: testBlock(0x06, 0x05),
	}}
	source := testSource(t, rpc)
	envelope, err := scantest.Collect[Observation](context.Background(), source, 5)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := envelope.Metadata["block_height"].(uint64); !ok || got != 42 {
		t.Fatalf("block 5 metadata = %#v, want block_height 42", envelope.Metadata)
	}
	bare, err := scantest.Collect[Observation](context.Background(), source, 6)
	if err != nil {
		t.Fatal(err)
	}
	if _, present := bare.Metadata["block_height"]; present {
		t.Fatalf("a block the node reports no height for recorded one: %#v", bare.Metadata)
	}
}

// The node's json accounts rendering: the signatures, then every key in the order its balances use.
func renderedAccounts(
	t *testing.T, signature solanago.Signature, keys ...solanago.PublicKey,
) *solanarpc.DataBytesOrJSON {
	t.Helper()
	rendered := map[string]any{"signatures": []string{signature.String()}}
	accounts := []map[string]any{}
	for index, key := range keys {
		accounts = append(accounts, map[string]any{
			"pubkey": key.String(), "signer": index == 0, "writable": index == 0, "source": "transaction",
		})
	}
	rendered["accountKeys"] = accounts
	return rawTransaction(t, rendered)
}

func rawTransaction(t *testing.T, rendered any) *solanarpc.DataBytesOrJSON {
	t.Helper()
	encoded, err := json.Marshal(rendered)
	if err != nil {
		t.Fatalf("render the transaction: %v", err)
	}
	var raw solanarpc.DataBytesOrJSON
	if err := raw.UnmarshalJSON(encoded); err != nil {
		t.Fatalf("wrap the transaction: %v", err)
	}
	return &raw
}

func TestABlockWithAVersionOneTransactionIsRead(t *testing.T) {
	payer := solanago.MustPublicKeyFromBase58("9WzDXwBbmkg8ZTbNMqUxvQRAyrZzDsGYdLVL9zYtAWWM")
	recipient := solanago.MustPublicKeyFromBase58("BiSoNHVpsVZW2F7rx2eQ59yQwKxzU5NvBcmKshCSUypi")
	block := testBlock(0x21, 0x20)
	block.Transactions = []solanarpc.TransactionWithMeta{{
		Transaction: renderedAccounts(t, solanago.Signature{7}, payer, recipient, solanago.SystemProgramID),
		Version:     1,
		Meta: &solanarpc.TransactionMeta{
			Fee:          5000,
			PreBalances:  []uint64{1_000_000_000, 0, 1},
			PostBalances: []uint64{999_994_999, 1, 1},
		},
	}}
	source := testSource(t, &fakeRPC{
		slot: 100, blocks: map[uint64]*solanarpc.GetBlockResult{100: block},
		newestTransactionVersion: 1,
	})

	envelope, err := scantest.Collect[Observation](context.Background(), source, 100)
	if err != nil {
		t.Fatalf("read a block carrying a v1 transaction: %v", err)
	}
	if len(envelope.Observations) != 1 {
		t.Fatalf("observations = %d, want the one transfer", len(envelope.Observations))
	}
	got := envelope.Observations[0]
	if got.Signature != (solanago.Signature{7}).String() ||
		len(got.AccountKeys) != 3 || got.AccountKeys[1] != recipient.String() ||
		got.PostBalances[1]-got.PreBalances[1] != 1 || got.FeeLamports != 5000 {
		t.Fatalf("observation = %+v, want the v1 transfer's accounts and balances", got)
	}
}
