package bitcoinoutbound

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const foreignSpend = "9e9e9e9e9e9e9e9e9e9e9e9e9e9e9e9e9e9e9e9e9e9e9e9e9e9e9e9e9e9e9e9e"

// Signs and broadcasts the fixture's payout as the lane does; returns its coin reservation.
func (f *outboundFixture) broadcastPayout(t *testing.T) uuid.UUID {
	t.Helper()
	f.asRuntime(t, &stubNode{outcome: SendAccepted}, &stubFees{rate: 10}, func(worker *Worker) { f.cycles(t, worker, 1) })
	if got := f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`, f.withdrawalID); got != "broadcast" {
		t.Fatalf("the payout is %s, want broadcast", got)
	}
	return uuid.MustParse(f.scalar(t, `SELECT id::text FROM bitcoin_utxo_reservations WHERE withdrawal_id = ?`,
		f.withdrawalID))
}

func (f *outboundFixture) failSpent(t *testing.T, attested bool) (ops.FailedSpentPayout, error) {
	t.Helper()
	var failed ops.FailedSpentPayout
	var err error
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		failed, err = ops.FailSpentPayout(context.Background(), runtime, ops.FailSpentPayoutRequest{
			WithdrawalID: f.withdrawalID, SpenderIsNotThisPayout: attested, Operator: "operator@example.test",
			Reason: "the coin went to a transaction this payout never signed"})
	})
	return failed, err
}

// A transaction the payout never signed spends its coin. Settlement and Fail payout refuse it, and
// before fail-spent-payout it kept both holds for good.
func TestAPayoutWhoseCoinAnotherTransactionSpentEndsThroughTheSpentCoinsDoor(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	ctx := context.Background()
	f.fund(t, nonPalindromicTxID, 0, 900_000)
	f.observeSpend(t, foreignSpend, f.spentOutpoints(t, f.broadcastPayout(t)))
	var out bytes.Buffer
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store, err := NewStore(runtime)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.ParkUnresolvableSigning(ctx, []uuid.UUID{f.blockchainID}, "bitcoin-gate"); err != nil {
			t.Fatalf("park: %v", err)
		}
		if err := store.SettleNext(ctx, "settler"); !errors.Is(err, ErrUnrecognisedSpend) {
			t.Fatalf("settlement = %v, want the foreign spend refused", err)
		}
		_, err = ops.FailPayout(ctx, runtime, ops.FailPayoutRequest{
			WithdrawalID: f.withdrawalID, Operator: "operator@example.test", Reason: "its coin went elsewhere"})
		var refusal *ops.FailPayoutRefusal
		if !errors.As(err, &refusal) || refusal.Code != ops.FailPayoutNotQueued {
			t.Fatalf("Fail payout = %v, want %s", err, ops.FailPayoutNotQueued)
		}
		if err := ops.Run(ctx, runtime, ops.Dependencies{}, &out, []string{"fail-spent-payout", "-withdrawal", f.withdrawalID.String(),
			"-spender-is-not-this-payout", "-operator", "operator@example.test",
			"-reason", "the coin went to a transaction this payout never signed"}); err != nil {
			t.Fatalf("fail-spent-payout: %v", err)
		}
		if err := store.SettleNext(ctx, "settler"); !errors.Is(err, ErrNothingToSettle) {
			t.Fatalf("settlement after the door = %v, want nothing to settle", err)
		}
		if _, err := store.ParkUnresolvableSigning(ctx, []uuid.UUID{f.blockchainID}, "bitcoin-gate"); !errors.Is(err,
			ErrNothingToPark) {
			t.Fatalf("parking after the door = %v, want nothing to park", err)
		}
	})
	if !strings.Contains(out.String(), "spent by:       "+foreignSpend) || !strings.Contains(out.String(),
		"released holds: 2") {
		t.Fatalf("the door printed %q", out.String())
	}
	const want = "failed/coins_spent_elsewhere/active=0/released=2/cases=cancelled:coins_spent_elsewhere" +
		"/events=payout.failed/audited=cli:operator@example.test"
	if got := f.scalar(t, `
		SELECT w.status || '/' || w.failure_code ||
		       '/active=' || (SELECT count(*) FROM withdrawal_reservations WHERE withdrawal_id = w.id AND status = 'active') ||
		       '/released=' || (SELECT count(*) FROM withdrawal_reservations
		                         WHERE withdrawal_id = w.id AND release_reason_code = 'coins_spent_elsewhere') ||
		       '/cases=' || (SELECT string_agg(status || ':' || COALESCE(resolution_code, '-'), ',')
		                       FROM outbound_reconciliation_cases WHERE withdrawal_id = w.id) ||
		       '/events=' || (SELECT string_agg(event_type, ',') FROM outbox_events
		                       WHERE aggregate_id = w.id::text AND event_type = 'payout.failed') ||
		       '/audited=' || (SELECT string_agg(actor_id, ',') FROM audit_events
		                        WHERE target_id = w.id::text AND action = 'withdrawal.failed_on_coins_spent_elsewhere')
		  FROM withdrawals AS w WHERE w.id = ?`, f.withdrawalID); got != want {
		t.Fatalf("after the door the payout is\n%s\nwant\n%s", got, want)
	}
}

// One of two coins spent elsewhere: the payout is parked at once, and the door gives the other coin back.
func TestTheSpentCoinsDoorGivesBackTheCoinsNoTransactionSpent(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	f.fund(t, nonPalindromicTxID, 0, 300_000)
	f.fund(t, strings.Repeat("7c", 32), 0, 300_000)
	reservation := f.broadcastPayout(t)
	f.observeSpend(t, foreignSpend, f.spentOutpoints(t, reservation)[:1])
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store, err := NewStore(runtime)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.ParkUnresolvableSigning(context.Background(), []uuid.UUID{f.blockchainID},
			"bitcoin-gate"); err != nil {
			t.Fatalf("park a payout with one coin spent elsewhere: %v", err)
		}
	})
	if got := f.scalar(t, `SELECT attention_reason_code FROM outbound_reconciliation_cases WHERE withdrawal_id = ?`,
		f.withdrawalID); got != codeSignedCoinsSpentElsewhere {
		t.Fatalf("parked as %s, want %s", got, codeSignedCoinsSpentElsewhere)
	}
	var failed ops.FailedSpentPayout
	err := testutil.DoorBehindALockedPayoutCase(t, f.db, f.withdrawalID, func() (err error) {
		failed, err = f.failSpent(t, true)
		return err
	})
	if err != nil || failed.ReleasedCoins != 1 || failed.ReleasedHolds != 2 {
		t.Fatalf("door = %+v, %v; want one coin and two holds back", failed, err)
	}
	if got := f.scalar(t, `
		SELECT (SELECT string_agg(status || ':' || COALESCE(spent_by_txid, '-'), ',' ORDER BY status)
		          FROM bitcoin_utxos WHERE blockchain_id = r.blockchain_id) || '/' ||
		       r.status || ':' || r.release_reason_code
		  FROM bitcoin_utxo_reservations AS r WHERE r.id = ?`, reservation); got !=
		"available:-,spent:"+foreignSpend+"/released:coins_spent_elsewhere" {
		t.Fatalf("coins and reservation after the door: %s", got)
	}
}

// Between sends the payout is queued with its coins held, and a claim that died leaves it signing under a lapsed
// lease: the door ends it in both, but not while a live claim holds it.
func TestTheSpentCoinsDoorEndsAQueuedOrStrandedPayoutButNotOneALiveClaimHolds(t *testing.T) {
	for name, lease := range map[string]time.Duration{"queued between sends": 0, "a claim that died": 2 * time.Second} {
		t.Run(name, func(t *testing.T) {
			f := newOutboundFixture(t)
			f.fund(t, nonPalindromicTxID, 0, 900_000)
			f.signAndLoseTheAnswer(t)
			f.observeSpend(t, foreignSpend, []string{nonPalindromicTxID + ":0"})
			f.due(t)
			claim := f.claim(t)
			_, err := f.failSpent(t, true)
			var refusal *ops.SpentPayoutRefusal
			if !errors.As(err, &refusal) || refusal.Code != ops.SpentPayoutNotAwaiting {
				t.Fatalf("door under a live claim = %v, want %s", err, ops.SpentPayoutNotAwaiting)
			}
			if err := f.store.ReleaseClaim(context.Background(), claim.Lease, 0, CodeSigningFailed); err != nil {
				t.Fatalf("release: %v", err)
			}
			if lease > 0 {
				f.due(t)
				if _, err := f.store.Claim(context.Background(), "worker-that-dies", []uuid.UUID{f.blockchainID},
					lease); err != nil {
					t.Fatalf("claim: %v", err)
				}
				f.awaitLapsedLease(t)
			}
			if failed, err := f.failSpent(t, true); err != nil || failed.ReleasedHolds != 2 {
				t.Fatalf("door = %+v, %v", failed, err)
			}
			if got := f.scalar(t, `SELECT status || '/' || failure_code || '/' || COALESCE(lease_owner, '-')
				 FROM withdrawals WHERE id = ?`, f.withdrawalID); got != "failed/coins_spent_elsewhere/-" {
				t.Fatalf("the payout is %s", got)
			}
		})
	}
}

// A coin the node takes ends its missing episode: reserving it clears the answer.
func TestACoinTheNodeTakesForgetsItWasCalledMissing(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	coin := f.fund(t, nonPalindromicTxID, 0, 900_000)
	mustExec(t, f.db, `UPDATE bitcoin_utxos SET node_missing_since_position = 1 WHERE id = ?`, coin)
	f.broadcastPayout(t)
	if got := f.scalar(t, `SELECT status || '/' || COALESCE(node_missing_since_position::text, '-')
		 FROM bitcoin_utxos WHERE id = ?`, coin); got != "reserved/-" {
		t.Fatalf("the reserved coin is %s, want reserved/-", got)
	}
}

// The door refuses while any version of the payout can still land, and for a payout with no signed coins.
func TestTheSpentCoinsDoorRefusesWithoutAForeignConfirmedSpend(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		attested bool
		spend    func(t *testing.T, f *outboundFixture, reservation uuid.UUID)
		code     string
	}{
		{name: "nothing spent its coins", attested: true, code: ops.SpentCoinsNotProven},
		{name: "unattested", spend: func(t *testing.T, f *outboundFixture, reservation uuid.UUID) {
			f.observeSpend(t, foreignSpend, f.spentOutpoints(t, reservation))
		}},
		// Even one whose transfer the scanner cannot read as paid: that is settlement's to refuse, not a foreign spend.
		{name: "its own version spent them", attested: true, code: ops.SpentCoinsNotProven,
			spend: func(t *testing.T, f *outboundFixture, reservation uuid.UUID) {
				f.credited = "0"
				own := f.scalar(t, `SELECT txid FROM bitcoin_transaction_intents WHERE withdrawal_id = ?`, f.withdrawalID)
				f.observeSpend(t, own, f.spentOutpoints(t, reservation))
			}},
		{name: "the spend is not ingested yet", attested: true, code: ops.SpentCoinsNotProven,
			spend: func(t *testing.T, f *outboundFixture, reservation uuid.UUID) {
				f.recordSpend(t, foreignSpend, f.spentOutpoints(t, reservation))
			}},
		// A version altered in flight keeps its outputs: paying the destination the amount, it is this payout.
		{name: "the spend pays the destination the amount", attested: true, code: ops.SpentPayoutPaid,
			spend: func(t *testing.T, f *outboundFixture, reservation uuid.UUID) {
				outpoints := f.spentOutpoints(t, reservation)
				f.recordSpend(t, foreignSpend, outpoints)
				mustExec(t, f.db, `
					INSERT INTO chain_effects (
						id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
						address, amount, raw_amount, kind)
					SELECT gen_random_uuid(), event.blockchain_id, event.id, 'out:0', 50, withdrawal.chain_asset_id,
					       withdrawal.destination_address, withdrawal.amount, '500000', 'balance_delta'
					  FROM chain_events AS event, withdrawals AS withdrawal
					 WHERE event.tx_id = ? AND withdrawal.id = ?`, foreignSpend, f.withdrawalID)
				f.ingest(t)
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newOutboundFixture(t)
			f.fund(t, nonPalindromicTxID, 0, 900_000)
			reservation := f.broadcastPayout(t)
			if tc.spend != nil {
				tc.spend(t, f, reservation)
			}
			_, err := f.failSpent(t, tc.attested)
			var refusal *ops.SpentPayoutRefusal
			switch {
			case tc.code == "" && !errors.Is(err, ops.ErrInvalidSpentPayout):
				t.Fatalf("door = %v, want the missing attestation refused", err)
			case tc.code != "" && (!errors.As(err, &refusal) || refusal.Code != tc.code):
				t.Fatalf("door = %v, want %s", err, tc.code)
			}
			// The helper's own rule, for any caller that does not ask bitcoin_payout_paid_by first.
			if tc.code == ops.SpentPayoutPaid {
				if got := f.scalar(t, `SELECT COALESCE(public.bitcoin_payout_coin_spender(?, ?), '-')`, f.withdrawalID,
					f.blockchainID); got != "-" {
					t.Fatalf("bitcoin_payout_coin_spender names %s, which paid the payout: no spend elsewhere", got)
				}
			}
			if got := f.scalar(t, `
				SELECT w.status || '/' || (SELECT count(*) FROM withdrawal_reservations
				                            WHERE withdrawal_id = w.id AND status = 'active')
				  FROM withdrawals AS w WHERE w.id = ?`, f.withdrawalID); got != "broadcast/2" {
				t.Fatalf("the refused door left the payout %s, want broadcast/2", got)
			}
		})
	}
	t.Run("a payout that never signed", func(t *testing.T) {
		f := newOutboundFixture(t)
		_, err := f.failSpent(t, true)
		var refusal *ops.SpentPayoutRefusal
		if !errors.As(err, &refusal) || refusal.Code != ops.SpentPayoutNotAwaiting {
			t.Fatalf("door = %v, want %s", err, ops.SpentPayoutNotAwaiting)
		}
	})
	t.Run("no such payout", func(t *testing.T) {
		f := newOutboundFixture(t)
		f.withdrawalID = uuid.New()
		if _, err := f.failSpent(t, true); !errors.Is(err, ops.ErrSpentPayoutNotFound) {
			t.Fatalf("door = %v, want no such withdrawal", err)
		}
	})
}

// The schema's own fences: no hold and no signed coin goes back for coins spent elsewhere without the foreign spend.
func TestNothingGoesBackForCoinsSpentElsewhereWithoutTheForeignSpend(t *testing.T) {
	for name, tc := range map[string]struct {
		release func(f *outboundFixture, reservation uuid.UUID) func(tx *gorm.DB) error
		refusal string
	}{
		"the holds": {
			release: func(f *outboundFixture, _ uuid.UUID) func(tx *gorm.DB) error {
				return func(tx *gorm.DB) error {
					return tx.Exec(`
						UPDATE withdrawal_reservations
						   SET status = 'released', release_reason_code = 'coins_spent_elsewhere',
						       released_by = 'operator@example.test', terminal_at = clock_timestamp(),
						       updated_at = clock_timestamp()
						 WHERE withdrawal_id = ? AND status = 'active'`, f.withdrawalID).Error
				}
			},
			refusal: "a payout hold is released for coins spent elsewhere only once",
		},
		"the coins": {
			release: func(_ *outboundFixture, reservation uuid.UUID) func(tx *gorm.DB) error {
				return func(tx *gorm.DB) error {
					if err := tx.Exec(`
						UPDATE bitcoin_utxos SET status = 'available', reserved_by_reservation_id = NULL
						 WHERE reserved_by_reservation_id = ?`, reservation).Error; err != nil {
						return err
					}
					return tx.Exec(`
						UPDATE bitcoin_utxo_reservations
						   SET status = 'released', lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
						       release_reason_code = 'coins_spent_elsewhere', released_by = 'operator@example.test',
						       terminal_at = clock_timestamp(), updated_at = clock_timestamp()
						 WHERE id = ?`, reservation).Error
				}
			},
			refusal: "cannot be released; a signed Bitcoin transaction never expires",
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newOutboundFixture(t)
			f.fund(t, nonPalindromicTxID, 0, 900_000)
			f.fund(t, strings.Repeat("7c", 32), 0, 300_000)
			reservation := f.broadcastPayout(t)
			// A coin the payout did not take went to a foreign spend: that proves nothing about the payout.
			f.observeSpend(t, foreignSpend, []string{strings.Repeat("7c", 32) + ":0"})
			testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
				if err := runtime.Transaction(tc.release(f, reservation)); err == nil ||
					!strings.Contains(err.Error(), tc.refusal) {
					t.Fatalf("release = %v, want %q", err, tc.refusal)
				}
			})
		})
	}
}
