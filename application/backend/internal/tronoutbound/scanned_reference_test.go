package tronoutbound

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"testing"

	api "github.com/devforth/fiatless/application/backend/pkg/proto/tron/api"
	core "github.com/devforth/fiatless/application/backend/pkg/proto/tron/core"

	"google.golang.org/protobuf/proto"
)

// Names a head of its own, as a node of another network would, and keeps what it is sent.
type foreignHeadNode struct {
	fundedTreasury
	height int64
	wire   []byte
}

func (n *foreignHeadNode) NowBlock(context.Context) (*api.BlockExtention, error) {
	id := make([]byte, 32)
	binary.BigEndian.PutUint64(id[:8], uint64(n.height))
	copy(id[8:], bytes.Repeat([]byte{0xab}, 24))
	return &api.BlockExtention{
		Blockid: id, BlockHeader: &core.BlockHeader{RawData: &core.BlockHeaderRaw{Number: n.height}},
	}, nil
}

func (n *foreignHeadNode) BroadcastRaw(_ context.Context, wire []byte) (bool, string, error) {
	n.wire = bytes.Clone(wire)
	return true, "tron-node-1", nil
}

// raw_data names its network only by its reference block (TRON-38, round 30 C-12): a head the node names inside the
// gate's lag still gets the payout signed against the block the scanner stored.
func TestATronPayoutSignsAgainstTheBlockItsScannerStored(t *testing.T) {
	t.Parallel()
	f := newAdoptionFixture(t)
	// The fixture's policy confirms at 20: a scanner 19 behind the node's head is inside the gate.
	node := &foreignHeadNode{height: 1 + 19}
	if err := f.workerWith(t, node).ProcessNext(context.Background()); err != nil {
		t.Fatalf("process the payout: %v", err)
	}
	var signed core.Transaction
	if len(node.wire) == 0 || proto.Unmarshal(node.wire, &signed) != nil || signed.RawData == nil {
		t.Fatalf("no signed transaction reached the node (%d bytes)", len(node.wire))
	}
	stored, err := hex.DecodeString(tronBlockID(1))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(signed.RawData.RefBlockBytes, []byte{0, 1}) ||
		!bytes.Equal(signed.RawData.RefBlockHash, stored[8:16]) {
		t.Fatalf("signed ref_block_bytes=%x ref_block_hash=%x, want the scanner's block 1: %x and %x",
			signed.RawData.RefBlockBytes, signed.RawData.RefBlockHash, []byte{0, 1}, stored[8:16])
	}
	if got := f.text(t, `SELECT status || '/' || attempt_count FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "broadcast/1" {
		t.Fatalf("the payout is %s, want broadcast on its first attempt", got)
	}
}

// A head the scanner trails by the gate's lag or more, another network's among them, signs nothing and spends no
// attempt: the bytes would name a block this scanner never read.
func TestNothingIsSignedUnderAHeadTheScannerTrailsPastItsGate(t *testing.T) {
	t.Parallel()
	for name, height := range map[string]int64{
		"the gate's lag":         1 + 20,
		"another network's head": 77_123_456,
	} {
		t.Run(name, func(t *testing.T) {
			f := newAdoptionFixture(t)
			node := &foreignHeadNode{height: height}
			if err := f.workerWith(t, node).ProcessNext(context.Background()); err != nil {
				t.Fatalf("a payout waiting for the scanner failed the cycle: %v", err)
			}
			if len(node.wire) != 0 {
				t.Fatal("a payout was sent signed under a block the scanner trails past its gate")
			}
			if got, want := f.text(t, withdrawalState, f.withdrawalID),
				"queued - reference_block_unavailable attempts=0 fence=1 lease=none ready"; got != want {
				t.Fatalf("the payout is %q, want %q", got, want)
			}
			if got := f.scalar(t, `SELECT count(*) FROM signed_transaction_intents WHERE withdrawal_id = ?`,
				f.withdrawalID); got != 0 {
				t.Fatalf("%d intents signed, want none", got)
			}
		})
	}
}
