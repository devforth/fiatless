package bitcoin

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg/v2"
	btchash "github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

// Real 80-byte headers, as the network made them: mainnet's last block of retarget period 483 and the checkpoint that
// opens 484 (mempool.space, 2026-11-22), and signet 2014-2016 across its first retarget, with each one's coinbase.
const (
	mainnet975743 = "00e028212fffe9308c114b5ed969e8aaae7ed72ab8489f711e5401000000000000000000f16ec0b62e1969b335762dbbb90d8a35" +
		"0fe9253a2974995bdb6fdfe9c7469221bfeaf76aace501173324b966"
	mainnet975744 = "00800820d8d0cab226457cc80a9c4fdc0aa45c33090948b566d001000000000000000000bf9072bf5d103441e0e44e084403b61c" +
		"ebd2303fbfa75b681273e699076b00a47aebf76a7316021700d87f1c"
	signet2014 = "00000020970e0889b15ebf88473f5fcb4ce559f9120b44c7bb7976aea367963728020000f889e7b31b624011d0f31525132f577e67" +
		"45694f24a1546aa3b7feb6c1a6631c08df535fae77031efbf01a00"
	signet2015 = "00000020dec6741f7dc5df6661bcb2d3ec2fceb14bd0e6def3db80da904ed1eeb8000000d1f308132e6a72852c04b059e92928ea89" +
		"1ae6d513cd3e67436f908c804ec7be51df535fae77031e4d00f800"
	signet2016 = "000000204de7ca88f25ebdb6a499b2bf22d50fb41453e24a86454ce66a1a84a3c0000000eef4cadbdfb67370f88951a0ad863a87d0" +
		"0b50bfa68c099705657a7b79a966e6ece1535fa72f011e37fc8a00"
	signetCoinbase = "010000000001010000000000000000000000000000000000000000000000000000000000000000ffffffff0302%s07feffffff" +
		"0200f2052a01000000160014%s0000000000000000776a24aa21a9ede2f61c3f71d1defd3fa999dfa36953755c690689799962b48bebd83" +
		"6974e8cf94c4fecc7daa249004730440220%s01000120000000000000000000000000000000000000000000000000000000000000000000" +
		"000000"
)

var signetCoinbases = map[uint64][3]string{
	2014: {"de", "3ffdd97c4ef722a2602e776701492a043c6b7b90", "0e737ede529f1aa351c0562220f93922f9b667659d7d5f86b4a6ca41a3948457" +
		"0220154ae028fae1435a825ae52592ccedebe2045745e2cdb3544d1f200535449dcb"},
	2015: {"df", "b92a6456725b789e468820812f3b61a568a897c8", "772c3436fb20b8453e67bcb1a4231e83e25fa4fc24367f270c69c0c756988a31" +
		"0220273cd8a3e954ac3f3df3128bf2502d2132b53bd9cd6dc743f6a7f58830101385"},
	2016: {"e0", "c8f6ba81be60b15cf080b76c79025ec28f2b4f1f", "236e99f1fb9e646bf0c21df23ae4d2c4cb7cea08a8339ebb58b621b382b43949" +
		"02201b1e08a8f7c82b285067e4c7e9304465dd0fc7ccceb5529f67ea755892c2d590"},
}

func realHeader(t *testing.T, raw string) wire.BlockHeader {
	t.Helper()
	bytes80, err := hex.DecodeString(raw)
	if err != nil || len(bytes80) != 80 {
		t.Fatalf("not 80 bytes of header: %v", err)
	}
	var header wire.BlockHeader
	if err := header.Deserialize(bytes.NewReader(bytes80)); err != nil {
		t.Fatal(err)
	}
	return header
}

// A real signet block: its header and its one transaction, the coinbase.
func signetBlock(t *testing.T, height uint64, raw string) *testBlock {
	t.Helper()
	parts := signetCoinbases[height]
	coinbase, err := hex.DecodeString(fmt.Sprintf(signetCoinbase, parts[0], parts[1], parts[2]))
	if err != nil {
		t.Fatal(err)
	}
	var tx wire.MsgTx
	if err := tx.Deserialize(bytes.NewReader(coinbase)); err != nil {
		t.Fatal(err)
	}
	block := &testBlock{height: height, header: realHeader(t, raw), txs: []*wire.MsgTx{&tx}, prevouts: map[wire.OutPoint]prevout{}}
	if root := testMerkleRoot([]btchash.Hash{tx.TxHash()}); root != block.header.MerkleRoot {
		t.Fatalf("signet %d's coinbase is not its merkle root", height)
	}
	return block
}

// Mainnet's checkpoint and its real neighbour prove: the block before it, one retarget easier, and the checkpoint.
func TestRealMainnetHeadersAcrossARetargetMeetTheCheckpoint(t *testing.T) {
	before := &testBlock{height: checkpointHeight - 1, header: realHeader(t, mainnet975743)}
	checkpoint := &testBlock{height: checkpointHeight, header: realHeader(t, mainnet975744)}
	if checkpoint.hash() != checkpointHash || checkpoint.header.Bits != checkpointBits ||
		checkpoint.header.PrevBlock != before.header.BlockHash() {
		t.Fatalf("the checkpoint is not the real block %d after %s", checkpointHeight, before.hash())
	}
	source := provenSource(t, newProvenNode(before, checkpoint), &chaincfg.MainNetParams)
	for _, block := range []*testBlock{before, checkpoint} {
		if header, err := source.Header(context.Background(), block.height); err != nil || header.Hash != "0x"+block.hash() {
			t.Fatalf("mainnet's real block %d = %+v, %v; want it proven", block.height, header, err)
		}
	}
	if err := followsParent(&chaincfg.MainNetParams, checkpointHeight, checkpoint.header.Bits,
		before.header.Bits); err != nil {
		t.Fatalf("the real retarget at %d: %v", checkpointHeight, err)
	}
	// Another real block named at the checkpoint's height is not the checkpoint.
	impostor := newProvenNode(before)
	impostor.hashes[checkpointHeight] = before.hash()
	impostor.headers[before.hash()] = strings.Replace(before.headerAnswer(),
		fmt.Sprintf(`"height":%d`, checkpointHeight-1), fmt.Sprintf(`"height":%d`, checkpointHeight), 1)
	_, err := provenSource(t, impostor, &chaincfg.MainNetParams).Header(context.Background(), checkpointHeight)
	requireUnproven(t, err, "not mainnet's checkpoint block")
}

// Round 30 sec-node N-02: the anchor provisioning stores came from an unproven Header, and each block was held only to
// the parent the node served, so mainnet's own 2009 genesis claimed as the anchor and block 1 at a modern height read as
// a proven block. Both are now held to the checkpoint's work, and the anchor proves itself before it is kept.
func TestAnAnchorFromTheNodeCannotLetMainnetReadA2009BlockAtAModernHeight(t *testing.T) {
	const claimed = uint64(checkpointHeight + 1)
	params := &chaincfg.MainNetParams
	genesis := params.GenesisBlock
	raw, err := hex.DecodeString("01000000010000000000000000000000000000000000000000000000000000000000000000ffffffff" +
		"0704ffff001d0104ffffffff0100f2052a0100000043410496b538e853519c726a2c91e61ec11600ae1390813a627c66fb8be7947be63c" +
		"52da7589379515d4e0a604f8141781e62294721166bf621e73a82cbf2342c858eeac00000000")
	if err != nil {
		t.Fatal(err)
	}
	var coinbase wire.MsgTx
	if err := coinbase.Deserialize(bytes.NewReader(raw)); err != nil {
		t.Fatal(err)
	}
	block1 := wire.BlockHeader{Version: 1, PrevBlock: genesis.Header.BlockHash(), MerkleRoot: coinbase.TxHash(),
		Timestamp: time.Unix(1231469665, 0), Bits: 0x1d00ffff, Nonce: 2573394689}
	if got := block1.BlockHash().String(); got != "00000000839a8e6886ab5951d76f411475428afc90947ee320161bbf18eb6048" {
		t.Fatalf("not mainnet block 1: %s", got)
	}
	anchor := &testBlock{height: claimed - 1, header: genesis.Header, txs: []*wire.MsgTx{genesis.Transactions[0]},
		prevouts: map[wire.OutPoint]prevout{}}
	child := &testBlock{height: claimed, header: block1, txs: []*wire.MsgTx{&coinbase}, prevouts: map[wire.OutPoint]prevout{}}
	node := newProvenNode(child)
	node.hashes[anchor.height] = anchor.hash()
	node.headers[anchor.hash()] = anchor.headerAnswer()
	// What provisioning reads first: the genesis claimed at the anchor's height under an invented parent.
	invented := strings.Replace(anchor.headerAnswer(), `"hash":`,
		fmt.Sprintf(`"previousblockhash":%q,"hash":`, btchash.Hash{0x42}), 1)
	source := provenSource(t, anchoredNode{provenNode: node, anchor: anchor.hash(), answer: invented}, params)

	_, err = source.Header(context.Background(), anchor.height)
	requireUnproven(t, err, "its header hashes to")
	_, err = readBlock(source, claimed)
	requireUnproven(t, err, "ask less work than mainnet held near height")
}

// Header(position) answers the anchor with an invented parent once; everything else as provenNode.
type anchoredNode struct {
	*provenNode
	anchor, answer string
}

func (n anchoredNode) Block(ctx context.Context, hash string, verbosity int) (json.RawMessage, error) {
	if hash == n.anchor && verbosity == headerVerbosity && n.provenNode.headerReads == 0 {
		n.provenNode.headerReads++
		return json.RawMessage(n.answer), nil
	}
	return n.provenNode.Block(ctx, hash, verbosity)
}

// Signet has no checkpoint: its real blocks prove as before, at its limit (0x1e0377ae) and past its first retarget.
func TestRealSignetBlocksStillProve(t *testing.T) {
	first, second, third := signetBlock(t, 2014, signet2014), signetBlock(t, 2015, signet2015), signetBlock(t, 2016, signet2016)
	if second.header.Bits != 0x1e0377ae || third.header.Bits == second.header.Bits {
		t.Fatalf("premise: signet's bits %08x then %08x", second.header.Bits, third.header.Bits)
	}
	source := provenSource(t, newProvenNode(first, second, third), &chaincfg.SigNetParams)
	for _, block := range []*testBlock{second, third} {
		read, err := readBlock(source, block.height)
		if err != nil || len(read) != 1 || !read[0].IsCoinbase || read[0].BlockHash != "0x"+block.hash() {
			t.Fatalf("signet's real block %d = %+v, %v; want its coinbase read as proven", block.height, read, err)
		}
	}
	if header, err := source.Header(context.Background(), 2014); err != nil || header.Hash != "0x"+first.hash() {
		t.Fatalf("signet's header 2014 = %+v, %v", header, err)
	}
	// Every network proves its anchor: a header under an invented parent is refused on signet too.
	invented := strings.Replace(second.headerAnswer(), first.hash(), btchash.Hash{0x42}.String(), 1)
	node := newProvenNode(first, second, third)
	forged := provenSource(t, anchoredNode{provenNode: node, anchor: second.hash(), answer: invented}, &chaincfg.SigNetParams)
	_, err := forged.Header(context.Background(), 2015)
	requireUnproven(t, err, "its header hashes to")
}

// The floor is the checkpoint's target in its own period, 4x easier per retarget after it and 8x per retarget before
// it (one bit for rounding), never past the limit; it holds only mainnet.
func TestTheWorkFloorEasesAsFastAsRetargetsAllow(t *testing.T) {
	target := compactTarget(checkpointBits)
	params := &chaincfg.MainNetParams
	for _, tc := range []struct {
		height uint64
		shift  uint
	}{
		{checkpointHeight, 0}, {checkpointHeight + 2015, 0}, {checkpointHeight + 2016, 2}, {checkpointHeight + 3*2016, 6},
		{checkpointHeight - 1, 3}, {checkpointHeight - 2016, 3}, {checkpointHeight - 2017, 5},
	} {
		if got, want := workFloor(params, tc.height), new(big.Int).Lsh(target, tc.shift); got.Cmp(want) != 0 {
			t.Fatalf("floor at %d = %x, want the checkpoint's target << %d", tc.height, got, tc.shift)
		}
	}
	if got := workFloor(params, checkpointHeight+40*2016); got.Cmp(params.PowLimit) != 0 {
		t.Fatalf("forty retargets on, the floor is %x, want the limit", got)
	}
	if workFloor(&chaincfg.SigNetParams, checkpointHeight) != nil || workFloor(easyNetwork(), checkpointHeight) != nil {
		t.Fatal("a network other than mainnet has a floor")
	}
}
