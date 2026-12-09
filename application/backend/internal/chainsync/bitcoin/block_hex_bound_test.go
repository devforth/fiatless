package bitcoin

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/pkg/httpclient"

	"github.com/btcsuite/btcd/wire/v2"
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
	*provenNode
	answer io.Reader
}

func (n streamingNode) StreamBlock(_ context.Context, _ string, read func(*httpclient.JSONStream) error) error {
	stream := httpclient.NewJSONStream(n.answer, maxElementBytes)
	if err := stream.Open('{'); err != nil {
		return err
	}
	return read(stream)
}

// Round 30 sec-node N-01: under a genuine header a node streamed 88 MiB of invented transactions, each a valid
// transaction of 50,000 outputs, and the read kept them all until the merkle root refused the block at its end.
// No block holds more than 8,000,000 hex characters of transactions, so the read stops there, by name.
func TestAGenuineHeaderCarriesNoMoreThanABlocksBytesOfTransactions(t *testing.T) {
	const transactions, outputs = 30, 50_000
	parent, block := provenChain(t)
	script := payTo(t, signetBech32, 1).PkScript
	render := func(index int) string {
		tx := wire.NewMsgTx(2)
		if index == 0 {
			tx.AddTxIn(&wire.TxIn{PreviousOutPoint: wire.OutPoint{Index: math.MaxUint32},
				SignatureScript: []byte{0x03, 1, 2, 3}, Sequence: math.MaxUint32})
		} else {
			spent := outpoint(byte(index), uint32(index))
			tx.AddTxIn(wire.NewTxIn(&spent, nil, [][]byte{bytes.Repeat([]byte{0x5a}, 64)}))
		}
		for output := range outputs {
			tx.AddTxOut(wire.NewTxOut(int64(1000+output), script))
		}
		vin, separator := fmt.Sprintf(`{"coinbase":"03010203","sequence":%d}`, uint32(math.MaxUint32)), ","
		if index > 0 {
			in := tx.TxIn[0].PreviousOutPoint
			vin = fmt.Sprintf(`{"txid":%q,"vout":%d,"prevout":{"value":20.00000000,"scriptPubKey":{"address":%q}}}`,
				in.Hash, in.Index, signetTaproot)
		} else {
			separator = ""
		}
		return fmt.Sprintf(`%s{"txid":%q,"vin":[%s],"vout":[],"hex":%q}`, separator, tx.TxHash(), vin,
			hex.EncodeToString(serialized(tx)))
	}
	answer := &generatedAnswer{last: transactions + 1, parts: func(index int) string {
		switch {
		case index == 0:
			return "{" + headerFields(block.height, block.header) + `,"tx":[`
		case index <= transactions:
			return render(index - 1)
		}
		return "]}"
	}}
	decoder, err := NewDecoder(Asset{ChainAssetID: uuid.New()})
	if err != nil {
		t.Fatal(err)
	}
	source := provenSource(t, streamingNode{provenNode: newProvenNode(parent, block), answer: answer}, easyNetwork())
	var kept []scan.DecodedTransaction
	_, err = source.Block(context.Background(), provenHeight, func(observation Observation) error {
		decoded, err := decoder.Decode(observation)
		kept = append(kept, decoded)
		return err
	})
	var named *scan.ReadFailure
	if !errors.As(err, &named) || named.Reason != NodeResponseTooLarge ||
		!strings.Contains(err.Error(), fmt.Sprintf("more than %d hex characters of transactions", maxTransactionHex)) {
		t.Fatalf("invented transactions under a genuine header = %v, want the named refusal at the block's bound", err)
	}
	// Each is 3.1 million hex characters: the third passes the bound, before it is kept.
	if len(kept) != 2 || answer.sent > 16<<20 {
		t.Fatalf("kept %d invented transactions and read %d MiB of the node's 88, want 2 and at most 16",
			len(kept), answer.sent>>20)
	}
}
