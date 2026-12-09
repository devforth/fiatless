package runtime_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// A stranger's AccountSet whose metadata touches forty directory pages: about 11 KB of JSON.
func strangerTransaction(index int) string {
	stranger := testAddress(0x03)
	var pages strings.Builder
	for page := range 40 {
		fmt.Fprintf(&pages, `,{"ModifiedNode":{"LedgerEntryType":"DirectoryNode","LedgerIndex":"%064X",`+
			`"FinalFields":{"Owner":%q,"RootIndex":"%064X","Flags":0,"IndexNext":"0","IndexPrevious":"0"},`+
			`"PreviousFields":{"IndexNext":"1"}}}`, index*64+page, stranger, page)
	}
	return fmt.Sprintf(`{"Account":%q,"Fee":"12","TransactionType":"AccountSet","hash":"%064X",`+
		`"metaData":{"TransactionIndex":%d,"TransactionResult":"tesSUCCESS","AffectedNodes":[`+
		`{"ModifiedNode":{"LedgerEntryType":"AccountRoot","FinalFields":{"Account":%q,"Balance":"99999988"},`+
		`"PreviousFields":{"Balance":"100000000"}}}%s]}}`,
		stranger, 0x10000+index, index, stranger, pages.String())
}

// A validated ledger past 32 MiB is read, and the tracked payment in it credited, rather than refused every tick.
func TestALedgerLargerThanThirtyTwoMiBIsRead(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := seedNetwork(t, db)
	node := newFakeRippled()
	node.set(100, fakeLedger{hash: nodeHash(100), parentHash: nodeHash(99)})
	bundle := newBundle(t, db, blockchainID, node, "xrpl-large-ledger")
	if err := bundle.Provision(context.Background()); err != nil {
		t.Fatalf("provision XRPL runtime: %v", err)
	}

	txHash := nodeHash(0x21)
	transactions := []string{payment(txHash)}
	size := len(transactions[0])
	for index := 1; size <= 34<<20; index++ {
		transactions = append(transactions, strangerTransaction(index))
		size += len(transactions[index])
	}
	node.set(101, fakeLedger{hash: nodeHash(101), parentHash: nodeHash(100), transactions: transactions})

	if err := tasksByName(t, bundle, blockchainID)["canonical-xrpl-live"](context.Background()); err != nil {
		t.Fatalf("a validated ledger of %d transactions and %d bytes was refused: %v", len(transactions), size, err)
	}
	var transaction models.ChainTransaction
	if err := db.First(&transaction, "blockchain_id = ? AND tx_hash = ?",
		blockchainID, canonicalHash(0x21)).Error; err != nil {
		t.Fatalf("the tracked payment in the large ledger was not ingested: %v", err)
	}
	var next int64
	if err := db.Raw(`SELECT next_position FROM chain_sync_checkpoints WHERE blockchain_id = ?`,
		blockchainID).Row().Scan(&next); err != nil || next != 102 {
		t.Fatalf("checkpoint next position = %d (%v), want 102", next, err)
	}
}
