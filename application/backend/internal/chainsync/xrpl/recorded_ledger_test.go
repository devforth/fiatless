package xrpl

import (
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
)

// Mainnet ledger 109206068 as rippled answers it: 91 transactions, among them payments delivering a token, path payments
// from a token to XRP and back, crossing offers, an AMM deposit and withdrawal, TrustSets, Batch inner transactions that
// pay no fee and a tec failure. Only its XRP is read: the pinned effects are its AccountRoots' moves and the burned fees.
func TestARecordedMainnetLedgerDecodesToItsXRPAlone(t *testing.T) {
	file, err := os.Open("testdata/mainnet-109206068.json.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	unzipped, err := gzip.NewReader(file)
	if err != nil {
		t.Fatal(err)
	}
	answer, err := io.ReadAll(unzipped)
	if err != nil {
		t.Fatal(err)
	}
	decoder, nativeID := testDecoder(t)
	var got strings.Builder
	header, err := serveLedger(t, string(answer)).Block(context.Background(), 109206068,
		func(observation Observation) error {
			decoded, err := decoder.Decode(observation)
			if err != nil {
				return err
			}
			fmt.Fprintf(&got, "tx %d %s %s\n", decoded.TransactionIndex, decoded.TxHash, observation.TransactionType)
			for _, event := range decoded.Events {
				for _, effect := range event.Effects {
					if effect.ChainAssetID != nativeID {
						t.Errorf("%s moved asset %s, not XRP", effect.EffectKey, effect.ChainAssetID)
					}
					fmt.Fprintf(&got, "  %s %s\n", effect.EffectKey, effect.RawAmount)
				}
			}
			return nil
		})
	if err != nil {
		t.Fatalf("the ledger stops the scanner: %v", err)
	}
	fmt.Fprintf(&got, "ledger %d %s after %s\n", header.Position, header.Hash, header.ParentHash)
	want, err := os.ReadFile("testdata/mainnet-109206068-effects.txt")
	if err != nil {
		t.Fatal(err)
	}
	if got.String() != string(want) {
		t.Fatalf("the recorded ledger decodes to\n%s\nwant\n%s", got.String(), want)
	}
}
