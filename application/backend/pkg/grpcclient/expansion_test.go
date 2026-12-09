package grpcclient

import (
	"errors"
	"strconv"
	"testing"

	api "github.com/devforth/fiatless/application/backend/pkg/proto/tron/api"
	core "github.com/devforth/fiatless/application/backend/pkg/proto/tron/core"

	"google.golang.org/grpc/mem"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"
)

func decodeBounded(wire []byte, into proto.Message) error {
	return boundedCodec{}.Unmarshal(mem.BufferSlice{mem.SliceBuffer(wire)}, into)
}

// Empty entries cost two bytes on the wire and a heap object each: refused before they decode (round 29,
// R29N-TRON-EXPANSION: 8 MiB of empty logs took 481 MiB).
func TestAnAnswerOfEmptyEntriesIsRefusedBeforeItDecodes(t *testing.T) {
	info := protowire.AppendBytes(protowire.AppendTag(nil, 1, protowire.BytesType), make([]byte, 32))
	for range 4 << 20 {
		info = protowire.AppendBytes(protowire.AppendTag(info, 8, protowire.BytesType), nil)
	}
	logs := protowire.AppendBytes(protowire.AppendTag(nil, 1, protowire.BytesType), info)
	var transactions []byte
	for range 4 << 20 {
		transactions = protowire.AppendBytes(protowire.AppendTag(transactions, 1, protowire.BytesType), nil)
	}
	for name, answer := range map[string]struct {
		wire []byte
		into proto.Message
	}{
		"a transaction info of empty logs": {logs, &api.TransactionInfoList{}},
		"a block of empty transactions":    {transactions, &api.BlockExtention{}},
	} {
		err := decodeBounded(answer.wire, answer.into)
		if !errors.Is(err, errAnswerExpands) {
			t.Fatalf("%s (%d KiB) = %v, want it refused before it decodes", name, len(answer.wire)>>10, err)
		}
	}
}

// Entries dense enough to pass the per-byte rule still stop at the count of the largest valid answer: 8-byte logs
// held 21 times their size, 2.7 times what the cheapest valid logs at the receive limit hold.
func TestAnAnswerListingMoreEntriesThanTheLargestValidOneIsRefused(t *testing.T) {
	defer func(kept int) { maxAnswerEntries = kept }(maxAnswerEntries)
	maxAnswerEntries = 1000
	log := protowire.AppendBytes(protowire.AppendTag(nil, 1, protowire.BytesType), make([]byte, 6))
	// The list's one transaction info is an entry too.
	for logs, refused := range map[int]bool{maxAnswerEntries - 1: false, maxAnswerEntries: true} {
		info := protowire.AppendBytes(protowire.AppendTag(nil, 1, protowire.BytesType), make([]byte, 32))
		for range logs {
			info = protowire.AppendBytes(protowire.AppendTag(info, 8, protowire.BytesType), log)
		}
		wire := protowire.AppendBytes(protowire.AppendTag(nil, 1, protowire.BytesType), info)
		err := decodeBounded(wire, &api.TransactionInfoList{})
		if errors.Is(err, errAnswerExpands) != refused || (!refused && err != nil) {
			t.Fatalf("%d logs of 8 bytes in %d bytes = %v, want refused = %v", logs, len(wire), err, refused)
		}
	}
}

// The densest valid answers decode: an account holding many TRC-10 tokens, which anyone can send it, and a
// transaction info of the cheapest logs.
func TestTheDensestValidAnswersDecode(t *testing.T) {
	account := &core.Account{Asset: map[string]int64{}, AssetV2: map[string]int64{}}
	for id := range 100_000 {
		account.Asset[strconv.Itoa(1_000_001+id)] = 1
		account.AssetV2[strconv.Itoa(1_000_001+id)] = 1
	}
	info := &core.TransactionInfo{Id: make([]byte, 32)}
	for range 100_000 {
		info.Log = append(info.Log, &core.TransactionInfo_Log{Address: make([]byte, 20)})
	}
	for _, valid := range []proto.Message{account, &api.TransactionInfoList{TransactionInfo: []*core.TransactionInfo{info}}} {
		wire, err := proto.Marshal(valid)
		if err != nil {
			t.Fatal(err)
		}
		decoded := valid.ProtoReflect().New().Interface()
		if err := decodeBounded(wire, decoded); err != nil || !proto.Equal(decoded, valid) {
			t.Fatalf("a valid %T of %d KiB = %v, want it decoded whole", valid, len(wire)>>10, err)
		}
	}
}

// java-tron never reads a transaction's auths: anyone may fill a block to the 2,001,000 bytes java-tron takes with
// empty ones, in transactions under its 500 KiB, and every node serves that block. Refusing it halted the scanner for
// good, for the few TRX the transactions cost.
func TestABlockOfEmptyAuthsAtTheProtocolsLimitDecodes(t *testing.T) {
	var raw []byte
	for range 250_000 {
		raw = protowire.AppendBytes(protowire.AppendTag(raw, 9, protowire.BytesType), nil)
	}
	transaction := protowire.AppendBytes(protowire.AppendTag(nil, 1, protowire.BytesType), raw)
	transaction = protowire.AppendBytes(protowire.AppendTag(transaction, 2, protowire.BytesType), make([]byte, 65))
	extension := protowire.AppendBytes(protowire.AppendTag(nil, 1, protowire.BytesType), transaction)
	extension = protowire.AppendBytes(protowire.AppendTag(extension, 2, protowire.BytesType), make([]byte, 32))
	var block []byte
	for range 4 {
		block = protowire.AppendBytes(protowire.AppendTag(block, 1, protowire.BytesType), extension)
	}
	var decoded api.BlockExtention
	err := decodeBounded(block, &decoded)
	if err != nil || len(decoded.Transactions) != 4 || len(decoded.Transactions[3].Transaction.RawData.Auths) != 250_000 {
		t.Fatalf("a %d-byte block of 1,000,000 empty auths = %v, want it decoded whole", len(block), err)
	}
}

// A packed run of one-byte varints decodes to 4 bytes an element: 32 MiB of them passed as one entry (N-03).
func TestAPackedRunOfScalarsIsRefusedBeforeItDecodes(t *testing.T) {
	path := protowire.AppendBytes(protowire.AppendTag(nil, 1, protowire.BytesType), make([]byte, 32<<20))
	wire := protowire.AppendBytes(protowire.AppendTag(nil, 1, protowire.BytesType), path)
	var decoded descriptorpb.SourceCodeInfo
	if err := decodeBounded(wire, &decoded); !errors.Is(err, errAnswerExpands) || len(decoded.Location) != 0 {
		t.Fatalf("32 MiB of packed int32s = %v with %d locations decoded, want it refused before it decodes", err,
			len(decoded.Location))
	}
}

// Each element counts, packed or one per tag, beside the location that holds them.
func TestRepeatedScalarsCountAnEntryPerElementPackedOrNot(t *testing.T) {
	defer func(kept int) { maxAnswerEntries = kept }(maxAnswerEntries)
	maxAnswerEntries = 1000
	for elements, refused := range map[int]bool{maxAnswerEntries - 1: false, maxAnswerEntries: true} {
		var unpacked, run []byte
		for range elements {
			unpacked = protowire.AppendVarint(protowire.AppendTag(unpacked, 1, protowire.VarintType), 300)
			run = protowire.AppendVarint(run, 300)
		}
		packed := protowire.AppendBytes(protowire.AppendTag(nil, 1, protowire.BytesType), run)
		for name, location := range map[string][]byte{"unpacked": unpacked, "packed": packed} {
			var decoded descriptorpb.SourceCodeInfo
			err := decodeBounded(protowire.AppendBytes(protowire.AppendTag(nil, 1, protowire.BytesType), location),
				&decoded)
			if errors.Is(err, errAnswerExpands) != refused || (!refused && (err != nil ||
				len(decoded.Location[0].Path) != elements)) {
				t.Fatalf("%d %s int32s = %v, want refused = %v", elements, name, err, refused)
			}
		}
	}
	for kind, width := range map[protoreflect.Kind]int{
		protoreflect.Fixed32Kind: 4, protoreflect.FloatKind: 4, protoreflect.Sfixed64Kind: 8, protoreflect.DoubleKind: 8,
	} {
		if got := packedElements(kind, make([]byte, 40)); got != 40/width {
			t.Fatalf("40 packed bytes of %s = %d elements, want %d", kind, got, 40/width)
		}
	}
}
