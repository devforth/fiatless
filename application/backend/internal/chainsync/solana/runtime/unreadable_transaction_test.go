package runtime_test

import (
	"context"
	"strings"
	"testing"

	chainsolana "github.com/devforth/fiatless/application/backend/internal/chainsync/solana"
	solanaruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/solana/runtime"
	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	solanago "github.com/gagliardetto/solana-go"
	solanarpc "github.com/gagliardetto/solana-go/rpc"
	"github.com/google/uuid"
)

// The live scanner names the first transaction it cannot read and waits; a press for each sends the running scanner on
// past them alone. A node that mangles a whole block writes one row a try, never a block of them.
func TestTheLiveTaskGoesOnPastEachUnreadableTransactionAPersonSkips(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := seedNetwork(t, db)
	payer, payee := solanago.NewWallet().PublicKey(), solanago.NewWallet().PublicKey()
	testutil.SeedCustodyRoot(t, db, uuid.New(), blockchainID, payee.String())
	node := &fakeRPC{
		slot: 100, genesis: clusterGenesis(t, solanaruntime.DevnetReference),
		blocks: map[uint64]*solanarpc.GetBlockResult{100: slotBlock(0x10, 0x0f)},
	}
	network := solanaruntime.Network{BlockchainID: blockchainID, Reference: solanaruntime.DevnetReference}

	// A key the node rendered that is no key: this release cannot read the transaction.
	stranger := func(seed byte) solanarpc.TransactionWithMeta {
		transaction := transfer(t, seed, payer, solanago.SystemProgramID, 1, 5_000)
		broken := strings.Replace(string(transaction.Transaction.GetRawJSON()), solanago.SystemProgramID.String(), "not-a-key", 1)
		if err := transaction.Transaction.UnmarshalJSON([]byte(broken)); err != nil {
			t.Fatal(err)
		}
		return transaction
	}
	node.blocks[101] = slotBlock(0x11, 0x10, stranger(0x31), transfer(t, 0x32, payer, payee, 4_000_000, 5_000),
		stranger(0x33))
	node.blocks[102] = slotBlock(0x12, 0x11)

	bundle, err := solanaruntime.New(db, node, network, testConfig("solana-unreadable-test"))
	if err != nil {
		t.Fatal(err)
	}
	if err := bundle.Provision(context.Background()); err != nil {
		t.Fatal(err)
	}
	node.slot = 102
	live := tasksByName(t, bundle, blockchainID)["canonical-solana-live"]

	block := testHash(0x11).String()
	for index, signature := range []string{signatureHash(0x31), signatureHash(0x33)} {
		for range 2 {
			if err := live(context.Background()); err == nil || !strings.Contains(err.Error(),
				chainsolana.TransactionUnreadable) || !strings.Contains(err.Error(), "Solana slot 101 block "+block) ||
				!strings.Contains(err.Error(), signature) {
				t.Fatalf("live task error = %v, want the slot, block and transaction %s named", err, signature)
			}
		}
		var waits string
		if err := db.Raw(`
			SELECT checkpoint.last_error || ' ' || waiting.block_position || ' ' || waiting.block_hash || ' ' ||
			       waiting.tx_hash || ' ' || waiting.ours || ' of ' || (SELECT count(*) FROM unreadable_transactions)
			  FROM chain_sync_checkpoints AS checkpoint
			  JOIN unreadable_transactions_waiting AS waiting ON waiting.blockchain_id = checkpoint.blockchain_id
			 WHERE checkpoint.stream = ?`, chainsolana.Stream).Scan(&waits).Error; err != nil ||
			waits != chainsolana.TransactionUnreadable+" 101 "+block+" "+signature+" false of "+[]string{"1", "2"}[index] {
			t.Fatalf("the scanner waits for %q, %v; want %s alone", waits, err, signature)
		}
		const reason = "a stranger's, looked up in an explorer"
		if _, err := ops.SkipUnreadable(t.Context(), db, ops.SkipUnreadableRequest{NetworkID: blockchainID,
			BlockHash: block, TxHash: signature, NothingLeftOwnAddresses: true, Operator: "operator:console", Reason: reason,
			ConsoleAuditEventID: testutil.ConsoleAuditEvent(t, db, "admin_console.scanners.skip_unreadable", "blockchain",
				blockchainID.String(), map[string]any{"reason": reason, "block": block, "transaction": signature,
					"nothing_left_own_addresses": true})}); err != nil {
			t.Fatal(err)
		}
	}
	if err := live(context.Background()); err != nil {
		t.Fatalf("live task after both skips: %v", err)
	}
	var stored string
	if err := db.Raw(`SELECT (SELECT next_position FROM chain_sync_checkpoints) || ' ' || string_agg(tx_hash, ',')
		FROM chain_transactions`).Scan(&stored).Error; err != nil {
		t.Fatal(err)
	}
	if stored != "103 "+signatureHash(0x32) {
		t.Fatalf("the scanner stands at %s, want slot 103 with only the tracked transfer", stored)
	}
}
