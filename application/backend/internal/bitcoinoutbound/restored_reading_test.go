package bitcoinoutbound

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/ops/opstest"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The old database's payout spends the first; the restored lane would pay it again over the second, the larger, and
// both transactions would confirm.
var oldCoin, newCoin = strings.Repeat("ab", 32), strings.Repeat("cd", 32)

// A network whose scanner is at block 99 and whose treasury holds the old coin.
func newRestoreFixture(t *testing.T) *outboundFixture {
	t.Helper()
	f := newOutboundFixture(t)
	f.fund(t, oldCoin, 0, 900_000)
	mustExec(t, f.db, `UPDATE chain_sync_checkpoints SET next_position = 100, observed_position = 99
		WHERE blockchain_id = ?`, f.blockchainID)
	return f
}

// The next payout due, signed and sent.
func (f *outboundFixture) sendPayout(t *testing.T) PreparedTransaction {
	t.Helper()
	ctx := context.Background()
	prepared, err := f.store.PrepareSignedTransaction(ctx, f.claim(t).Lease, f.signer, f.request())
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	if _, err := f.store.Broadcast(ctx, prepared, 0, func(context.Context, []byte) (SendOutcome, string, error) {
		return SendAccepted, "node-1", nil
	}); err != nil {
		t.Fatalf("broadcast: %v", err)
	}
	return prepared
}

// The restored copy, its recovery begun, with the new coin beside the old one.
func (f *outboundFixture) restoredFrom(t *testing.T, db *gorm.DB) *outboundFixture {
	t.Helper()
	restored := f.on(t, db)
	restored.fund(t, newCoin, 1, 2_000_000)
	restored.beginRecovery(t)
	return restored
}

func (f *outboundFixture) beginRecovery(t *testing.T) {
	t.Helper()
	if err := f.runtime(t, func(runtime *gorm.DB) error {
		_, err := ops.BeginRecovery(context.Background(), runtime, ops.BeginRecoveryRequest{
			RecoveryPoint: time.Now().Add(-time.Minute), Operator: "bob", Reason: "restored from the dump"})
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func (f *outboundFixture) cycle(t *testing.T, node Node) {
	t.Helper()
	if err := f.worker(t, node, &stubFees{rate: 10}).ProcessNext(context.Background()); err != nil {
		t.Fatalf("a payout cycle: %v", err)
	}
}

// The accept and recovery-status both wait for the mempool's reading, or for the transactions it saw.
func (f *outboundFixture) requireAcceptWaitsForTheMempool(t *testing.T, when string, seen ...string) {
	t.Helper()
	waits := "the Bitcoin payout lane has not yet read the node's mempool"
	if len(seen) > 0 {
		waits = "no block the scanner here has read holds it: " + strings.Join(seen, ", ") + ";"
	}
	var refusal *ops.RecoveryRefusal
	if err := f.accept(t); !errors.As(err, &refusal) || refusal.Code != ops.RecoveryNotSettled ||
		!strings.Contains(refusal.Message, waits) {
		t.Fatalf("%s: accept = %v, want it to wait for the mempool's reading", when, err)
	}
	if status := f.recoveryStatus(t); !strings.Contains(status, waits) {
		t.Fatalf("%s: recovery-status does not name the mempool's reading:\n%s", when, status)
	}
}

// Before: a backup taken during an open recovery, its mempool read, brought it back as finished: the accept passed at
// once with the lost database's transaction in the mempool, and the lane paid the payout again.
func TestABackupTakenDuringARecoveryReadsTheMempoolAgain(t *testing.T) {
	t.Parallel()
	f := newRestoreFixture(t)
	f.beginRecovery(t)
	f.ingest(t)
	f.pastTheRecoveryWindow(t)
	f.cycle(t, &mempoolNode{})
	restore := testutil.Dump(t, f.db)
	if err := f.accept(t); err != nil {
		t.Fatalf("accept the first recovery: %v", err)
	}
	opstest.Approve(t, f.db, f.withdrawalID)
	old := f.sendPayout(t)

	restored := f.restoredFrom(t, restore(t))
	node := &mempoolNode{outcome: SendAccepted, spenders: map[string]string{oldCoin + ":0": old.TxID}}
	restored.requireAcceptWaitsForTheMempool(t, "before the lane's first cycle")
	restored.cycle(t, node)
	restored.requireAcceptWaitsForTheMempool(t, "right after recovery-begin")
	restored.ingest(t)
	restored.pastTheRecoveryWindow(t)
	restored.cycle(t, node)
	restored.requireAcceptWaitsForTheMempool(t, "with the old transaction in the mempool", old.TxID)
	if node.calls != 0 {
		t.Fatalf("the restored lane sent %d times", node.calls)
	}
}

// Before: the lane saw the old transaction, its node lost it (a crash keeps no mempool), and the next clean reading let
// the accept pass: the lane paid the payout again, and a block could still take the old transaction.
func TestAnOldTransactionTheNodeLostHoldsTheRecovery(t *testing.T) {
	t.Parallel()
	for _, gone := range []bool{false, true} {
		t.Run(map[bool]string{false: "until a block here holds it", true: "until it is begun again"}[gone], func(t *testing.T) {
			f := newRestoreFixture(t)
			restore := testutil.Dump(t, f.db)
			old := f.sendPayout(t)
			f.landPaid(t, old.TxID, []consolidationCoin{{outpoint: oldCoin + ":0", address: f.treasury, sats: 900_000}}, old.FeeSat)

			restored := f.restoredFrom(t, restore(t))
			restored.ingest(t)
			restored.pastTheRecoveryWindow(t)
			node := &mempoolNode{outcome: SendAccepted, spenders: map[string]string{oldCoin + ":0": old.TxID}}
			restored.cycle(t, node)
			restored.requireAcceptWaitsForTheMempool(t, "with the old transaction in the mempool", old.TxID)
			node.spenders = nil
			restored.cycle(t, node)
			if got := restored.readings(t); got != "1" {
				t.Fatalf("premise: %s readings of the emptied mempool, want one", got)
			}
			restored.requireAcceptWaitsForTheMempool(t, "with the old transaction lost by the node", old.TxID)
			mustExec(t, restored.db, `UPDATE chains SET is_active = FALSE`)
			restored.requireAcceptWaitsForTheMempool(t, "with the family switched off too", old.TxID)
			mustExec(t, restored.db, `UPDATE chains SET is_active = TRUE`)
			if gone {
				restored.beginRecovery(t)
				restored.ingest(t)
				restored.pastTheRecoveryWindow(t)
				restored.requireAcceptWaitsForTheMempool(t, "begun again")
				restored.cycle(t, node)
			} else {
				testutil.Replay(t, f.db, restored.db, f.blockchainID, old.TxID)
				restored.ingest(t)
				restored.pastTheRecoveryWindow(t)
			}
			if err := restored.accept(t); err != nil {
				t.Fatalf("accept: %v", err)
			}
		})
	}
}

// A payout asked for as order-77: queued, or over the automatic limit.
func (f *outboundFixture) askPayout(t *testing.T, status string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	destination, _ := taprootAddress(t, testKey(7))
	mustExec(t, f.db, `
		INSERT INTO withdrawals (id, blockchain_id, chain_asset_id, amount, destination_type, destination_address,
			fee_policy, status, next_attempt_at, requested_by, external_id, approval_reason)
		SELECT ?, ?, ?, 0.005, 'address', ?, 'normal', asked.status, CASE WHEN asked.status = 'queued' THEN now() END,
		       'outbound-test', 'order-77', CASE WHEN asked.status <> 'queued' THEN 'over the automatic limit' END
		  FROM (VALUES (?)) AS asked (status)`, id, f.blockchainID, f.assetID, destination, status)
	return id
}

// Before: the reading was recorded clean once a block took the old transaction out of the mempool, and the accept
// passed though the scanner had not read that block, so nothing listed the transfer and the lane paid the payout again.
func TestAMempoolReadingCountsOnlyOnceTheScannerHasReadItsTip(t *testing.T) {
	t.Parallel()
	f := newRestoreFixture(t)
	restore := testutil.Dump(t, f.db)
	old := f.sendPayout(t)
	f.landPaid(t, old.TxID, []consolidationCoin{{outpoint: oldCoin + ":0", address: f.treasury, sats: 900_000}}, old.FeeSat)

	restored := f.restoredFrom(t, restore(t))
	restored.ingest(t)
	restored.pastTheRecoveryWindow(t)
	// The block that took it, which the scanner here has not read.
	node := &mempoolNode{outcome: SendAccepted}
	if err := f.db.Raw(`SELECT inclusion_position, inclusion_block_hash FROM chain_transactions WHERE tx_hash = ?`,
		old.TxID).Row().Scan(&node.tip.Position, &node.tip.Hash); err != nil {
		t.Fatal(err)
	}
	restored.cycle(t, node)
	if got := restored.readings(t); got != "1" {
		t.Fatalf("premise: %s readings of the clean mempool, want one", got)
	}
	restored.requireAcceptWaitsForTheMempool(t, "with the old transaction in a block the scanner has not read")

	// The scanner reads it: the transfer is listed, and recorded, with the reading that now counts.
	testutil.Replay(t, f.db, restored.db, f.blockchainID, old.TxID)
	restored.ingest(t)
	restored.pastTheRecoveryWindow(t)
	if status := restored.recoveryStatus(t); !strings.Contains(status, old.TxID) {
		t.Fatalf("with the block read, recovery-status does not list the transfer:\n%s", status)
	}
	if err := restored.accept(t); err != nil {
		t.Fatalf("accept: %v", err)
	}
	restored.cycle(t, node)
	if node.calls != 0 {
		t.Fatalf("the restored lane sent %d times", node.calls)
	}
}

// Before: a reading recorded while the old transaction stood in a block stayed good when a reorg of that one block put
// the transaction back into the mempool: the transfer was listed no more, the accept passed and the lane paid again.
func TestAMempoolReadingEndsWithTheBlockItWasTakenAt(t *testing.T) {
	t.Parallel()
	f := newRestoreFixture(t)
	mustExec(t, f.db, `
		INSERT INTO confirmation_policies (id, blockchain_id, version, required_confirmation_count, created_by,
		       change_reason, activated_at)
		SELECT gen_random_uuid(), blockchain_id, version + 1, 2, 'test', 'a depth of two', now()
		  FROM confirmation_policies WHERE blockchain_id = ?`, f.blockchainID)
	restore := testutil.Dump(t, f.db)
	old := f.sendPayout(t)
	f.landPaid(t, old.TxID, []consolidationCoin{{outpoint: oldCoin + ":0", address: f.treasury, sats: 900_000}}, old.FeeSat)

	restored := f.restoredFrom(t, restore(t))
	restored.ingest(t)
	restored.pastTheRecoveryWindow(t)
	// Its block, one deep of the two asked for, is the node's tip and read here.
	transaction := testutil.Replay(t, f.db, restored.db, f.blockchainID, old.TxID)
	mustExec(t, restored.db, `
		UPDATE chain_blocks AS block SET block_time = clock_timestamp(), created_at = clock_timestamp()
		  FROM chain_transactions AS landed WHERE landed.inclusion_block_id = block.id AND landed.id = ?`, transaction)
	mustExec(t, restored.db, `
		UPDATE chain_transactions AS landed
		   SET state = 'confirming', effective_policy_id = policy.id, effective_policy_version = policy.version,
		       required_confirmation_count = 2, current_confirmation_count = 1, remaining_confirmation_count = 1,
		       progress_percent = 50, confirmed_at = NULL, required_position = landed.inclusion_position + 1
		  FROM confirmation_policies AS policy
		 WHERE policy.blockchain_id = landed.blockchain_id AND policy.version = 2 AND landed.id = ?`, transaction)
	node := &mempoolNode{outcome: SendAccepted}
	if err := restored.db.Raw(`SELECT inclusion_position, inclusion_block_hash FROM chain_transactions WHERE id = ?`,
		transaction).Row().Scan(&node.tip.Position, &node.tip.Hash); err != nil {
		t.Fatal(err)
	}
	restored.cycle(t, node)
	var refusal *ops.RecoveryRefusal
	if err := restored.accept(t); !errors.As(err, &refusal) || !strings.Contains(refusal.Message, "is not confirmed yet") ||
		strings.Contains(refusal.Message, "mempool") {
		t.Fatalf("premise: accept = %v, want the unconfirmed transfer alone", err)
	}

	// The scanner rewinds the block and reads its replacement before the lane's next cycle.
	if err := restored.rewind(t, transaction); err != nil {
		t.Fatal(err)
	}
	mustExec(t, restored.db, `UPDATE chain_blocks SET status = 'orphaned', updated_at = clock_timestamp()
		WHERE blockchain_id = ? AND position = ?`, f.blockchainID, node.tip.Position)
	mustExec(t, restored.db, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status)
		VALUES (?, ?, ?, ?, ?, now(), 'canonical')`, uuid.New(), f.blockchainID, node.tip.Position,
		strings.Repeat("77", 32), strings.Repeat("f", 64))
	restored.requireAcceptWaitsForTheMempool(t, "with the block taken back")
	node.tip, node.spenders = Tip{}, map[string]string{oldCoin + ":0": old.TxID}
	restored.cycle(t, node)
	restored.requireAcceptWaitsForTheMempool(t, "with the old transaction back in the mempool", old.TxID)
	restored.landAgain(t, transaction)
	restored.requireAcceptWaitsForTheMempool(t, "with the old transaction in a block no confirmation counted yet", old.TxID)
	if node.calls != 0 {
		t.Fatalf("the restored lane sent %d times", node.calls)
	}
}

// Before: the accept asked for the reading only where the backup held the payout queued. One it held under approval, or
// not at all, was approved or asked for again after the accept and paid twice. So was the network's first payout, which
// left the backup without any, though the lane saw its transaction and said that the recovery stays open. Before the
// lane's first look that one holds nothing, so status sends the operator to an explorer.
func TestTheAcceptWaitsForTheMempoolWhateverTheBackupHoldsOfThePayout(t *testing.T) {
	t.Parallel()
	for _, held := range []string{"waiting for approval", "unknown to the backup", "the network's first"} {
		t.Run(held, func(t *testing.T) {
			f := newRestoreFixture(t)
			// The fixture's own payout is long final: it says only that the network pays.
			mustExec(t, f.db, `UPDATE withdrawals SET status = 'failed', next_attempt_at = NULL, failure_code = 'test',
				failure_message = 'test', completed_at = clock_timestamp() WHERE id = ?`, f.withdrawalID)
			if held == "the network's first" {
				mustExec(t, f.db, `DELETE FROM withdrawals WHERE id = ?`, f.withdrawalID)
			}
			var restore func(*testing.T) *gorm.DB
			if held != "waiting for approval" {
				restore = testutil.Dump(t, f.db)
				f.askPayout(t, "queued")
			} else {
				payout := f.askPayout(t, "needs_approval")
				restore = testutil.Dump(t, f.db)
				testutil.WithTriggersDisabled(t, f.db, "withdrawals", func(tx *gorm.DB) {
					mustExec(t, tx, `UPDATE withdrawals SET status = 'queued', next_attempt_at = now(),
						approval_reason = NULL WHERE id = ?`, payout)
				})
			}
			old := f.sendPayout(t)

			restored := f.restoredFrom(t, restore(t))
			restored.ingest(t)
			restored.pastTheRecoveryWindow(t)
			if held != "the network's first" {
				restored.requireAcceptWaitsForTheMempool(t, "before the lane's first reading")
			} else if status := restored.recoveryStatus(t); !strings.Contains(status, "Before recovery-accept:\n  - on Bitcoin "+
				"outbound test look at the treasury address "+f.treasury+" on an explorer") ||
				!strings.Contains(status, "shows none\n  nothing holds it: recovery-accept") {
				t.Fatalf("recovery-status does not send the operator to an explorer first:\n%s", status)
			}
			node := &mempoolNode{outcome: SendAccepted}
			node.tip = Tip{Position: 100, Hash: strings.Repeat("66", 32)}
			restored.cycle(t, node)
			restored.requireAcceptWaitsForTheMempool(t, "with a clean mempool at a block the scanner has not read")
			node.tip, node.spenders = Tip{}, map[string]string{oldCoin + ":0": old.TxID}
			restored.cycle(t, node)
			restored.requireAcceptWaitsForTheMempool(t, "with the old transaction in the mempool", old.TxID)
			// Switched off, its lane would pay the payout again once it is on.
			mustExec(t, restored.db, `UPDATE chains SET is_active = FALSE`)
			restored.requireAcceptWaitsForTheMempool(t, "with the family switched off after it was seen", old.TxID)
		})
	}
}

// Before: Core answers while it still loads its saved mempool, at the tip it had, so a restarted node read as clean: the
// accept passed and the lane paid again beside the old transaction, loaded a moment later.
func TestANodeStillLoadingItsMempoolGivesNoReading(t *testing.T) {
	t.Parallel()
	for _, under := range []bool{false, true} {
		t.Run(map[bool]string{false: "restarted before the reading", true: "restarted under it"}[under], func(t *testing.T) {
			f := newRestoreFixture(t)
			restore := testutil.Dump(t, f.db)
			old := f.sendPayout(t)
			restored := f.restoredFrom(t, restore(t))
			restored.ingest(t)
			restored.pastTheRecoveryWindow(t)
			var loading, restarts atomic.Bool
			loading.Store(!under)
			restarts.Store(under)
			node := coreNode(t, func(method string, params json.RawMessage) string {
				switch method {
				case "getblockchaininfo":
					return `{"blocks":5,"bestblockhash":"` + strings.Repeat("22", 32) + `"}`
				case "getmempoolinfo":
					return fmt.Sprintf(`{"loaded":%t}`, !loading.Load())
				}
				if restarts.Swap(false) {
					loading.Store(true)
				}
				var asked [][]map[string]any
				if err := json.Unmarshal(params, &asked); err != nil {
					return "null"
				}
				for _, coin := range asked[0] {
					if coin["txid"] == oldCoin && !loading.Load() {
						coin["spendingtxid"] = old.TxID
					}
				}
				answer, _ := json.Marshal(asked[0])
				return string(answer)
			})
			// One worker: it keeps where its reading stopped.
			worker := restored.worker(t, node, &stubFees{rate: 10})
			for _, step := range []struct {
				when string
				seen []string
			}{{"while the node loads its mempool", nil}, {"once it holds the old transaction", []string{old.TxID}}} {
				if err := worker.ProcessNext(context.Background()); err != nil {
					t.Fatal(err)
				}
				if got := restored.readings(t); got != "0" {
					t.Fatalf("%s: a clean reading is recorded", step.when)
				}
				restored.requireAcceptWaitsForTheMempool(t, step.when, step.seen...)
				loading.Store(false)
			}
		})
	}
}

// Answers its tip this many times, then refuses it, or runs out of the time the reading has.
type tiplessNode struct {
	mempoolNode
	answers   int
	outOfTime context.CancelFunc
}

func (n *tiplessNode) Tip(ctx context.Context) (Tip, error) {
	if n.answers--; n.answers >= 0 {
		return n.mempoolNode.Tip(ctx)
	}
	if n.outOfTime != nil {
		n.outOfTime()
		return Tip{}, ctx.Err()
	}
	return Tip{}, errors.New("still loading")
}

// The pages a reading keeps may be a restarted node's, answered while it loaded: once it refuses its tip they are read
// again. One that only ran out of time keeps its place, or a large treasury's reading would never end.
func TestAReadingKeepsItsPlaceOnlyWhenItRanOutOfTime(t *testing.T) {
	t.Parallel()
	f := newRestoreFixture(t)
	f.beginRecovery(t)
	f.ingest(t)
	f.pastTheRecoveryWindow(t)
	for _, tc := range []struct {
		when            string
		answers, placed int
	}{{"before its pages", 0, 500}, {"after its one coin", 1, 1}} {
		for _, outOfTime := range []bool{false, true} {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			node, from, want := &tiplessNode{answers: tc.answers}, MempoolPosition{page: 7, read: 500}, 0
			if outOfTime {
				node.outOfTime, want = cancel, tc.placed
			}
			if _, err := f.store.ReadRecoveryMempool(ctx, f.blockchainID, node, &from); err == nil ||
				from.read != want || from.page != 7 {
				t.Fatalf("no tip %s, out of time %v: %v, the position is %+v, want %d coins read", tc.when, outOfTime,
					err, from, want)
			}
		}
	}
}

func (f *outboundFixture) cli(t *testing.T, args ...string) string {
	t.Helper()
	var out strings.Builder
	if err := f.runtime(t, func(runtime *gorm.DB) error {
		return ops.Run(context.Background(), runtime, ops.Dependencies{}, &out, args)
	}); err != nil {
		t.Fatalf("%v: %v\n%s", args, err, out.String())
	}
	return out.String()
}

// Before: the lane saw the old transaction and the node lost it; a failover or a second restore then replaced the
// recovery that waited for it, the accept passed and the lane paid again. The recovery on another cluster takes over
// what the first one saw; begun again on the same cluster, by a person's word, it names what it no longer waits for.
func TestARecoveryOnAnotherClusterStillWaitsForWhatTheFirstOneSaw(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"the api starts after a failover", "recovery-begin after a failover",
		"a backup taken during the recovery"} {
		t.Run(how, func(t *testing.T) {
			f := newRestoreFixture(t)
			testutil.WithTriggersDisabled(t, f.db, "withdrawals", func(tx *gorm.DB) {
				mustExec(t, tx, `UPDATE withdrawals SET created_at = now() - interval '3 hours' WHERE id = ?`, f.withdrawalID)
			})
			restore := testutil.Dump(t, f.db)
			old := f.sendPayout(t)
			restored := f.restoredFrom(t, restore(t))
			settle := func(node Node) {
				restored.ingest(t)
				restored.pastTheRecoveryWindow(t)
				restored.cycle(t, node)
			}
			node := &mempoolNode{outcome: SendAccepted, spenders: map[string]string{oldCoin + ":0": old.TxID}}
			settle(node)
			restored.requireAcceptWaitsForTheMempool(t, "seen", old.TxID)
			node.spenders = nil

			another := func() { mustExec(t, restored.db, `UPDATE database_identities SET timeline = timeline + 1`) }
			begin := []string{"recovery-begin", "-recovery-point", time.Now().Add(-time.Minute).UTC().Format(time.RFC3339),
				"-operator", "bob", "-reason", "status said so"}
			switch how {
			case "the api starts after a failover":
				another()
				if err := restored.runtime(t, func(runtime *gorm.DB) error {
					hold, err := ops.GuardDatabaseIdentity(context.Background(), runtime)
					if err == nil && (hold == nil || hold.OpenedBy != "fiatless:startup") {
						return fmt.Errorf("the guard answered %+v", hold)
					}
					return err
				}); err != nil {
					t.Fatal(err)
				}
			case "recovery-begin after a failover":
				another()
				if out := restored.cli(t, begin...); strings.Contains(out, old.TxID) {
					t.Fatalf("recovery-begin on another cluster names %s as forgotten:\n%s", old.TxID, out)
				}
			case "a backup taken during the recovery":
				restored = restored.on(t, testutil.Dump(t, restored.db)(t))
				another()
				restored.cli(t, begin...)
			}
			restored.requireAcceptWaitsForTheMempool(t, "before a reading of its own", old.TxID)
			settle(node)
			restored.requireAcceptWaitsForTheMempool(t, "after a clean reading of its own", old.TxID)
			_, err := opstest.Fail(t, restored.db, f.withdrawalID)
			opstest.RequireRefusal(t, err, ops.PayoutApprovalWhileRecover, "Fail payout")
			// Switched off, nothing here reads its block: the status says what ends the wait.
			mustExec(t, restored.db, `UPDATE chains SET is_active = FALSE`)
			if status := restored.recoveryStatus(t); !strings.Contains(status, "The network does not run here: run it "+
				"until its scanner has read the block that holds the transaction") {
				t.Fatalf("recovery-status with the family off:\n%s", status)
			}
			mustExec(t, restored.db, `UPDATE chains SET is_active = TRUE`)

			out := restored.cli(t, begin...)
			if !strings.Contains(out, "The closed recovery waited for these transactions") || !strings.Contains(out,
				"Bitcoin outbound test "+old.TxID) {
				t.Fatalf("recovery-begin on the same cluster does not name %s:\n%s", old.TxID, out)
			}
			settle(node)
			if err := restored.accept(t); err != nil {
				t.Fatalf("accept, begun again by a person: %v", err)
			}
			if node.calls != 0 {
				t.Fatalf("the restored lane sent %d times", node.calls)
			}
		})
	}
}
