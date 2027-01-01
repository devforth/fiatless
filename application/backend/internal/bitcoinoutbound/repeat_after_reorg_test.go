package bitcoinoutbound

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/ops/opstest"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

func (f *outboundFixture) requireNothingClaimed(t *testing.T, stage string) {
	t.Helper()
	execution, err := f.store.Claim(context.Background(), "repeat-worker", []uuid.UUID{f.blockchainID}, time.Minute)
	if !errors.Is(err, ErrNoWork) {
		t.Fatalf("%s: the lane claimed a payout (%+v, %v), want it left for a person", stage, execution, err)
	}
}

// A person failed the payout because another transaction spent its coins; a reorg takes that spend, so the payout's own
// bytes are valid again, and a Bitcoin transaction never expires.
func failedPayoutWhoseCoinsAReorgFreed(t *testing.T) *outboundFixture {
	t.Helper()
	f := newOutboundFixture(t)
	f.broadcastSigned(t, nonPalindromicTxID)
	stranger, _ := taprootAddress(t, testKey(8))
	spend := f.confirmedSpend(t, foreignSpend, []consolidationCoin{{outpoint: nonPalindromicTxID + ":0", address: f.treasury,
		sats: 900_000}}, []treasuryOutput{{address: stranger, sats: 899_000}})
	if _, err := f.failSpent(t); err != nil {
		t.Fatalf("premise: fail the payout: %v", err)
	}
	if f.countedOffChain(t) {
		t.Fatal("premise: counted off chain while another transaction holds its coins")
	}
	if err := f.rewind(t, spend); err != nil {
		t.Fatal(err)
	}
	if got := f.scalar(t, `SELECT status || ' may_land=' || ended_payout_may_land(id) FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "failed may_land=true" {
		t.Fatalf("premise: the payout is %q, want it failed and able to land", got)
	}
	return f
}

// Whether the alert counts the payout (server/metrics.go fiatless_payouts_off_chain).
func (f *outboundFixture) countedOffChain(t *testing.T) bool {
	t.Helper()
	return f.scalar(t, `SELECT count(*) FROM blockchains AS network
		CROSS JOIN LATERAL `+outbound.TakenByReorg("blockchain_id = network.id", "moved")+`
		WHERE moved.id = ? AND `+outbound.MayLandAgain("moved"), f.withdrawalID) == "1"
}

func TestARepeatOfAPayoutWhoseCoinsAReorgFreedWaits(t *testing.T) {
	t.Parallel()
	f := failedPayoutWhoseCoinsAReorgFreed(t)
	f.fund(t, strings.Repeat("7d", 32), 0, 5_000_000)
	f.seedWithdrawal(t, "0.005")
	f.requireNothingClaimed(t, "the first payout's coins are free again")
}

// The alert counts it, and the runbook's queries list it and the coin whose spend would end the wait.
func TestAFailedPayoutWhoseCoinsAReorgFreedIsCountedOffChain(t *testing.T) {
	t.Parallel()
	f := failedPayoutWhoseCoinsAReorgFreed(t)
	if !f.countedOffChain(t) {
		t.Error("the failed payout's bytes may land again, and nothing counts it")
	}
	const page = "operate/alerts/payouts.md"
	query := func(from string) string {
		return strings.TrimSuffix(strings.TrimSpace(testutil.DocsQuery(t, page, from)), ";")
	}
	if got := f.scalar(t, `SELECT string_agg(id::text, ',') FROM (`+query("SELECT payout.id, payout.kind, network.name")+
		`) AS listed`); got != f.withdrawalID.String() {
		t.Errorf("the runbook lists %q off the chain, want the failed payout", got)
	}
	coins := strings.Replace(query("SELECT coin.txid, coin.vout"), "<hash>", f.scalar(t, `SELECT tx_hash
		FROM signed_transaction_intents WHERE withdrawal_id = ?`, f.withdrawalID), 1)
	if got := f.scalar(t, `SELECT string_agg(txid || ':' || vout, ',') FROM (`+coins+`) AS coin`); got != nonPalindromicTxID+":0" {
		t.Errorf("the runbook names the coins %q, want %s:0", got, nonPalindromicTxID)
	}
}

// A payment by hand paid the queued payout and a reorg took it: a Bitcoin transaction never expires, so it can land
// again and the payout still waits.
func TestAPayoutAReorgedPaymentByHandPaidStillWaits(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	f.openTreasuryBranch(t)
	f.fund(t, nonPalindromicTxID, 0, 900_000)
	payment := f.confirmedSpend(t, paidElsewhere, []consolidationCoin{{outpoint: nonPalindromicTxID + ":0",
		address: f.treasury, sats: 900_000}}, []treasuryOutput{{address: f.destination(t), sats: 500_000}})
	f.fund(t, strings.Repeat("7d", 32), 0, 5_000_000)
	if got := f.scalar(t, `SELECT string_agg(kind, ',') FROM treasury_incidents WHERE chain_transaction_id = ?`,
		payment); got != "outside_outflow" {
		t.Fatalf("premise: the payment raised %q", got)
	}
	f.requireNothingClaimed(t, "premise: the payment stands")
	if err := f.rewind(t, payment); err != nil {
		t.Fatal(err)
	}
	f.requireNothingClaimed(t, "a reorg took the payment")
}

// A payout confirmed on a payment by hand that a reorg took, then one of its own two versions, taken too: Send anyway is
// refused while either version may pay, also with the other one in a block, and offered once that one is confirmed.
func TestSendAnywayWaitsWhileAnyVersionOfAConfirmedPayoutMayPay(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	f.openTreasuryBranch(t)
	f.fund(t, nonPalindromicTxID, 0, 900_000)
	first, second := f.twoVersions(t)
	byHand := f.paidBy(t, paidElsewhere, []consolidationCoin{{outpoint: nonPalindromicTxID + ":0", address: f.treasury,
		sats: 900_000}}, 398_000)
	if _, err := f.settleSpent(t); err != nil {
		t.Fatalf("premise: confirm the payout on the payment by hand: %v", err)
	}
	if err := f.rewind(t, byHand); err != nil {
		t.Fatal(err)
	}
	f.fund(t, strings.Repeat("7d", 32), 0, 5_000_000)
	repeat := f.seedWithdrawal(t, "0.005")
	sendAnyway := func() error {
		_, err := ops.ReleaseRepeatedPayout(t.Context(), f.db, ops.ReleaseRepeatedPayoutRequest{WithdrawalID: repeat,
			Operator: "operator:console", Reason: "another debt", ConsoleAuditEventID: testutil.ConsoleAuditEvent(t, f.db,
				"admin_console.payouts.release_repeated", "withdrawal", repeat.String(), map[string]any{"reason": "another debt"})})
		return err
	}
	requireRefused := func(stage string) {
		t.Helper()
		var refusal *ops.DoorRefusal
		if err := sendAnyway(); !errors.As(err, &refusal) || refusal.Code != ops.RepeatedPayoutEarlierMayLand {
			t.Errorf("%s: Send anyway answered %v, want %s", stage, err, ops.RepeatedPayoutEarlierMayLand)
		}
		f.requireNothingClaimed(t, stage)
	}
	requireRefused("a reorg took the payment by hand")
	own, _ := f.landPayoutVersion(t, first.TxID)
	f.drainConfirmations(t)
	f.ingest(t)
	if err := f.rewind(t, own); err != nil {
		t.Fatal(err)
	}
	requireRefused("both versions are off the chain")
	f.landPayoutVersion(t, second.TxID)
	requireRefused("the second version is in a block")
	policy := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO confirmation_policies (id, blockchain_id, version, required_confirmation_count, created_by,
		       change_reason, activated_at)
		SELECT ?, blockchain_id, version + 1, 2, 'test', 'a depth of two', now()
		  FROM confirmation_policies WHERE blockchain_id = ?`, policy, f.blockchainID)
	mustExec(t, f.db, `
		UPDATE chain_transactions AS landed
		   SET state = 'confirming', effective_policy_id = policy.id, effective_policy_version = policy.version,
		       required_confirmation_count = 2, current_confirmation_count = 1, remaining_confirmation_count = 1,
		       progress_percent = 50
		  FROM confirmation_policies AS policy WHERE policy.id = ? AND landed.tx_hash = ?`, policy, second.TxID)
	requireRefused("the second version is one block short of its depth")
	f.setDepth(t, second.TxID, "confirmed")
	f.ingest(t)
	if err := sendAnyway(); err != nil {
		t.Fatalf("Send anyway once the second version is confirmed: %v", err)
	}
	execution, err := f.store.Claim(t.Context(), "w", []uuid.UUID{f.blockchainID}, time.Minute)
	if err != nil || execution.Lease.WithdrawalID != repeat {
		t.Fatalf("the lane claims %v (%v), want the released repeat", execution, err)
	}
}

// The runbook's payment by hand with the first payout's coin ends that payout's wait and pays two repeats: each waits
// for the person's word, with the treasury counted or not, and the next equal one goes out.
func TestARepeatPaidByHandWithTheFirstPayoutsCoinIsNotSent(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct{ counted, paidNoPayout bool }{
		"not counted": {}, "counted": {counted: true}, "counted, and it paid no payout": {counted: true, paidNoPayout: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := failedPayoutWhoseCoinsAReorgFreed(t)
			if test.counted {
				f.openTreasuryBranch(t)
			}
			f.fund(t, strings.Repeat("7d", 32), 0, 5_000_000)
			f.fund(t, strings.Repeat("7e", 32), 0, 500_000)
			repeats := []uuid.UUID{f.seedWithdrawal(t, "0.005"), f.seedWithdrawal(t, "0.005")}
			payment := f.confirmedSpend(t, paidElsewhere, []consolidationCoin{
				{outpoint: nonPalindromicTxID + ":0", address: f.treasury, sats: 900_000},
				{outpoint: strings.Repeat("7e", 32) + ":0", address: f.treasury, sats: 500_000},
			}, []treasuryOutput{{address: f.destination(t), sats: 500_000}, {address: f.destination(t), sats: 500_000},
				{address: f.treasury, sats: 399_000}})
			if test.paidNoPayout {
				f.requireNothingClaimed(t, "nobody answered for the payment by hand")
				mustExec(t, f.db, `UPDATE treasury_incidents SET acknowledged_at = clock_timestamp(), paid_no_payout = true,
					acknowledged_by = 'owner@example.test', acknowledgement_reason = 'another debt'
					WHERE chain_transaction_id = ?`, payment)
				execution, err := f.store.Claim(t.Context(), "w", []uuid.UUID{f.blockchainID}, time.Minute)
				if err != nil || execution.Lease.WithdrawalID != repeats[0] {
					t.Fatalf("the lane claims %v (%v), want the repeat the payment did not pay", execution, err)
				}
				return
			}
			for i, repeat := range repeats {
				f.requireNothingClaimed(t, fmt.Sprintf("the payment by hand paid both repeats, %d ended", i))
				if _, err := opstest.PaidBy(t, f.db, repeat, paidElsewhere); err != nil {
					t.Fatalf("This transaction paid it, repeat %d: %v", i, err)
				}
			}
			next := f.seedWithdrawal(t, "0.005")
			execution, err := f.store.Claim(t.Context(), "w", []uuid.UUID{f.blockchainID}, time.Minute)
			if err != nil || execution.Lease.WithdrawalID != next {
				t.Fatalf("the lane claims %v (%v), want the next payout", execution.Lease.WithdrawalID, err)
			}
		})
	}
}

// Each held repeat finds what spent the failed payout's coin by the coin's key, not among everything confirmed since the
// coin's block. The statistics are from before the rows.
func TestHeldRepeatsReadTheFailedPayoutsCoinByKey(t *testing.T) {
	t.Parallel()
	const repeats, later = 10, 2_000
	f := failedPayoutWhoseCoinsAReorgFreed(t)
	for range repeats {
		f.seedWithdrawal(t, "0.005")
	}
	mustExec(t, f.db, `ANALYZE`)
	testutil.WithTriggersDisabled(t, f.db, "chain_transactions", func(tx *gorm.DB) {
		mustExec(t, tx, `INSERT INTO chain_transactions SELECT (jsonb_populate_record(one, jsonb_build_object(
			'id', gen_random_uuid(), 'tx_hash', md5(n::text) || md5(n::text)))).*
			FROM chain_transactions AS one, generate_series(1, ?::int) AS n WHERE id = ?`, later, f.chainTxID)
	})
	testutil.WithTriggersDisabled(t, f.db, "chain_effects", func(tx *gorm.DB) {
		mustExec(t, tx, `INSERT INTO chain_effects SELECT (jsonb_populate_record(one, jsonb_build_object(
			'id', gen_random_uuid(), 'effect_key', 'in:' || n, 'effect_index', 10 + n))).*
			FROM chain_effects AS one, generate_series(1, ?::int) AS n WHERE effect_key = ?`, later, "in:"+nonPalindromicTxID+":0")
	})
	tx := f.db.Begin()
	defer tx.Rollback()
	tables := []string{"chain_transactions", "chain_events", "chain_effects"}
	before := testutil.RowsRead(t, tx, tables...)
	var held int
	if err := tx.Raw(`SELECT count(*) FROM withdrawals WHERE status = 'queued' AND payout_repeats_outflow(id)`).Row().
		Scan(&held); err != nil || held != repeats {
		t.Fatalf("premise: %d repeats are held (%v), want %d", held, err, repeats)
	}
	if read := testutil.RowsRead(t, tx, tables...) - before; read > later {
		t.Errorf("%d held repeats read %d rows and index entries of the chain, want at most %d", repeats, read, later)
	}
}
