package runtime_test

import (
	"context"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/blockchains/tron/client/jsonrpc"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	chaintron "github.com/devforth/fiatless/application/backend/internal/chainsync/tron"
	tronruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/tron/runtime"
	"github.com/devforth/fiatless/application/backend/internal/ops"
	api "github.com/devforth/fiatless/application/backend/internal/proto/tron/api"
	core "github.com/devforth/fiatless/application/backend/internal/proto/tron/core"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The same node behind a small plan: blocks by the range, infos one at a time, no token to log.
type rangedNode struct{ *fakeNode }

func (n rangedNode) GetBlockRange(_ context.Context, from, to int64) ([]*api.BlockExtention, error) {
	var blocks []*api.BlockExtention
	for number := from; number < to && number <= n.head; number++ {
		blocks = append(blocks, n.blocks[number])
	}
	return blocks, nil
}

func (n rangedNode) GetTransactionInfoByID(_ context.Context, id []byte) (*core.TransactionInfo, error) {
	for number, infos := range n.infos {
		for _, info := range infos {
			if string(info.GetId()) == string(id) {
				return &core.TransactionInfo{Id: id, BlockNumber: number, Fee: info.Fee, Result: info.Result}, nil
			}
		}
	}
	return nil, fmt.Errorf("no info of %s", hex.EncodeToString(id))
}

func (n rangedNode) Head(context.Context) (uint64, error) { return uint64(n.head), nil }

func (rangedNode) Logs(context.Context, uint64, uint64, []string, string) ([]jsonrpc.Log, error) {
	return nil, nil
}

func (rangedNode) BlockHash(_ context.Context, number uint64) (string, error) {
	return fmt.Sprintf("0x%064x", number), nil
}

// A person's skip through the console's door, as the network's page sends it.
func skipUnreadable(t *testing.T, db *gorm.DB, network uuid.UUID, block, transaction string) error {
	t.Helper()
	const reason = "a stranger's, looked up in an explorer"
	_, err := ops.SkipUnreadable(t.Context(), db, ops.SkipUnreadableRequest{NetworkID: network, BlockHash: block,
		TxHash: transaction, NothingLeftOwnAddresses: true, Operator: "operator:console", Reason: reason,
		ConsoleAuditEventID: testutil.ConsoleAuditEvent(t, db, "admin_console.scanners.skip_unreadable", "blockchain",
			network.String(), map[string]any{"reason": reason, "block": block, "transaction": transaction,
				"nothing_left_own_addresses": true})})
	return err
}

// The live scanner names what it cannot read and waits; one press sends the running scanner on past that transaction
// alone, in both ways it reads a block.
func TestTheLiveTaskGoesOnPastAnUnreadableContractOnceAPersonSkipsIt(t *testing.T) {
	for name, cheap := range map[string]bool{"in full": false, "in cheap mode": true} {
		t.Run(name, func(t *testing.T) {
			db := testutil.NewPostgresDB(t)
			blockchainID := seedNetwork(t, db)
			node := &fakeNode{
				head: 1, blocks: nileChain(t), infos: map[int64][]*core.TransactionInfo{0: {}, 1: {}},
			}
			network := tronruntime.Network{BlockchainID: blockchainID, Reference: tronruntime.NileReference}
			if cheap {
				ranged := rangedNode{node}
				network.Cheap = &chaintron.CheapReads{Cheap: func() bool { return true }, Ranges: ranged, Logs: ranged,
					LogsSetting: "TRON_NODE_HTTP_URL"}
			}
			testutil.SeedCustodyRoot(t, db, uuid.New(), blockchainID, tronTestAddress(0x22))

			stranger := transfer(t, 0x31, 0x41, 0x42, 7)
			// An end-group tag outside any group: protobuf-java refuses the body.
			parameter := stranger.Transaction.RawData.Contract[0].Parameter
			parameter.Value = append(parameter.Value, 0xc4, 0x06)
			key, err := crypto.GenerateKey()
			if err != nil {
				t.Fatal(err)
			}
			signature, err := crypto.Sign(stranger.Txid, key)
			if err != nil {
				t.Fatal(err)
			}
			stranger.Transaction.Signature = [][]byte{signature}
			node.blocks[2] = block(2, 2, 1, stranger, transfer(t, 0x32, 0x11, 0x22, 4_000_000))
			node.infos[2] = []*core.TransactionInfo{
				{Id: hash(0x31), Fee: 100, Result: core.TransactionInfo_SUCESS},
				{Id: hash(0x32), Fee: 100, Result: core.TransactionInfo_SUCESS},
			}
			node.blocks[3], node.infos[3] = block(3, 3, 2), []*core.TransactionInfo{}
			node.blocks[4], node.infos[4] = block(4, 4, 3), []*core.TransactionInfo{}

			// Provisioned at block 1, then started again: cheap mode reads the head once a range.
			var bundle *tronruntime.Bundle
			for _, head := range []int64{1, 4} {
				var err error
				node.head = head
				if bundle, err = tronruntime.New(db, node, network, testConfig("tron-unreadable-test")); err != nil {
					t.Fatal(err)
				}
				if err := bundle.Provision(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			live := func() error {
				for _, task := range bundle.Tasks() {
					if strings.HasPrefix(task.Name, "canonical-tron-live-") {
						return task.Do(context.Background())
					}
				}
				t.Fatal("no live task")
				return nil
			}

			strangerID, blockHash := tronTestHash(0x31), tronTestHash(2)
			for range 2 {
				err := live()
				if err == nil || !strings.Contains(err.Error(), chaintron.ContractUnreadable) ||
					!strings.Contains(err.Error(), strangerID) || !strings.Contains(err.Error(), "Tron block 2 "+blockHash) {
					t.Fatalf("live task error = %v, want the transaction and block named", err)
				}
			}
			var waits string
			if err := db.Raw(`
				SELECT checkpoint.last_error || ' ' || waiting.block_position || ' ' || waiting.block_hash || ' ' ||
				       waiting.tx_hash || ' ' || COALESCE(waiting.ours::text, 'unknown')
				  FROM chain_sync_checkpoints AS checkpoint
				  JOIN unreadable_transactions_waiting AS waiting ON waiting.blockchain_id = checkpoint.blockchain_id
				 WHERE checkpoint.stream = ?`, chaintron.Stream).Scan(&waits).Error; err != nil ||
				waits != fmt.Sprintf("%s 2 %s %s unknown", chaintron.ContractUnreadable, blockHash, strangerID) {
				t.Fatalf("the scanner waits for %q, %v", waits, err)
			}

			if err := skipUnreadable(t, db, blockchainID, blockHash, strangerID); err != nil {
				t.Fatal(err)
			}
			if err := live(); err != nil {
				t.Fatalf("live task after the skip: %v", err)
			}
			var stored string
			if err := db.Raw(`SELECT (SELECT next_position FROM chain_sync_checkpoints) || ' ' ||
				string_agg(tx_hash, ',') FROM chain_transactions`).Scan(&stored).Error; err != nil {
				t.Fatal(err)
			}
			if stored != "5 "+tronTestHash(0x32) {
				t.Fatalf("the scanner stands at %s, want block 5 with only the tracked transfer", stored)
			}
		})
	}
}

// A failing question leaves the block unread, whatever was skipped before.
func TestADatabaseThatCannotAnswerLeavesTheBlockUnread(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := seedNetwork(t, db)
	skipped := scan.SkippedBy(db, blockchainID)
	unread := scan.Unreadable{Position: 2, BlockHash: tronTestHash(2), TxHash: tronTestHash(0x31),
		Signers: []string{"T1"}}
	ask := func(want bool) {
		t.Helper()
		if got, err := skipped(t.Context(), unread); err != nil || got != want {
			t.Fatalf("skipped = %t, %v, want %t", got, err, want)
		}
	}
	ask(false)
	audit := testutil.ConsoleAuditEvent(t, db, "admin_console.scanners.skip_unreadable", "blockchain", "x",
		map[string]any{})
	testutil.MustExec(t, db, `UPDATE unreadable_transactions SET skip_audit_event_id = ?`, audit)
	ask(true)
	unread.BlockHash = tronTestHash(3)
	ask(false)
	unread.BlockHash = tronTestHash(2)
	testutil.MustExec(t, db, `ALTER TABLE unreadable_transactions RENAME TO gone`)
	if got, err := skipped(t.Context(), unread); err == nil || got {
		t.Fatalf("skipped = %t, %v with no table to ask, want the read failed", got, err)
	}
}

// A row keeps every signer an answer proved, after the skip too, and what the last answer says of the sender; each asking
// stamps it. A skip holds until an answer proves the transaction ours, and from then on no answer takes that back.
func TestASkipHoldsUntilAnAnswerProvesTheTransactionOurs(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := seedNetwork(t, db)
	treasury := tronTestAddress(0x22)
	testutil.BindTreasury(t, db, blockchainID, treasury)
	var asked time.Time
	answer := func(want string, wantSkipped bool, sender string, signers ...string) {
		t.Helper()
		var got bool
		var err error
		testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
			got, err = scan.SkippedBy(runtime, blockchainID)(t.Context(), scan.Unreadable{Position: 2,
				BlockHash: tronTestHash(2), TxHash: tronTestHash(0x31), Signers: signers, Sender: sender})
		})
		if err != nil || got != wantSkipped {
			t.Fatalf("skipped = %t, %v, want %t", got, err, wantSkipped)
		}
		var row struct {
			Shown   string
			AskedAt time.Time
		}
		if err := db.Raw(`SELECT concat((SELECT string_agg(signer, ' ' ORDER BY signer) FROM unnest(signers) AS signer),
			' sent by ', COALESCE(sender, 'unknown')) AS shown, asked_at FROM unreadable_transactions`).Scan(&row).Error; err != nil {
			t.Fatal(err)
		}
		if row.Shown != want || !row.AskedAt.After(asked) {
			t.Fatalf("after %v by %q: %q, asked at %s after %s; want %q and a later time", signers, sender, row.Shown,
				row.AskedAt, asked, want)
		}
		asked = row.AskedAt
	}
	answer(" sent by unknown", false, "")
	answer("T2 sent by T2", false, "T2", "T2")
	answer("T2 sent by unknown", false, "")
	answer("T1 T2 sent by unknown", false, "", "T2", "T1")
	testutil.MustExec(t, db, `UPDATE unreadable_transactions SET skip_audit_event_id = ?`,
		testutil.ConsoleAuditEvent(t, db, "admin_console.scanners.skip_unreadable", "blockchain", "x", map[string]any{}))
	answer("T1 T2 T3 sent by T1", true, "T1", "T3")
	answer("T1 T2 T3 sent by "+treasury, true, treasury)
	answer("T1 T2 T3 "+treasury+" sent by "+treasury, false, treasury, treasury)
	answer("T1 T2 T3 "+treasury+" sent by T1", false, "T1", "T1")
}
