package bitcoin

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"math/big"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/bitcoin/bitcointest"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/pkg/httpclient"

	btcaddress "github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	btchash "github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/google/uuid"
)

// Signet's rules under regtest's limit, so a test mines a block in a few hashes.
func easyNetwork() *chaincfg.Params {
	params := chaincfg.SigNetParams
	params.PowLimit, params.PowLimitBits = chaincfg.RegressionNetParams.PowLimit, chaincfg.RegressionNetParams.PowLimitBits
	return &params
}

const (
	easyBits     = 0x207fffff
	provenHeight = 300_001

	signetBech32  = "tb1q4fyu7d5zfukrkse9ws79pq6rstvfzr32ca4t6p"
	signetTaproot = "tb1pkv5df5chxj5ntzs6c2v9mzfzeqcql2e7rtys245q27urrx6th9vqdxjsfs"
	signetP2SH    = "2NAgPNZe3FaB1HFKjPsPwDqeeUNZNxFU7RR"
	signetP2PKH   = "mrtqBgZxsCKR6iq1XATsMG9B7zy8p4imXV"
)

type prevout struct {
	value   int64
	address string
}

type testBlock struct {
	height   uint64
	header   wire.BlockHeader
	txs      []*wire.MsgTx
	prevouts map[wire.OutPoint]prevout
}

func payTo(t *testing.T, address string, value int64) *wire.TxOut {
	t.Helper()
	decoded, err := btcaddress.DecodeAddress(address, &chaincfg.SigNetParams)
	if err != nil {
		t.Fatal(err)
	}
	script, err := txscript.PayToAddrScript(decoded)
	if err != nil {
		t.Fatal(err)
	}
	return wire.NewTxOut(value, script)
}

func coinbaseTx(height uint64, outputs ...*wire.TxOut) *wire.MsgTx {
	tx := wire.NewMsgTx(2)
	tx.AddTxIn(&wire.TxIn{
		PreviousOutPoint: wire.OutPoint{Index: math.MaxUint32},
		SignatureScript:  []byte{0x03, byte(height), byte(height >> 8), byte(height >> 16)},
		Sequence:         math.MaxUint32,
	})
	for _, output := range outputs {
		tx.AddTxOut(output)
	}
	return tx
}

// A key-path spend: one 64-byte signature as its witness.
func spendTx(spent []wire.OutPoint, outputs ...*wire.TxOut) *wire.MsgTx {
	tx := wire.NewMsgTx(2)
	for _, outpoint := range spent {
		tx.AddTxIn(wire.NewTxIn(&outpoint, nil, [][]byte{bytes.Repeat([]byte{0x5a}, 64)}))
	}
	for _, output := range outputs {
		tx.AddTxOut(output)
	}
	return tx
}

func outpoint(seed byte, index uint32) wire.OutPoint {
	var hash btchash.Hash
	hash[0], hash[31] = seed, 0x11
	return wire.OutPoint{Hash: hash, Index: index}
}

// Built here, apart from the code under test: the tree as the network builds it, and a target from bits >= 3.
func testMerkleRoot(ids []btchash.Hash) btchash.Hash {
	for len(ids) > 1 {
		if len(ids)%2 == 1 {
			ids = append(ids, ids[len(ids)-1])
		}
		next := make([]btchash.Hash, 0, len(ids)/2)
		for index := 0; index < len(ids); index += 2 {
			next = append(next, btchash.DoubleHashH(append(ids[index][:], ids[index+1][:]...)))
		}
		ids = next
	}
	return ids[0]
}

func meets(hash btchash.Hash, bits uint32) bool {
	target := new(big.Int).Lsh(big.NewInt(int64(bits&0xffffff)), 8*(uint(bits>>24)-3))
	reversed := make([]byte, len(hash))
	for index := range hash {
		reversed[len(hash)-1-index] = hash[index]
	}
	return new(big.Int).SetBytes(reversed).Cmp(target) <= 0
}

func mineHeader(header *wire.BlockHeader) {
	for header.Nonce = 0; !meets(header.BlockHash(), header.Bits); header.Nonce++ {
	}
}

func newTestBlock(height uint64, parent btchash.Hash, bits uint32, txs ...*wire.MsgTx) *testBlock {
	block := &testBlock{height: height, txs: txs, prevouts: map[wire.OutPoint]prevout{}, header: wire.BlockHeader{
		Version: 0x20000000, PrevBlock: parent, Timestamp: time.Unix(1_700_000_000+int64(height)*600, 0), Bits: bits,
	}}
	block.mine()
	return block
}

func (b *testBlock) mine() {
	ids := make([]btchash.Hash, 0, len(b.txs))
	for _, tx := range b.txs {
		ids = append(ids, tx.TxHash())
	}
	b.header.MerkleRoot = testMerkleRoot(ids)
	mineHeader(&b.header)
}

func (b *testBlock) hash() string { return b.header.BlockHash().String() }

func btcValue(sat int64) string { return fmt.Sprintf("%d.%08d", sat/100_000_000, sat%100_000_000) }

func renderedAddress(script []byte) string {
	_, addresses, _, _ := txscript.ExtractPkScriptAddrs(script, &chaincfg.SigNetParams)
	if len(addresses) != 1 {
		return ""
	}
	return addresses[0].EncodeAddress()
}

func headerFields(height uint64, header wire.BlockHeader) string {
	parent := ""
	if header.PrevBlock != (btchash.Hash{}) {
		parent = fmt.Sprintf(`"previousblockhash":%q,`, header.PrevBlock)
	}
	return fmt.Sprintf(`"hash":%q,"confirmations":1,"height":%d,"version":%d,"versionHex":"%08x","merkleroot":%q,`+
		`"time":%d,"mediantime":%d,"nonce":%d,"bits":"%08x","difficulty":1,"chainwork":"00",%s`+
		`"strippedsize":1,"size":1,"weight":4`, header.BlockHash(), height, header.Version, header.Version,
		header.MerkleRoot, header.Timestamp.Unix(), header.Timestamp.Unix()-600, header.Nonce, header.Bits, parent)
}

// getblock at verbosity 1: the header and txids.
func (b *testBlock) headerAnswer() string {
	ids := make([]string, 0, len(b.txs))
	for _, tx := range b.txs {
		ids = append(ids, fmt.Sprintf("%q", tx.TxHash()))
	}
	return "{" + headerFields(b.height, b.header) + `,"tx":[` + strings.Join(ids, ",") + "]}"
}

func (b *testBlock) transactionAnswer(tx *wire.MsgTx) string {
	var raw bytes.Buffer
	if err := tx.Serialize(&raw); err != nil {
		panic(err)
	}
	var vin, vout []string
	for _, input := range tx.TxIn {
		if input.PreviousOutPoint.Index == math.MaxUint32 {
			vin = append(vin, fmt.Sprintf(`{"coinbase":"%x","sequence":%d}`, input.SignatureScript, input.Sequence))
			continue
		}
		spent := b.prevouts[input.PreviousOutPoint]
		vin = append(vin, fmt.Sprintf(`{"txid":%q,"vout":%d,"txinwitness":["%x"],"prevout":{"generated":false,`+
			`"height":1,"value":%s,"scriptPubKey":{"address":%q,"type":"witness_v1_taproot"}},"sequence":%d}`,
			input.PreviousOutPoint.Hash, input.PreviousOutPoint.Index, input.Witness[0], btcValue(spent.value),
			spent.address, input.Sequence))
	}
	for index, output := range tx.TxOut {
		vout = append(vout, fmt.Sprintf(`{"value":%s,"n":%d,"scriptPubKey":{"hex":"%x","address":%q}}`,
			btcValue(output.Value), index, output.PkScript, renderedAddress(output.PkScript)))
	}
	return fmt.Sprintf(`{"txid":%q,"hash":%q,"version":2,"vin":[%s],"vout":[%s],"hex":%q}`, tx.TxHash(),
		tx.WitnessHash(), strings.Join(vin, ","), strings.Join(vout, ","), hex.EncodeToString(raw.Bytes()))
}

// getblock at verbosity 3, in Core's field order: the header, then the transactions with their prevouts.
func (b *testBlock) blockAnswer() string {
	txs := make([]string, 0, len(b.txs))
	for _, tx := range b.txs {
		txs = append(txs, b.transactionAnswer(tx))
	}
	return "{" + headerFields(b.height, b.header) + `,"tx":[` + strings.Join(txs, ",") + "]}"
}

type provenNode struct {
	hashes  map[uint64]string
	blocks  map[string]string
	headers map[string]string
	// Verbosity 1 reads, which is how a parent's header is fetched.
	headerReads int
}

func newProvenNode(blocks ...*testBlock) *provenNode {
	node := &provenNode{hashes: map[uint64]string{}, blocks: map[string]string{}, headers: map[string]string{}}
	for _, block := range blocks {
		node.add(block)
	}
	return node
}

func (n *provenNode) add(block *testBlock) {
	n.hashes[block.height] = block.hash()
	n.blocks[block.hash()] = block.blockAnswer()
	n.headers[block.hash()] = block.headerAnswer()
}

func (n *provenNode) BlockCount(context.Context) (uint64, error) { return provenHeight, nil }

func (n *provenNode) BlockHash(_ context.Context, position uint64) (string, error) {
	if hash, ok := n.hashes[position]; ok {
		return hash, nil
	}
	return "", fmt.Errorf("block height %d out of range", position)
}

func (n *provenNode) Block(_ context.Context, hash string, verbosity int) (json.RawMessage, error) {
	answers := n.blocks
	if verbosity == headerVerbosity {
		n.headerReads++
		answers = n.headers
	}
	if answer, ok := answers[hash]; ok {
		return json.RawMessage(answer), nil
	}
	return nil, fmt.Errorf("block not found: %s", hash)
}

func (n *provenNode) StreamBlock(ctx context.Context, hash string, read func(*httpclient.JSONStream) error) error {
	raw, err := n.Block(ctx, hash, blockVerbosity)
	return bitcointest.Stream(raw, err, read)
}

func provenSource(t *testing.T, node RPC, params *chaincfg.Params) *RPCSource {
	t.Helper()
	source, err := NewRPCSource(node, RPCSourceConfig{Params: params})
	if err != nil {
		t.Fatal(err)
	}
	return source
}

func readBlock(source *RPCSource, position uint64) ([]Observation, error) {
	var read []Observation
	_, err := source.Block(context.Background(), position, func(observation Observation) error {
		read = append(read, observation)
		return nil
	})
	return read, err
}

// A parent at provenHeight-1, and the block of a coinbase and two spends at provenHeight.
func provenChain(t *testing.T) (*testBlock, *testBlock) {
	t.Helper()
	parent := newTestBlock(provenHeight-1, btchash.Hash{0x07}, easyBits, coinbaseTx(provenHeight-1, payTo(t, signetP2SH, 1)))
	first, second := outpoint(0xa1, 0), outpoint(0xa2, 3)
	block := newTestBlock(provenHeight, parent.header.BlockHash(), easyBits,
		coinbaseTx(provenHeight, payTo(t, signetBech32, 312_500_000)),
		spendTx([]wire.OutPoint{first}, payTo(t, signetTaproot, 70_000), payTo(t, signetP2PKH, 29_000)),
		spendTx([]wire.OutPoint{second}, payTo(t, signetP2SH, 5_000)))
	block.prevouts[first] = prevout{value: 100_000, address: signetBech32}
	block.prevouts[second] = prevout{value: 6_000, address: signetTaproot}
	return parent, block
}

func requireUnproven(t *testing.T, err error, want string) {
	t.Helper()
	var named *scan.ReadFailure
	if !errors.As(err, &named) || named.Reason != NodeBlockUnproven || !strings.Contains(err.Error(), want) ||
		!strings.Contains(err.Error(), "BITCOIN_NODE_URL") {
		t.Fatalf("read = %v, want the named %s refusal saying %q and naming BITCOIN_NODE_URL", err,
			NodeBlockUnproven, want)
	}
}

func TestAProvenBlockIsReadFromItsOwnBytes(t *testing.T) {
	parent, block := provenChain(t)
	node := newProvenNode(parent, block)
	// The rendering lies about the first spend's outputs; the bytes are what the network holds.
	spend := block.transactionAnswer(block.txs[1])
	lie := strings.Replace(spend, `"value":0.00070000`, `"value":50.00000000`, 1)
	lie = strings.Replace(lie, renderedAddress(block.txs[1].TxOut[0].PkScript), signetBech32, 1)
	node.blocks[block.hash()] = strings.Replace(block.blockAnswer(), spend, lie, 1)

	read, err := readBlock(provenSource(t, node, easyNetwork()), provenHeight)
	if err != nil {
		t.Fatalf("a proven block was refused: %v", err)
	}
	if len(read) != 3 || read[0].TxID != block.txs[0].TxHash().String() || !read[0].IsCoinbase {
		t.Fatalf("read %d transactions: %+v", len(read), read)
	}
	want := []Output{{Index: 0, Address: signetTaproot, ValueSat: 70_000}, {Index: 1, Address: signetP2PKH, ValueSat: 29_000}}
	if fmt.Sprint(read[1].Outputs) != fmt.Sprint(want) {
		t.Fatalf("outputs = %+v, want the bytes' %+v", read[1].Outputs, want)
	}
	if read[1].Inputs[0].ValueSat != 100_000 || read[2].Inputs[0].PrevVout != 3 {
		t.Fatalf("inputs = %+v / %+v", read[1].Inputs, read[2].Inputs)
	}
	if node.headerReads != 1 {
		t.Fatalf("the parent's header was read %d times, want once", node.headerReads)
	}
	// The next block's parent is the block just proven: not read again.
	next := newTestBlock(provenHeight+1, block.header.BlockHash(), easyBits,
		coinbaseTx(provenHeight+1, payTo(t, signetBech32, 312_500_000)))
	node.add(next)
	source := provenSource(t, node, easyNetwork())
	node.headerReads = 0
	if _, err := readBlock(source, provenHeight); err != nil {
		t.Fatal(err)
	}
	if _, err := readBlock(source, provenHeight+1); err != nil || node.headerReads != 1 {
		t.Fatalf("next block = %v after %d header reads, want 1", err, node.headerReads)
	}
}

func TestABlockThatDoesNotProveItselfIsRefusedByName(t *testing.T) {
	for _, test := range []struct {
		name string
		edit func(*testing.T, *testBlock, *provenNode)
		want string
	}{
		{
			name: "its header does not hash to its hash",
			edit: func(t *testing.T, block *testBlock, node *provenNode) {
				node.blocks[block.hash()] = strings.Replace(block.blockAnswer(),
					fmt.Sprintf(`"nonce":%d`, block.header.Nonce), fmt.Sprintf(`"nonce":%d`, block.header.Nonce+1), 1)
			},
			want: "its header hashes to",
		},
		{
			name: "its hash is above its target",
			edit: func(t *testing.T, block *testBlock, node *provenNode) {
				block.header.Bits = 0x1d00ffff
				node.add(block)
				node.hashes[provenHeight] = block.hash()
			},
			want: "its hash is above the target its bits 1d00ffff name",
		},
		{
			name: "its bits name a target above the network's limit",
			edit: func(t *testing.T, block *testBlock, node *provenNode) {
				block.header.Bits = 0x21008000
				mineHeader(&block.header)
				node.add(block)
			},
			want: "its bits 21008000 name no target the network allows",
		},
		{
			name: "a transaction's bytes do not hash to its txid",
			edit: func(t *testing.T, block *testBlock, node *provenNode) {
				spend := block.transactionAnswer(block.txs[1])
				var other bytes.Buffer
				altered := block.txs[1].Copy()
				altered.TxOut[0].Value++
				_ = altered.Serialize(&other)
				node.blocks[block.hash()] = strings.Replace(block.blockAnswer(), spend, strings.Replace(spend,
					hex.EncodeToString(serialized(block.txs[1])), hex.EncodeToString(other.Bytes()), 1), 1)
			},
			want: "transaction 1: its bytes hash to",
		},
		{
			name: "its transactions do not hash to its merkle root",
			edit: func(t *testing.T, block *testBlock, node *provenNode) {
				node.blocks[block.hash()] = strings.Replace(block.blockAnswer(),
					","+block.transactionAnswer(block.txs[2]), "", 1)
			},
			want: "not to its header's",
		},
		{
			name: "it lists its last transaction twice",
			edit: func(t *testing.T, block *testBlock, node *provenNode) {
				last := block.transactionAnswer(block.txs[2])
				node.blocks[block.hash()] = strings.Replace(block.blockAnswer(), last, last+","+last, 1)
			},
			want: "lists a transaction twice",
		},
		{
			name: "an input's listed outpoint is not the one its bytes spend",
			edit: func(t *testing.T, block *testBlock, node *provenNode) {
				node.blocks[block.hash()] = strings.Replace(block.blockAnswer(),
					fmt.Sprintf(`"txid":%q,"vout":0`, outpoint(0xa1, 0).Hash), fmt.Sprintf(`"txid":%q,"vout":0`,
						outpoint(0xa9, 0).Hash), 1)
			},
			want: "input 0 spends",
		},
		{
			name: "the node answers another block than the one it named",
			edit: func(t *testing.T, block *testBlock, node *provenNode) {
				other := newTestBlock(provenHeight, block.header.PrevBlock, easyBits,
					coinbaseTx(provenHeight, payTo(t, signetTaproot, 1)))
				node.blocks[block.hash()] = other.blockAnswer()
			},
			want: "answered for another block",
		},
		{
			name: "its parent's header does not hash to the parent's hash",
			edit: func(t *testing.T, block *testBlock, node *provenNode) {
				parent := block.header.PrevBlock.String()
				node.headers[parent] = strings.Replace(node.headers[parent], `"version":`, `"version":1`, 1)
			},
			want: "its parent's header does not prove itself",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			parent, block := provenChain(t)
			node := newProvenNode(parent, block)
			test.edit(t, block, node)
			_, err := readBlock(provenSource(t, node, easyNetwork()), provenHeight)
			requireUnproven(t, err, test.want)
		})
	}
}

func serialized(tx *wire.MsgTx) []byte {
	var raw bytes.Buffer
	_ = tx.Serialize(&raw)
	return raw.Bytes()
}

// btcd sizes each slice by its count before reading what it counts: these 9, 51 and 63 bytes claiming 818,400 inputs,
// 3,000,000 outputs and 4,000,000 witness items allocated 85, 114 and 91 MiB, once per block read and prefetch.
func TestATransactionsCountsAreHeldToItsBytesBeforeTheyAreRead(t *testing.T) {
	if !countsFit(serialized(chaincfg.MainNetParams.GenesisBlock.Transactions[0])) {
		t.Fatal("the genesis coinbase's counts do not fit its bytes")
	}
	spent := strings.Repeat("00", 36) + "00" + "ffffffff"
	for name, raw := range map[string]string{
		"inputs":  "02000000" + "fee07c0c00",
		"outputs": "02000000" + "01" + spent + "fec0c62d00",
		"witness": "02000000" + "0001" + "01" + spent + "01" + strings.Repeat("00", 8) + "00" + "fe00093d00",
	} {
		t.Run(name, func(t *testing.T) {
			parent, block := provenChain(t)
			node := newProvenNode(parent, block)
			node.blocks[block.hash()] = strings.Replace(block.blockAnswer(),
				hex.EncodeToString(serialized(block.txs[1])), raw, 1)
			var before, after runtime.MemStats
			runtime.GC()
			runtime.ReadMemStats(&before)
			_, err := readBlock(provenSource(t, node, easyNetwork()), provenHeight)
			runtime.ReadMemStats(&after)
			requireUnproven(t, err, "transaction 1: its bytes are not one transaction")
			if grew := (after.TotalAlloc - before.TotalAlloc) >> 20; grew > 16 {
				t.Fatalf("%d bytes of transaction allocated %d MiB", len(raw)/2, grew)
			}
		})
	}
}

// Signet and mainnet keep their bits through a retarget period, and lower the work at most fourfold at a retarget.
func TestABlocksWorkIsHeldToItsParents(t *testing.T) {
	const retarget = 2016 * 149
	for _, test := range []struct {
		name               string
		height             uint64
		parentBits, bits   uint32
		refused            string
		testnetRulesPasses bool
	}{
		{name: "the same bits inside a period", height: retarget + 5, parentBits: 0x201fffff, bits: 0x201fffff},
		{name: "easier bits inside a period", height: retarget + 5, parentBits: 0x201fffff, bits: 0x207fffff,
			refused: "differ from its parent's 201fffff inside a retarget period", testnetRulesPasses: true},
		{name: "harder bits inside a period", height: retarget + 5, parentBits: 0x207fffff, bits: 0x201fffff,
			refused: "differ from its parent's", testnetRulesPasses: true},
		{name: "fourfold easier at a retarget", height: retarget, parentBits: 0x201fffff, bits: 0x207ffffc},
		{name: "eightfold easier at a retarget", height: retarget, parentBits: 0x200fffff, bits: 0x207fffff,
			refused: "ask less than a 4th of its parent's 200fffff work", testnetRulesPasses: true},
		{name: "harder at a retarget", height: retarget, parentBits: 0x207fffff, bits: 0x200fffff},
	} {
		t.Run(test.name, func(t *testing.T) {
			parent := newTestBlock(test.height-1, btchash.Hash{0x07}, test.parentBits,
				coinbaseTx(test.height-1, payTo(t, signetP2SH, 1)))
			block := newTestBlock(test.height, parent.header.BlockHash(), test.bits,
				coinbaseTx(test.height, payTo(t, signetBech32, 1)))
			_, err := readBlock(provenSource(t, newProvenNode(parent, block), easyNetwork()), test.height)
			if test.refused == "" && err != nil {
				t.Fatalf("refused: %v", err)
			}
			if test.refused != "" {
				requireUnproven(t, err, test.refused)
			}
			testnet := easyNetwork()
			testnet.ReduceMinDifficulty = true
			if _, err := readBlock(provenSource(t, newProvenNode(parent, block), testnet), test.height); (err == nil) !=
				(test.refused == "" || test.testnetRulesPasses) {
				t.Fatalf("under testnet rules = %v", err)
			}
		})
	}
}

// Round 29 hostile-node review's reproduction: one answer naming the hash ff..ff and an invented coinbase that pays
// 50 BTC to a deposit address was read and decoded into that credit.
func TestAnInventedBlockIsNeverReadAsAPayment(t *testing.T) {
	const depositAddress = "bc1qar0srrr7xfkvy5l643lydnw9re59gtzzwf5mdq"
	invented := strings.Repeat("ff", 32)
	answer := `{"hash":"` + invented + `","height":7,"time":1700000000,` +
		`"previousblockhash":"` + strings.Repeat("ee", 32) + `","merkleroot":"` + strings.Repeat("00", 32) + `",` +
		`"tx":[{"txid":"` + strings.Repeat("ab", 32) + `","vin":[{"coinbase":"00","sequence":4294967295}],` +
		`"vout":[{"value":50,"n":0,"scriptPubKey":{"address":"` + depositAddress + `"}}]}]}`
	for _, version := range []string{"", `"version":536870912,"bits":"1d00ffff","nonce":7,`} {
		decoder, err := NewDecoder(Asset{ChainAssetID: uuid.New()})
		if err != nil {
			t.Fatal(err)
		}
		node := &inventedNode{hash: invented, answer: strings.Replace(answer, `"time"`, version+`"time"`, 1)}
		var credited []string
		_, readErr := provenSource(t, node, &chaincfg.MainNetParams).Block(context.Background(), 7,
			func(observation Observation) error {
				decoded, err := decoder.Decode(observation)
				if err != nil {
					return err
				}
				for _, effect := range decoded.Events[0].Effects {
					credited = append(credited, effect.Address+" "+effect.RawAmount)
				}
				return nil
			})
		if len(credited) > 0 {
			t.Fatalf("an invented block was decoded into %v", credited)
		}
		requireUnproven(t, readErr, "does not prove itself")
	}
}

type inventedNode struct{ hash, answer string }

func (n *inventedNode) BlockCount(context.Context) (uint64, error)        { return 7, nil }
func (n *inventedNode) BlockHash(context.Context, uint64) (string, error) { return n.hash, nil }
func (n *inventedNode) Block(context.Context, string, int) (json.RawMessage, error) {
	return json.RawMessage(n.answer), nil
}
func (n *inventedNode) StreamBlock(ctx context.Context, hash string, read func(*httpclient.JSONStream) error) error {
	return bitcointest.Stream(json.RawMessage(n.answer), nil, read)
}

func TestTheSourceRefusesToComposeWithoutTheNetworksRules(t *testing.T) {
	if _, err := NewRPCSource(&inventedNode{}, RPCSourceConfig{}); err == nil ||
		!strings.Contains(err.Error(), "requires the network's parameters") {
		t.Fatalf("a source with no network = %v, want a refusal", err)
	}
}

var setsWithoutProof = regexp.MustCompile(`TestBlocksWithoutProof\s*(:|=[^=])`)

// Only tests invent blocks: no production code reads one unproven.
func TestNoProductionCodeReadsBlocksWithoutProof(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		body, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, line := range strings.Split(string(body), "\n") {
			if setsWithoutProof.MatchString(line) && !strings.Contains(line, "network.TestBlocksWithoutProof") {
				t.Errorf("%s reads blocks without proof: %s", path, strings.TrimSpace(line))
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// The tree's known answers: one transaction is its own root; two hash as a pair; an odd one out pairs with itself.
func TestTheMerkleRootIsTheNetworks(t *testing.T) {
	a, b, c := btchash.HashH([]byte("a")), btchash.HashH([]byte("b")), btchash.HashH([]byte("c"))
	pair := func(x, y btchash.Hash) btchash.Hash { return btchash.DoubleHashH(append(x[:], y[:]...)) }
	for _, test := range []struct {
		ids     []btchash.Hash
		root    btchash.Hash
		mutated bool
	}{
		{ids: []btchash.Hash{a}, root: a},
		{ids: []btchash.Hash{a, b}, root: pair(a, b)},
		{ids: []btchash.Hash{a, b, c}, root: pair(pair(a, b), pair(c, c))},
		{ids: []btchash.Hash{a, b, c, c}, root: pair(pair(a, b), pair(c, c)), mutated: true},
		{ids: []btchash.Hash{a, a}, root: pair(a, a), mutated: true},
	} {
		root, mutated := merkleRoot(test.ids)
		if root != test.root || mutated != test.mutated {
			t.Fatalf("merkleRoot(%d ids) = %s, %t; want %s, %t", len(test.ids), root, mutated, test.root, test.mutated)
		}
	}
	// The mainnet genesis block: its only transaction's id is its root.
	genesis := chaincfg.MainNetParams.GenesisBlock
	if root, _ := merkleRoot([]btchash.Hash{genesis.Transactions[0].TxHash()}); root != genesis.Header.MerkleRoot {
		t.Fatalf("genesis root = %s", root)
	}
	if target := compactTarget(genesis.Header.Bits); target.Cmp(chaincfg.MainNetParams.PowLimit) > 0 ||
		hashNumber(genesis.BlockHash()).Cmp(target) > 0 {
		t.Fatalf("genesis does not meet its own target %x", target)
	}
}
