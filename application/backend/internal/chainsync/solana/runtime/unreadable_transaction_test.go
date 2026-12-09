package runtime_test

import (
	"context"
	"strings"
	"testing"

	chainsolana "github.com/devforth/fiatless/application/backend/internal/chainsync/solana"
	solanaruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/solana/runtime"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	solanago "github.com/gagliardetto/solana-go"
	solanarpc "github.com/gagliardetto/solana-go/rpc"
	"github.com/google/uuid"
)

// Named failure first; with the operator's pass the live task skips that transaction alone.
func TestLiveTaskNamesAnUnreadableTransactionAndPassesItOnlyOnConfig(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := seedNetwork(t, db)
	payer, payee := solanago.NewWallet().PublicKey(), solanago.NewWallet().PublicKey()
	testutil.SeedCustodyRoot(t, db, uuid.New(), blockchainID, payee.String())
	node := &fakeRPC{
		slot: 100, genesis: clusterGenesis(t, solanaruntime.DevnetReference),
		blocks: map[uint64]*solanarpc.GetBlockResult{100: slotBlock(0x10, 0x0f)},
	}
	network := solanaruntime.Network{BlockchainID: blockchainID, Reference: solanaruntime.DevnetReference}

	var signature solanago.Signature
	signature[0], signature[63] = 0x31, 0x31
	// A key the node rendered that is no key: this release cannot read the transaction.
	stranger := solanarpc.TransactionWithMeta{
		Transaction: nodeRendering(t, &solanago.Transaction{
			Signatures: []solanago.Signature{signature},
			Message:    solanago.Message{AccountKeys: []solanago.PublicKey{payer, solanago.SystemProgramID}},
		}),
		Meta: &solanarpc.TransactionMeta{Fee: 5_000, PreBalances: []uint64{10_000, 1}, PostBalances: []uint64{5_000, 1}},
	}
	broken := strings.Replace(string(stranger.Transaction.GetRawJSON()), payer.String(), "not-a-key", 1)
	if err := stranger.Transaction.UnmarshalJSON([]byte(broken)); err != nil {
		t.Fatal(err)
	}
	node.blocks[101] = slotBlock(0x11, 0x10, stranger, transfer(t, 0x32, payer, payee, 4_000_000, 5_000))
	node.blocks[102] = slotBlock(0x12, 0x11)

	live := func(config solanaruntime.Config) error {
		bundle, err := solanaruntime.New(db, node, network, config)
		if err != nil {
			t.Fatal(err)
		}
		if err := bundle.Provision(context.Background()); err != nil {
			t.Fatal(err)
		}
		node.slot = 102
		return tasksByName(t, bundle, blockchainID)["canonical-solana-live"](context.Background())
	}

	err := live(testConfig("solana-unreadable-test"))
	if err == nil || !strings.Contains(err.Error(), chainsolana.TransactionUnreadable) ||
		!strings.Contains(err.Error(), "Solana slot 101 block "+testHash(0x11).String()+" transaction 0 "+
			signature.String()) {
		t.Fatalf("live task error = %v, want the slot, block and transaction named", err)
	}
	var lastError string
	if err := db.Raw(`SELECT last_error FROM chain_sync_checkpoints WHERE blockchain_id = ? AND stream = ?`,
		blockchainID, chainsolana.Stream).Scan(&lastError).Error; err != nil || lastError != chainsolana.TransactionUnreadable {
		t.Fatalf("checkpoint last_error = %q, %v", lastError, err)
	}

	config := testConfig("solana-unreadable-test")
	config.PassUnreadable = signature.String() + "@" + testHash(0x11).String()
	if err := live(config); err != nil {
		t.Fatalf("passed live task: %v", err)
	}
	var stored []string
	if err := db.Raw(`SELECT tx_hash FROM chain_transactions WHERE blockchain_id = ? ORDER BY tx_hash`,
		blockchainID).Scan(&stored).Error; err != nil {
		t.Fatal(err)
	}
	if len(stored) != 1 || stored[0] != signatureHash(0x32) {
		t.Fatalf("stored transactions = %v, want only the tracked transfer", stored)
	}
}
