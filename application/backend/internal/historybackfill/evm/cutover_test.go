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

// History owns H inclusive. EVM refuses a page with an above-boundary block rather than dropping the
// row, so a boundary tightened to >= strands the wallet instead of losing the deposit quietly.
func TestTheCutoverBlockItselfIsImported(t *testing.T) {
	chain := newNodeChain(t)
	// Block 100 IS the frozen boundary testBoundary pins.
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

// The boundary hash is frozen too; only at exactly H is it compared, so a reorged H must be refused.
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
		"0x"+strings.Repeat("bd", 32)) // the reorged-away block at 100

	_, err := adapter.FetchPage(context.Background(), job)
	if err == nil {
		t.Fatal("a transaction at the frozen boundary was imported although the node " +
			"holds a different block there; the boundary's hash is recorded precisely " +
			"so a reorged handoff point cannot be silently accepted")
	}
	// Assert WHICH refusal: any other validation failure would pass without the hash comparison running.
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
