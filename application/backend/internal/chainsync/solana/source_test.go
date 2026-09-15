package solana

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"testing"

	solanago "github.com/gagliardetto/solana-go"
	solanarpc "github.com/gagliardetto/solana-go/rpc"
	"github.com/gagliardetto/solana-go/rpc/jsonrpc"
)

// fakeRPC answers from a fixed set of slots. Only slots present in blocks are
// listed by getBlocks, which is exactly how a node distinguishes a produced
// block from a slot whose leader missed its turn.
type fakeRPC struct {
	slot     uint64
	blocks   map[uint64]*solanarpc.GetBlockResult
	fetchErr map[uint64]error
	listErr  error
	// newestTransactionVersion is the highest transaction version any block
	// here carries. Like the node, a read WITH transactions is refused unless
	// the caller declared at least that version; a header read is exempt.
	newestTransactionVersion uint64
}

func (f *fakeRPC) GetSlot(context.Context, solanarpc.CommitmentType) (uint64, error) {
	return f.slot, nil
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
		if slot >= start && slot <= last {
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
	block, produced := f.blocks[slot]
	if !produced {
		return nil, solanarpc.ErrNotConfirmed
	}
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

func testBlock(seed, parentSeed byte) *solanarpc.GetBlockResult {
	blockTime := solanago.UnixTimeSeconds(1_700_000_000)
	block := &solanarpc.GetBlockResult{BlockTime: &blockTime}
	copy(block.Blockhash[:], fill(32, seed))
	copy(block.PreviousBlockhash[:], fill(32, parentSeed))
	return block
}

func testSource(t *testing.T, rpc RPC) *RPCSource {
	t.Helper()
	source, err := NewRPCSource(rpc, RPCSourceConfig{HeadLookback: 16})
	if err != nil {
		t.Fatalf("new Solana source: %v", err)
	}
	return source
}

// TestSkippedSlotIsNotANodeFailure is the check the whole Source design turns
// on. An empty slot is permanent and ordinary; a node that could not answer is
// retryable. Confusing them either spins forever on a slot that will never have
// contents, or steps over a block full of deposits.
func TestSkippedSlotIsNotANodeFailure(t *testing.T) {
	unreachable := errors.New("connection reset")
	rpc := &fakeRPC{
		slot: 102,
		blocks: map[uint64]*solanarpc.GetBlockResult{
			100: testBlock(0x10, 0x0f),
			102: testBlock(0x12, 0x10),
		},
		// Slot 102 has a block, but this fetch of it failed.
		fetchErr: map[uint64]error{102: unreachable},
	}
	source := testSource(t, rpc)
	ctx := context.Background()

	if _, err := source.Header(ctx, 101); !errors.Is(err, ErrSlotSkipped) {
		t.Fatalf("empty slot error = %v, want ErrSlotSkipped", err)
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

	// With getBlocks itself unavailable there is no evidence either way, so the
	// slot must not be declared empty.
	rpc.listErr = unreachable
	if _, err := source.Header(ctx, 101); errors.Is(err, ErrSlotSkipped) {
		t.Fatal("a slot was declared empty without confirming it")
	}
}

// TestALaggingBackendIsNotAnEmptySlot is the same distinction under the
// condition that actually produces it in production.
//
// Every Solana endpoint worth using is a POOL. Heads() is answered by a backend
// that has finalized slot 105; the getBlock for it lands on a sibling that is
// still twenty slots behind. That sibling says "block not available" and lists
// no blocks — the identical answer a skipped slot gives. Believing it makes the
// scanner commit a checkpoint past slot 105 forever, so every deposit in a real
// block is lost with no error anywhere. The node has to prove it got past the
// slot before its silence about that slot means anything.
func TestALaggingBackendIsNotAnEmptySlot(t *testing.T) {
	behind := errors.New("Block not available for slot 105")
	source := testSource(t, &fakeRPC{
		slot: 105,
		// This backend has nothing at or after 105: it has not caught up.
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

// TestHeadsWalksBackPastEmptySlots proves the head is a slot that actually has
// a block. getSlot alone returns the cluster's current slot, which is often
// empty and therefore has no hash for scan to anchor reorg detection on.
func TestHeadsWalksBackPastEmptySlots(t *testing.T) {
	source := testSource(t, &fakeRPC{
		slot: 105,
		blocks: map[uint64]*solanarpc.GetBlockResult{
			100: testBlock(0x10, 0x0f),
		},
	})
	heads, err := source.Heads(context.Background())
	if err != nil {
		t.Fatalf("read heads: %v", err)
	}
	if heads.Observed.Position != 100 {
		t.Fatalf("observed head = %d, want the newest slot with a block", heads.Observed.Position)
	}
	expected := "0x" + hex.EncodeToString(fill(32, 0x10))
	if heads.Observed.Hash != expected {
		t.Fatalf("observed hash = %q, want %q", heads.Observed.Hash, expected)
	}
	// The default commitment is finalized, so the observed head genuinely is.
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

// TestBlockRefusesAPrunedParent covers the node's all-zero parent hash, which
// means the parent block is gone. Committing it would put an unverifiable
// ancestor into the chain scan walks during a reorg.
func TestBlockRefusesAPrunedParent(t *testing.T) {
	pruned := testBlock(0x10, 0x00)
	pruned.PreviousBlockhash = solanago.Hash{}
	source := testSource(t, &fakeRPC{
		slot:   100,
		blocks: map[uint64]*solanarpc.GetBlockResult{100: pruned},
	})
	if _, err := source.Block(context.Background(), 100); err == nil {
		t.Fatal("a block whose parent was pruned was accepted")
	}
}

// TestNewRPCSourceRejectsProcessedCommitment pins a configuration that would
// fail on every getBlock call at runtime instead of at construction.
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

// A Solana block's height is not its slot: slots skip, heights do not, and a
// transaction's blockhash horizon (lastValidBlockHeight) is a height. The
// source carries the node's blockHeight in the envelope's metadata so the
// block row records it; a node that omits it records nothing.
func TestABlockCarriesTheClusterBlockHeight(t *testing.T) {
	with := testBlock(0x05, 0x04)
	height := uint64(42)
	with.BlockHeight = &height
	rpc := &fakeRPC{slot: 6, blocks: map[uint64]*solanarpc.GetBlockResult{
		4: testBlock(0x04, 0x03), 5: with, 6: testBlock(0x06, 0x05),
	}}
	source := testSource(t, rpc)
	envelope, err := source.Block(context.Background(), 5)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := envelope.Metadata["block_height"].(uint64); !ok || got != 42 {
		t.Fatalf("block 5 metadata = %#v, want block_height 42", envelope.Metadata)
	}
	bare, err := source.Block(context.Background(), 6)
	if err != nil {
		t.Fatal(err)
	}
	if _, present := bare.Metadata["block_height"]; present {
		t.Fatalf("a block the node reports no height for recorded one: %#v", bare.Metadata)
	}
}

// TestABlockWithAVersionOneTransactionIsRead.
//
// Solana devnet carries transaction version 1 (SIMD-0385: a transactionConfig
// in the message, no address-table lookups) since September 2026: a sampled
// block held 24 legacy, 7 v0 and 2 v1 transactions. getBlock refuses the WHOLE
// block, not the transaction, when the caller declares a lower version, so a
// source pinned to v0 could not read a single devnet block and the chain froze
// at its first slot. The declared version must be at least 1, and the decoder
// must read what it asked for: this transaction is v1 on the wire (0x81
// prefix), and its balances are what the ledger is built from.
func TestABlockWithAVersionOneTransactionIsRead(t *testing.T) {
	payer, recipient := votePayer(), solanago.MustPublicKeyFromBase58(
		"BiSoNHVpsVZW2F7rx2eQ59yQwKxzU5NvBcmKshCSUypi")
	message := solanago.Message{
		AccountKeys: []solanago.PublicKey{payer, recipient, solanago.SystemProgramID},
		Header:      solanago.MessageHeader{NumRequiredSignatures: 1, NumReadonlyUnsignedAccounts: 1},
		Instructions: []solanago.CompiledInstruction{{
			ProgramIDIndex: 2, Accounts: []uint16{0, 1}, Data: []byte{2, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0},
		}},
		TransactionConfig: solanago.TransactionConfig{}.WithPriorityFee(1),
	}
	if _, err := message.SetVersion(solanago.MessageVersionV1); err != nil {
		t.Fatalf("build a v1 message: %v", err)
	}
	transaction := solanago.Transaction{Signatures: []solanago.Signature{{7}}, Message: message}
	wire, err := transaction.MarshalBinary()
	if err != nil {
		t.Fatalf("encode the v1 transaction: %v", err)
	}
	// v1 puts the prefixed message first and the signatures after it.
	if wire[0] != 0x81 {
		t.Fatalf("the test transaction is not version 1 on the wire: prefix %#x", wire[0])
	}

	block := testBlock(0x21, 0x20)
	block.Transactions = []solanarpc.TransactionWithMeta{{
		Transaction: solanarpc.DataBytesOrJSONFromBytes(wire),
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

	envelope, err := source.Block(context.Background(), 100)
	if err != nil {
		t.Fatalf("read a block carrying a v1 transaction: %v", err)
	}
	if len(envelope.Observations) != 1 {
		t.Fatalf("observations = %d, want the one transfer", len(envelope.Observations))
	}
	got := envelope.Observations[0]
	if got.Signature != transaction.Signatures[0].String() ||
		len(got.AccountKeys) != 3 || got.AccountKeys[1] != recipient.String() ||
		got.PostBalances[1]-got.PreBalances[1] != 1 || got.FeeLamports != 5000 {
		t.Fatalf("observation = %+v, want the v1 transfer's accounts and balances", got)
	}
}
