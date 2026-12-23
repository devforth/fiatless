package bitcoin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/bitcoin/bitcointest"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan/scantest"
	"github.com/devforth/fiatless/application/backend/internal/httpclient"

	"github.com/google/uuid"
)

const blockTimeUnix = 1_690_000_000

type fakeBitcoinRPC struct {
	count   uint64
	hashes  map[uint64]string
	headers map[string]string
	blocks  map[string]string
	err     error

	verbosities []int
}

func (r *fakeBitcoinRPC) BlockCount(context.Context) (uint64, error) {
	return r.count, r.err
}

func (r *fakeBitcoinRPC) BlockHash(_ context.Context, position uint64) (string, error) {
	if r.err != nil {
		return "", r.err
	}
	hash, ok := r.hashes[position]
	if !ok {
		return "", fmt.Errorf("block height %d out of range", position)
	}
	return hash, nil
}

func (r *fakeBitcoinRPC) Block(
	_ context.Context, hash string, verbosity int,
) (json.RawMessage, error) {
	if r.err != nil {
		return nil, r.err
	}
	r.verbosities = append(r.verbosities, verbosity)
	source := r.blocks
	if verbosity == headerVerbosity {
		source = r.headers
	}
	body, ok := source[hash]
	if !ok {
		return nil, fmt.Errorf("block not found: %s", hash)
	}
	return json.RawMessage(body), nil
}

func (r *fakeBitcoinRPC) StreamBlock(ctx context.Context, hash string, read func(*httpclient.JSONStream) error) error {
	raw, err := r.Block(ctx, hash, blockVerbosity)
	return bitcointest.Stream(raw, err, read)
}

func headerJSON(height uint64, hash, parent string) string {
	return fmt.Sprintf(`{
		"hash": %q, "confirmations": 12, "height": %d, "version": 536870912,
		"time": %d, "mediantime": %d, "nonce": 1, "bits": "17053894",
		"previousblockhash": %q, "nextblockhash": %q,
		"tx": [%q, %q]
	}`, hash, height, blockTimeUnix, blockTimeUnix-600, parent,
		bareHash(0xf0), bareHash(0xc0), bareHash(0xc1))
}

// These amounts lose a satoshi through float64 * 1e8, so a float path fails the exactness test.
const (
	inputOneSat  = 814_115_487 // 8.14115487 BTC; float64 gives 814115486
	inputTwoSat  = 12_345
	outputOneSat = 481_188_671 // 4.81188671 BTC; float64 gives 481188670
	outputTwoSat = 332_934_161
	spendFeeSat  = inputOneSat + inputTwoSat - outputOneSat - outputTwoSat
)

func blockJSON(height uint64, hash, parent string) string {
	return fmt.Sprintf(`{
		"hash": %q, "height": %d, "time": %d, "previousblockhash": %q,
		"tx": [
			{
				"txid": %q, "hash": %q,
				"vin": [{"coinbase": "03a01f0c1b4d696e6572", "sequence": 4294967295}],
				"vout": [
					{"value": 6.25005000, "n": 0,
					 "scriptPubKey": {"address": %q, "type": "witness_v0_keyhash"}},
					{"value": 0.00000000, "n": 1,
					 "scriptPubKey": {"asm": "OP_RETURN aa21a9ed", "type": "nulldata"}}
				]
			},
			{
				"txid": %q, "hash": %q,
				"vin": [
					{"txid": %q, "vout": 0, "prevout": {
						"generated": false, "height": 799999, "value": 8.14115487,
						"scriptPubKey": {"address": %q, "type": "pubkeyhash"}}},
					{"txid": %q, "vout": 3, "prevout": {
						"generated": false, "height": 799998, "value": 0.00012345,
						"scriptPubKey": {"address": %q, "type": "witness_v0_keyhash"}}}
				],
				"vout": [
					{"value": 4.81188671, "n": 0,
					 "scriptPubKey": {"address": %q, "type": "scripthash"}},
					{"value": 3.32934161, "n": 1,
					 "scriptPubKey": {"address": %q, "type": "witness_v1_taproot"}}
				]
			}
		]
	}`, hash, height, blockTimeUnix, parent,
		bareHash(0xc0), bareHash(0xc0), bech32Address,
		bareHash(0xc1), bareHash(0xc1),
		bareHash(0xd0), p2pkhAddress,
		bareHash(0xd1), bech32Address,
		p2shAddress, bech32MAddress)
}

func testRPC() *fakeBitcoinRPC {
	hash, parent := bareHash(0xa1), bareHash(0xa0)
	return &fakeBitcoinRPC{
		count:   800_000,
		hashes:  map[uint64]string{800_000: hash},
		headers: map[string]string{hash: headerJSON(800_000, hash, parent)},
		blocks:  map[string]string{hash: blockJSON(800_000, hash, parent)},
	}
}

func newTestSource(t *testing.T, rpc *fakeBitcoinRPC) *RPCSource {
	t.Helper()
	source, err := NewRPCSource(rpc, RPCSourceConfig{
		Clock: func() time.Time { return time.Unix(blockTimeUnix, 0).UTC() },
	})
	if err != nil {
		t.Fatal(err)
	}
	return source
}

func TestSourceConvertsBTCDecimalsToExactSatoshis(t *testing.T) {
	rpc := testRPC()
	envelope, err := scantest.Collect(context.Background(), newTestSource(t, rpc), 800_000)
	if err != nil {
		t.Fatalf("read Bitcoin block: %v", err)
	}
	if len(rpc.verbosities) != 1 || rpc.verbosities[0] != 3 {
		t.Fatalf("node was asked for verbosities %v, want a single 3", rpc.verbosities)
	}
	if len(envelope.Observations) != 2 {
		t.Fatalf("observations = %d, want coinbase + spend", len(envelope.Observations))
	}
	spend := envelope.Observations[1]
	if spend.Inputs[0].ValueSat != inputOneSat || spend.Inputs[1].ValueSat != inputTwoSat {
		t.Fatalf("input values = %d / %d, want %d / %d",
			spend.Inputs[0].ValueSat, spend.Inputs[1].ValueSat, inputOneSat, inputTwoSat)
	}
	if spend.Outputs[0].ValueSat != outputOneSat || spend.Outputs[1].ValueSat != outputTwoSat {
		t.Fatalf("output values = %d / %d, want %d / %d",
			spend.Outputs[0].ValueSat, spend.Outputs[1].ValueSat, outputOneSat, outputTwoSat)
	}
	if spend.Inputs[0].Address != p2pkhAddress || spend.Outputs[0].Address != p2shAddress {
		t.Fatalf("addresses = %q / %q", spend.Inputs[0].Address, spend.Outputs[0].Address)
	}

	decoder, err := NewDecoder(Asset{ChainAssetID: uuid.New()})
	if err != nil {
		t.Fatal(err)
	}
	for _, observation := range envelope.Observations {
		decoded, err := decoder.Decode(observation)
		if err != nil {
			t.Fatalf("decoder rejected a source observation: %v", err)
		}
		if decoded.BlockHash != envelope.Hash {
			t.Fatalf("transaction block hash %s does not match block %s",
				decoded.BlockHash, envelope.Hash)
		}
	}
	decoded, err := decoder.Decode(spend)
	if err != nil {
		t.Fatal(err)
	}
	if want := strconv.Itoa(spendFeeSat); decoded.RawFee == nil || *decoded.RawFee != want {
		t.Fatalf("fee = %v, want %s sat", decoded.RawFee, want)
	}
}

// A mixed spelling makes reorg detection fire on every block.
func TestSourceNormalizesEveryHashIdentically(t *testing.T) {
	source := newTestSource(t, testRPC())
	header, err := source.Header(context.Background(), 800_000)
	if err != nil {
		t.Fatalf("read Bitcoin header: %v", err)
	}
	envelope, err := scantest.Collect(context.Background(), source, 800_000)
	if err != nil {
		t.Fatalf("read Bitcoin block: %v", err)
	}
	if !reflect.DeepEqual(header, envelope.Header()) {
		t.Fatalf("header %#v does not match the envelope's %#v", header, envelope.Header())
	}
	if header.Hash != bareHash(0xa1) || header.ParentHash != bareHash(0xa0) {
		t.Fatalf("header hashes = %s / %s", header.Hash, header.ParentHash)
	}
	if !header.BlockTime.Equal(time.Unix(blockTimeUnix, 0).UTC()) {
		t.Fatalf("block time = %s", header.BlockTime)
	}
	if envelope.Observations[0].TxID != bareHash(0xc0) {
		t.Fatalf("transaction id = %s", envelope.Observations[0].TxID)
	}
}

// Bitcoin has no safe/finalized tag; claiming one would anchor bootstrap to a forkable block.
func TestSourceReportsObservedHeadOnly(t *testing.T) {
	heads, err := newTestSource(t, testRPC()).Heads(context.Background())
	if err != nil {
		t.Fatalf("read Bitcoin heads: %v", err)
	}
	if heads.Observed.Position != 800_000 || heads.Observed.Hash != bareHash(0xa1) {
		t.Fatalf("observed head = %#v", heads.Observed)
	}
	if heads.Safe != nil || heads.Finalized != nil {
		t.Fatalf("Bitcoin reported a finality tag it does not have: %#v", heads)
	}
	if heads.ObservedAt.IsZero() {
		t.Fatal("heads carry no observation time")
	}
}

func TestSourceRefusesBlocksItCannotFullyResolve(t *testing.T) {
	hash, parent := bareHash(0xa1), bareHash(0xa0)
	for _, test := range []struct {
		name  string
		block string
		want  string
	}{
		{
			name: "prevout missing",
			block: fmt.Sprintf(`{"hash":%q,"height":800000,"time":%d,"previousblockhash":%q,
				"tx":[{"txid":%q,"vin":[{"coinbase":"03"}],
					   "vout":[{"value":6.25,"n":0,"scriptPubKey":{"address":%q}}]},
					  {"txid":%q,"vin":[{"txid":%q,"vout":0}],
					   "vout":[{"value":1.0,"n":0,"scriptPubKey":{"address":%q}}]}]}`,
				hash, blockTimeUnix, parent, bareHash(0xc0), bech32Address,
				bareHash(0xc1), bareHash(0xd0), p2shAddress),
			want: ErrPrevoutUnavailable.Error(),
		},
		{
			name: "sub-satoshi value",
			block: fmt.Sprintf(`{"hash":%q,"height":800000,"time":%d,"previousblockhash":%q,
				"tx":[{"txid":%q,"vin":[{"coinbase":"03"}],
					   "vout":[{"value":0.000000001,"n":0,"scriptPubKey":{"address":%q}}]}]}`,
				hash, blockTimeUnix, parent, bareHash(0xc0), bech32Address),
			want: "not a whole number of satoshis",
		},
		{
			name: "output index disagrees with its position",
			block: fmt.Sprintf(`{"hash":%q,"height":800000,"time":%d,"previousblockhash":%q,
				"tx":[{"txid":%q,"vin":[{"coinbase":"03"}],
					   "vout":[{"value":6.25,"n":7,"scriptPubKey":{"address":%q}}]}]}`,
				hash, blockTimeUnix, parent, bareHash(0xc0), bech32Address),
			want: "reports index",
		},
		{
			name: "first transaction is not a coinbase",
			block: fmt.Sprintf(`{"hash":%q,"height":800000,"time":%d,"previousblockhash":%q,
				"tx":[{"txid":%q,"vin":[{"txid":%q,"vout":0,"prevout":{"value":1.0,
					   "scriptPubKey":{"address":%q}}}],
					   "vout":[{"value":0.9,"n":0,"scriptPubKey":{"address":%q}}]}]}`,
				hash, blockTimeUnix, parent, bareHash(0xc1), bareHash(0xd0),
				p2pkhAddress, p2shAddress),
			want: "coinbase=false at that position",
		},
		{
			name: "node answered with another block",
			block: fmt.Sprintf(`{"hash":%q,"height":800001,"time":%d,"previousblockhash":%q,
				"tx":[{"txid":%q,"vin":[{"coinbase":"03"}],
					   "vout":[{"value":6.25,"n":0,"scriptPubKey":{"address":%q}}]}]}`,
				hash, blockTimeUnix, parent, bareHash(0xc0), bech32Address),
			want: "returned block 800001 for position 800000",
		},
		{
			name: "no parent hash",
			block: fmt.Sprintf(`{"hash":%q,"height":800000,"time":%d,
				"tx":[{"txid":%q,"vin":[{"coinbase":"03"}],
					   "vout":[{"value":6.25,"n":0,"scriptPubKey":{"address":%q}}]}]}`,
				hash, blockTimeUnix, bareHash(0xc0), bech32Address),
			want: "block parent hash is empty",
		},
		{
			name: "no transactions",
			block: fmt.Sprintf(`{"hash":%q,"height":800000,"time":%d,"previousblockhash":%q,"tx":[]}`,
				hash, blockTimeUnix, parent),
			want: "returned no transactions",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			rpc := testRPC()
			rpc.blocks[hash] = test.block
			_, err := scantest.Collect(context.Background(), newTestSource(t, rpc), 800_000)
			if err == nil {
				t.Fatal("source committed a block it could not fully resolve")
			}
			if !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v, want it to mention %q", err, test.want)
			}
		})
	}
}

// A block is asked for by its hash: a node or a proxy that answers another is refused before any transaction is read.
func TestSourceRefusesABlockOtherThanTheOneAskedFor(t *testing.T) {
	asked, other, parent := bareHash(0xa1), bareHash(0xa2), bareHash(0xa0)
	rpc := testRPC()
	rpc.headers[asked], rpc.blocks[asked] = headerJSON(800_000, other, parent), blockJSON(800_000, other, parent)
	source := newTestSource(t, rpc)
	_, headerErr := source.Header(context.Background(), 800_000)
	read := 0
	_, blockErr := source.Block(context.Background(), 800_000, func(Observation) error { read++; return nil })
	for name, err := range map[string]error{"header": headerErr, "block": blockErr} {
		if err == nil || !strings.Contains(err.Error(), "answered block "+other+", not the block it named at position 800000") {
			t.Errorf("another block's %s = %v, want it refused by its hash", name, err)
		}
	}
	if read != 0 {
		t.Errorf("%d transactions of another block were read", read)
	}
}

func TestSourceReportsMissingPrevoutsAsAnOperationalFault(t *testing.T) {
	hash, parent := bareHash(0xa1), bareHash(0xa0)
	rpc := testRPC()
	rpc.blocks[hash] = fmt.Sprintf(`{"hash":%q,"height":800000,"time":%d,"previousblockhash":%q,
		"tx":[{"txid":%q,"vin":[{"coinbase":"03"}],
			   "vout":[{"value":6.25,"n":0,"scriptPubKey":{"address":%q}}]},
			  {"txid":%q,"vin":[{"txid":%q,"vout":0}],
			   "vout":[{"value":1.0,"n":0,"scriptPubKey":{"address":%q}}]}]}`,
		hash, blockTimeUnix, parent, bareHash(0xc0), bech32Address,
		bareHash(0xc1), bareHash(0xd0), p2shAddress)

	_, err := scantest.Collect(context.Background(), newTestSource(t, rpc), 800_000)
	if !errors.Is(err, ErrPrevoutUnavailable) {
		t.Fatalf("error = %v, want ErrPrevoutUnavailable", err)
	}
}
