package bitcoinoutbound

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/bitcoinutxo"
	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A page of the treasury's history walk as the page writer writes it: an older transaction paying the treasury, in a
// block below the UTXO ingester's cursor, and the replay cursor pulled back to that block in the page's transaction.
func (f *outboundFixture) historyPage(t *testing.T, txid string, position, sats int64) {
	t.Helper()
	blockID, blockHash := uuid.New(), fmt.Sprintf("%062x%02x", 0xa8, position)
	mustExec(t, f.db, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status)
		VALUES (?, ?, ?, ?, ?, now(), 'canonical')`,
		blockID, f.blockchainID, position, blockHash, strings.Repeat("a9", 32))
	var policyID uuid.UUID
	if err := f.db.Raw(`SELECT policy_id FROM confirmation_policy_heads WHERE blockchain_id = ?`,
		f.blockchainID).Row().Scan(&policyID); err != nil {
		t.Fatal(err)
	}
	transactionID, eventID := uuid.New(), uuid.New()
	mustExec(t, f.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash,
			state, succeeded, fee, raw_fee, effective_policy_id, effective_policy_version,
			required_confirmation_count, current_confirmation_count, remaining_confirmation_count,
			progress_percent, confirmed_at, confirmation_calculated_at, scanner_stale, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, 'confirmed', true, 0.00001, '1000', ?, 1, 1, 1, 0, 100,
			now(), now(), false, now(), now())`,
		transactionID, f.blockchainID, txid, blockID, position, blockHash, policyID)
	mustExec(t, f.db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash, event_key, tx_id, chain_transaction_id,
			event_kind, source, status, finality, allowlist_revision, event_time
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'bitcoin_transfer', 'node', 'canonical', 'confirmed', 1, now())`,
		eventID, f.blockchainID, blockID, position, blockHash, txid, txid, transactionID)
	mustExec(t, f.db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address, amount, raw_amount, kind
		) VALUES (?, ?, ?, 'out:0', 0, ?, ?, trim_scale(?::numeric / 100000000), ?, 'balance_delta')`,
		uuid.New(), f.blockchainID, eventID, f.assetID, f.treasury, sats, strconv.FormatInt(sats, 10))
	if err := f.db.Transaction(func(tx *gorm.DB) error {
		return bitcoinutxo.ReplayFrom(tx, f.blockchainID, position)
	}); err != nil {
		t.Fatal(err)
	}
}

// The network's main wallet, the treasury, with its history walk in this state.
func (f *outboundFixture) treasuryWalk(t *testing.T, status string) uuid.UUID {
	t.Helper()
	meta := uuid.New()
	testutil.SeedCustodyRoot(t, f.db, meta, f.blockchainID, f.treasury)
	switch status {
	case "completed":
		f.treasuryWalked(t)
	case "failed":
		mustExec(t, f.db, `
			UPDATE wallet_meta SET history_sync_status = 'failed', history_sync_failure_code = 'history_provider_failed',
			       history_sync_failure_message = 'the index stopped answering'
			 WHERE id = ?`, meta)
	default:
		mustExec(t, f.db, `UPDATE wallet_meta SET history_sync_status = ? WHERE id = ?`, status, meta)
	}
	return meta
}

// The treasury's history walk completes, now, as the history lane records it.
func (f *outboundFixture) treasuryWalked(t *testing.T) {
	t.Helper()
	mustExec(t, f.db, `
		UPDATE wallet_meta SET history_sync_status = 'completed', history_sync_completed_at = clock_timestamp(),
		       history_sync_failure_code = NULL, history_sync_failure_message = NULL
		 WHERE blockchain_id = ?`, f.blockchainID)
}

// The reading as the api's role runs it.
func (f *outboundFixture) readAsRuntime(t *testing.T, reader MempoolReader, from *MempoolPosition) (string, error) {
	t.Helper()
	var spender string
	err := f.runtime(t, func(runtime *gorm.DB) error {
		store, err := NewStore(runtime)
		if err != nil {
			return err
		}
		spender, err = store.ReadRecoveryMempool(context.Background(), f.blockchainID, reader, from)
		return err
	})
	return spender, err
}

func (f *outboundFixture) recoveryStatus(t *testing.T) string {
	t.Helper()
	var status strings.Builder
	if err := f.runtime(t, func(runtime *gorm.DB) error {
		return ops.PrintRecoveryStatus(context.Background(), runtime, &status)
	}); err != nil {
		t.Fatal(err)
	}
	return status.String()
}

// The networks read clean: a row with no tip says that a transaction of the old database is still in the mempool.
func (f *outboundFixture) readings(t *testing.T) string {
	t.Helper()
	return f.scalar(t, `SELECT count(tip_hash)::text FROM recovery_send_readings`)
}

const historyOwed = "on Bitcoin outbound test the treasury's history walk still owes coins"

// Before: with a history page imported and not replayed, the reading recorded itself, never asked about the coin the
// replay then added and the old database's send spent, and the accept let the payout go out again. Now it waits.
func TestTheRecoveryMempoolReadingWaitsForTheHistoryTheIngesterOwes(t *testing.T) {
	t.Parallel()
	for _, replayFirst := range []bool{false, true} {
		t.Run(map[bool]string{false: "history owed", true: "history replayed first"}[replayFirst], func(t *testing.T) {
			f := newOutboundFixture(t)
			ctx := context.Background()
			f.treasuryCoins(t, 3)
			// A coin the live ingester read: the restored lane would pay with it, beside the old database's send.
			f.fund(t, strings.Repeat("cd", 32), 1, 2_000_000)
			if _, err := ops.BeginRecovery(ctx, f.db, ops.BeginRecoveryRequest{
				RecoveryPoint: time.Now().Add(-time.Minute), Operator: "bob", Reason: "restored"}); err != nil {
				t.Fatal(err)
			}
			f.ingest(t)
			history, stranger := strings.Repeat("a7", 32), strings.Repeat("e9", 32)
			f.historyPage(t, history, 3, 900_000)
			f.pastTheRecoveryWindow(t)
			// The old database spent the history's coin in a transaction still in the mempool.
			node := &mempoolNode{outcome: SendAccepted,
				spenders: map[string]string{history + ":0": stranger}}
			if replayFirst {
				f.ingest(t)
			} else {
				if spender, err := f.readAsRuntime(t, node, nil); err != nil || spender != "" || node.asked != 0 ||
					f.readings(t) != "0" {
					t.Fatalf("with a history page not replayed: spender %q (%v) after %d coins, %s readings", spender,
						err, node.asked, f.readings(t))
				}
				if status := f.recoveryStatus(t); !strings.Contains(status,
					historyOwed+", and one may be a coin the old database spent, so that mempool reading waits: its "+
						"UTXO ingester replays blocks 3 to 6") {
					t.Fatalf("recovery-status does not name the history the ingester owes:\n%s", status)
				}
				f.ingest(t)
			}
			if spender, err := f.readAsRuntime(t, node, nil); err != nil || spender != stranger ||
				f.readings(t) != "0" {
				t.Fatalf("with the history replayed: spender %q (%v), %s readings, want the stranger", spender, err,
					f.readings(t))
			}
			var refusal *ops.RecoveryRefusal
			if err := f.accept(t); !errors.As(err, &refusal) || refusal.Code != ops.RecoveryNotSettled {
				t.Fatalf("accept with the old database's send pending = %v, want %s", err, ops.RecoveryNotSettled)
			}
			if err := f.worker(t, node, &stubFees{rate: 10}).ProcessNext(ctx); err != nil || node.calls != 0 {
				t.Fatalf("a payout cycle during the recovery: %v, %d sends", err, node.calls)
			}
		})
	}
}

// A treasury whose history walk has not completed, whether not yet started, running or failed, may still owe a coin
// the old database spent: the reading waits for it, and recovery-status names the walk and its door.
func TestTheRecoveryMempoolReadingWaitsForTheTreasurysHistoryWalk(t *testing.T) {
	t.Parallel()
	for _, walk := range []struct{ status, named string }{
		{"pending", "the walk is pending (fiatless history shows it)"},
		{"running", "the walk is running (fiatless history shows it)"},
		{"failed", "the walk failed: fix its cause (fiatless history names it), then history-resume -wallet "},
	} {
		t.Run(walk.status, func(t *testing.T) {
			f := newOutboundFixture(t)
			f.treasuryCoins(t, 3)
			meta := f.treasuryWalk(t, walk.status)
			if _, err := ops.BeginRecovery(context.Background(), f.db, ops.BeginRecoveryRequest{
				RecoveryPoint: time.Now().Add(-time.Minute), Operator: "bob", Reason: "restored"}); err != nil {
				t.Fatal(err)
			}
			f.ingest(t)
			f.pastTheRecoveryWindow(t)
			node := &mempoolNode{}
			if spender, err := f.readAsRuntime(t, node, nil); err != nil || spender != "" || node.asked != 0 ||
				f.readings(t) != "0" {
				t.Fatalf("with the treasury's walk %s: spender %q (%v) after %d coins, %s readings", walk.status,
					spender, err, node.asked, f.readings(t))
			}
			named := historyOwed + ", and one may be a coin the old database spent, so that mempool reading waits: " +
				walk.named
			if walk.status == "failed" {
				named += meta.String()
			}
			if status := f.recoveryStatus(t); !strings.Contains(status, named+"\n") {
				t.Fatalf("recovery-status does not name the walk:\n%s", status)
			}
			var refusal *ops.RecoveryRefusal
			if err := f.accept(t); !errors.As(err, &refusal) || !strings.Contains(refusal.Message,
				"the treasury's history walk owes no coin (recovery-status names what it still owes)") {
				t.Fatalf("the accept's refusal does not name the treasury's history walk: %v", err)
			}
			f.treasuryWalked(t)
			if spender, err := f.readAsRuntime(t, node, nil); err != nil || spender != "" || node.asked != 3 ||
				f.readings(t) != "1" {
				t.Fatalf("once the walk completed: spender %q (%v) after %d of 3 coins, %s readings", spender, err,
					node.asked, f.readings(t))
			}
		})
	}
}

// With no payout ever asked for there, or its family off and none waiting, the accept does not wait for the network's
// reading, and status names no wait for it. An explorer is named where the family is on.
func TestRecoveryStatusNamesTheTreasurysWalkOnlyWhereTheAcceptWaitsForTheReading(t *testing.T) {
	t.Parallel()
	for _, off := range []bool{false, true} {
		f := newOutboundFixture(t)
		if off {
			mustExec(t, f.db, `UPDATE withdrawals SET status = 'failed', next_attempt_at = NULL, failure_code = 'test',
				failure_message = 'test', completed_at = clock_timestamp() WHERE id = ?`, f.withdrawalID)
			mustExec(t, f.db, `UPDATE chains SET is_active = FALSE`)
		} else {
			mustExec(t, f.db, `DELETE FROM withdrawals WHERE id = ?`, f.withdrawalID)
		}
		f.treasuryWalk(t, "pending")
		if _, err := ops.BeginRecovery(context.Background(), f.db, ops.BeginRecoveryRequest{
			RecoveryPoint: time.Now().Add(-time.Minute), Operator: "bob", Reason: "restored"}); err != nil {
			t.Fatal(err)
		}
		f.ingest(t)
		f.pastTheRecoveryWindow(t)
		// The floor's line keeps the list of what the accept waits for non-empty.
		if status := f.recoveryStatus(t); strings.Contains(status, historyOwed) ||
			strings.Contains(status, "look at the treasury address "+f.treasury) == off ||
			!strings.Contains(status, "Before recovery-accept:\n  - no deposit index floor is set on Bitcoin outbound test") {
			t.Fatalf("family off %v: recovery-status names a wait for the reading:\n%s", off, status)
		}
	}
}

// A reading cut short keeps its position only over the coin set it began on: a history page landing while it waits,
// or a walk that completed in between, may add a coin before the position, so it starts over at the first coin. So does
// a block found in between: it may have taken a transaction out of the mempool the first page did not show.
func TestAResumedRecoveryMempoolReadingStartsOverWhenTheTreasurysHistoryMoves(t *testing.T) {
	t.Parallel()
	for _, moved := range []string{"nothing moves", "a history page lands", "a walk completes", "a block is found"} {
		t.Run(moved, func(t *testing.T) {
			f := newOutboundFixture(t)
			if moved != "a history page lands" {
				f.treasuryWalk(t, "completed")
			}
			f.treasuryCoins(t, 1_200)
			if _, err := ops.BeginRecovery(context.Background(), f.db, ops.BeginRecoveryRequest{
				RecoveryPoint: time.Now().Add(-time.Minute), Operator: "bob", Reason: "restored"}); err != nil {
				t.Fatal(err)
			}
			f.ingest(t)
			f.pastTheRecoveryWindow(t)
			from := &MempoolPosition{}
			if _, err := f.readAsRuntime(t, &cuttingNode{pages: 1}, from); !errors.Is(err, context.DeadlineExceeded) ||
				from.read != mempoolReadingPage {
				t.Fatalf("a reading cut after its first page: %v, %d coins kept", err, from.read)
			}
			if moved == "nothing moves" {
				// Over the walk it began on, it reads on past its first page and records.
				node := &cuttingNode{pages: 1_000}
				if spender, err := f.readAsRuntime(t, node, from); err != nil || spender != "" ||
					node.asked != 1_200-mempoolReadingPage || f.readings(t) != "1" {
					t.Fatalf("resumed over the same walk: spender %q (%v) after %d coins, %s readings", spender, err,
						node.asked, f.readings(t))
				}
				return
			}
			if moved == "a block is found" {
				tip := Tip{Position: 6, Hash: strings.Repeat("66", 32)}
				node := &cuttingNode{pages: 1_000, tip: tip}
				if spender, err := f.readAsRuntime(t, node, from); err != nil || spender != "" || node.asked != 1_200 ||
					f.readings(t) != "1" {
					t.Fatalf("resumed at another tip: spender %q (%v) after %d of 1200 coins, %s readings", spender, err,
						node.asked, f.readings(t))
				}
				return
			}
			// The history's coin is the treasury's largest: it sorts before the first page.
			history, stranger := strings.Repeat("a7", 32), strings.Repeat("e9", 32)
			f.historyPage(t, history, 3, 900_000)
			if moved == "a history page lands" {
				waiting := &cuttingNode{pages: 1_000}
				if spender, err := f.readAsRuntime(t, waiting, from); err != nil || spender != "" ||
					waiting.asked != 0 || *from != (MempoolPosition{}) {
					t.Fatalf("with the page not replayed: spender %q (%v) after %d coins, position %+v", spender, err,
						waiting.asked, *from)
				}
				f.ingest(t)
			} else {
				// All of it between two cycles: the reading never sees the history owed.
				f.ingest(t)
				f.treasuryWalked(t)
			}
			node := &cuttingNode{pages: 1_000, spenders: map[string]string{history + ":0": stranger}}
			if spender, err := f.readAsRuntime(t, node, from); err != nil || spender != stranger ||
				f.readings(t) != "0" {
				t.Fatalf("after %s: spender %q (%v) after %d coins, %s readings, want the stranger", moved, spender,
					err, node.asked, f.readings(t))
			}
		})
	}
}

// Asks before each answer what happens beside the reading.
type besideNode struct {
	mempoolNode
	beside func()
}

func (n *besideNode) MempoolSpenders(ctx context.Context, outpoints []Outpoint) ([]string, error) {
	if n.beside != nil {
		n.beside()
		n.beside = nil
	}
	return n.mempoolNode.MempoolSpenders(ctx, outpoints)
}

// The statement that records the reading checks the coin set again: a history page imported, or a walk completed,
// while the last page was asked leaves it unrecorded, to be read again from the first coin. So does a block found then.
func TestTheRecoveryMempoolReadingIsNotRecordedOverHistoryThatMovedWhileItRead(t *testing.T) {
	t.Parallel()
	for _, moved := range []string{"a history page lands", "a walk completes", "a block is found"} {
		t.Run(moved, func(t *testing.T) {
			f := newOutboundFixture(t)
			f.treasuryWalk(t, "completed")
			f.treasuryCoins(t, 3)
			if _, err := ops.BeginRecovery(context.Background(), f.db, ops.BeginRecoveryRequest{
				RecoveryPoint: time.Now().Add(-time.Minute), Operator: "bob", Reason: "restored"}); err != nil {
				t.Fatal(err)
			}
			f.ingest(t)
			f.pastTheRecoveryWindow(t)
			node := &besideNode{}
			node.beside = func() {
				switch moved {
				case "a history page lands":
					f.historyPage(t, strings.Repeat("a7", 32), 3, 900_000)
				case "a walk completes":
					f.treasuryWalked(t)
				default:
					node.tip = Tip{Position: 6, Hash: strings.Repeat("66", 32)}
				}
			}
			from := &MempoolPosition{}
			if spender, err := f.readAsRuntime(t, node, from); err != nil || spender != "" || node.asked != 3 ||
				f.readings(t) != "0" || *from != (MempoolPosition{}) {
				t.Fatalf("with %s while it read: spender %q (%v) after %d of 3 coins, %s readings, position %+v", moved,
					spender, err, node.asked, f.readings(t), *from)
			}
		})
	}
}

// An attacker's dust at the treasury: coins of one amount.
func (f *outboundFixture) dustCoins(t *testing.T, count int, sats int64) {
	t.Helper()
	mustExec(t, f.db, `
		INSERT INTO bitcoin_utxos (id, blockchain_id, txid, vout, address, script_pubkey, amount_sat,
		                           observed_block_id, observed_position, chain_transaction_id, status)
		SELECT gen_random_uuid(), ?, lpad(to_hex(n), 64, '0'), 0, ?, ?, ?, ?, 5, ?, 'available'
		  FROM generate_series(1, ?) AS n`, f.blockchainID, f.treasury, f.script, sats, f.blockID, f.chainTxID, count)
}

// Rows the plan's scans returned or filtered out.
func scannedRows(node map[string]any) float64 {
	total := 0.0
	if kind, _ := node["Node Type"].(string); strings.HasSuffix(kind, "Scan") {
		rows, _ := node["Actual Rows"].(float64)
		loops, _ := node["Actual Loops"].(float64)
		removed, _ := node["Rows Removed by Filter"].(float64)
		total += rows*loops + removed
	}
	children, _ := node["Plans"].([]any)
	for _, child := range children {
		if plan, ok := child.(map[string]any); ok {
			total += scannedRows(plan)
		}
	}
	return total
}

// Before: the page's keyset sought on the amount alone, so over dust of one amount each page read the run's earlier
// coins again, and the reading grew with the square of the dust. Now a page reads its own coins only, in the plan
// PostgreSQL makes for the values and in the generic plan a prepared statement settles on.
func TestARecoveryMempoolReadingPageReadsOnlyItsOwnCoinsOverDustOfOneAmount(t *testing.T) {
	t.Parallel()
	const coins = 20_000
	f := newOutboundFixture(t)
	f.dustCoins(t, coins, 330)
	mustExec(t, f.db, `ANALYZE bitcoin_utxos`)
	page := mempoolReadingPage
	numbered := treasuryCoinPage
	for i := 1; strings.Contains(numbered, "?"); i++ {
		numbered = strings.Replace(numbered, "?", "$"+strconv.Itoa(i), 1)
	}
	for _, offset := range []int{coins / 10, coins / 2, coins - 2*page} {
		var at uuid.UUID
		if err := f.db.Raw(`SELECT id FROM bitcoin_utxos WHERE address = ? ORDER BY amount_sat DESC, id OFFSET ? LIMIT 1`,
			f.treasury, offset).Row().Scan(&at); err != nil {
			t.Fatal(err)
		}
		args := []any{f.blockchainID, f.treasury, "available", int64(330), at, page,
			f.blockchainID, f.treasury, "available", int64(330), page, page}
		for _, generic := range []bool{false, true} {
			var plan []string
			if err := f.db.Connection(func(conn *gorm.DB) error {
				if !generic {
					return conn.Raw(`EXPLAIN (ANALYZE, FORMAT JSON) `+treasuryCoinPage, args...).Scan(&plan).Error
				}
				if err := conn.Exec(`PREPARE coin_page AS ` + numbered).Error; err != nil {
					return err
				}
				defer conn.Exec(`DEALLOCATE coin_page`)
				defer conn.Exec(`RESET plan_cache_mode`)
				if err := conn.Exec(`SET plan_cache_mode = force_generic_plan`).Error; err != nil {
					return err
				}
				return conn.Raw(fmt.Sprintf(`EXPLAIN (ANALYZE, FORMAT JSON) EXECUTE coin_page(
					'%s', '%s', 'available', 330, '%s', %d, '%s', '%s', 'available', 330, %d, %d)`,
					f.blockchainID, f.treasury, at, page, f.blockchainID, f.treasury, page, page)).Scan(&plan).Error
			}); err != nil {
				t.Fatal(err)
			}
			var parsed []struct {
				Plan map[string]any `json:"Plan"`
			}
			if err := json.Unmarshal([]byte(plan[0]), &parsed); err != nil {
				t.Fatal(err)
			}
			if scanned := scannedRows(parsed[0].Plan); scanned > float64(2*page) {
				t.Fatalf("a page past %d coins of one amount (generic plan %v) scanned %.0f rows for its %d", offset,
					generic, scanned, page)
			}
		}
	}
}

func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &logs
}

// Stalls on a call larger than it answers in time, as a slow node does past the reading's share.
type slowNode struct {
	mempoolNode
	most int
}

func (n *slowNode) MempoolSpenders(ctx context.Context, outpoints []Outpoint) ([]string, error) {
	if len(outpoints) > n.most {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return n.mempoolNode.MempoolSpenders(ctx, outpoints)
}

// Before: a node whose one call outlasted the reading's share never answered a page, and the recovery waited for good.
// Now a cycle whose first call is cut asks half as many outpoints a call the next time, down to one, and logs it.
func TestARecoveryMempoolReadingHalvesItsPageWhenACallAloneOutlastsItsShare(t *testing.T) {
	f := newOutboundFixture(t)
	f.treasuryCoins(t, 400)
	if _, err := ops.BeginRecovery(context.Background(), f.db, ops.BeginRecoveryRequest{
		RecoveryPoint: time.Now().Add(-time.Minute), Operator: "bob", Reason: "restored"}); err != nil {
		t.Fatal(err)
	}
	f.ingest(t)
	f.pastTheRecoveryWindow(t)
	budget := mempoolReadingBudget
	mempoolReadingBudget = time.Second
	t.Cleanup(func() { mempoolReadingBudget = budget })
	logs := captureLogs(t)
	node := &slowNode{most: mempoolReadingPage / 4}
	worker := f.worker(t, node, &stubFees{rate: 10})
	// Two cut cycles halve the call to what the node answers; the cycles after read on, a page or more each.
	for cycle := 0; cycle < 6 && f.readings(t) == "0"; cycle++ {
		run, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		worker.readRecoveryMempool(run)
		cancel()
	}
	if node.asked != 400 || f.readings(t) != "1" ||
		!strings.Contains(logs.String(), "outpoints_per_call="+strconv.Itoa(mempoolReadingPage/2)) ||
		!strings.Contains(logs.String(), "outpoints_per_call="+strconv.Itoa(mempoolReadingPage/4)) {
		t.Fatalf("after six cycles: %d of 400 coins answered, %s readings, logged %q", node.asked, f.readings(t),
			logs.String())
	}
}
