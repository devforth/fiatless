package bitcoin

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/httpclient"

	"github.com/google/uuid"
)

// Writes parts(0..last) as the node streams them, counting what it sent.
type generatedAnswer struct {
	parts   func(index int) string
	last    int
	index   int
	pending string
	sent    int64
}

func (g *generatedAnswer) Read(p []byte) (int, error) {
	for g.pending == "" {
		if g.index > g.last {
			return 0, io.EOF
		}
		g.pending = g.parts(g.index)
		g.index++
	}
	n := copy(p, g.pending)
	g.pending = g.pending[n:]
	g.sent += int64(n)
	return n, nil
}

type streamingNode struct {
	*fakeBitcoinRPC
	answer io.Reader
}

func (n streamingNode) StreamBlock(_ context.Context, _ string, read func(*httpclient.JSONStream) error) error {
	stream := httpclient.NewJSONStream(n.answer, maxElementBytes)
	if err := stream.Open('{'); err != nil {
		return err
	}
	return read(stream)
}

// No block holds more than 8,000,000 hex characters of transactions, in the hex the node sends or in the inputs and
// outputs it lists without it: a node streaming more is named and no longer read, before the read keeps it all.
func TestABlockHoldsNoMoreThanItsBytesOfTransactions(t *testing.T) {
	const transactions = 30
	for name, test := range map[string]struct {
		outputs, hex, kept int
		sent               int64
	}{
		"hex of 3.1 million characters each": {outputs: 1, hex: 3_100_000, kept: 2, sent: 16 << 20},
		"50,000 outputs each and no hex":     {outputs: 50_000, kept: 8, sent: 40 << 20},
	} {
		t.Run(name, func(t *testing.T) {
			answer := &generatedAnswer{last: transactions + 1, parts: func(index int) string {
				switch index {
				case 0:
					return fmt.Sprintf(`{"hash":%q,"height":800000,"time":%d,"previousblockhash":%q,"tx":[`,
						bareHash(0xa1), blockTimeUnix, bareHash(0xa0))
				case transactions + 1:
					return "]}"
				}
				vin, separator := `{"coinbase":"03010203"}`, ""
				if index > 1 {
					vin = fmt.Sprintf(`{"txid":"%064x","vout":0,"prevout":{"value":20,"scriptPubKey":{}}}`, index)
					separator = ","
				}
				outputs := make([]string, test.outputs)
				for n := range outputs {
					outputs[n] = fmt.Sprintf(`{"value":0.00001,"n":%d,"scriptPubKey":{}}`, n)
				}
				return fmt.Sprintf(`%s{"txid":"%064x","vin":[%s],"vout":[%s],"hex":%q}`, separator, 0xc00+index, vin,
					strings.Join(outputs, ","), strings.Repeat("0", test.hex))
			}}
			decoder, err := NewDecoder(Asset{ChainAssetID: uuid.New()})
			if err != nil {
				t.Fatal(err)
			}
			source, err := NewRPCSource(streamingNode{fakeBitcoinRPC: testRPC(), answer: answer}, RPCSourceConfig{})
			if err != nil {
				t.Fatal(err)
			}
			var kept []scan.DecodedTransaction
			_, err = source.Block(context.Background(), 800_000, func(observation Observation) error {
				decoded, err := decoder.Decode(observation)
				kept = append(kept, decoded)
				return err
			})
			var named *scan.ReadFailure
			if !errors.As(err, &named) || named.Reason != NodeResponseTooLarge ||
				!strings.Contains(err.Error(), fmt.Sprintf("more than %d hex characters of transactions", maxTransactionHex)) {
				t.Fatalf("a block past its bytes = %v, want the named refusal at the block's bound", err)
			}
			if len(kept) != test.kept || answer.sent > test.sent {
				t.Fatalf("kept %d transactions and read %d MiB, want %d and at most %d", len(kept), answer.sent>>20,
					test.kept, test.sent>>20)
			}
		})
	}
}
