package evm

import (
	"context"
	"encoding/json"
	"math/big"
	"net/http"
	"strings"
	"testing"

	"fiatless/internal/historybackfill"
	"fiatless/internal/models"
)

// TestTheCutoverBlockItselfIsImported closes R1's H/H+1 cutover cell for EVM.
//
// Enrollment freezes the upper boundary at `checkpoint.NextPosition - 1`
// (activation.go enqueueHistory) — H, the last block the live scanner has
// COMMITTED. History owns everything up to and including H; live owns H+1
// onward. The seam is fetch.go:386:
//
//	if block < 0 || block > boundary.Position
//
// EVM's shape differs from the other four families and is safer for it: they DROP
// an above-boundary position silently as defence in depth, while this refuses the
// whole page. So a boundary mistake here cannot lose a deposit quietly — but it
// can still strand one. Tightened to `>=`, a wallet whose deposit landed in the
// cutover block can never finish history: every page carrying it is refused, the
// job dies, history_sync_status stays short of 'completed', and because every
// consolidation query requires 'completed' that wallet's whole balance becomes
// unsweepable. Loud, and still a wallet whose money cannot move.
//
// No fixture in this package placed a transaction AT the boundary before this one.
// TestFrozenBoundaryIsEnforcedOnNodeEvidence puts the node's block at 101 and the
// indexer's claim at 99, and TestIndexerClaimsAreDiscardedAndOnlyNodeValuesAreWritten
// uses 99 — so the fixtures straddle 100 without ever landing on it, and both
// comparisons in withinBoundary were satisfied by every one of them.
func TestTheCutoverBlockItselfIsImported(t *testing.T) {
	chain := newNodeChain(t)
	// The node's truth: 9 wei to the wallet in block 100, which IS the frozen
	// boundary testBoundary pins (position 100, chain.blockHash(100)).
	hash := chain.include(includedTransaction{
		sender: chain.otherKey, block: 100, index: 0,
		recipient: chain.wallet, value: big.NewInt(9), succeeded: true,
	})

	adapter, _ := testAdapter(t, chain, StreamTxList, 1, nativeSnapshot(),
		func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("page") == "1" {
				// The indexer's claims are discarded either way; what matters here
				// is that it hands over a row whose NODE evidence sits exactly on H.
				writeEnvelope(w, "["+lyingNormalRow(hash, 100)+"]")
				return
			}
			writeEnvelope(w, "[]")
		})

	page, err := adapter.FetchPage(context.Background(), testJob(t, chain, StreamTxList))
	if err != nil {
		t.Fatalf("a transaction in the cutover block was refused: %v — history stops "+
			"below H and live scanning has already passed it, so this wallet can "+
			"never complete and its balance can never be swept", err)
	}
	batch := payloadBatch(t, page)
	if len(batch.Transactions) != 1 {
		t.Fatalf("transactions = %+v, want the one in the cutover block: nothing "+
			"else imports block H", batch.Transactions)
	}
	transaction := batch.Transactions[0]
	if transaction.TxHash != hash || transaction.Block.Position != 100 ||
		transaction.Block.Hash != chain.blockHash(100) {
		t.Fatalf("imported %+v, want the node's block 100", transaction.Block)
	}
	credit := findEffect(t, batch, models.ChainEffectKindBalanceDelta, chain.wallet.Hex())
	if credit.RawAmount != "9" {
		t.Fatalf("credited %q, want the node's 9 wei", credit.RawAmount)
	}
}

// TestAReorgedBoundaryBlockIsRefused pins the second half of withinBoundary,
// fetch.go:389, which no fixture reached because none had a transaction at H.
//
// The frozen boundary records H's HASH as well as its height, and it is frozen:
// nothing updates it after enrollment. If H is reorged away between enrollment and
// the import, the node's block 100 is a different block, and a transaction the
// indexer reports at 100 belongs to a chain this job was never bounded to. Writing
// it would anchor a canonical transaction to a block hash the boundary contradicts
// — the live scanner's reorg walk would then be reconciling one history and the
// backfill another, with the wallet's balance the difference between them.
//
// Only reachable at exactly H: above it the height check refuses first, below it
// the hash is not compared at all.
func TestAReorgedBoundaryBlockIsRefused(t *testing.T) {
	chain := newNodeChain(t)
	hash := chain.include(includedTransaction{
		sender: chain.otherKey, block: 100, index: 0,
		recipient: chain.wallet, value: big.NewInt(9), succeeded: true,
	})

	adapter, _ := testAdapter(t, chain, StreamTxList, 1, nativeSnapshot(),
		func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("page") == "1" {
				writeEnvelope(w, "["+lyingNormalRow(hash, 100)+"]")
				return
			}
			writeEnvelope(w, "[]")
		})

	job := testJob(t, chain, StreamTxList)
	job.FrozenUpperBoundary = boundaryWithHash(t,
		"0x"+strings.Repeat("bd", 32)) // the block that used to be at 100

	_, err := adapter.FetchPage(context.Background(), job)
	if err == nil {
		t.Fatal("a transaction at the frozen boundary was imported although the node " +
			"holds a different block there; the boundary's hash is recorded precisely " +
			"so a reorged handoff point cannot be silently accepted")
	}
	// WHICH refusal, not merely that one happened. "The page was rejected" passes
	// on any unrelated validation failure — a malformed fixture row, a bad cursor —
	// and the boundary hash comparison would then never have run at all.
	if !strings.Contains(err.Error(), "frozen boundary has a different hash") {
		t.Fatalf("refused with %q, want the boundary hash comparison: any other "+
			"refusal means fetch.go:389 was never reached and this test proves "+
			"nothing about a reorged handoff point", err)
	}
	if safe := safeFailure(t, err); safe.Retryable {
		t.Fatalf("boundary hash mismatch = %+v, want a permanent failure: the frozen "+
			"boundary never changes, so retrying cannot resolve it", safe)
	}
}

// boundaryWithHash is testBoundary with the boundary block's hash under the
// caller's control, which is the only way to express a boundary whose block the
// node no longer has.
func boundaryWithHash(t *testing.T, blockHash string) historybackfill.Boundary {
	t.Helper()
	encoded, err := json.Marshal(map[string]any{
		"position": 100, "block_hash": blockHash,
		"checkpoint_id": testCheckpointID, "checkpoint_version": 9,
		"checkpoint_stream": "live:evm:canonical:v1",
	})
	if err != nil {
		t.Fatal(err)
	}
	return historybackfill.Boundary(encoded)
}
