package bitcoin

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// Real signet blocks as getblock answers them: 2014 to 2016 hold a coinbase each, 336461 also spends P2WPKH and anchor
// coins to P2TR, P2WPKH and data outputs. Their effects were pinned while each block was still checked against its bytes.
func TestRecordedSignetBlocksDecodeToTheSameEffects(t *testing.T) {
	decoder, err := NewDecoder(Asset{ChainAssetID: uuid.New()})
	if err != nil {
		t.Fatal(err)
	}
	var got strings.Builder
	for _, height := range []uint64{2014, 2015, 2016, 336461} {
		answer, err := os.ReadFile(fmt.Sprintf("testdata/signet-%d.json", height))
		if err != nil {
			t.Fatal(err)
		}
		var named struct{ Hash string }
		if err := json.Unmarshal(answer, &named); err != nil {
			t.Fatal(err)
		}
		source, err := NewRPCSource(&fakeBitcoinRPC{hashes: map[uint64]string{height: named.Hash},
			blocks: map[string]string{named.Hash: string(answer)}}, RPCSourceConfig{})
		if err != nil {
			t.Fatal(err)
		}
		header, err := source.Block(context.Background(), height, func(observation Observation) error {
			decoded, err := decoder.Decode(observation)
			if err != nil {
				return err
			}
			fee := "none"
			if decoded.RawFee != nil {
				fee = *decoded.RawFee
			}
			fmt.Fprintf(&got, "tx %s fee %s\n", decoded.TxHash, fee)
			for _, effect := range decoded.Events[0].Effects {
				fmt.Fprintf(&got, "  %s %s %s\n", effect.EffectKey, effect.Address, effect.RawAmount)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("read block %d: %v", height, err)
		}
		fmt.Fprintf(&got, "block %d %s after %s\n", header.Position, header.Hash, header.ParentHash)
	}
	want, err := os.ReadFile("testdata/signet-effects.txt")
	if err != nil {
		t.Fatal(err)
	}
	if got.String() != string(want) {
		t.Fatalf("the recorded blocks decode to\n%s\nwant\n%s", got.String(), want)
	}
}
