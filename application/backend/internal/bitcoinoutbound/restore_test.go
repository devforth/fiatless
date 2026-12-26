package bitcoinoutbound

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A node whose mempool holds the transactions spending the outpoints named, and that takes every send.
type mempoolNode struct {
	stubNode
	spenders map[string]string
	// Outpoints asked about.
	asked int
}

func (n *mempoolNode) MempoolSpenders(_ context.Context, outpoints []Outpoint) ([]string, error) {
	n.asked += len(outpoints)
	var found []string
	for _, outpoint := range outpoints {
		if spender, ok := n.spenders[outpoint.TxID+":"+strconv.FormatUint(uint64(outpoint.Vout), 10)]; ok {
			found = append(found, spender)
		}
	}
	return found, nil
}

// The same network on another database: a restored copy.
func (f *outboundFixture) on(t *testing.T, db *gorm.DB) *outboundFixture {
	t.Helper()
	restored := *f
	store, err := NewStore(db)
	if err != nil {
		t.Fatal(err)
	}
	restored.db, restored.store = db, store
	return &restored
}

// The payout's transaction confirmed as the scanner and the UTXO ingester record it: the coins in, the amount to the
// destination, the change back, the fee the decoder computes.
func (f *outboundFixture) landPaid(t *testing.T, txid string, coins []consolidationCoin, feeSat int64) {
	t.Helper()
	in := int64(0)
	for _, coin := range coins {
		in += coin.sats
	}
	destination := f.scalar(t, `SELECT destination_address FROM withdrawals WHERE id = ?`, f.withdrawalID)
	outputs := []treasuryOutput{{address: destination, sats: 500_000}}
	if change := in - 500_000 - feeSat; change > 0 {
		outputs = append(outputs, treasuryOutput{address: f.treasury, sats: change})
	}
	spend := f.landSpend(t, txid, coins, outputs)
	mustExec(t, f.db, `UPDATE chain_transactions SET fee = trim_scale(?::numeric / 100000000), raw_fee = ? WHERE id = ?`,
		feeSat, strconv.FormatInt(feeSat, 10), spend)
	f.drainConfirmations(t)
	f.ingest(t)
}

func (f *outboundFixture) runtime(t *testing.T, door func(*gorm.DB) error) error {
	t.Helper()
	var err error
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) { err = door(runtime) })
	return err
}

// The recovery's first minutes are behind the scanner and the UTXO ingester: every block was made after them.
func (f *outboundFixture) pastTheRecoveryWindow(t *testing.T) {
	t.Helper()
	testutil.RecoveryPastItsMargin(t, f.db)
	mustExec(t, f.db, `UPDATE chain_blocks SET block_time = (SELECT opened_at FROM recovery_holds WHERE accepted_at IS NULL)
		+ interval '5 minutes 1 second' WHERE blockchain_id = ?`, f.blockchainID)
	mustExec(t, f.db, `UPDATE chain_sync_checkpoints SET last_successful_scan_at = clock_timestamp(),
		node_heads_observed_at = clock_timestamp() WHERE blockchain_id = ?`, f.blockchainID)
}

func (f *outboundFixture) accept(t *testing.T) error {
	t.Helper()
	return f.runtime(t, func(runtime *gorm.DB) error {
		_, _, err := ops.AcceptRecovery(context.Background(), runtime, ops.AcceptRecoveryRequest{
			Operator: "alice", Reason: "every transfer decided"})
		return err
	})
}

const payoutPostings = `
	SELECT w.status || ' ' || COALESCE((SELECT string_agg(p.role || '=' || trim_scale(p.amount)::text, ',' ORDER BY p.role)
	                                      FROM ledger_postings AS p WHERE p.withdrawal_id = w.id), '-')
	  FROM withdrawals AS w WHERE w.id = ?`

// Before: a payout the old database paid after the restore point was queued again in the restored one, and no door
// settled a Bitcoin payout on its transfer; accepting with that transfer still in the mempool let the lane pay it again
// over other coins. Now the restored database settles it as the lane did and waits for the mempool's reading.
func TestARestoredBitcoinPayoutSettlesOnTheTransferThatPaidItAndIsNeverSentAgain(t *testing.T) {
	t.Parallel()
	for _, inFlight := range []bool{false, true} {
		t.Run(map[bool]string{false: "confirmed before the accept", true: "in the mempool at the accept"}[inFlight],
			func(t *testing.T) {
				f := newOutboundFixture(t)
				ctx := context.Background()
				coinTxID := strings.Repeat("ab", 32)
				f.fund(t, coinTxID, 0, 900_000)
				mustExec(t, f.db, `UPDATE chain_sync_checkpoints SET next_position = 100, observed_position = 99
					WHERE blockchain_id = ?`, f.blockchainID)
				var point time.Time
				if err := f.db.Raw(`SELECT clock_timestamp()`).Row().Scan(&point); err != nil {
					t.Fatal(err)
				}
				restore := testutil.Dump(t, f.db)

				// The old database pays the payout over its first coin; the chain confirms it and the lane settles it.
				execution := f.claim(t)
				prepared, err := f.store.PrepareSignedTransaction(ctx, execution.Lease, f.signer, f.request())
				if err != nil {
					t.Fatalf("sign: %v", err)
				}
				if got := f.scalar(t, `SELECT string_agg(txid || ':' || vout, ',') FROM bitcoin_utxos
					WHERE reserved_by_reservation_id = ?`, prepared.CoinReservationID); got != coinTxID+":0" {
					t.Fatalf("premise: the old database paid over %s", got)
				}
				if _, err := f.store.Broadcast(ctx, prepared, 0, func(context.Context, []byte) (SendOutcome, string, error) {
					return SendAccepted, "node-1", nil
				}); err != nil {
					t.Fatalf("broadcast: %v", err)
				}
				paid := []consolidationCoin{{outpoint: coinTxID + ":0", address: f.treasury, sats: 900_000}}
				f.landPaid(t, prepared.TxID, paid, prepared.FeeSat)
				if err := f.store.SettleNext(ctx, "settler-1"); err != nil {
					t.Fatalf("the old database settles: %v", err)
				}
				settled := f.scalar(t, payoutPostings, f.withdrawalID)
				if settled != "confirmed network_fee="+btcText(prepared.FeeSat)+",principal=0.005" {
					t.Fatalf("premise: the old database settled %s", settled)
				}

				restored := f.on(t, restore(t))
				if got := restored.scalar(t, payoutPostings, f.withdrawalID); got != "queued -" {
					t.Fatalf("premise: the restored payout is %s", got)
				}
				// A larger coin received after the send: the restored lane would pay with it, beside the old one.
				restored.fund(t, strings.Repeat("cd", 32), 1, 2_000_000)
				if err := restored.runtime(t, func(runtime *gorm.DB) error {
					_, err := ops.BeginRecovery(ctx, runtime, ops.BeginRecoveryRequest{
						RecoveryPoint: point, Operator: "bob", Reason: "restored from the dump before the send"})
					return err
				}); err != nil {
					t.Fatal(err)
				}
				node := &mempoolNode{outcome: SendAccepted}
				if inFlight {
					node.spenders = map[string]string{coinTxID + ":0": prepared.TxID}
				}
				worker := restored.worker(t, node, &stubFees{rate: 10})
				var readings string
				if !inFlight {
					testutil.Replay(t, f.db, restored.db, f.blockchainID, prepared.TxID)
				}
				restored.ingest(t)
				restored.pastTheRecoveryWindow(t)
				if err := worker.ProcessNext(ctx); err != nil {
					t.Fatalf("a cycle during the recovery: %v", err)
				}
				readings = restored.scalar(t, `SELECT count(tip_hash)::text FROM recovery_send_readings`)
				if node.calls != 0 || restored.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`,
					f.withdrawalID) != "queued" {
					t.Fatalf("the lane sent %d times during the recovery", node.calls)
				}
				if inFlight {
					// The reproduction: with the old database's transaction still in the mempool, nothing may accept.
					if readings != "0" {
						t.Fatalf("the lane recorded its mempool reading with the old database's transaction pending")
					}
					var refusal *ops.RecoveryRefusal
					if err := restored.accept(t); !errors.As(err, &refusal) || refusal.Code != ops.RecoveryNotSettled ||
						!strings.Contains(refusal.Message, "no block the scanner here has read holds it: "+prepared.TxID) {
						t.Fatalf("accept with the old database's transaction in the mempool = %v", err)
					}
					// It confirms; the mempool lets it go.
					testutil.Replay(t, f.db, restored.db, f.blockchainID, prepared.TxID)
					restored.ingest(t)
					restored.pastTheRecoveryWindow(t)
					node.spenders = nil
				}

				var status strings.Builder
				if err := ops.PrintRecoveryStatus(ctx, restored.db, &status); err != nil {
					t.Fatal(err)
				}
				if want := "recovery-match-payout -withdrawal " + f.withdrawalID.String() + " -tx " + prepared.TxID; !strings.Contains(status.String(), want) {
					t.Fatalf("recovery-status does not offer %q:\n%s", want, status.String())
				}
				if err := restored.runtime(t, func(runtime *gorm.DB) error {
					_, err := ops.MatchRecoveredPayout(ctx, runtime, ops.MatchRecoveredPayoutRequest{
						WithdrawalID: f.withdrawalID, TxHash: prepared.TxID, Operator: "alice",
						Reason: "the old database's log shows it sent"})
					return err
				}); err != nil {
					t.Fatalf("match: %v", err)
				}
				if got := restored.scalar(t, payoutPostings, f.withdrawalID); got != settled {
					t.Fatalf("the restored database settled %s, the old one %s", got, settled)
				}
				if err := worker.ProcessNext(ctx); err != nil {
					t.Fatalf("a cycle after the match: %v", err)
				}
				// Read once the old database's transaction left the mempool, or at the first cycle when it never was.
				if got := restored.scalar(t, `SELECT count(tip_hash)::text FROM recovery_send_readings`); got != "1" ||
					!inFlight && readings != "1" {
					t.Fatalf("the lane recorded %s mempool readings (%s at the first cycle)", got, readings)
				}
				if err := restored.accept(t); err != nil {
					t.Fatalf("accept: %v", err)
				}
				for range 2 {
					if err := worker.ProcessNext(ctx); err != nil {
						t.Fatalf("a cycle after the accept: %v", err)
					}
				}
				if node.calls != 0 || restored.scalar(t, payoutPostings, f.withdrawalID) != settled {
					t.Fatalf("after the accept the lane sent %d times and the payout is %s", node.calls,
						restored.scalar(t, payoutPostings, f.withdrawalID))
				}
				if got := restored.scalar(t, `SELECT status || ' ' || spent_by_txid FROM bitcoin_utxos WHERE txid = ?`,
					coinTxID); got != "spent "+prepared.TxID {
					t.Fatalf("the paid coin is %s in the restored database", got)
				}
				if got := restored.scalar(t, `SELECT count(*)::text FROM bitcoin_utxo_reservations`); got != "0" {
					t.Fatalf("the restored lane reserved coins %s times", got)
				}
			})
	}
}

// A payout queued between sends still holds money for versions of its own that may land: the match door leaves it to
// its lane and settle-spent-payout, and changes nothing.
func TestTheMatchDoorRefusesABitcoinPayoutQueuedBetweenSends(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	ctx := context.Background()
	f.fund(t, nonPalindromicTxID, 0, 900_000)
	f.signAndLoseTheAnswer(t)
	const state = `
		SELECT w.status || ' ' || w.attempt_count || ' ' ||
		       (SELECT string_agg(purpose || ':' || status, ',' ORDER BY purpose)
		          FROM withdrawal_reservations WHERE withdrawal_id = w.id) || ' ' ||
		       (SELECT count(*) FROM recovery_outflow_decisions)
		  FROM withdrawals AS w WHERE w.id = ?`
	before := f.scalar(t, state, f.withdrawalID)
	if before != "queued 1 network_fee:active,principal:active 0" {
		t.Fatalf("premise: the payout is %s, want queued between sends with its holds", before)
	}
	if _, err := ops.BeginRecovery(ctx, f.db, ops.BeginRecoveryRequest{
		RecoveryPoint: time.Now().Add(-time.Minute), Operator: "bob", Reason: "restored"}); err != nil {
		t.Fatal(err)
	}
	err := f.runtime(t, func(runtime *gorm.DB) error {
		_, err := ops.MatchRecoveredPayout(ctx, runtime, ops.MatchRecoveredPayoutRequest{
			WithdrawalID: f.withdrawalID, TxHash: strings.Repeat("9e", 32), Operator: "alice", Reason: "checked"})
		return err
	})
	var refusal *ops.RecoveryRefusal
	if !errors.As(err, &refusal) || refusal.Code != ops.RecoveryPayoutHolds ||
		!strings.Contains(refusal.Message, "settle-spent-payout") {
		t.Fatalf("match of a payout queued between sends = %v, want %s naming settle-spent-payout", err,
			ops.RecoveryPayoutHolds)
	}
	if after := f.scalar(t, state, f.withdrawalID); after != before {
		t.Fatalf("the refused match left the payout %s", after)
	}
}

// The ledger's own fence behind the door: a recovery's match proves a Bitcoin payout's fee only where every coin its
// transfer spent was the treasury's. A transfer another sender's coin helped pay is refused, whatever the door says.
func TestTheLedgerRefusesARecoveredBitcoinFeeAnotherSendersCoinHelpedPay(t *testing.T) {
	f := newOutboundFixture(t)
	ctx := context.Background()
	coin := strings.Repeat("ab", 32)
	f.fund(t, coin, 0, 900_000)
	mustExec(t, f.db, `UPDATE chain_sync_checkpoints SET next_position = 100, observed_position = 99
		WHERE blockchain_id = ?`, f.blockchainID)
	foreign, _ := taprootAddress(t, testKey(9))
	paid := strings.Repeat("5e", 32)
	f.landPaid(t, paid, []consolidationCoin{
		{outpoint: coin + ":0", address: f.treasury, sats: 900_000},
		{outpoint: strings.Repeat("f0", 32) + ":3", address: foreign, sats: 100_000},
	}, 1_500)
	transaction, err := uuid.Parse(f.scalar(t, `SELECT id::text FROM chain_transactions WHERE tx_hash = ?`, paid))
	if err != nil {
		t.Fatal(err)
	}
	begun, err := ops.BeginRecovery(ctx, f.db, ops.BeginRecoveryRequest{
		RecoveryPoint: time.Now().Add(-time.Minute), Operator: "bob", Reason: "restored"})
	if err != nil {
		t.Fatal(err)
	}
	// What the door writes, past its own check that the transfer moved exactly the payout from the treasury.
	err = f.runtime(t, func(runtime *gorm.DB) error {
		return runtime.Transaction(func(tx *gorm.DB) error {
			audit := uuid.New()
			if err := tx.Exec(`
				INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata, occurred_at)
				VALUES (?, 'admin_user', 'cli:alice', 'withdrawal.recovery_matched', 'withdrawal', ?, '{}', now())`,
				audit, f.withdrawalID.String()).Error; err != nil {
				return err
			}
			if err := tx.Exec(`
				INSERT INTO recovery_outflow_decisions (chain_transaction_id, blockchain_id, hold_id, decision,
				                                        withdrawal_id, audit_event_id)
				VALUES (?, ?, ?, 'payout', ?, ?)`, transaction, f.blockchainID, begun.Hold.ID, f.withdrawalID,
				audit).Error; err != nil {
				return err
			}
			lease := outbound.Lease{
				WithdrawalID: f.withdrawalID, BlockchainID: f.blockchainID, ChainAssetID: f.assetID, Owner: "cli:alice",
			}
			if err := tx.Raw(`
				UPDATE withdrawals
				   SET status = 'signing', next_attempt_at = NULL, lease_owner = 'cli:alice',
				       lease_acquired_at = clock_timestamp(), lease_expires_at = clock_timestamp() + interval '5 minutes',
				       lease_fencing_token = lease_fencing_token + 1, attempt_count = attempt_count + 1,
				       last_attempt_at = clock_timestamp(), updated_at = clock_timestamp()
				 WHERE id = ? AND status = 'queued'
				RETURNING lease_fencing_token, attempt_count, lease_expires_at`, f.withdrawalID).Row().
				Scan(&lease.FencingToken, &lease.AttemptCount, &lease.ExpiresAt); err != nil {
				return err
			}
			return outbound.SettleRecovered(tx, lease, transaction)
		})
	})
	if err == nil ||
		!strings.Contains(err.Error(), "fee settlement requires a bound-signer confirmed or protocol-failed receipt") {
		t.Fatalf("settling a fee another sender's coin helped pay = %v, want the ledger's refusal", err)
	}
}

// The door names that shape before the ledger refuses it: a transfer that paid the payout and took from the treasury
// exactly its amount and fee, while another address's coin went in and out to a third, is a payment by hand.
func TestARecoveredBitcoinTransferAnotherSendersCoinWentIntoIsRefused(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	ctx := context.Background()
	coin := strings.Repeat("ab", 32)
	f.fund(t, coin, 0, 900_000)
	mustExec(t, f.db, `UPDATE chain_sync_checkpoints SET next_position = 100, observed_position = 99
		WHERE blockchain_id = ?`, f.blockchainID)
	if _, err := ops.BeginRecovery(ctx, f.db, ops.BeginRecoveryRequest{
		RecoveryPoint: time.Now().Add(-time.Minute), Operator: "bob", Reason: "restored"}); err != nil {
		t.Fatal(err)
	}
	foreign, _ := taprootAddress(t, testKey(9))
	third, _ := taprootAddress(t, testKey(10))
	paid := strings.Repeat("5e", 32)
	spend := f.landSpend(t, paid, []consolidationCoin{
		{outpoint: coin + ":0", address: f.treasury, sats: 900_000},
		{outpoint: strings.Repeat("f0", 32) + ":3", address: foreign, sats: 100_000},
	}, []treasuryOutput{
		{address: f.scalar(t, `SELECT destination_address FROM withdrawals WHERE id = ?`, f.withdrawalID), sats: 500_000},
		{address: f.treasury, sats: 398_500}, {address: third, sats: 100_000},
	})
	mustExec(t, f.db, `UPDATE chain_transactions SET fee = 0.000015, raw_fee = '1500' WHERE id = ?`, spend)
	f.drainConfirmations(t)
	f.ingest(t)
	const state = `
		SELECT w.status || ' ' || (SELECT count(*) FROM recovery_outflow_decisions) || ' ' ||
		       (SELECT count(*) FROM ledger_postings WHERE withdrawal_id = w.id)
		  FROM withdrawals AS w WHERE w.id = ?`
	if before := f.scalar(t, state, f.withdrawalID); before != "queued 0 0" {
		t.Fatalf("premise: the payout is %s", before)
	}
	err := f.runtime(t, func(runtime *gorm.DB) error {
		_, err := ops.MatchRecoveredPayout(ctx, runtime, ops.MatchRecoveredPayoutRequest{
			WithdrawalID: f.withdrawalID, TxHash: paid, Operator: "alice", Reason: "it pays the payout"})
		return err
	})
	var refusal *ops.RecoveryRefusal
	if !errors.As(err, &refusal) || refusal.Code != ops.RecoveryTransferNotExact ||
		!strings.Contains(refusal.Message, "also spent coins of "+foreign+", not the treasury's") {
		t.Fatalf("match of a transfer another address's coin went into = %v, want %s naming %s", err,
			ops.RecoveryTransferNotExact, foreign)
	}
	if after := f.scalar(t, state, f.withdrawalID); after != "queued 0 0" {
		t.Fatalf("the refused match left the payout %s", after)
	}
}

// The old instance claimed a consolidation's last attempt before the point, then signed, sent and settled it after.
// The restored database knows no version of it: recovery-status names it as information, and once the recovery is
// accepted the treasury branch posts its credit where the treasury is counted; elsewhere the gap is that credit, settled,
// for a Count.
func TestRecoveryStatusNamesAConsolidationTheOldInstanceSentAfterThePoint(t *testing.T) {
	t.Parallel()
	for _, counted := range []bool{false, true} {
		t.Run(map[bool]string{false: "treasury not counted", true: "treasury counted"}[counted], func(t *testing.T) {
			f := newOutboundFixture(t)
			ctx, settings := context.Background(), f.sweepSettings()
			if counted {
				f.openTreasuryBranch(t)
			}
			f.fundDeposit(t, 21, strings.Repeat("a1", 32), 0, 400_000)
			f.fundDeposit(t, 22, strings.Repeat("b2", 32), 0, 600_000)
			worker := f.sweepWorker(t, &stubNode{outcome: SendAccepted}, &stubFees{rate: 10})
			if err := worker.OpenSweep(ctx, f.sweepNetwork(), settings); err != nil {
				t.Fatalf("open: %v", err)
			}
			mustExec(t, f.db, `UPDATE bitcoin_sweep_runs SET max_attempts = 1 WHERE blockchain_id = ?`, f.blockchainID)
			run, err := f.store.ClaimSweep(ctx, "sweep-worker", []uuid.UUID{f.blockchainID}, 5*time.Minute)
			if err != nil {
				t.Fatalf("claim: %v", err)
			}
			var point time.Time
			if err := f.db.Raw(`SELECT clock_timestamp()`).Row().Scan(&point); err != nil {
				t.Fatal(err)
			}
			restore := testutil.Dump(t, f.db)
			spendsAtPoint := f.spends

			prepared, err := f.store.PrepareSweep(ctx, *run, f.sweepSigner(t), 10, SweepPolicy{
				MinimumSweepSat: settings.MinimumSweepSat, ProviderID: "bitcoin-core"})
			if err != nil {
				t.Fatalf("sign: %v", err)
			}
			if err := worker.sendSweep(ctx, prepared); err != nil {
				t.Fatalf("send: %v", err)
			}
			coins := f.reservedCoins(t)
			f.landVersion(t, prepared.TxID, coins, prepared.TreasurySat)
			old := f.runtimePool(t)
			f.drainAsRuntime(t, old)
			if err := worker.LinkSweeps(ctx, settings); err != nil {
				t.Fatalf("link: %v", err)
			}
			f.drainAsRuntime(t, old)
			if err := worker.SettleSweeps(ctx, settings); err != nil {
				t.Fatalf("settle: %v", err)
			}
			f.drainAsRuntime(t, old)

			restored := f.on(t, restore(t))
			restored.spends = spendsAtPoint
			if err := restored.runtime(t, func(runtime *gorm.DB) error {
				_, err := ops.BeginRecovery(ctx, runtime, ops.BeginRecoveryRequest{
					RecoveryPoint: point, Operator: "bob", Reason: "restored from the dump taken at the claim"})
				return err
			}); err != nil {
				t.Fatal(err)
			}
			restored.timePasses(t, run.ID)
			rworker := restored.sweepWorkerOn(t, restored.store, &stubNode{outcome: SendAccepted}, &stubFees{rate: 10})
			if err := rworker.OpenSweep(ctx, restored.sweepNetwork(), settings); err != nil {
				t.Fatalf("open during the recovery: %v", err)
			}
			// The restored scanner reads the old instance's consolidation.
			restored.landVersion(t, prepared.TxID, coins, prepared.TreasurySat)
			runtime := restored.runtimePool(t)
			restored.drainAsRuntime(t, runtime)
			var status strings.Builder
			if err := restored.runtime(t, func(runtime *gorm.DB) error {
				return ops.PrintRecoveryStatus(ctx, runtime, &status)
			}); err != nil {
				t.Fatal(err)
			}
			listed := status.String()
			start := strings.Index(listed, "Deposit addresses spent by a transaction no sweep here names")
			end := strings.Index(listed, "Payouts not yet sent")
			if start < 0 || end < start || !strings.Contains(listed[start:end], prepared.TxID) {
				t.Fatalf("recovery-status does not name the old instance's consolidation:\n%s", listed)
			}

			if err := restored.runtime(t, func(runtime *gorm.DB) error {
				_, err := ops.SetRecoveryIndexFloor(ctx, runtime, ops.SetRecoveryIndexFloorRequest{
					BlockchainID: f.blockchainID, Index: 2, Operator: "alice", Reason: "two addresses handed out"})
				return err
			}); err != nil {
				t.Fatalf("floor: %v", err)
			}
			restored.treasuryWalked(t)
			restored.pastTheRecoveryWindow(t)
			if err := restored.worker(t, &mempoolNode{outcome: SendAccepted},
				&stubFees{rate: 10}).ProcessNext(ctx); err != nil {
				t.Fatalf("the payout lane's reading: %v", err)
			}
			if err := restored.accept(t); err != nil {
				t.Fatalf("accept: %v", err)
			}
			restored.drainAsRuntime(t, runtime)
			// Where its intent and link are known, as in the old database, it is not listed.
			testutil.OpenRecoveryHold(t, f.db)
			var own strings.Builder
			if err := ops.PrintRecoveryStatus(ctx, f.db, &own); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(own.String(), prepared.TxID) {
				t.Fatalf("recovery-status lists a consolidation its database signed:\n%s", own.String())
			}
			if counted {
				if got, want := restored.ledgerBalance(t), f.ledgerBalance(t); got != want {
					t.Fatalf("the counted treasury's ledger holds %s, the old database %s", got, want)
				}
				return
			}
			short := restored.scalar(t, `SELECT trim_scale(?::numeric - ?::numeric - ?::numeric / 100000000)::text`,
				f.ledgerBalance(t), restored.ledgerBalance(t), prepared.TreasurySat)
			if short != "0" || restored.custodyAt(t, 99) != "" {
				t.Fatalf("the ledger is short by the credit and %s more, custody reads %q: want the credit alone, "+
					"settled for a Count", short, restored.custodyAt(t, 99))
			}
		})
	}
}

// Treasury coins, the smallest of which a page reads last.
func (f *outboundFixture) treasuryCoins(t *testing.T, count int) {
	t.Helper()
	mustExec(t, f.db, `
		INSERT INTO bitcoin_utxos (id, blockchain_id, txid, vout, address, script_pubkey, amount_sat,
		                           observed_block_id, observed_position, chain_transaction_id, status)
		SELECT gen_random_uuid(), ?, lpad(to_hex(n), 64, '0'), 0, ?, ?, 10000 + n, ?, 5, ?, 'available'
		  FROM generate_series(1, ?) AS n`, f.blockchainID, f.treasury, f.script, f.blockID, f.chainTxID, count)
}

// The reading waits until the UTXO ingester has passed the recovery's first minutes, then asks the node about every
// treasury coin, available or reserved, page by page: a version of ours in the mempool does not hold it, another
// transaction leaves no reading that counts until it leaves, whether an earlier one was clean or not.
func TestTheRecoveryMempoolReadingReadsEveryTreasuryCoinOnceIngested(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	ctx := context.Background()
	f.treasuryCoins(t, 1_200)
	own := f.signAndLoseTheAnswer(t)
	reserved := f.scalar(t, `SELECT txid || ':' || vout FROM bitcoin_utxos WHERE reserved_by_reservation_id = ?
		ORDER BY amount_sat LIMIT 1`, own.CoinReservationID)
	if _, err := ops.BeginRecovery(ctx, f.db, ops.BeginRecoveryRequest{
		RecoveryPoint: time.Now().Add(-time.Minute), Operator: "bob", Reason: "restored"}); err != nil {
		t.Fatal(err)
	}
	f.ingest(t)
	stranger, smallest := strings.Repeat("e1", 32), strings.Repeat("0", 63)+"1:0"
	node := &mempoolNode{spenders: map[string]string{smallest: stranger, reserved: own.TxID}}
	// As the api's role reads and records it.
	read := func() string {
		t.Helper()
		var spender string
		if err := f.runtime(t, func(runtime *gorm.DB) error {
			store, err := NewStore(runtime)
			if err != nil {
				return err
			}
			spender, err = store.ReadRecoveryMempool(ctx, f.blockchainID, node, nil)
			return err
		}); err != nil {
			t.Fatalf("read the mempool: %v", err)
		}
		return spender
	}
	readings := func() string { return f.scalar(t, `SELECT count(tip_hash)::text FROM recovery_send_readings`) }
	if spender := read(); spender != "" || node.asked != 0 || readings() != "0" {
		t.Fatalf("before the ingester passed the recovery's first minutes: spender %q, %d outpoints asked, %s "+
			"readings", spender, node.asked, readings())
	}
	f.pastTheRecoveryWindow(t)
	// Reserved coins first, then available ones down to the smallest.
	held := f.scalar(t, `SELECT count(*)::text FROM bitcoin_utxos WHERE address = ?
		AND status IN ('available', 'reserved')`, f.treasury)
	if spender := read(); spender != stranger || strconv.Itoa(node.asked) != held || readings() != "0" {
		t.Fatalf("with a stranger's transaction spending the smallest coin: spender %q after %d of %s held coins, "+
			"%s readings", spender, node.asked, held, readings())
	}
	delete(node.spenders, smallest)
	node.asked = 0
	if spender := read(); spender != "" || node.asked != 1_200 || readings() != "1" {
		t.Fatalf("with only our own version pending: spender %q after %d of 1200 coins, %s readings", spender,
			node.asked, readings())
	}
	// Recorded, it is read again at every cycle while the recovery is open, and the new reading replaces it.
	node.asked, node.tip = 0, Tip{Position: 6, Hash: strings.Repeat("66", 32)}
	if read(); node.asked != 1_200 || f.scalar(t, `SELECT string_agg(tip_position || ' ' || tip_hash, ',')
		FROM recovery_send_readings`) != "6 "+node.tip.Hash {
		t.Fatalf("at the next tip: %d outpoints asked, %s readings", node.asked, readings())
	}
	node.spenders[smallest] = stranger
	if spender := read(); spender != stranger || f.scalar(t, `SELECT count(tip_hash)::text
		FROM recovery_send_readings`) != "0" {
		t.Fatalf("a stranger's transaction found after a clean reading: spender %q, and that reading still stands", spender)
	}
}

// Attacker-chosen dust at the treasury: the reading reads 200,000 coins within the payout lane's cycle, on absent
// statistics and on fresh ones, each page by its keyset in the treasury's coin index, whether the amounts differ or are
// all one.
func TestTheRecoveryMempoolReadingFitsItsCycleAtTwoHundredThousandCoins(t *testing.T) {
	testutil.Budget(t)
	const coins = 200_000
	for _, oneAmount := range []bool{false, true} {
		t.Run(map[bool]string{false: "amounts", true: "one amount"}[oneAmount], func(t *testing.T) {
			f := newOutboundFixture(t)
			ctx := context.Background()
			if oneAmount {
				f.dustCoins(t, coins, 330)
			} else {
				f.treasuryCoins(t, coins)
			}
			if _, err := ops.BeginRecovery(ctx, f.db, ops.BeginRecoveryRequest{
				RecoveryPoint: time.Now().Add(-time.Minute), Operator: "bob", Reason: "restored"}); err != nil {
				t.Fatal(err)
			}
			f.ingest(t)
			f.pastTheRecoveryWindow(t)
			for _, statistics := range []string{`
				SELECT pg_clear_relation_stats('public', 'bitcoin_utxos'),
				       pg_clear_relation_stats('public', 'idx_bitcoin_utxos_address'),
				       (SELECT count(pg_clear_attribute_stats('public', 'bitcoin_utxos', attname::text, false))
				          FROM pg_attribute WHERE attrelid = 'public.bitcoin_utxos'::regclass AND attnum > 0
				           AND NOT attisdropped)`, `ANALYZE bitcoin_utxos`,
			} {
				mustExec(t, f.db, statistics)
				mustExec(t, f.db, `DELETE FROM recovery_send_readings`)
				node := &mempoolNode{}
				started := time.Now()
				if spender, err := f.store.ReadRecoveryMempool(ctx, f.blockchainID, node, nil); err != nil ||
					spender != "" {
					t.Fatalf("%s: %q, %v", statistics, spender, err)
				}
				elapsed := time.Since(started)
				t.Logf("%s: %d coins read in %s", statistics, node.asked, elapsed)
				if node.asked != coins || f.scalar(t, `SELECT count(tip_hash)::text FROM recovery_send_readings`) != "1" {
					t.Fatalf("%s: %d of %d coins asked", statistics, node.asked, coins)
				}
				// One budget: the rest is the node's answers, a few milliseconds a page.
				if elapsed > mempoolReadingBudget {
					t.Fatalf("%s: the reading took %s, past its budget of %s", statistics, elapsed,
						mempoolReadingBudget)
				}
			}
		})
	}
}

// Answers pages, then runs out of time as the reading's budget does.
type cuttingNode struct {
	tipNode
	pages, asked int
	spenders     map[string]string
}

func (n *cuttingNode) MempoolSpenders(_ context.Context, outpoints []Outpoint) ([]string, error) {
	if n.pages == 0 {
		return nil, context.DeadlineExceeded
	}
	n.pages--
	n.asked += len(outpoints)
	var found []string
	for _, outpoint := range outpoints {
		if spender, ok := n.spenders[outpoint.TxID+":"+strconv.FormatUint(uint64(outpoint.Vout), 10)]; ok {
			found = append(found, spender)
		}
	}
	return found, nil
}

// Before: each cycle read the treasury's coins from the first again, so a reading longer than the cycle never ended
// and the recovery stayed open. Now a reading cut short resumes past the pages it read. Strangers' spends are all kept,
// on whichever page, or a node that dies next would show the later ones to nobody; the next reading starts over.
func TestTheRecoveryMempoolReadingResumesWhereItStopped(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	ctx := context.Background()
	f.treasuryCoins(t, 1_200)
	if _, err := ops.BeginRecovery(ctx, f.db, ops.BeginRecoveryRequest{
		RecoveryPoint: time.Now().Add(-time.Minute), Operator: "bob", Reason: "restored"}); err != nil {
		t.Fatal(err)
	}
	f.ingest(t)
	f.pastTheRecoveryWindow(t)
	coins, err := strconv.Atoi(f.scalar(t, `SELECT count(*)::text FROM bitcoin_utxos WHERE address = ?
		AND status IN ('available', 'reserved')`, f.treasury))
	if err != nil {
		t.Fatal(err)
	}
	readings := func() string { return f.scalar(t, `SELECT count(tip_hash)::text FROM recovery_send_readings`) }
	from := &MempoolPosition{}
	cut := &cuttingNode{pages: 1}
	if _, err := f.store.ReadRecoveryMempool(ctx, f.blockchainID, cut, from); !errors.Is(err, context.DeadlineExceeded) ||
		cut.asked != mempoolReadingPage || from.read != mempoolReadingPage || readings() != "0" {
		t.Fatalf("a reading cut after its first page: %v after %d coins (%d kept), %s readings", err, cut.asked,
			from.read, readings())
	}
	// Strangers' transactions spend two coins of the second page and one of the third.
	stranger := &cuttingNode{pages: 1_000, spenders: map[string]string{}}
	for n, offset := range []int{mempoolReadingPage + 1, mempoolReadingPage + 2, 2*mempoolReadingPage + 1} {
		stranger.spenders[f.scalar(t, `SELECT txid || ':' || vout FROM bitcoin_utxos WHERE address = ?
			ORDER BY amount_sat DESC, id OFFSET ? LIMIT 1`, f.treasury, offset)] = strings.Repeat("e"+strconv.Itoa(n), 32)
	}
	if spender, err := f.store.ReadRecoveryMempool(ctx, f.blockchainID, stranger, from); err != nil ||
		spender == "" || stranger.asked != coins-mempoolReadingPage || readings() != "0" {
		t.Fatalf("resumed past the first page: spender %q (%v) after %d coins, %s readings, want a stranger",
			spender, err, stranger.asked, readings())
	}
	if got := f.scalar(t, `SELECT array_to_string(ARRAY(SELECT left(seen, 2) FROM recovery_send_readings,
		unnest(seen_txids) AS seen ORDER BY 1), ' ')`); got != "e0 e1 e2" {
		t.Fatalf("the transactions kept: %s, want all three", got)
	}
	clean := &cuttingNode{pages: 1_000}
	if spender, err := f.store.ReadRecoveryMempool(ctx, f.blockchainID, clean, from); err != nil || spender != "" ||
		clean.asked != coins || readings() != "1" || *from != (MempoolPosition{}) {
		t.Fatalf("after the stranger: spender %q (%v) after %d of %d coins, %s readings, position %+v", spender, err,
			clean.asked, coins, readings(), *from)
	}
}

// Answers until it has answered a page holding one of the coins named, then runs out of time as the budget does.
type pausingNode struct {
	tipNode
	pauseAfter map[string]bool
	spenders   map[string]string
	paused     bool
}

func (n *pausingNode) MempoolSpenders(_ context.Context, outpoints []Outpoint) ([]string, error) {
	if n.paused {
		return nil, context.DeadlineExceeded
	}
	var found []string
	for _, outpoint := range outpoints {
		key := outpoint.TxID + ":" + strconv.FormatUint(uint64(outpoint.Vout), 10)
		n.paused = n.paused || n.pauseAfter[key]
		if spender, ok := n.spenders[key]; ok {
			found = append(found, spender)
		}
	}
	return found, nil
}

// Before: available coins were read first, so a reserved coin released while the reading waited between cycles moved
// behind it and was never read. Reserved first, the reading meets it on the available side.
func TestAResumedRecoveryMempoolReadingReadsACoinReleasedWhileItWaited(t *testing.T) {
	page := mempoolReadingPage
	mempoolReadingPage = 10
	t.Cleanup(func() { mempoolReadingPage = page })
	f := newOutboundFixture(t)
	ctx := context.Background()
	f.treasuryCoins(t, 100)
	own := f.signAndLoseTheAnswer(t)
	var reserved []string
	if err := f.db.Raw(`SELECT txid || ':' || vout FROM bitcoin_utxos WHERE reserved_by_reservation_id = ?
		ORDER BY amount_sat DESC, id`, own.CoinReservationID).Scan(&reserved).Error; err != nil ||
		len(reserved) <= mempoolReadingPage {
		t.Fatalf("premise: the payout holds %d coins (%v), want more than a page", len(reserved), err)
	}
	if _, err := ops.BeginRecovery(ctx, f.db, ops.BeginRecoveryRequest{
		RecoveryPoint: time.Now().Add(-time.Minute), Operator: "bob", Reason: "restored"}); err != nil {
		t.Fatal(err)
	}
	f.ingest(t)
	f.pastTheRecoveryWindow(t)
	pause := map[string]bool{}
	for _, coin := range reserved {
		pause[coin] = true
	}
	from := &MempoolPosition{}
	if _, err := f.store.ReadRecoveryMempool(ctx, f.blockchainID, &pausingNode{pauseAfter: pause}, from); !errors.Is(
		err, context.DeadlineExceeded) {
		t.Fatalf("the first cycle's reading: %v, want it cut after a page of reserved coins", err)
	}
	// While it waits, its smallest reserved coin goes back to available, unread; a stranger spends it.
	last := reserved[len(reserved)-1]
	testutil.WithTriggersDisabled(t, f.db, "bitcoin_utxos", func(tx *gorm.DB) {
		mustExec(t, tx, `UPDATE bitcoin_utxos SET status = 'available', reserved_by_reservation_id = NULL
			WHERE txid || ':' || vout = ?`, last)
	})
	stranger := strings.Repeat("e2", 32)
	spender, err := f.store.ReadRecoveryMempool(ctx, f.blockchainID,
		&pausingNode{spenders: map[string]string{last: stranger}}, from)
	if err != nil || spender != stranger {
		t.Fatalf("the resumed reading: spender %q (%v), want the stranger spending the coin released while it waited",
			spender, err)
	}
}

// A node that never answers the mempool question.
type stalledNode struct {
	stubNode
	asked int
}

func (n *stalledNode) MempoolSpenders(ctx context.Context, _ []Outpoint) ([]string, error) {
	n.asked++
	<-ctx.Done()
	return nil, ctx.Err()
}

// Before: the reading ran on the cycle's own deadline, so a node slow to answer left adoption, the stranded sends and
// the claim no time and the cycle failed. Now the reading stops at its budget and the cycle runs on.
func TestTheRecoveryMempoolReadingLeavesTheCycleItsTime(t *testing.T) {
	f := newOutboundFixture(t)
	f.fund(t, strings.Repeat("ab", 32), 0, 900_000)
	if _, err := ops.BeginRecovery(context.Background(), f.db, ops.BeginRecoveryRequest{
		RecoveryPoint: time.Now().Add(-time.Minute), Operator: "bob", Reason: "restored"}); err != nil {
		t.Fatal(err)
	}
	f.ingest(t)
	f.pastTheRecoveryWindow(t)
	budget := mempoolReadingBudget
	mempoolReadingBudget = 300 * time.Millisecond
	t.Cleanup(func() { mempoolReadingBudget = budget })
	node := &stalledNode{outcome: SendAccepted}
	worker := f.worker(t, node, &stubFees{rate: 10})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	started := time.Now()
	if err := worker.ProcessNext(ctx); err != nil {
		t.Fatalf("a cycle whose node never answers the reading: %v after %s", err, time.Since(started))
	}
	if elapsed := time.Since(started); node.asked != 1 || elapsed < mempoolReadingBudget || elapsed > 3*time.Second {
		t.Fatalf("the node was asked %d times and the cycle took %s, its reading's budget %s", node.asked, elapsed,
			mempoolReadingBudget)
	}
	if got := f.scalar(t, `SELECT count(tip_hash)::text FROM recovery_send_readings`); got != "0" {
		t.Fatalf("an unanswered reading was recorded %s times", got)
	}
}
