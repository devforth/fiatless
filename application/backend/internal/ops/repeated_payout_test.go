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

	"github.com/devforth/fiatless/application/backend/internal/models"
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

// The fail door ends a repeated payout at once, though it is fresh: the outflow already paid it. The release door then
// has nothing to release.
func TestFailPayoutEndsAPayoutAnOutflowAlreadyPaid(t *testing.T) {
	f := newRecoveryFixture(t)
	f.incident(t, f.landed(t, paidHash, recoveryDestination, "2.5", 0, 0), "outside_outflow")
	failed, err := asRuntime(t, f.db, func(runtime *gorm.DB) (FailedPayout, error) {
		return FailPayout(context.Background(), runtime, FailPayoutRequest{
			WithdrawalID: f.payout, Operator: "alice", Reason: "the outflow paid it"})
	})
	if err != nil || !failed.SetAside || failed.Status != "failed" {
		t.Fatalf("Fail payout = %+v, %v; want the repeated payout failed as set aside", failed, err)
	}
	if got := f.scalar(t, `SELECT string_agg(action, ',') FROM audit_events WHERE target_id = ?`,
		f.payout.String()); got != failPayoutAuditAction {
		t.Fatalf("the payout's audit rows are %s, want one %s", got, failPayoutAuditAction)
	}
	_, err = f.releaseRepeat(t, f.payout)
	requireDoorRefusal(t, err, RepeatedPayoutNotHeld)
	if got := f.scalar(t, `SELECT count(*) FROM repeated_payout_releases`); got != "0" {
		t.Fatalf("%s release rows after Fail payout", got)
	}
}

// Only the payout the outflow pays exactly waits: one of its amount elsewhere and one of another amount to its
// destination are claimed, and the door refuses them.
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
	for range 2 {
		lease, err := f.claim(t)
		if err != nil {
			t.Fatalf("claim: %v", err)
		}
		claimed[lease.WithdrawalID] = true
	}
	if !claimed[amountOnly] || !claimed[destinationOnly] {
		t.Fatalf("the lane claimed %v, want the amount-only and destination-only payouts", claimed)
	}
	if lease, err := f.claim(t); !errors.Is(err, outbound.ErrNoWork) {
		t.Fatalf("the lane claimed %s (%v), want the repeated payout left queued", lease.WithdrawalID, err)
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

// No line credits an issuer, so the transfer match pays an XRPL payout to its currency's issuer on the treasury's debit
// and the destination its redemption names: the fence asks the function about such a payout, and holds it exactly as
// the function does.
func TestAPayoutToAnIssuerWaitsOnAnOutflowOfItsCurrency(t *testing.T) {
	db := testutilDB(t)
	network, coinCode := xrplNetwork(t, db)
	approveIssuer(t, db, network, issuerAlpha)
	admitted, err := AdmitAsset(context.Background(), db, AdmitAssetRequest{
		BlockchainID: network, Standard: models.AssetStandardXRPLIssued, Contract: "USD", Issuer: issuerAlpha,
		Coin: coinCode, Operator: "listing@example.com", Reason: "an IOU",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := EnableAsset(context.Background(), db, EnableAssetRequest{SameCoinConfirmed: true,
		BlockchainID: network, ChainAssetID: admitted.ChainAssetID, Withdraw: true, Operator: "listing@example.com",
		Reason: "verified", VerificationSource: "issuer",
	}); err != nil {
		t.Fatal(err)
	}
	const treasury, customer = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh", "rPT1Sjq2YGrBMTttX4GZHjKu9dyfzbpAYe"
	testutil.MustExec(t, db, `
		INSERT INTO chain_signer_bindings (blockchain_id, signer_profile, derivation_scheme, coin_type, main_address,
		                                   main_derivation_path, activated_at, created_by, change_reason, created_at)
		VALUES (?, 'xrpl-local', 'bip44', 144, ?, 'm/44''/144''/0''/0/0', now(), 'repeat-test', 'test', now())`,
		network, treasury)
	meta, wallet := uuid.New(), uuid.New()
	testutil.SeedCustodyRoot(t, db, meta, network, "main")
	testutil.MustExec(t, db, `INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path)
		VALUES (?, ?, ?, 0, 'm/44''/144''/0''/0/0')`, wallet, treasury, meta)
	var policy uuid.UUID
	var version int64
	if err := db.Raw(`SELECT head.policy_id, policy.version FROM confirmation_policy_heads AS head
		JOIN confirmation_policies AS policy ON policy.id = head.policy_id WHERE head.blockchain_id = ?`, network).
		Row().Scan(&policy, &version); err != nil {
		t.Fatal(err)
	}
	var block uuid.UUID
	var blockHash string
	if err := db.Raw(`SELECT id, block_hash FROM chain_blocks WHERE blockchain_id = ?`, network).Row().
		Scan(&block, &blockHash); err != nil {
		t.Fatal(err)
	}
	// The treasury sent 5 USD to the customer, its line's debit and the customer's credit, and redeemed 5 USD at the
	// issuer, its debit alone. Neither named a destination tag, which the decoder records as null.
	type move struct{ address, amount string }
	for _, outflow := range []struct {
		hash, key, recipient string
		moves                []move
	}{
		{strings.Repeat("A1", 32), "payment", customer, []move{{treasury, "-5"}, {customer, "5"}}},
		{strings.Repeat("B2", 32), "redemption", issuerAlpha, []move{{treasury, "-5"}}},
	} {
		transfer, event := uuid.New(), uuid.New()
		testutil.MustExec(t, db, `
			INSERT INTO chain_transactions (
				id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash, state, succeeded,
				sender_address, recipient_address, effective_policy_id, effective_policy_version,
				required_confirmation_count, current_confirmation_count, remaining_confirmation_count, progress_percent,
				required_position, confirmed_at, confirmation_calculated_at, scanner_stale, metadata, created_at, updated_at
			) VALUES (?, ?, ?, ?, 1, ?, 'confirmed', true, ?, ?, ?, ?, 1, 1, 0, 100, 1, now(), now(), false,
			          '{"destination_tag": null}', now(), now())`,
			transfer, network, outflow.hash, block, blockHash, treasury, outflow.recipient, policy, version)
		testutil.MustExec(t, db, `
			INSERT INTO chain_events (id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id,
			                          event_key, tx_id, event_kind, source, status, finality, allowlist_revision)
			VALUES (?, ?, ?, 1, ?, ?, 'xrpl:repeat:' || ?, 'repeat-' || ?, 'xrpl_issued_payment', 'node', 'canonical',
			        'finalized', (SELECT max(revision) FROM asset_allowlist_revisions WHERE blockchain_id = ?))`,
			event, network, block, blockHash, transfer, outflow.key, outflow.key, network)
		for index, effect := range outflow.moves {
			testutil.MustExec(t, db, `
				INSERT INTO chain_effects (id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address,
				                           amount, raw_amount, kind)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?::numeric, ?, 'balance_delta')`,
				uuid.New(), network, event, effect.address, index, admitted.ChainAssetID, effect.address, effect.amount,
				effect.amount)
		}
		testutil.MustExec(t, db, `
			INSERT INTO treasury_incidents (blockchain_id, chain_transaction_id, wallet_id, chain_asset_id, amount, kind)
			VALUES (?, ?, ?, ?, -5, 'outside_outflow')`, network, transfer, wallet, admitted.ChainAssetID)
	}
	queue := func(destination string) uuid.UUID {
		id := uuid.New()
		testutil.MustExec(t, db, `
			INSERT INTO withdrawals (
				id, blockchain_id, chain_asset_id, amount, destination_type,
				destination_address, fee_policy, status, requested_by, external_id
			) VALUES (?, ?, ?,
			          5, 'address', ?, 'normal', 'queued', 'repeat-test', gen_random_uuid()::text)`,
			id, network, admitted.ChainAssetID, destination)
		return id
	}
	for destination, want := range map[string]bool{
		issuerAlpha: true, customer: true, "rf1BiGeXwwQoi8Z2ueFYTEXSwuJYfV2Jpn": false,
	} {
		payout := queue(destination)
		var fence, function bool
		if err := db.Raw(`SELECT NOT `+sqlfrag.NoRepeatHold("withdrawal")+`, public.payout_repeats_outflow(withdrawal.id)
			FROM withdrawals AS withdrawal WHERE withdrawal.id = ?`, payout).Row().Scan(&fence, &function); err != nil {
			t.Fatal(err)
		}
		if fence != want || function != want {
			t.Errorf("a payout of 5 USD to %s: held by the fence %t, by the function %t; want %t", destination, fence,
				function, want)
		}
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
				if refused == nil || !strings.Contains(refused.Error(), "already acknowledged") {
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
