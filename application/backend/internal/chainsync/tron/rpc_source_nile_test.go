package tron

import (
	"context"
	"encoding/hex"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/blockchains/tron/javaproto"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	api "github.com/devforth/fiatless/application/backend/internal/proto/tron/api"
	core "github.com/devforth/fiatless/application/backend/internal/proto/tron/core"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
)

const (
	nileWireBlock       = 72441760
	nileWireBlockHash   = "0000000004515fa042ddbc45e4a8ab7950cd7f34f9f36010db9acd50135121bb"
	nileWireTransaction = "9c78f385a8e3d6e80624089a3e57851f3db6fde3b587e810a4e7842a0f70a140"
)

// Nile's gRPC answers for the block, byte for byte.
func nileWireAnswers(t *testing.T) (*api.BlockExtention, []*core.TransactionInfo) {
	t.Helper()
	var block api.BlockExtention
	var infos api.TransactionInfoList
	for path, message := range map[string]proto.Message{
		"testdata/nile-block-72441760.pb": &block, "testdata/nile-infos-72441760.pb": &infos,
	} {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := proto.Unmarshal(raw, message); err != nil {
			t.Fatal(err)
		}
	}
	return &block, infos.TransactionInfo
}

func nileSource(
	t *testing.T, block *api.BlockExtention, infos []*core.TransactionInfo, config RPCSourceConfig,
) *RPCSource {
	t.Helper()
	source, err := NewRPCSource(&fakeTronRPC{
		blocks: map[int64]*api.BlockExtention{nileWireBlock: block},
		infos:  map[int64][]*core.TransactionInfo{nileWireBlock: infos},
	}, config)
	if err != nil {
		t.Fatal(err)
	}
	return source
}

func nileWireSource(t *testing.T) *RPCSource {
	t.Helper()
	block, infos := nileWireAnswers(t)
	return nileSource(t, block, infos, RPCSourceConfig{})
}

// Amount repeats behind 98 80 80 80 10, field 3 to java; the node's balance trace moved 1 SUN.
func TestNileTransferBehindAFiveByteTagCreditsTheOneSunTheChainMoved(t *testing.T) {
	envelope, err := nileWireSource(t).Block(context.Background(), nileWireBlock)
	if err != nil {
		t.Fatalf("a block java-tron executed must decode: %v", err)
	}
	if len(envelope.Observations) != 13 {
		t.Fatalf("observations = %d, want all 13 transactions", len(envelope.Observations))
	}
	var observation *Observation
	for index := range envelope.Observations {
		if envelope.Observations[index].TxHash == nileWireTransaction {
			observation = &envelope.Observations[index]
		}
	}
	if observation == nil {
		t.Fatal("the transfer is missing from the block")
	}
	if observation.From != "TDk9Xo9B18po7We4ZGVVBX2juegZwGrqZW" || observation.To == nil ||
		*observation.To != "TEKofWkJRL1sf9hfEGTtaK73yxxSAThKHH" || observation.ValueSun != "1" ||
		observation.FeeSun != "1100000" || !observation.Succeeded {
		t.Fatalf("observation = %+v (to %v), want TDk9 -> TEKo, 1 SUN, fee 1100000", *observation, observation.To)
	}

	decoder, err := NewDecoder(Asset{ChainAssetID: uuid.New(), Decimals: 6}, nil)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := decoder.Decode(*observation)
	if err != nil {
		t.Fatal(err)
	}
	moved := map[string]string{}
	for _, event := range decoded.Events {
		for _, effect := range event.Effects {
			moved[event.EventKind+" "+effect.Address] = effect.RawAmount
		}
	}
	want := map[string]string{
		EventKindNativeTransfer + " TDk9Xo9B18po7We4ZGVVBX2juegZwGrqZW": "-1",
		EventKindNativeTransfer + " TEKofWkJRL1sf9hfEGTtaK73yxxSAThKHH": "1",
		EventKindTransactionFee + " TDk9Xo9B18po7We4ZGVVBX2juegZwGrqZW": "-1100000",
	}
	if len(moved) != len(want) {
		t.Fatalf("effects = %v, want %v", moved, want)
	}
	for key, amount := range want {
		if moved[key] != amount {
			t.Fatalf("effects = %v, want %v", moved, want)
		}
	}
}

// A body java refuses is named with its block; a pass skips it only there, and never hides a readable body.
func TestAnUnreadableContractIsNamedAndPassedOnlyInItsBlock(t *testing.T) {
	block, infos := nileWireAnswers(t)
	var parameter *anypb.Any
	for _, transaction := range block.Transactions {
		if hex.EncodeToString(transaction.Txid) == nileWireTransaction {
			parameter = transaction.Transaction.RawData.Contract[0].Parameter
		}
	}
	readable := parameter.Value
	// An end-group tag outside any group: protobuf-java's parseFrom refuses it.
	parameter.Value = append(append([]byte(nil), readable...), 0xc4, 0x06)

	_, err := nileSource(t, block, infos, RPCSourceConfig{}).Block(context.Background(), nileWireBlock)
	var named *scan.ReadFailure
	if !errors.As(err, &named) || named.Reason != ContractUnreadable || !errors.Is(err, javaproto.ErrRefused) {
		t.Fatalf("error = %v, want a %s read failure", err, ContractUnreadable)
	}
	for _, name := range []string{"72441760", nileWireBlockHash, nileWireTransaction} {
		if !strings.Contains(err.Error(), name) {
			t.Fatalf("error %q does not name %s", err, name)
		}
	}

	elsewhere := map[string]string{nileWireTransaction: strings.Repeat("ab", 32)}
	if _, err := nileSource(t, block, infos, RPCSourceConfig{PassUnreadable: elsewhere}).Block(
		context.Background(), nileWireBlock); !errors.As(err, &named) {
		t.Fatalf("a pass proven for another block let this one through: %v", err)
	}

	passed := map[string]string{nileWireTransaction: nileWireBlockHash}
	envelope, err := nileSource(t, block, infos, RPCSourceConfig{PassUnreadable: passed}).Block(
		context.Background(), nileWireBlock)
	if err != nil {
		t.Fatalf("passed block: %v", err)
	}
	if len(envelope.Observations) != 12 {
		t.Fatalf("observations = %d, want the 12 other transactions", len(envelope.Observations))
	}
	for _, observation := range envelope.Observations {
		if observation.TxHash == nileWireTransaction {
			t.Fatal("the passed transaction was observed")
		}
	}

	parameter.Value = readable
	envelope, err = nileSource(t, block, infos, RPCSourceConfig{PassUnreadable: passed}).Block(
		context.Background(), nileWireBlock)
	if err != nil || len(envelope.Observations) != 13 {
		t.Fatalf("a pass hid a readable body: %d observations, %v", len(envelope.Observations), err)
	}
}

func TestPassUnreadableEntriesAreTransactionAtBlock(t *testing.T) {
	passed, err := ParsePassUnreadable(" 0x" + strings.ToUpper(nileWireTransaction) + "@" + nileWireBlockHash + ", ")
	if err != nil || len(passed) != 1 || passed[nileWireTransaction] != nileWireBlockHash {
		t.Fatalf("passed = %v, %v", passed, err)
	}
	for _, malformed := range []string{
		nileWireTransaction,
		nileWireTransaction + "@",
		nileWireTransaction + "@" + strings.Repeat("0", 64),
		"@" + nileWireBlockHash,
		nileWireBlockHash[:62] + "@" + nileWireBlockHash,
	} {
		if _, err := ParsePassUnreadable(malformed); err == nil ||
			!strings.Contains(err.Error(), "is not <transaction id>@<block hash>") {
			t.Errorf("%q: %v, want it refused as not <transaction id>@<block hash>", malformed, err)
		}
	}
}
