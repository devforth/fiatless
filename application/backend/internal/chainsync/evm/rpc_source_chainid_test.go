package evm

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
)

// Blocks and receipts as rpc.sepolia.ethpandaops.io answered on 2026-10-08, gzipped unmodified: 11867098 tx 151
// is unprotected (v 0x1c), given "chainId":"0x0", and reverted; 11867679 tx 78 is the same sender's, and paid.
const (
	sepoliaChainID      = 11155111
	sepoliaWedgedBlock  = uint64(11867098)
	sepoliaWedgedHash   = "0x51b05a51c52fb8d884b376556acdeb372227c8063b7ad50bae5c6843198c6266"
	sepoliaWedgedTx     = "0xfa7e85275c5e4f537f58929803af204ad69b320fb2fb5c465aa50fd3a55ae479"
	sepoliaPaidBlock    = uint64(11867679)
	sepoliaPaidHash     = "0x484d93460051c1af890a2a0efa04870536a735fafe0efaa50879954b7f0700a3"
	sepoliaPaidTx       = "0xd5aaf1cc9106606fc90c2e9eaad99ddfa12d1cf5c41e46caa470af996e4750d1"
	unprotectedSender   = "0x8ae3ac6fcb5830e092ca4a6049bc3d326ea83b78"
	unprotectedReceiver = "0x629575ff34713441df622f0e4514f2e6e15e8b88"
)

type recordedBlock struct {
	position uint64
	hash     string
	block    json.RawMessage
	receipts json.RawMessage
}

func recordedSepoliaBlock(t *testing.T, position uint64, hash string) recordedBlock {
	t.Helper()
	result := func(name string) json.RawMessage {
		var answer struct {
			Result json.RawMessage `json:"result"`
		}
		if err := json.Unmarshal(fixtureJSON(t, name), &answer); err != nil || len(answer.Result) == 0 {
			t.Fatalf("recorded answer %s: %v", name, err)
		}
		return answer.Result
	}
	return recordedBlock{
		position: position, hash: hash,
		block:    result(fmt.Sprintf("sepolia_%d_block.json.gz", position)),
		receipts: result(fmt.Sprintf("sepolia_%d_receipts.json.gz", position)),
	}
}

func (b recordedBlock) transactions(t *testing.T) []map[string]any {
	t.Helper()
	var body struct {
		Transactions []map[string]any `json:"transactions"`
	}
	if err := json.Unmarshal(b.block, &body); err != nil {
		t.Fatal(err)
	}
	return body.Transactions
}

// The answer with one transaction's fields rewritten; nil deletes a field.
func (b recordedBlock) with(t *testing.T, index int, fields map[string]any) recordedBlock {
	t.Helper()
	var block map[string]any
	if err := json.Unmarshal(b.block, &block); err != nil {
		t.Fatal(err)
	}
	transaction := block["transactions"].([]any)[index].(map[string]any)
	for field, value := range fields {
		if value == nil {
			delete(transaction, field)
		} else {
			transaction[field] = value
		}
	}
	edited, err := json.Marshal(block)
	if err != nil {
		t.Fatal(err)
	}
	b.block = edited
	return b
}

// The scanner's path: block and receipts read raw.
func (b recordedBlock) raw(t *testing.T) *RPCSource {
	t.Helper()
	rpc := newRawFakeRPC(&fakeRPC{})
	rpc.results["eth_getBlockByNumber "+hexutil.EncodeUint64(b.position)] = b.block
	rpc.results["eth_getBlockReceipts "+b.hash] = b.receipts
	return sourceWith(t, rpc, big.NewInt(sepoliaChainID), nil)
}

// The same answers as go-ethereum decodes them: a node without raw calls, and history by hash.
func (b recordedBlock) typed(t *testing.T) (*RPCSource, error) {
	t.Helper()
	var header types.Header
	if err := json.Unmarshal(b.block, &header); err != nil {
		t.Fatal(err)
	}
	var body struct {
		Transactions []json.RawMessage `json:"transactions"`
	}
	if err := json.Unmarshal(b.block, &body); err != nil {
		t.Fatal(err)
	}
	node := &fakeRPC{
		headers:      map[string]*types.Header{fmt.Sprint(b.position): &header},
		blocks:       map[uint64]*types.Block{},
		receipts:     map[common.Hash]*types.Receipt{},
		transactions: map[common.Hash]*types.Transaction{},
	}
	transactions := make([]*types.Transaction, 0, len(body.Transactions))
	for _, encoded := range body.Transactions {
		transaction := new(types.Transaction)
		if err := transaction.UnmarshalJSON(encoded); err != nil {
			return nil, err
		}
		transactions = append(transactions, transaction)
		node.transactions[transaction.Hash()] = transaction
	}
	node.blocks[b.position] = types.NewBlockWithHeader(&header).WithBody(types.Body{Transactions: transactions})
	var receipts []*types.Receipt
	if err := json.Unmarshal(b.receipts, &receipts); err != nil {
		t.Fatal(err)
	}
	for _, receipt := range receipts {
		node.receipts[receipt.TxHash] = receipt
	}
	return sourceWith(t, node, big.NewInt(sepoliaChainID), nil), nil
}

func decodesWhole(t *testing.T, decoder *Decoder, envelope scan.BlockEnvelope[Observation]) map[string]scan.DecodedTransaction {
	t.Helper()
	decoded := make(map[string]scan.DecodedTransaction, len(envelope.Observations))
	for index, observation := range envelope.Observations {
		transaction, err := decoder.Decode(observation)
		if err != nil {
			t.Fatalf("block %d transaction %d (%s) does not decode: %v", envelope.Position, index, observation.TxHash, err)
		}
		decoded[observation.TxHash] = transaction
	}
	return decoded
}

func TestTheBlockThatWedgedSepoliaIsReadTheSameOnEveryPath(t *testing.T) {
	ctx := context.Background()
	recorded := recordedSepoliaBlock(t, sepoliaWedgedBlock, sepoliaWedgedHash)
	if got := recorded.transactions(t)[151]; got["hash"] != sepoliaWedgedTx || got["v"] != "0x1c" || got["chainId"] != "0x0" {
		t.Fatalf("fixture transaction 151 = %v, want the unprotected call the provider gave chainId 0x0", got)
	}

	envelope, err := recorded.raw(t).Block(ctx, sepoliaWedgedBlock)
	if err != nil {
		t.Fatalf("the provider's answer: %v", err)
	}
	if envelope.Hash != sepoliaWedgedHash || len(envelope.Observations) != 156 {
		t.Fatalf("block %s with %d observations", envelope.Hash, len(envelope.Observations))
	}
	call := envelope.Observations[151]
	if call.TxHash != sepoliaWedgedTx || call.From != unprotectedSender || call.To == nil || *call.To != unprotectedReceiver ||
		call.ValueAtomic != "10000000000000000" || call.Succeeded || call.FeeAtomic != "260750000" {
		t.Fatalf("transaction 151 = %#v", call)
	}

	typed, err := recorded.typed(t)
	if err != nil {
		t.Fatalf("go-ethereum refuses the block: %v", err)
	}
	typedEnvelope, err := typed.Block(ctx, sepoliaWedgedBlock)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(typedEnvelope, envelope) {
		for index := range min(len(typedEnvelope.Observations), len(envelope.Observations)) {
			if !reflect.DeepEqual(typedEnvelope.Observations[index], envelope.Observations[index]) {
				t.Fatalf("transaction %d typed %#v, raw %#v", index, typedEnvelope.Observations[index], envelope.Observations[index])
			}
		}
		t.Fatal("the typed block walk differs from the raw one")
	}
	evidence, err := typed.TransactionByHash(ctx, sepoliaWedgedTx)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(evidence.Observation, call) {
		t.Fatalf("by hash %#v, in the block %#v", evidence.Observation, call)
	}

	// A revert moves no value: the sender pays the fee, the receiver gets nothing.
	native := uuid.New()
	decoded := decodesWhole(t, mustDecoder(t, Asset{ChainAssetID: native, Decimals: 18}, nil), envelope)[sepoliaWedgedTx]
	if len(decoded.Events) != 1 || decoded.Events[0].EventKind != EventKindTransactionFee ||
		len(decoded.Events[0].Effects) != 1 || decoded.Events[0].Effects[0].Address != unprotectedSender ||
		decoded.Events[0].Effects[0].RawAmount != "-260750000" {
		t.Fatalf("decoded = %#v, want the sender's fee alone", decoded.Events)
	}
}

func TestAnUnprotectedLegacyPaymentToATrackedAddressIsCredited(t *testing.T) {
	recorded := recordedSepoliaBlock(t, sepoliaPaidBlock, sepoliaPaidHash)
	if got := recorded.transactions(t)[78]; got["hash"] != sepoliaPaidTx || got["v"] != "0x1b" || got["chainId"] != nil {
		t.Fatalf("fixture transaction 78 = %v, want the unprotected payment with no chainId", got)
	}
	for _, test := range []struct {
		name  string
		block recordedBlock
	}{
		{"as the provider served it", recorded},
		{"with the chainId 0x0 it wrote on the sender's previous call", recorded.with(t, 78, map[string]any{"chainId": "0x0"})},
	} {
		t.Run(test.name, func(t *testing.T) {
			envelope, err := test.block.raw(t).Block(context.Background(), sepoliaPaidBlock)
			if err != nil {
				t.Fatal(err)
			}
			if len(envelope.Observations) != 90 {
				t.Fatalf("%d observations, want 90", len(envelope.Observations))
			}
			payment := envelope.Observations[78]
			if payment.TxHash != sepoliaPaidTx || !payment.Succeeded || payment.FeeAtomic != "368947165188" {
				t.Fatalf("transaction 78 = %#v", payment)
			}
			native := uuid.New()
			decoded := decodesWhole(t, mustDecoder(t, Asset{ChainAssetID: native, Decimals: 18}, nil), envelope)[sepoliaPaidTx]
			if len(decoded.Events) != 2 || decoded.Events[0].EventKind != EventKindNativeTransfer {
				t.Fatalf("decoded = %#v, want the payment and its fee", decoded.Events)
			}
			assertTransferEffects(t, decoded.Events[0].Effects, native, unprotectedSender, unprotectedReceiver,
				"-10000000000000000", "10000000000000000", "-0.01", "0.01")

			blockID := uuid.New()
			transaction, err := scan.CanonicalTransaction(decoded, &blockID, &envelope.BlockTime)
			if err != nil {
				t.Fatal(err)
			}
			// The scanner keeps what touches a tracked address and posts its effects.
			for _, event := range transaction.Events {
				for _, effect := range event.Effects {
					if effect.Address == unprotectedReceiver && effect.RawAmount == "10000000000000000" {
						return
					}
				}
			}
			t.Fatalf("the tracked receiver has no credit in %#v", transaction.Events)
		})
	}
}

// Only what the signature commits to counts: v for a legacy transaction, chainId for a typed one.
// A type go-ethereum cannot decode is taken at the node's word, whatever its v.
func TestAChainIDTheSignatureDoesNotCommitToIsRefusedOnEveryPath(t *testing.T) {
	recorded := recordedSepoliaBlock(t, sepoliaWedgedBlock, sepoliaWedgedHash)
	transactions := recorded.transactions(t)
	first, blob := transactions[0], transactions[4]
	if first["type"] != "0x2" || first["chainId"] != "0xaa36a7" || blob["type"] != "0x3" || blob["chainId"] != "0xaa36a7" {
		t.Fatalf("fixture transactions 0 and 4 = %v, %v, want type-2 and type-3 Sepolia transactions", first, blob)
	}
	refused := func(index, kind int, reason string) string {
		return fmt.Sprintf("transaction %d: type %d transaction %s %s", index, kind, transactions[index]["hash"], reason)
	}
	const (
		foreign     = "transaction 151: transaction chain ID 1 differs from configured 11155111"
		zero        = "transaction 0: transaction chain ID 0 differs from configured 11155111"
		noV         = "transaction 151: legacy transaction " + sepoliaWedgedTx + " reports no v"
		noChainID   = "missing required field 'chainId'"
		unsupported = "transaction type not supported"
		leadingZero = "hex number with leading zero digits"
	)
	for _, test := range []struct {
		name   string
		index  int
		fields map[string]any
		raw    string // empty: the block is read
		typed  string
	}{
		{"a legacy transaction protected for chain 1 (v 37)", 151,
			map[string]any{"v": "0x25", "chainId": nil}, foreign, foreign},
		{"the same, whatever chainId the node writes", 151,
			map[string]any{"v": "0x25", "chainId": "0xaa36a7"}, foreign, foreign},
		{"a type-2 transaction with chain ID 0", 0, map[string]any{"chainId": "0x0"}, zero, zero},
		{"a type-1 transaction with no chain ID", 0, map[string]any{"type": "0x1", "chainId": nil},
			refused(0, 1, "reports no chain ID"), noChainID},
		{"a type-2 transaction with no chain ID", 0, map[string]any{"chainId": nil},
			refused(0, 2, "reports no chain ID"), noChainID},
		{"a type-3 transaction with no chain ID", 4, map[string]any{"chainId": nil},
			refused(4, 3, "reports no chain ID"), noChainID},
		{"a type-4 transaction with no chain ID", 0, map[string]any{"type": "0x4", "chainId": nil},
			refused(0, 4, "reports no chain ID"), noChainID},
		{"a deposit (0x7e) with chain ID 0", 0, map[string]any{"type": "0x7e", "chainId": "0x0"}, zero, unsupported},
		{"a state-sync (0x7f) with a foreign chain ID", 0, map[string]any{"type": "0x7f", "chainId": "0x89"},
			"transaction 0: transaction chain ID 137 differs from configured 11155111", unsupported},
		{"a deposit (0x7e) with no chain ID", 0, map[string]any{"type": "0x7e", "chainId": nil}, "", unsupported},
		{"a legacy transaction with no v", 151, map[string]any{"v": nil}, noV, "missing required field 'v'"},
		{"a legacy transaction with a null v", 151, map[string]any{"v": json.RawMessage("null")},
			noV, "missing required field 'v'"},
		{"a legacy transaction with a malformed v", 151, map[string]any{"v": "0x01b"},
			refused(151, 0, `reports a malformed v "0x01b"`), leadingZero},
		{"a type-4 transaction with a malformed v", 0, map[string]any{"type": "0x4", "v": "0x00"},
			refused(0, 4, `reports a malformed v "0x00"`), leadingZero},
		{"a legacy transaction with a raw 0xff byte in v", 151, map[string]any{"v": json.RawMessage("\"\xff\"")},
			refused(151, 0, `reports a malformed v "?"`), "hex string without 0x prefix"},
		{"a legacy transaction with a 1 MiB v", 151, map[string]any{"v": "0x1" + strings.Repeat("0", 1<<20)},
			refused(151, 0, `reports a malformed v "0x1`+strings.Repeat("0", 62)+`: json`), "hex number > 256 bits"},
		{"a type-5 transaction with a malformed v", 0, map[string]any{"type": "0x5", "v": "0x00"}, "", leadingZero},
		{"a state-sync (0x7f) with a non-canonical v", 0,
			map[string]any{"type": "0x7f", "chainId": nil, "v": "0x00"}, "", leadingZero},
		{"a deposit (0x7e) with a numeric v", 0,
			map[string]any{"type": "0x7e", "chainId": nil, "v": 0}, "", "cannot unmarshal non-string"},
		{"a type-2 transaction with a malformed nonce", 0, map[string]any{"nonce": "0x00"},
			refused(0, 2, `reports a malformed nonce "0x00"`), leadingZero},
		{"a deposit (0x7e) with a malformed nonce", 0,
			map[string]any{"type": "0x7e", "chainId": nil, "nonce": "0x00"}, "", leadingZero},
		{"an unknown type (0x71) with a nonce over 64 bits", 0,
			map[string]any{"type": "0x71", "chainId": nil, "nonce": "0x10000000000000000"}, "", "hex number > 64 bits"},
	} {
		t.Run(test.name, func(t *testing.T) {
			edited := recorded.with(t, test.index, test.fields)
			_, err := edited.raw(t).Block(context.Background(), sepoliaWedgedBlock)
			if (err == nil) != (test.raw == "") || (err != nil && !strings.Contains(err.Error(), test.raw)) {
				t.Fatalf("raw: %v, want %q", err, test.raw)
			}
			// The refusal reaches task_health and the log.
			if err != nil && (!utf8.ValidString(err.Error()) || len(err.Error()) > 512) {
				t.Fatalf("raw: a %d-byte refusal, valid UTF-8 %v", len(err.Error()), utf8.ValidString(err.Error()))
			}
			typed, err := edited.typed(t)
			if err == nil {
				_, err = typed.Block(context.Background(), sepoliaWedgedBlock)
			}
			if err == nil || !strings.Contains(err.Error(), test.typed) {
				t.Fatalf("typed: %v, want %q", err, test.typed)
			}
		})
	}
}
