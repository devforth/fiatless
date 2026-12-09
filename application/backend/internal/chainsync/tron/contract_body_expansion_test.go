package tron

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	api "github.com/devforth/fiatless/application/backend/pkg/proto/tron/api"
	core "github.com/devforth/fiatless/application/backend/pkg/proto/tron/core"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/types/known/anypb"
)

// A contract's body rides in an Any, which the answer's codec counts as plain bytes, and the decoder unpacks it by
// the contract's type: 8 MiB of empty votes took 329 MiB (round 30, the last path of R29N-TRON-EXPANSION). Past the
// 500 KiB java-tron takes in a whole transaction it is refused before it decodes, as the named wait the runbook gives a
// door for. Up to it a body reads however dense: java-tron never checks a deploy's ABI, so a valid one can be.
func TestAContractBodyPastATransactionsSizeIsANamedWaitAndNeverDecodes(t *testing.T) {
	owner := rawAddress(7)
	emptyVotes := func(size int) []byte {
		body := protowire.AppendBytes(protowire.AppendTag(nil, 1, protowire.BytesType), owner)
		for len(body)+2 <= size {
			body = protowire.AppendBytes(protowire.AppendTag(body, 2, protowire.BytesType), nil)
		}
		return body
	}
	for name, body := range map[string][]byte{
		"500 KiB of empty votes": emptyVotes(500 << 10), "8 MiB of empty votes": emptyVotes(8 << 20),
	} {
		block := testBlock(8, 8, 7, &api.TransactionExtention{Txid: rawHash(1), Transaction: &core.Transaction{
			RawData: &core.TransactionRaw{Contract: []*core.Transaction_Contract{{
				Type: core.Transaction_Contract_VoteWitnessContract, Parameter: &anypb.Any{Value: body},
			}}},
			Ret: []*core.Transaction_Result{{ContractRet: core.Transaction_Result_SUCCESS}},
		}})
		source, err := NewRPCSource(&fakeTronRPC{blocks: map[int64]*api.BlockExtention{8: block},
			infos: map[int64][]*core.TransactionInfo{8: {{Id: rawHash(1), Fee: 100}}}}, RPCSourceConfig{})
		if err != nil {
			t.Fatal(err)
		}
		var envelope scan.BlockEnvelope[Observation]
		grew := livePeak(func() { envelope, err = source.Block(context.Background(), 8) })
		if len(body) <= 500<<10 {
			if err != nil || len(envelope.Observations) != 1 || envelope.Observations[0].From == "" {
				t.Fatalf("%s = %+v, %v; want its voter read", name, envelope.Observations, err)
			}
			continue
		}
		var named *scan.ReadFailure
		if !errors.As(err, &named) || named.Reason != NodeResponseTooLarge ||
			!strings.Contains(err.Error(), "larger than any transaction java-tron takes") {
			t.Fatalf("%s = %v, want the named wait", name, err)
		}
		if grew > 32<<20 {
			t.Fatalf("%s held %d MiB of live heap", name, grew>>20)
		}
		t.Logf("%s refused, live heap +%d MiB", name, grew>>20)
	}
}
