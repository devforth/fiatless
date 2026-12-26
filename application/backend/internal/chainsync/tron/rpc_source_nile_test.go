package tron

import (
	"context"
	"encoding/hex"
	"errors"
	"os"
	"slices"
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

// A person's skips, by transaction and block, and everything a read asked about.
type skipped struct {
	transaction, block string
	asked              []scan.Unreadable
}

func (s *skipped) by(_ context.Context, unread scan.Unreadable) (bool, error) {
	s.asked = append(s.asked, unread)
	return unread.TxHash == s.transaction && unread.BlockHash == s.block, nil
}

// A body java refuses is named with its block; a skip leaves it out only there, and is not even asked of a readable body.
func TestAnUnreadableContractIsNamedAndSkippedOnlyInItsBlock(t *testing.T) {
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
	read := func(skips *skipped) (scan.BlockEnvelope[Observation], error) {
		config := RPCSourceConfig{}
		if skips != nil {
			config.Skipped = skips.by
		}
		return nileSource(t, block, infos, config).Block(context.Background(), nileWireBlock)
	}

	for name, skips := range map[string]*skipped{
		"nobody is asked":          nil,
		"no one skipped it":        {},
		"skipped in another block": {transaction: nileWireTransaction, block: strings.Repeat("ab", 32)},
		"another one is skipped":   {transaction: strings.Repeat("ab", 32), block: nileWireBlockHash},
	} {
		_, err := read(skips)
		var named *scan.ReadFailure
		if !errors.As(err, &named) || named.Reason != ContractUnreadable || !errors.Is(err, javaproto.ErrRefused) {
			t.Fatalf("%s: error = %v, want a %s read failure", name, err, ContractUnreadable)
		}
		for _, name := range []string{"72441760", nileWireBlockHash, nileWireTransaction} {
			if !strings.Contains(err.Error(), name) {
				t.Fatalf("error %q does not name %s", err, name)
			}
		}
	}

	skips := &skipped{transaction: nileWireTransaction, block: nileWireBlockHash}
	envelope, err := read(skips)
	if err != nil {
		t.Fatalf("skipped block: %v", err)
	}
	if len(envelope.Observations) != 12 {
		t.Fatalf("observations = %d, want the 12 other transactions", len(envelope.Observations))
	}
	for _, observation := range envelope.Observations {
		if observation.TxHash == nileWireTransaction {
			t.Fatal("the skipped transaction was observed")
		}
	}
	if len(skips.asked) != 1 || skips.asked[0].Position != nileWireBlock || skips.asked[0].Sender != "" ||
		!slices.Equal(skips.asked[0].Signers, []string{"TDk9Xo9B18po7We4ZGVVBX2juegZwGrqZW"}) {
		t.Fatalf("asked %+v, want the one transaction with its block, who signed it and no sure sender", skips.asked)
	}

	parameter.Value, skips.asked = readable, nil
	envelope, err = read(skips)
	if err != nil || len(envelope.Observations) != 13 || skips.asked != nil {
		t.Fatalf("a skip hid a readable body: %d observations, %v, asked %+v", len(envelope.Observations), err,
			skips.asked)
	}
}

// The question failed, so nobody skipped it: the block stays unread under its own name.
func TestAFailedQuestionIsNeverASkip(t *testing.T) {
	block, infos := nileWireAnswers(t)
	for _, transaction := range block.Transactions {
		if hex.EncodeToString(transaction.Txid) == nileWireTransaction {
			parameter := transaction.Transaction.RawData.Contract[0].Parameter
			parameter.Value = append(append([]byte(nil), parameter.Value...), 0xc4, 0x06)
		}
	}
	lost := errors.New("the database went away")
	_, err := nileSource(t, block, infos, RPCSourceConfig{Skipped: func(context.Context, scan.Unreadable) (bool, error) {
		return true, lost
	}}).Block(context.Background(), nileWireBlock)
	var named *scan.ReadFailure
	if !errors.As(err, &named) || named.Reason != ContractUnreadable || !errors.Is(err, lost) {
		t.Fatalf("error = %v, want the %s failure with the database's", err, ContractUnreadable)
	}
}
