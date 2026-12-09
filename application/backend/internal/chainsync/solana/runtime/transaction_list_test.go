package runtime_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	chainsolana "github.com/devforth/fiatless/application/backend/internal/chainsync/solana"
	solanaruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/solana/runtime"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/solana/solanatest"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	solanago "github.com/gagliardetto/solana-go"
	solanarpc "github.com/gagliardetto/solana-go/rpc"
	"github.com/google/uuid"
)

// A node answering some slots' full reads with its typed block's members, the transaction list written as list says.
type rewritingRPC struct {
	*fakeRPC
	list map[uint64]func(original string) string
}

func (r *rewritingRPC) RPCCallWithCallback(
	ctx context.Context, method string, params []any, callback func(*http.Request, *http.Response) error,
) error {
	slot, _ := params[0].(uint64)
	list, rewritten := r.list[slot]
	if !rewritten {
		return r.fakeRPC.RPCCallWithCallback(ctx, method, params, callback)
	}
	block, err := r.GetBlockWithOpts(ctx, slot, nil)
	if err != nil {
		return err
	}
	encoded, err := json.Marshal(block)
	if err != nil {
		return err
	}
	var members map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &members); err != nil {
		return err
	}
	original := string(members["transactions"])
	delete(members, "transactions")
	// Sorted, so the blockhash comes before the list, as Agave sends it.
	rest, err := json.Marshal(members)
	if err != nil {
		return err
	}
	result := string(rest)
	if written := list(original); written != "" {
		result = strings.TrimSuffix(result, "}") + "," + written + "}"
	}
	return solanatest.Answer(ctx, strings.NewReader(`{"jsonrpc":"2.0","result":`+result+`,"id":1}`), callback)
}

// Codex R02 (round 30 SOLANA review): a full block's answer with no transaction list, a null one, or two, read as a
// block the node served whole, so a payout landed in it was never recorded and its absence proof could pass.
func TestABlockAnswerWithoutExactlyOneTransactionListLeavesTheCheckpointInPlace(t *testing.T) {
	payer, treasury := solanago.NewWallet().PublicKey(), solanago.NewWallet().PublicKey()
	for _, test := range []struct {
		name    string
		list    func(original string) string
		refused bool
	}{
		{"no list", func(string) string { return "" }, true},
		{"a null list", func(string) string { return `"transactions":null` }, true},
		{"two lists", func(original string) string { return `"transactions":[],"transactions":` + original }, true},
		{"an empty list", func(string) string { return `"transactions":[]` }, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			db := testutil.NewPostgresDB(t)
			blockchainID := seedNetwork(t, db)
			testutil.SeedCustodyRoot(t, db, uuid.New(), blockchainID, treasury.String())
			node := &rewritingRPC{fakeRPC: &fakeRPC{
				slot: 100, genesis: clusterGenesis(t, solanaruntime.DevnetReference),
				blocks: map[uint64]*solanarpc.GetBlockResult{100: slotBlock(0x10, 0x0f)},
			}}
			bundle, err := solanaruntime.New(db, node, solanaruntime.Network{
				BlockchainID: blockchainID, Reference: solanaruntime.DevnetReference,
			}, testConfig("solana-transaction-list"))
			if err != nil || bundle == nil {
				t.Fatalf("compose the Solana runtime: %v", err)
			}
			if err := bundle.Provision(context.Background()); err != nil {
				t.Fatalf("provision: %v", err)
			}
			live := tasksByName(t, bundle, blockchainID)["canonical-solana-live"]
			// The treasury's payout lands in slot 101.
			node.blocks[101] = slotBlock(0x11, 0x10, transfer(t, 0x51, treasury, payer, 1_000_000_000, 5_000))
			node.slot = 101
			node.list = map[uint64]func(string) string{101: test.list}

			err = live(context.Background())
			checkpoint := readCheckpoint(t, db, blockchainID)
			if !test.refused {
				if err != nil || checkpoint.Next != 102 {
					t.Fatalf("an explicit empty list is a block of no transactions: %v, %+v", err, checkpoint)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), chainsolana.NodeAnswerMalformed) ||
				!strings.Contains(err.Error(), "SOLANA_NODE_URL") {
				t.Fatalf("the read must stop by name, naming the node to replace, got %v", err)
			}
			if checkpoint.Next != 101 || checkpoint.LastBlock != 100 || checkpoint.Halted || checkpoint.LastError == nil ||
				*checkpoint.LastError != chainsolana.NodeAnswerMalformed {
				t.Fatalf("slot 101 must be neither read nor skipped, its wait named: %+v", checkpoint)
			}
			// Once the node answers the block whole, the scanner reads it and records the payout.
			node.list = nil
			if err := live(context.Background()); err != nil {
				t.Fatalf("live task once the node answers the block whole: %v", err)
			}
			var landed int64
			if err := db.Model(&models.ChainTransaction{}).
				Where("blockchain_id = ? AND tx_hash = ?", blockchainID, signatureHash(0x51)).
				Count(&landed).Error; err != nil {
				t.Fatal(err)
			}
			if checkpoint := readCheckpoint(t, db, blockchainID); checkpoint.Next != 102 || landed != 1 {
				t.Fatalf("the block read whole must record its payout: %+v, %d recorded", checkpoint, landed)
			}
		})
	}
}
