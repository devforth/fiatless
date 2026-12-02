package testutil

import (
	"bytes"
	"encoding/hex"
	"fmt"

	"github.com/btcsuite/btcd/wire/v2"
)

// Every network proves the header its scanner anchors on, so a fake node serves a real block there, as Core answers
// getblock at verbosity 1: mainnet's checkpoint 975,744 (chainsync/bitcoin's) or signet's block 2014. A scanner with
// no finalized tag anchors the reorg depth (5) below the tip, so the fake's tip is BitcoinAnchorTip.
const (
	bitcoinMainnetAnchorHeight = 975_744
	bitcoinMainnetAnchorHeader = "00800820d8d0cab226457cc80a9c4fdc0aa45c33090948b566d001000000000000000000bf9072bf5d" +
		"103441e0e44e084403b61cebd2303fbfa75b681273e699076b00a47aebf76a7316021700d87f1c"
	bitcoinSignetAnchorHeight = 2014
	bitcoinSignetAnchorHeader = "00000020970e0889b15ebf88473f5fcb4ce559f9120b44c7bb7976aea367963728020000f889e7b31b" +
		"624011d0f31525132f577e6745694f24a1546aa3b7feb6c1a6631c08df535fae77031efbf01a00"
)

// The tip a fake node reports for its network's anchor.
func BitcoinAnchorTip(mainnet bool) uint64 {
	height, _, _ := BitcoinAnchor(mainnet)
	return height + 5
}

// The network's real anchor block: its height, its hash and its header at verbosity 1.
func BitcoinAnchor(mainnet bool) (uint64, string, map[string]any) {
	height, raw := uint64(bitcoinSignetAnchorHeight), bitcoinSignetAnchorHeader
	if mainnet {
		height, raw = bitcoinMainnetAnchorHeight, bitcoinMainnetAnchorHeader
	}
	decoded, err := hex.DecodeString(raw)
	var header wire.BlockHeader
	if err != nil || header.Deserialize(bytes.NewReader(decoded)) != nil {
		panic("the anchor header is not 80 bytes of header")
	}
	hash := header.BlockHash().String()
	return height, hash, map[string]any{
		"hash": hash, "height": height, "version": header.Version, "time": header.Timestamp.Unix(),
		"merkleroot": header.MerkleRoot.String(), "nonce": header.Nonce, "bits": fmt.Sprintf("%08x", header.Bits),
		"previousblockhash": header.PrevBlock.String(), "tx": []any{},
	}
}
