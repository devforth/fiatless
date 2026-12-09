package runtime_test

import (
	"context"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// Round 29: a ledger whose Account held U+0100 panicked xrpl-go's decoder in a read-ahead goroutine, which no recover
// reached, so every chain, the API and webhooks crash-looped. It stops this network's scan, by name, at that ledger.
func TestALedgerNamingNoClassicAddressStopsTheScanAtItByName(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := seedNetwork(t, db)
	node := newFakeRippled()
	node.set(100, fakeLedger{hash: nodeHash(100), parentHash: nodeHash(99)})
	bundle := newBundle(t, db, blockchainID, node, "xrpl-poisoned-ledger")
	if err := bundle.Provision(context.Background()); err != nil {
		t.Fatalf("provision: %v", err)
	}
	poisoned := strings.Replace(payment(nodeHash(0x22)), `"Account": "`+senderAddress,
		`"Account": "r`+string(rune(0x100))+senderAddress[2:], 1)
	node.set(101, fakeLedger{hash: nodeHash(101), parentHash: nodeHash(100)})
	node.set(102, fakeLedger{hash: nodeHash(102), parentHash: nodeHash(101), transactions: []string{poisoned}})
	for position := uint64(103); position <= 110; position++ {
		node.set(position, fakeLedger{hash: nodeHash(byte(position)), parentHash: nodeHash(byte(position - 1))})
	}

	err := tasksByName(t, bundle, blockchainID)["canonical-xrpl-live"](context.Background())
	if err == nil || !strings.Contains(err.Error(), "sender classic address") {
		t.Fatalf("the live scan over the poisoned ledger = %v, want it stopped by the decoder's refusal", err)
	}
	var next int64
	if err := db.Raw(`SELECT next_position FROM chain_sync_checkpoints WHERE blockchain_id = ?`,
		blockchainID).Row().Scan(&next); err != nil || next != 102 {
		t.Fatalf("the scan stands at %d (%v), want at the poisoned ledger 102", next, err)
	}
}
