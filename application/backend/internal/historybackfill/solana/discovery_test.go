package solana

import (
	"context"
	"testing"

	solanago "github.com/gagliardetto/solana-go"
	solanarpc "github.com/gagliardetto/solana-go/rpc"
)

type recordingIndex struct {
	entries    []*solanarpc.TransactionSignature
	opts       []*solanarpc.GetSignaturesForAddressOpts
	err        error
	firstBlock uint64
	firstErr   error
}

func (r *recordingIndex) GetFirstAvailableBlock(context.Context) (uint64, error) {
	return r.firstBlock, r.firstErr
}

func (r *recordingIndex) GetSignaturesForAddressWithOpts(
	_ context.Context, _ solanago.PublicKey, opts *solanarpc.GetSignaturesForAddressOpts,
) ([]*solanarpc.TransactionSignature, error) {
	r.opts = append(r.opts, opts)
	if r.err != nil {
		return nil, r.err
	}
	return r.entries, nil
}

func mustSignature(t *testing.T, seed byte) solanago.Signature {
	t.Helper()
	parsed, err := solanago.SignatureFromBase58(signature(seed))
	if err != nil {
		t.Fatalf("parse signature: %v", err)
	}
	return parsed
}

// TestDiscoveryResumesFromTheOldestSignatureOnThePage is where the newest-first
// bug actually lives.
//
// getSignaturesForAddress returns newest first and `before` means "start below
// this". Naming the newest entry as the resume point asks the node for the page
// that was just read — forever, on every delivery, so the walk never reaches the
// history it was created to import and the job never terminates.
func TestDiscoveryResumesFromTheOldestSignatureOnThePage(t *testing.T) {
	newest, middle, oldest := mustSignature(t, 0x71), mustSignature(t, 0x72), mustSignature(t, 0x73)
	index := &recordingIndex{entries: []*solanarpc.TransactionSignature{
		{Signature: newest, Slot: 300},
		{Signature: middle, Slot: 200},
		{Signature: oldest, Slot: 100},
	}}
	discovery, err := NewNodeDiscovery(index)
	if err != nil {
		t.Fatalf("compose discovery: %v", err)
	}
	page, err := discovery.SlotsForAddress(context.Background(), walletAddress, "", 3)
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	if page.Next != oldest.String() {
		t.Fatalf("resume point = %q, want the OLDEST entry %q", page.Next, oldest.String())
	}
	if page.Exhausted {
		t.Fatal("a full page reported exhaustion; the older pages would never be walked")
	}
	if len(page.Slots) != 3 || page.Slots[0] != 300 || page.Slots[2] != 100 {
		t.Fatalf("slots = %v, want every entry's slot in the order returned", page.Slots)
	}
	if len(index.opts) != 1 || index.opts[0].Commitment != solanarpc.CommitmentFinalized {
		t.Fatalf("options = %#v, want a single finalized read", index.opts)
	}
	if !index.opts[0].Before.IsZero() {
		t.Fatalf("an empty cursor sent before=%s, want the head of the index",
			index.opts[0].Before)
	}

	// A short page is the bottom of this walk.
	index.entries = index.entries[:1]
	page, err = discovery.SlotsForAddress(context.Background(), walletAddress, oldest.String(), 3)
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	if !page.Exhausted {
		t.Fatal("a short page did not end the walk, so the job cannot terminate")
	}
	if index.opts[1].Before != oldest {
		t.Fatalf("resumed at before=%s, want %s", index.opts[1].Before, oldest)
	}
}

// TestDiscoveryRefusesAnEmptySignature. A zero signature cannot become the
// resume point; a page ending on one would leave `before` unset and the walk
// would re-read the head of the index until the attempt budget ran out.
func TestDiscoveryRefusesAnEmptySignature(t *testing.T) {
	index := &recordingIndex{entries: []*solanarpc.TransactionSignature{
		{Signature: mustSignature(t, 0x74), Slot: 300},
		{Slot: 200},
	}}
	discovery, err := NewNodeDiscovery(index)
	if err != nil {
		t.Fatalf("compose discovery: %v", err)
	}
	if _, err := discovery.SlotsForAddress(
		context.Background(), walletAddress, "", 3); err == nil {
		t.Fatal("an empty signature was accepted as a resume point")
	}
}

// TestDiscoveryRefusesANonBase58Address. A wallet address the node cannot parse
// would otherwise be walked as "no history at all", which is indistinguishable
// from a wallet that has never been used.
func TestDiscoveryRefusesANonBase58Address(t *testing.T) {
	discovery, err := NewNodeDiscovery(&recordingIndex{})
	if err != nil {
		t.Fatalf("compose discovery: %v", err)
	}
	if _, err := discovery.SlotsForAddress(
		context.Background(), "not-an-address", "", 3); err == nil {
		t.Fatal("an unparseable address was accepted")
	}
	if _, err := NewNodeDiscovery(nil); err == nil {
		t.Fatal("discovery composed without a node client")
	}
}
