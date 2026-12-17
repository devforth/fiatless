package runtime_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	chaintron "github.com/devforth/fiatless/application/backend/internal/chainsync/tron"
	tronruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/tron/runtime"
	core "github.com/devforth/fiatless/application/backend/internal/proto/tron/core"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
)

// Named failure first; with the operator's pass the live task skips that transaction alone.
func TestLiveTaskNamesAnUnreadableContractAndPassesItOnlyOnConfig(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := seedNetwork(t, db)
	node := &fakeNode{
		head: 1, blocks: nileChain(t), infos: map[int64][]*core.TransactionInfo{0: {}, 1: {}},
	}
	network := tronruntime.Network{BlockchainID: blockchainID, Reference: tronruntime.NileReference}
	testutil.SeedCustodyRoot(t, db, uuid.New(), blockchainID, tronTestAddress(0x22))

	stranger := transfer(t, 0x31, 0x41, 0x42, 7)
	// An end-group tag outside any group: protobuf-java refuses the body.
	parameter := stranger.Transaction.RawData.Contract[0].Parameter
	parameter.Value = append(parameter.Value, 0xc4, 0x06)
	node.blocks[2] = block(2, 2, 1, stranger, transfer(t, 0x32, 0x11, 0x22, 4_000_000))
	node.infos[2] = []*core.TransactionInfo{
		{Id: hash(0x31), Fee: 100, Result: core.TransactionInfo_SUCESS},
		{Id: hash(0x32), Fee: 100, Result: core.TransactionInfo_SUCESS},
	}
	node.blocks[3], node.infos[3] = block(3, 3, 2), []*core.TransactionInfo{}
	node.blocks[4], node.infos[4] = block(4, 4, 3), []*core.TransactionInfo{}

	live := func(config tronruntime.Config) error {
		bundle, err := tronruntime.New(db, node, network, config)
		if err != nil {
			t.Fatal(err)
		}
		if err := bundle.Provision(context.Background()); err != nil {
			t.Fatal(err)
		}
		node.head = 4
		for _, task := range bundle.Tasks() {
			if strings.HasPrefix(task.Name, "canonical-tron-live-") {
				return task.Do(context.Background())
			}
		}
		t.Fatal("no live task")
		return nil
	}

	strangerID, blockHash := fmt.Sprintf("%064x", 0x31), fmt.Sprintf("%064x", 2)
	err := live(testConfig("tron-unreadable-test"))
	if err == nil || !strings.Contains(err.Error(), chaintron.ContractUnreadable) ||
		!strings.Contains(err.Error(), strangerID) || !strings.Contains(err.Error(), "Tron block 2 "+blockHash) {
		t.Fatalf("live task error = %v, want the transaction and block named", err)
	}
	var lastError string
	if err := db.Raw(`SELECT last_error FROM chain_sync_checkpoints WHERE blockchain_id = ? AND stream = ?`,
		blockchainID, chaintron.Stream).Scan(&lastError).Error; err != nil || lastError != chaintron.ContractUnreadable {
		t.Fatalf("checkpoint last_error = %q, %v", lastError, err)
	}

	config := testConfig("tron-unreadable-test")
	config.PassUnreadable = strangerID + "@" + blockHash
	if err := live(config); err != nil {
		t.Fatalf("passed live task: %v", err)
	}
	var stored []string
	if err := db.Raw(`SELECT tx_hash FROM chain_transactions WHERE blockchain_id = ? ORDER BY tx_hash`,
		blockchainID).Scan(&stored).Error; err != nil {
		t.Fatal(err)
	}
	if len(stored) != 1 || stored[0] != fmt.Sprintf("%064x", 0x32) {
		t.Fatalf("stored transactions = %v, want only the tracked transfer", stored)
	}
}
