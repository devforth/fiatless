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

	"github.com/google/uuid"
)

const blockTimeUnix = 1_690_000_000

type fakeBitcoinRPC struct {
	count   uint64
	hashes  map[uint64]string
	headers map[string]string
	blocks  map[string]string
	err     error

	// verbosities records what was actually asked of the node, so a test can
	// prove the block path used 3 rather than silently falling back to 2.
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

// headerJSON is a getblock verbosity-1 response: tx is a list of txids, which is
// exactly what the header path must tolerate without decoding transactions.
func headerJSON(height uint64, hash, parent string) string {
	return fmt.Sprintf(`{
		"hash": %q, "confirmations": 12, "height": %d, "version": 536870912,
		"time": %d, "mediantime": %d, "nonce": 1, "bits": "17053894",
		"previousblockhash": %q, "nextblockhash": %q,
		"tx": [%q, %q]
	}`, hash, height, blockTimeUnix, blockTimeUnix-600, parent,
		bareHash(0xf0), bareHash(0xc0), bareHash(0xc1))
}

// blockJSON is a getblock verbosity-3 response: a coinbase plus one 2-in-2-out
// spend. The values are written the way Core writes them — BTC as a JSON decimal.
//
// 8.14115487 and 4.81188671 are not decorative. Each is a BTC amount whose
// float64 nearest neighbour multiplied by 1e8 truncates one satoshi LOW, which
// is exactly what the obvious `value * 1e8` implementation does. With these
// numbers the exactness test fails against a float path instead of passing by
// luck, as it did with round amounts.
const (
	inputOneSat  = 814_115_487 // 8.14115487 BTC; float64 gives 814115486
	inputTwoSat  = 12_345      // 0.00012345 BTC
	outputOneSat = 481_188_671 // 4.81188671 BTC; float64 gives 481188670
	outputTwoSat = 332_934_161 // 3.32934161 BTC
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

// TestSourceConvertsBTCDecimalsToExactSatoshis is the reason this Source does
// not reuse the existing client. 0.00012345 BTC has no exact binary
// representation, so `value * 1e8` on a float64 lands off by a satoshi — and a
// satoshi lost here is a fee overstated and a balance short, forever.
func TestSourceConvertsBTCDecimalsToExactSatoshis(t *testing.T) {
	rpc := testRPC()
	envelope, err := newTestSource(t, rpc).Block(context.Background(), 800_000)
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
	// Addresses arrive verbatim: case-significant encodings must not be folded.
	if spend.Inputs[0].Address != p2pkhAddress || spend.Outputs[0].Address != p2shAddress {
		t.Fatalf("addresses = %q / %q", spend.Inputs[0].Address, spend.Outputs[0].Address)
	}

	// The Source and the Decoder are the two halves of one adapter; their
	// agreement is the whole contract.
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

// TestSourceNormalizesEveryHashIdentically proves the header path and the block
// path spell one block the same way. A bare header hash beside a 0x transaction
// hash is two identities for one block, and reorg detection then fires on every
// block forever.
func TestSourceNormalizesEveryHashIdentically(t *testing.T) {
	source := newTestSource(t, testRPC())
	header, err := source.Header(context.Background(), 800_000)
	if err != nil {
		t.Fatalf("read Bitcoin header: %v", err)
	}
	envelope, err := source.Block(context.Background(), 800_000)
	if err != nil {
		t.Fatalf("read Bitcoin block: %v", err)
	}
	if !reflect.DeepEqual(header, envelope.Header()) {
		t.Fatalf("header %#v does not match the envelope's %#v", header, envelope.Header())
	}
	if header.Hash != "0x"+bareHash(0xa1) || header.ParentHash != "0x"+bareHash(0xa0) {
		t.Fatalf("header hashes = %s / %s", header.Hash, header.ParentHash)
	}
	if !header.BlockTime.Equal(time.Unix(blockTimeUnix, 0).UTC()) {
		t.Fatalf("block time = %s", header.BlockTime)
	}
	if envelope.Observations[0].TxID != "0x"+bareHash(0xc0) {
		t.Fatalf("transaction id = %s", envelope.Observations[0].TxID)
	}
}

// TestSourceReportsObservedHeadOnly pins the deliberate absence of safe and
// finalized: Bitcoin offers confirmation depth and nothing else, and claiming a
// tag it does not have would let bootstrap anchor to a forkable block.
func TestSourceReportsObservedHeadOnly(t *testing.T) {
	heads, err := newTestSource(t, testRPC()).Heads(context.Background())
	if err != nil {
		t.Fatalf("read Bitcoin heads: %v", err)
	}
	if heads.Observed.Position != 800_000 || heads.Observed.Hash != "0x"+bareHash(0xa1) {
		t.Fatalf("observed head = %#v", heads.Observed)
	}
	if heads.Safe != nil || heads.Finalized != nil {
		t.Fatalf("Bitcoin reported a finality tag it does not have: %#v", heads)
	}
	if heads.ObservedAt.IsZero() {
		t.Fatal("heads carry no observation time")
	}
}

// TestSourceRefusesBlocksItCannotFullyResolve covers the ways a node can answer
// something that looks like a block but is not one this system may commit.
func TestSourceRefusesBlocksItCannotFullyResolve(t *testing.T) {
	hash, parent := bareHash(0xa1), bareHash(0xa0)
	for _, test := range []struct {
		name  string
		block string
		want  string
	}{
		{
			// A pre-25.0 or pruned node returns the verbosity-2 shape. Every input
			// would then be addressless and value-less, so the fee would be the
			// whole output total and every debit would vanish.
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
			// Marking a real transaction coinbase would suppress all of its input
			// effects and its fee, so the shape is checked rather than assumed.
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
			// Genesis, or a truncated header. "0x" is a hash no block equals, and
			// the scanner's ancestry walk requires a real parent.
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
			_, err := newTestSource(t, rpc).Block(context.Background(), 800_000)
			if err == nil {
				t.Fatal("source committed a block it could not fully resolve")
			}
			if !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v, want it to mention %q", err, test.want)
			}
		})
	}
}

// TestSourceReportsMissingPrevoutsAsAnOperationalFault proves the one failure
// with a single operational fix — run Core >= 25.0, unpruned — is separable
// from a malformed block, so an operator is told what to change.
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

	_, err := newTestSource(t, rpc).Block(context.Background(), 800_000)
	if !errors.Is(err, ErrPrevoutUnavailable) {
		t.Fatalf("error = %v, want ErrPrevoutUnavailable", err)
	}
}
