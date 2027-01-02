package ops

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// An incident naming the transfer, as the treasury branch raises one, on the fixture's native asset.
func (f *recoveryFixture) incident(t *testing.T, transfer uuid.UUID, kind string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	testutil.MustExec(t, f.db, `
		INSERT INTO treasury_incidents (id, blockchain_id, chain_transaction_id, wallet_id, chain_asset_id, amount, kind)
		SELECT ?, ?, ?, wallet.id, ?, -2.5, ? FROM wallets AS wallet WHERE wallet.address = ?`,
		id, f.network, transfer, f.native, kind, f.family.treasury)
	return id
}

func (f *recoveryFixture) waitingReason(t *testing.T, payout uuid.UUID) string {
	t.Helper()
	store, err := repositories.NewSQLExternalAPIStore(f.db, []uuid.UUID{f.network}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	record, err := store.GetWithdrawal(context.Background(), payout)
	if err != nil {
		t.Fatal(err)
	}
	if record.WaitingReason == nil {
		return ""
	}
	return string(*record.WaitingReason)
}

func (f *recoveryFixture) releaseRepeat(t *testing.T, payout uuid.UUID) (ReleasedRepeatedPayout, error) {
	t.Helper()
	request := ReleaseRepeatedPayoutRequest{WithdrawalID: payout, ConsoleDoor: consoleDoor(t, f.db,
		releasePayoutConsoleAction, "withdrawal", payout.String(),
		map[string]any{"reason": "that transfer paid an invoice by hand"})}
	return asRuntime(t, f.db, func(runtime *gorm.DB) (ReleasedRepeatedPayout, error) {
		return ReleaseRepeatedPayout(context.Background(), runtime, request)
	})
}

// The console's acknowledgement, as fiatless_admin writes it: with "no", the operator's word it paid no payout.
func (f *recoveryFixture) acknowledge(t *testing.T, incident uuid.UUID, paidNoPayout bool) error {
	t.Helper()
	var err error
	testutil.WithPostgresRole(t, f.db, testutil.PostgresAdminRole, func(console *gorm.DB) {
		err = console.Exec(`UPDATE treasury_incidents SET acknowledged_at = clock_timestamp(),
			acknowledged_by = 'owner@example.test', acknowledgement_reason = 'checked on the explorer',
			paid_no_payout = ? WHERE id = ?`, paidNoPayout, incident).Error
	})
	return err
}

func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &logs
}

// An outflow an incident names, acknowledged or not, that pays a queued payout exactly holds it out of every
// claim, needs_operator, until the release door states it paid something else: one audit row, one release row.
func TestAPayoutAnOutflowAlreadyPaidWaitsUntilAnOperatorReleasesIt(t *testing.T) {
	for _, kind := range []string{"outside_outflow", "reserved_input_spent", "failed_payout_landed"} {
		t.Run(kind, func(t *testing.T) {
			f := newRecoveryFixture(t)
			logs := captureLogs(t)
			incident := f.incident(t, f.landed(t, paidHash, recoveryDestination, "2.5", 0, 0), kind)
			held := func(stage string) {
				t.Helper()
				if lease, err := f.claim(t); !errors.Is(err, outbound.ErrNoWork) {
					t.Fatalf("%s: the lane claimed %s (%v), want the repeated payout left queued", stage,
						lease.WithdrawalID, err)
				}
				if got := f.scalar(t, `SELECT status || '/' || attempt_count FROM withdrawals WHERE id = ?`,
					f.payout); got != "queued/0" {
					t.Fatalf("%s: the payout is %s, want queued with no attempt spent", stage, got)
				}
				if got := f.waitingReason(t, f.payout); got != "needs_operator" {
					t.Fatalf("%s: the merchant reads waiting_reason %q, want needs_operator", stage, got)
				}
			}
			held("unacknowledged")
			if want := `msg="` + outbound.RepeatHoldWaiting + `" lane=tron network_id=` + f.network.String(); !strings.
				Contains(logs.String(), want) {
				t.Fatalf("the idle claim logged %q, want %s", logs.String(), want)
			}
			testutil.MustExec(t, f.db, `UPDATE treasury_incidents SET acknowledged_at = clock_timestamp(),
				acknowledged_by = 'alice', acknowledgement_reason = 'seen' WHERE id = ?`, incident)
			held("acknowledged")

			released, err := f.releaseRepeat(t, f.payout)
			if err != nil || released.NetworkID != f.network || strings.Join(released.Transactions, ",") != paidHash {
				t.Fatalf("release = %+v, %v", released, err)
			}
			if got := f.scalar(t, `SELECT count(*) || '/' || count(*) FILTER (WHERE released.audit_event_id = ?)
				FROM repeated_payout_releases AS released WHERE released.withdrawal_id = ?`, released.AuditEventID,
				f.payout); got != "1/1" {
				t.Fatalf("release rows (all/naming the audit row) = %s, want 1/1", got)
			}
			if got := f.scalar(t, `SELECT count(*) FROM audit_events WHERE target_id = ? AND action = ?`, f.payout.String(),
				releasePayoutAuditAction); got != "1" {
				t.Fatalf("%s audit rows name the payout, want 1", got)
			}
			if lease, err := f.claim(t); err != nil || lease.WithdrawalID != f.payout {
				t.Fatalf("after the release the lane claims %v: %v", lease.WithdrawalID, err)
			}
			_, err = f.releaseRepeat(t, f.payout)
			requireDoorRefusal(t, err, RepeatedPayoutNotHeld)
		})
	}
}

// While a transfer Fiatless knows paid a waiting payout, neither "It was not paid" nor Reject ends it, until the person
// says of each such transfer that it paid something else. The payout is fresh: the transfers alone keep its lane away.
func TestAPayoutATransferPaidIsNotFailedUntilThePersonSaysItPaidSomethingElse(t *testing.T) {
	for _, status := range []string{"queued", "needs_approval"} {
		t.Run(status, func(t *testing.T) {
			f := newRecoveryFixture(t)
			payout := f.payout
			if status == "needs_approval" {
				payout = f.awaitingApproval(t, "2.5")
			}
			f.incident(t, f.landed(t, paidHash, recoveryDestination, "2.5", 0, 0), "outside_outflow")
			f.incident(t, f.landed(t, otherHash, recoveryDestination, "2.5", 0, 0), "outside_outflow")
			end := func(notPaidBy ...string) error {
				if status == "needs_approval" {
					_, err := f.reject(t, payout, notPaidBy...)
					return err
				}
				_, err := failPayoutAsRuntime(t, f.db, failRequest(t, f.db, payout, notPaidBy...))
				return err
			}
			for _, notPaidBy := range [][]string{{}, {paidHash}, {earlierHash}} {
				err := end(notPaidBy...)
				requireDoorRefusal(t, err, FailPayoutPaidAfterThePoint)
				if !strings.Contains(err.Error(), otherHash) {
					t.Fatalf("the refusal beside %v names no other transfer: %v", notPaidBy, err)
				}
			}
			if got := f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`, payout); got != status {
				t.Fatalf("the refused doors left the payout %s", got)
			}
			if err := end(paidHash, otherHash); err != nil {
				t.Fatalf("with both transfers answered: %v", err)
			}
			if got := f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`, payout); got != "failed" {
				t.Fatalf("the payout is %s, want failed", got)
			}
			_, err := f.releaseRepeat(t, payout)
			requireDoorRefusal(t, err, RepeatedPayoutNotHeld)
		})
	}
}

// Only the payout the outflow pays exactly waits: one of its amount elsewhere and one of another amount to its
// destination are claimed, and the door refuses them. A claim asks payout_repeats_outflow of the first alone.
func TestOnlyAPayoutAnOutflowPaysExactlyWaits(t *testing.T) {
	f := newRecoveryFixture(t)
	f.incident(t, f.landed(t, paidHash, recoveryDestination, "2.5", 0, 0), "outside_outflow")
	queue := func(amount, destination string) uuid.UUID {
		id := uuid.New()
		testutil.MustExec(t, f.db, `
			INSERT INTO withdrawals (
				id, blockchain_id, chain_asset_id, amount, destination_type,
				destination_address, fee_policy, status, requested_by, external_id
			) VALUES (?, ?, ?, ?::numeric, 'address', ?, 'normal', 'queued', 'recovery-test', gen_random_uuid()::text)`,
			id, f.network, f.native, amount, destination)
		return id
	}
	amountOnly := queue("2.5", "TVjsyZ7fYF3qLF6BQgPmTEZy1xrNNyVAAA")
	destinationOnly := queue("1", recoveryDestination)
	for _, payout := range []uuid.UUID{amountOnly, destinationOnly} {
		_, err := f.releaseRepeat(t, payout)
		requireDoorRefusal(t, err, RepeatedPayoutNotHeld)
	}
	claimed := map[uuid.UUID]bool{}
	asked := testutil.FunctionCalls(t, f.db, "payout_repeats_outflow", func(tx *gorm.DB) {
		lane, err := outbound.NewStore(tx, outbound.Lane{Name: "tron", Namespace: "tron", Protocol: "tron"})
		if err != nil {
			t.Fatal(err)
		}
		for range 2 {
			lease, err := (&recoveryFixture{network: f.network, lane: lane}).claim(t)
			if err != nil {
				t.Fatalf("claim: %v", err)
			}
			claimed[lease.WithdrawalID] = true
		}
	})
	if !claimed[amountOnly] || !claimed[destinationOnly] || asked != 2 {
		t.Fatalf("the lane claimed %v asking the repeat rule %d times, want the amount-only and destination-only payouts "+
			"and the repeated one alone asked, once a claim", claimed, asked)
	}
	if lease, err := f.claim(t); !errors.Is(err, outbound.ErrNoWork) {
		t.Fatalf("the lane claimed %s (%v), want the repeated payout left queued", lease.WithdrawalID, err)
	}
}

// After a restore that lost thousands of payouts, their merchants repeat each: 2,500 payouts held by as many incidents
// among 20,000 transfers. The merchant's page and the lane's first tick, which claims the payout queued behind
// them, read each held payout's few movements by key, on statistics from before the rows and on fresh ones.
func TestAPayoutBehindThousandsOfHeldOnesIsClaimedInOneTick(t *testing.T) {
	testutil.Budget(t)
	testutil.StartOwnPostgres(t)
	const held, transfers, deadline, bound = 2_500, 20_000, 30 * time.Second, 40 * 2_500
	f := newRecoveryFixture(t)
	testutil.MustExec(t, f.db, `ANALYZE`)
	transfer := f.landed(t, paidHash, recoveryDestination, "2.5", 0, 0)
	incident := f.incident(t, transfer, "outside_outflow")
	// Copies of the fixture's transfer, incident and payout, each with a destination of its own.
	const destination = `'TRepeatScale' || lpad(n::text, 22, '0')`
	for _, copied := range []struct {
		table, own, where string
		source            uuid.UUID
		count             int
	}{
		{"chain_transactions", `'id', md5('t' || n)::uuid, 'tx_hash', md5('t' || n) || md5('h' || n)`, "id = ?",
			transfer, transfers},
		{"chain_events", `'id', md5('e' || n)::uuid, 'chain_transaction_id', md5('t' || n)::uuid, 'event_key', 'e' || n`,
			"chain_transaction_id = ?", transfer, transfers},
		{"chain_effects", `'id', gen_random_uuid(), 'event_id', md5('e' || n)::uuid, 'address',
			CASE WHEN one.amount > 0 THEN ` + destination + ` ELSE one.address END`,
			"event_id = (SELECT id FROM chain_events WHERE chain_transaction_id = ?)", transfer, transfers},
		{"treasury_incidents", `'id', gen_random_uuid(), 'chain_transaction_id', md5('t' || n)::uuid`, "id = ?", incident, held},
		{"withdrawals", `'id', gen_random_uuid(), 'external_id', 'repeat-' || n, 'destination_address', ` + destination,
			"id = ?", f.payout, held},
	} {
		testutil.MustExec(t, f.db, `INSERT INTO `+copied.table+`
			SELECT (jsonb_populate_record(one, jsonb_build_object(`+copied.own+`))).*
			  FROM `+copied.table+` AS one, generate_series(1, ?::int) AS n WHERE `+copied.where, copied.count, copied.source)
	}
	behind := f.anotherPayout(t, "1", "queued")
	for _, statistics := range []string{"from before the rows", "fresh"} {
		if statistics == "fresh" {
			testutil.MustExec(t, f.db, `ANALYZE`)
		}
		ctx, cancel := context.WithTimeout(t.Context(), deadline)
		tx := f.db.WithContext(ctx).Begin()
		store, err := repositories.NewSQLExternalAPIStore(tx, []uuid.UUID{f.network}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		lane, err := outbound.NewStore(tx, outbound.Lane{Name: "tron", Namespace: "tron", Protocol: "tron"})
		if err != nil {
			t.Fatal(err)
		}
		before := testutil.RowsRead(t, tx, "chain_effects")
		page, err := store.ListWithdrawals(ctx, repositories.WithdrawalListQuery{Limit: 100})
		if err != nil || len(page) != 100 {
			t.Fatalf("statistics %s: the merchant's page holds %d payouts (%v), want 100", statistics, len(page), err)
		}
		listed := testutil.RowsRead(t, tx, "chain_effects")
		lease, err := lane.Claim(ctx, "scale-lane", []uuid.UUID{f.network}, time.Minute, outbound.ClaimOptions{},
			func(*gorm.DB, outbound.Lease) error { return nil })
		if err != nil || lease.WithdrawalID != behind {
			t.Fatalf("statistics %s: the lane claims %s (%v), want the payout behind the held ones", statistics,
				lease.WithdrawalID, err)
		}
		claimed := testutil.RowsRead(t, tx, "chain_effects")
		if listed-before > bound || claimed-listed > bound {
			t.Errorf("statistics %s: the page reads %d movements and index entries and the claim %d, want at most %d each",
				statistics, listed-before, claimed-listed, bound)
		}
		tx.Rollback()
		cancel()
	}
}

// Each held repeat of a failed payout reads that payout, its sends and their transactions by key, beside thousands of
// other failed and paid payouts, whatever the statistics: half the failed ones are in no block, half landed. The bound
// is one pass over the payouts, which the claim's own look for a candidate takes on the first statistics, and a half.
func TestAPayoutBehindHeldRepeatsOfFailedOnesReadsEachByKey(t *testing.T) {
	t.Parallel()
	const held, others, bound = 100, 5_000, 30_000
	tables := []string{"withdrawals", "signed_transaction_intents", "chain_transactions"}
	f := newRecoveryFixture(t)
	transfer := f.landed(t, paidHash, recoveryDestination, "2.5", 0, 0)
	testutil.MustExec(t, f.db, `ANALYZE`)
	failed := f.anotherPayout(t, "2.5", "queued")
	testutil.WithTriggersDisabled(t, f.db, "signed_transaction_intents", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO signed_transaction_intents (id, withdrawal_id, blockchain_id, chain_asset_id, signing_generation,
			       withdrawal_fencing_token, protocol, protocol_identity, tx_hash, signed_transaction_bytes,
			       signed_transaction_sha256, signer_key_reference, signed_by, signed_at, tron_expiration)
			SELECT gen_random_uuid(), id, blockchain_id, chain_asset_id, 1, 1, 'tron', '{}', ?, '\x01', sha256('\x01'),
			       'key', 'test', now(), now() + interval '1 day' FROM withdrawals WHERE id = ?`, strings.Repeat("e", 64), failed)
	})
	testutil.PastThePayoutEndingRules(t, f.db, func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `UPDATE withdrawals SET status = 'failed', failure_code = 'protocol_execution_failed',
			failure_message = 'x', next_attempt_at = NULL, completed_at = clock_timestamp() WHERE id = ?`, failed)
	})
	// Copies of the four, each repeat with a failed payout of its own; the first held / 2 failed ones' sends landed.
	const destination = `'destination_address', 'TRepeatScale' || lpad(n::text, 22, '0')`
	for _, copied := range []struct {
		table, own, where string
		source            uuid.UUID
		count             int
	}{
		{"chain_transactions", `'id', md5('t' || n)::uuid, 'tx_hash', md5('t' || n) || md5('t' || n)`, "id = ?", transfer, others},
		{"withdrawals", `'id', md5('f' || n)::uuid, 'external_id', 'failed-' || n, ` + destination, "id = ?", failed, others},
		{"signed_transaction_intents", `'id', gen_random_uuid(), 'withdrawal_id', md5('f' || n)::uuid,
			'tx_hash', CASE WHEN n <= 50 THEN md5('t' || n) || md5('t' || n) ELSE md5('s' || n) || md5('s' || n) END,
			'signed_transaction_sha256', sha256(n::text::bytea)`, "withdrawal_id = ?", failed, others},
		{"withdrawals", `'id', gen_random_uuid(), 'external_id', 'paid-' || n, 'destination_address', 'TPaid' || n,
			'status', 'confirmed', 'failure_code', NULL, 'failure_message', NULL, 'broadcast_at', one.created_at,
			'chain_transaction_id', md5('t' || n)::uuid, 'tx_hash', md5('t' || n) || md5('t' || n)`,
			"n > 50 AND id = ?", failed, others},
		{"withdrawals", `'id', gen_random_uuid(), 'external_id', 'repeat-' || n, ` + destination, "id = ?", f.payout, held},
	} {
		testutil.WithTriggersDisabled(t, f.db, copied.table, func(tx *gorm.DB) {
			testutil.MustExec(t, tx, `INSERT INTO `+copied.table+`
				SELECT (jsonb_populate_record(one, jsonb_build_object(`+copied.own+`))).*
				  FROM `+copied.table+` AS one, generate_series(1, ?::int) AS n WHERE `+copied.where, copied.count, copied.source)
		})
	}
	behind := f.anotherPayout(t, "1", "queued")
	for _, statistics := range []struct {
		name string
		take func()
	}{
		{"of one row", func() {}},
		{"none", func() { testutil.NeverAnalyzed(t, f.db, tables...) }},
		{"fresh", func() { testutil.MustExec(t, f.db, `ANALYZE`) }},
	} {
		statistics.take()
		tx := f.db.Begin()
		lane, err := outbound.NewStore(tx, outbound.Lane{Name: "tron", Namespace: "tron", Protocol: "tron"})
		if err != nil {
			t.Fatal(err)
		}
		before := testutil.RowsRead(t, tx, tables...)
		lease, err := lane.Claim(t.Context(), "scale-lane", []uuid.UUID{f.network}, time.Minute, outbound.ClaimOptions{},
			func(*gorm.DB, outbound.Lease) error { return nil })
		if err != nil || lease.WithdrawalID != behind {
			t.Fatalf("statistics %s: the lane claims %s (%v), want the payout behind the held ones", statistics.name,
				lease.WithdrawalID, err)
		}
		if read := testutil.RowsRead(t, tx, tables...) - before; read > bound {
			t.Errorf("statistics %s: the claim reads %d rows and index entries, want at most %d", statistics.name, read, bound)
		}
		tx.Rollback()
	}
}

// One payment by hand settled hundreds of payouts, and a customer's next equal payout asks it about that customer's
// alone: asked of every payout on it, each of them read every transfer of the payment.
func TestARepeatAsksAPaymentOfManyPayoutsAboutItsOwn(t *testing.T) {
	t.Parallel()
	const settled, bound = 300, 3_000
	f := newRecoveryFixture(t)
	transfer := f.landed(t, paidHash, recoveryDestination, "2.5", 0, 0)
	f.incident(t, transfer, "outside_outflow")
	const destination = `CASE WHEN n > 1 THEN 'TSettled' || n ELSE ? END`
	testutil.WithTriggersDisabled(t, f.db, "withdrawals", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `INSERT INTO withdrawals SELECT (jsonb_populate_record(one, jsonb_build_object(
			'id', gen_random_uuid(), 'external_id', 'settled-' || n, 'destination_address', `+destination+`, 'status', 'confirmed',
			'next_attempt_at', NULL, 'broadcast_at', one.created_at, 'completed_at', now(),
			'chain_transaction_id', ?::uuid, 'tx_hash', ?::text))).*
			FROM withdrawals AS one, generate_series(1, ?::int) AS n WHERE id = ?`,
			recoveryDestination, transfer, paidHash, settled, f.payout)
	})
	testutil.WithTriggersDisabled(t, f.db, "chain_effects", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `INSERT INTO chain_effects SELECT (jsonb_populate_record(one, jsonb_build_object(
			'id', gen_random_uuid(), 'effect_key', 'settled:' || n, 'effect_index', 1000 + n, 'address', 'TSettled' || n))).*
			FROM chain_effects AS one, generate_series(2, ?::int) AS n
			WHERE amount = 2.5 AND event_id IN (SELECT id FROM chain_events WHERE chain_transaction_id = ?)`, settled, transfer)
	})
	testutil.MustExec(t, f.db, `ANALYZE`)
	tx := f.db.Begin()
	defer tx.Rollback()
	before := testutil.RowsRead(t, tx, "chain_effects")
	var held int
	if err := tx.Raw(`SELECT count(*) FROM payout_held_by(?)`, f.payout).Row().Scan(&held); err != nil || held != 0 {
		t.Fatalf("the payment holds the next payout %d times (%v), want none: it answers for the one it settled", held, err)
	}
	if read := testutil.RowsRead(t, tx, "chain_effects") - before; read > bound {
		t.Errorf("the next payout reads %d movements and index entries of %d settled ones, want at most %d", read, settled, bound)
	}
}

// A claim that read its candidate before a hold committed re-reads every hold in its write.
func TestASharedClaimThatReadItsCandidateBeforeAHoldLeavesThePayoutQueued(t *testing.T) {
	for name, hold := range map[string]func(t *testing.T, f *recoveryFixture, transfer uuid.UUID){
		"payout sends": func(t *testing.T, f *recoveryFixture, _ uuid.UUID) {
			if _, err := SetPayoutSends(context.Background(), f.db, PayoutSendHoldRequest{Held: true,
				ConsoleDoor: consoleDoor(t, f.db, payoutSendsConsoleAction, "payout_sends", "every network",
					map[string]any{"held": true, "reason": "a backup"})}); err != nil {
				t.Fatal(err)
			}
		},
		"recovery": func(t *testing.T, f *recoveryFixture, _ uuid.UUID) { testutil.OpenRecoveryHold(t, f.db) },
		"repeated payout": func(t *testing.T, f *recoveryFixture, transfer uuid.UUID) {
			f.incident(t, transfer, "outside_outflow")
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRecoveryFixture(t)
			transfer := f.landed(t, paidHash, recoveryDestination, "2.5", 0, 0)
			// SHARE admits the claim's FOR UPDATE read and holds its write: the hold commits in between.
			holder := f.db.Begin()
			t.Cleanup(func() { holder.Rollback() })
			if err := holder.Exec(`LOCK TABLE withdrawals IN SHARE MODE`).Error; err != nil {
				t.Fatal(err)
			}
			claimed := make(chan error, 1)
			var lease outbound.Lease
			go func() {
				var err error
				lease, err = f.claim(t)
				claimed <- err
			}()
			for waits := 0; f.scalar(t, `SELECT count(*) FROM pg_locks AS lock JOIN pg_stat_activity AS session
			                               ON session.pid = lock.pid
			                              WHERE NOT lock.granted AND lock.locktype = 'relation'
			                                AND session.datname = current_database()`) == "0"; waits++ {
				if waits == 1000 {
					t.Fatal("the claim never waited to write its candidate")
				}
				time.Sleep(20 * time.Millisecond)
			}
			hold(t, f, transfer)
			if err := holder.Rollback().Error; err != nil {
				t.Fatal(err)
			}
			if err := <-claimed; !errors.Is(err, outbound.ErrNoWork) {
				t.Fatalf("the claim after the %s hold = %s, %v; want no work", name, lease.WithdrawalID, err)
			}
			if got := f.scalar(t, `SELECT status || '/' || attempt_count FROM withdrawals WHERE id = ?`,
				f.payout); got != "queued/0" {
				t.Fatalf("the payout is %s, want queued with no attempt spent", got)
			}
			if got := f.scalar(t, `SELECT count(*) FROM lane_item_quarantine`); got != "0" {
				t.Fatalf("%s quarantine rows: a hold is no refusal", got)
			}
		})
	}
}

// A release states what one outflow paid: an outflow that pays the payout of another amount is not named, a later one
// that pays it exactly holds it again, and the door then releases it from that one alone.
func TestAReleaseCoversOnlyTheOutflowItNames(t *testing.T) {
	f := newRecoveryFixture(t)
	f.incident(t, f.landed(t, paidHash, recoveryDestination, "2.5", 0, 0), "outside_outflow")
	f.incident(t, f.landed(t, strings.Repeat("c3", 32), recoveryDestination, "1", 0, 0), "outside_outflow")
	if released, err := f.releaseRepeat(t, f.payout); err != nil || strings.Join(released.Transactions, ",") != paidHash {
		t.Fatalf("the first release = %+v, %v; want it from %s alone", released, err, paidHash)
	}
	f.incident(t, f.landed(t, otherHash, recoveryDestination, "2.5", 0, 0), "outside_outflow")
	if lease, err := f.claim(t); !errors.Is(err, outbound.ErrNoWork) {
		t.Fatalf("the lane claimed %s (%v), want the payout held by the second outflow", lease.WithdrawalID, err)
	}
	released, err := f.releaseRepeat(t, f.payout)
	if err != nil || strings.Join(released.Transactions, ",") != otherHash {
		t.Fatalf("the second release = %+v, %v; want it from %s alone", released, err, otherHash)
	}
	if lease, err := f.claim(t); err != nil || lease.WithdrawalID != f.payout {
		t.Fatalf("after both releases the lane claims %v: %v", lease.WithdrawalID, err)
	}
}

// An outflow answered "paid no payout" holds nothing, so a release beside it names only the outflow that held it.
func TestAReleaseNamesNoOutflowAnsweredPaidNoPayout(t *testing.T) {
	f := newRecoveryFixture(t)
	f.incident(t, f.landed(t, paidHash, recoveryDestination, "2.5", 0, 0), "outside_outflow")
	answered := f.incident(t, f.landed(t, otherHash, recoveryDestination, "2.5", 0, 0), "outside_outflow")
	if err := f.acknowledge(t, answered, true); err != nil {
		t.Fatalf("acknowledge: %v", err)
	}
	released, err := f.releaseRepeat(t, f.payout)
	if err != nil || strings.Join(released.Transactions, ",") != paidHash {
		t.Fatalf("release = %+v, %v; want it from %s alone", released, err, paidHash)
	}
	if got := f.scalar(t, `SELECT count(*) FROM repeated_payout_releases WHERE withdrawal_id = ?`, f.payout); got != "1" {
		t.Fatalf("%s release rows, want 1", got)
	}
}

// Acknowledging an outside outflow answers whether it paid a payout: "no" ends the hold its transaction puts on every
// payout it pays exactly; "yes", or no answer, keeps it, as a send a restore lost needs, whenever its payout was asked
// for. The answer is the acknowledgement's and is final.
func TestAnOutflowAnOperatorSaysPaidNoPayoutHoldsNone(t *testing.T) {
	for _, kind := range []string{"outside_outflow", "reserved_input_spent"} {
		for _, paidNoPayout := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/paid no payout %t", kind, paidNoPayout), func(t *testing.T) {
				f := newRecoveryFixture(t)
				incident := f.incident(t, f.landed(t, paidHash, recoveryDestination, "2.5", 0, 0), kind)
				if err := f.acknowledge(t, incident, paidNoPayout); err != nil {
					t.Fatalf("acknowledge: %v", err)
				}
				held := f.scalar(t, `SELECT (NOT `+sqlfrag.NoRepeatHold("withdrawal")+`)::text || '/' ||
					public.payout_repeats_outflow(withdrawal.id)::text FROM withdrawals AS withdrawal WHERE id = ?`,
					f.payout)
				lease, err := f.claim(t)
				if paidNoPayout {
					if held != "false/false" || err != nil || lease.WithdrawalID != f.payout {
						t.Fatalf("after a no the payout is held %s and the lane claims %v (%v), want it sent", held,
							lease.WithdrawalID, err)
					}
					return
				}
				if held != "true/true" || !errors.Is(err, outbound.ErrNoWork) || f.waitingReason(t, f.payout) != "needs_operator" {
					t.Fatalf("after a yes the payout is held %s and the lane claims %v (%v), want it held", held,
						lease.WithdrawalID, err)
				}
				// The answer is final: the acknowledgement guard refuses a later no.
				var refused error
				testutil.WithPostgresRole(t, f.db, testutil.PostgresAdminRole, func(console *gorm.DB) {
					refused = console.Exec(`UPDATE treasury_incidents SET paid_no_payout = true WHERE id = ?`,
						incident).Error
				})
				if refused == nil || !strings.Contains(refused.Error(), "may only be acknowledged, once") {
					t.Fatalf("a later no = %v, want the acknowledgement guard's refusal", refused)
				}
			})
		}
	}
}

// A landed failed payout's send IS a payout: the answer is never taken for it, and the payout it pays keeps waiting.
func TestALandedFailedPayoutsSendNeverTakesTheAnswer(t *testing.T) {
	f := newRecoveryFixture(t)
	incident := f.incident(t, f.landed(t, paidHash, recoveryDestination, "2.5", 0, 0), "failed_payout_landed")
	err := f.acknowledge(t, incident, true)
	if err == nil || !strings.Contains(err.Error(), "ck_treasury_incidents_paid_no_payout") {
		t.Fatalf("a no on a landed failed payout = %v, want the check's refusal", err)
	}
	if err := f.acknowledge(t, incident, false); err != nil {
		t.Fatalf("acknowledge: %v", err)
	}
	if lease, err := f.claim(t); !errors.Is(err, outbound.ErrNoWork) {
		t.Fatalf("the lane claimed %s (%v), want the payout the failed payout's send paid left queued",
			lease.WithdrawalID, err)
	}
}
