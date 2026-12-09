package bitcoin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"runtime"
	"runtime/metrics"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/pkg/httpclient"

	btchash "github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/google/uuid"
)

const (
	// A block's 1 MB of non-witness bytes over the smallest taproot key-path input (57.5 vbytes).
	maxBlockInputs = 1_000_000 * 10 / 575
	// The live Bitcoin run, and the most of its 300 s lease a block's read may take.
	bitcoinRun       = 120 * time.Second
	bitcoinReadBound = 300*time.Second - 5*time.Second
)

// An input spending an output whose script is 10,000 bytes, the most any script may run: verbosity 3 renders
// it three times over, so a block of them answers in a gigabyte from 1 MB of its own bytes.
var prevoutHeavyRest = func() string {
	script := strings.Repeat("51", 10_000)
	return fmt.Sprintf(`","vout":0,"scriptSig":{"asm":"","hex":""},"txinwitness":["%s"],`+
		`"prevout":{"generated":false,"height":800000,"value":0.00010000,"scriptPubKey":{"asm":"%s",`+
		`"desc":"raw(%s)#7jx2vyz4","hex":"%s","type":"nonstandard"}},"sequence":4294967295}`,
		strings.Repeat("ab", 64), strings.Repeat("1 ", 10_000), script, script)
}()

func prevoutHeavyInput(index int) string {
	return `{"txid":"` + fmt.Sprintf("%064x", index+1) + prevoutHeavyRest
}

// A node answering getblockhash and a streamed getblock of one coinbase and one transaction of inputs inputs.
func prevoutHeavyNode(t *testing.T, position uint64, inputs int, input func(int) string) (*NodeClient, *atomic.Int64) {
	t.Helper()
	hash := fmt.Sprintf("%064x", 0xb10c)
	served := new(atomic.Int64)
	return newTestNode(t, func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&request)
		if request.Method == "getblockhash" {
			fmt.Fprintf(w, `{"result":%q,"error":null,"id":1}`, hash)
			return
		}
		write := func(part string) {
			written, _ := io.WriteString(w, part)
			served.Add(int64(written))
		}
		write(fmt.Sprintf(`{"result":{"hash":%q,"confirmations":1,"height":%d,"version":1,"time":1700000000,`+
			`"previousblockhash":"%064x","nTx":2,"tx":[{"txid":"%064x","vin":[{"coinbase":"03a01f0c",`+
			`"sequence":4294967295}],"vout":[{"value":3.125,"n":0,"scriptPubKey":{"address":"bc1qminer",`+
			`"type":"witness_v0_keyhash"}}]},{"txid":"%064x","vin":[`, hash, position, 0xb10b, 0xc0, 0xd0))
		for index := 0; index < inputs; index++ {
			if index > 0 {
				write(",")
			}
			write(input(index))
		}
		write(`],"vout":[{"value":0.001,"n":0,"scriptPubKey":{"address":"bc1qpaid","type":"witness_v0_keyhash"}}],` +
			`"hex":"` + strings.Repeat("00", 1000) + `"}]},"error":null,"id":1}`)
	}), served
}

// The same block, real under easyNetwork: its bytes, merkle root and work prove it, and its parent's header is served.
func provenPrevoutHeavyNode(t *testing.T, position uint64, inputs int) (*NodeClient, *atomic.Int64) {
	t.Helper()
	spent := make([]wire.OutPoint, inputs)
	for index := range spent {
		hash, err := btchash.NewHashFromStr(fmt.Sprintf("%064x", index+1))
		if err != nil {
			t.Fatal(err)
		}
		spent[index] = wire.OutPoint{Hash: *hash}
	}
	heavy := spendTx(spent, payTo(t, signetBech32, 100_000))
	parent := newTestBlock(position-1, btchash.Hash{0x07}, easyBits, coinbaseTx(position-1, payTo(t, signetP2SH, 1)))
	block := newTestBlock(position, parent.header.BlockHash(), easyBits,
		coinbaseTx(position, payTo(t, signetBech32, 312_500_000)), heavy)
	served := new(atomic.Int64)
	return newTestNode(t, func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Method string `json:"method"`
			Params []any  `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&request)
		if request.Method == "getblockhash" {
			fmt.Fprintf(w, `{"result":%q,"error":null,"id":1}`, block.hash())
			return
		}
		if len(request.Params) == 2 && request.Params[1] == float64(headerVerbosity) {
			fmt.Fprintf(w, `{"result":%s,"error":null,"id":1}`, parent.headerAnswer())
			return
		}
		write := func(part string) {
			written, _ := io.WriteString(w, part)
			served.Add(int64(written))
		}
		write(`{"result":{` + headerFields(position, block.header) + `,"tx":[` + block.transactionAnswer(block.txs[0]) +
			fmt.Sprintf(`,{"txid":%q,"vin":[`, heavy.TxHash()))
		for index := 0; index < inputs; index++ {
			if index > 0 {
				write(",")
			}
			write(prevoutHeavyInput(index))
		}
		write(fmt.Sprintf(`],"vout":[{"value":0.001,"n":0,"scriptPubKey":{"address":%q}}],"hex":"%x"}]},`+
			`"error":null,"id":1}`, signetBech32, serialized(heavy)))
	}), served
}

// Set by race_detector_test.go.
var raceDetector bool

// Prevouts are rendered from other blocks, so 1 MB of inputs answers in about a gigabyte; each is read and
// kept as an address and a value, and the block is proven. FIATLESS_BITCOIN_PROTOCOL_MAX=1 reads the block's every
// input; by default a sixteenth, projected.
func TestABlockOfPrevoutHeavyInputsIsReadInBoundedMemory(t *testing.T) {
	if raceDetector {
		t.Skip("the race detector slows decoding several times over; the bound is measured without it")
	}
	inputs := maxBlockInputs / 16
	if os.Getenv("FIATLESS_BITCOIN_PROTOCOL_MAX") == "1" {
		inputs = maxBlockInputs
	}
	const position = 870_000
	node, served := provenPrevoutHeavyNode(t, position, inputs)
	source, err := NewRPCSource(node, RPCSourceConfig{Params: easyNetwork()})
	if err != nil {
		t.Fatal(err)
	}
	decoder, err := NewDecoder(Asset{ChainAssetID: uuid.New()})
	if err != nil {
		t.Fatal(err)
	}
	live := []metrics.Sample{{Name: "/gc/heap/live:bytes"}}
	runtime.GC()
	metrics.Read(live)
	base := live[0].Value.Uint64()
	var observations []Observation
	started := time.Now()
	header, err := source.Block(context.Background(), position, func(observation Observation) error {
		if _, err := decoder.Decode(observation); err != nil {
			return err
		}
		observations = append(observations, observation)
		return nil
	})
	elapsed := time.Since(started)
	metrics.Read(live)
	if err != nil || header.Position != position || len(observations) != 2 || len(observations[1].Inputs) != inputs {
		t.Fatalf("read %d transactions, header %+v: %v", len(observations), header, err)
	}
	grown := live[0].Value.Uint64() - min(live[0].Value.Uint64(), base)
	projected := elapsed * time.Duration(maxBlockInputs) / time.Duration(inputs)
	t.Logf("%d prevout-heavy inputs, %d MiB answered: read and decoded in %s, live heap grew %d MiB; the block's "+
		"%d inputs project to %s against the %s run and the %s a read may take", inputs, served.Load()>>20,
		elapsed.Round(time.Millisecond), grown>>20, maxBlockInputs, projected.Round(time.Millisecond), bitcoinRun,
		bitcoinReadBound)
	// Kept: a value and no address per input, under 200 bytes; each answered input is about 60 KB.
	if limit := uint64(inputs)*512 + 16<<20; grown > limit {
		t.Errorf("the live heap grew %d MiB, past %d MiB: the answer, not what is kept, is held", grown>>20, limit>>20)
	}
	if projected > bitcoinRun/2 {
		t.Errorf("the block projects to %s, past half the %s run", projected, bitcoinRun)
	}
}

// No block holds 100,000 transactions: past that the answer is a broken node's, named and no longer read.
func TestABlockListingMoreTransactionsThanOneHoldsIsRefusedByName(t *testing.T) {
	hash := fmt.Sprintf("%064x", 0xb10c)
	node := newTestNode(t, func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&request)
		if request.Method == "getblockhash" {
			fmt.Fprintf(w, `{"result":%q,"error":null,"id":1}`, hash)
			return
		}
		fmt.Fprintf(w, `{"result":{"hash":%q,"height":870002,"time":1700000000,"previousblockhash":"%064x","tx":[`+
			`{"txid":"%064x","vin":[{"coinbase":"03a01f0c"}],"vout":[{"value":3.125,"n":0,"scriptPubKey":{}}]}`,
			hash, 0xb10b, 0xc0)
		for index := range maxBlockTransactions {
			fmt.Fprintf(w, `,{"txid":"%064x","vin":[{"txid":"%064x","vout":0,"prevout":{"value":0.0001,`+
				`"scriptPubKey":{}}}],"vout":[{"value":0.00005,"n":0,"scriptPubKey":{}}]}`, index+1, index+1)
		}
		_, _ = io.WriteString(w, `]},"error":null,"id":1}`)
	})
	source, err := NewRPCSource(node, RPCSourceConfig{TestBlocksWithoutProof: true})
	if err != nil {
		t.Fatal(err)
	}
	read := 0
	_, err = source.Block(context.Background(), 870_002, func(Observation) error { read++; return nil })
	var named *scan.ReadFailure
	if !errors.As(err, &named) || named.Reason != NodeResponseTooLarge || read != maxBlockTransactions ||
		!strings.Contains(err.Error(), fmt.Sprintf("more than %d transactions", maxBlockTransactions)) {
		t.Fatalf("a block of %d transactions = %v after %d, want the named refusal at %d", maxBlockTransactions+1,
			err, read, maxBlockTransactions)
	}
}

// No block's weight holds a transaction of 200,000 inputs and outputs: past that the answer is a broken node's,
// named and no longer read, before the inputs it keeps grow with the answer.
func TestATransactionListingMoreInputsThanABlockHoldsIsRefusedByName(t *testing.T) {
	small := func(index int) string {
		return fmt.Sprintf(`{"txid":"%064x","vout":0,"prevout":{"value":0.0001,"scriptPubKey":{}}}`, index+1)
	}
	node, _ := prevoutHeavyNode(t, 870_003, maxTransactionElements+1, small)
	source, err := NewRPCSource(node, RPCSourceConfig{TestBlocksWithoutProof: true})
	if err != nil {
		t.Fatal(err)
	}
	_, err = source.Block(context.Background(), 870_003, func(Observation) error { return nil })
	var named *scan.ReadFailure
	if !errors.As(err, &named) || named.Reason != NodeResponseTooLarge ||
		!strings.Contains(err.Error(), fmt.Sprintf("more than %d inputs and outputs", maxTransactionElements)) {
		t.Fatalf("a transaction of %d inputs = %v, want the named refusal", maxTransactionElements+1, err)
	}
}

// No valid input renders past 64 MiB: one that does is a broken node, named, and never held.
func TestAnInputNoBlockCouldHoldIsRefusedByName(t *testing.T) {
	broken := func(int) string {
		return `{"txid":"` + strings.Repeat("a", 64) + `","vout":0,"scriptSig":{"hex":"` +
			strings.Repeat("ab", (maxElementBytes>>1)+1) + `"}}`
	}
	node, _ := prevoutHeavyNode(t, 870_001, 1, broken)
	source, err := NewRPCSource(node, RPCSourceConfig{TestBlocksWithoutProof: true})
	if err != nil {
		t.Fatal(err)
	}
	_, err = source.Block(context.Background(), 870_001, func(Observation) error { return nil })
	var named *scan.ReadFailure
	if !errors.As(err, &named) || named.Reason != NodeResponseTooLarge || !errors.Is(err, httpclient.ErrResponseTooLarge) ||
		!strings.Contains(err.Error(), "BITCOIN_NODE_URL") {
		t.Fatalf("an input past 64 MiB = %v, want the named wait", err)
	}
}
