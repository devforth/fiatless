package bitcoinoutbound

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/ops/opstest"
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

// Says of the paying spend that it paid something else: no word of a person's fails a payout its own coins paid.
func (f *outboundFixture) failSpent(t *testing.T) (ops.FailedPayout, error) {
	t.Helper()
	return opstest.Fail(t, f.db, f.withdrawalID, paidElsewhere)
}

// A transaction the payout never signed spends its coin: settlement refuses it, and "It was not paid" ends the payout.
func TestAPayoutWhoseCoinAnotherTransactionSpentIsFailedByTheDoor(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	ctx := context.Background()
	f.fund(t, nonPalindromicTxID, 0, 900_000)
	f.observeSpend(t, foreignSpend, f.spentOutpoints(t, f.broadcastPayout(t)))
	asLane := func(run func(store *Store)) {
		testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
			store, err := NewStore(runtime)
			if err != nil {
				t.Fatal(err)
			}
			run(store)
		})
	}
	asLane(func(store *Store) {
		if _, err := store.ParkUnresolvableSigning(ctx, []uuid.UUID{f.blockchainID}, "bitcoin-gate"); err != nil {
			t.Fatalf("park: %v", err)
		}
		if err := store.SettleNext(ctx, "settler"); !errors.Is(err, ErrUnrecognisedSpend) {
			t.Fatalf("settlement = %v, want the foreign spend refused", err)
		}
	})
	if failed, err := f.failSpent(t); err != nil || failed.ReleasedHolds != 2 {
		t.Fatalf("the door = %+v, %v; want both holds back", failed, err)
	}
	asLane(func(store *Store) {
		if err := store.SettleNext(ctx, "settler"); !errors.Is(err, ErrNothingToSettle) {
			t.Fatalf("settlement after the door = %v, want nothing to settle", err)
		}
		if _, err := store.ParkUnresolvableSigning(ctx, []uuid.UUID{f.blockchainID}, "bitcoin-gate"); !errors.Is(err,
			ErrNothingToPark) {
			t.Fatalf("parking after the door = %v, want nothing to park", err)
		}
	})
	const want = "failed/failed_by_operator/active=0/released=2/cases=cancelled:failed_by_operator" +
		"/events=payout.failed/audited=owner@example.test:" + foreignSpend
	if got := f.scalar(t, `
		SELECT w.status || '/' || w.failure_code ||
		       '/active=' || (SELECT count(*) FROM withdrawal_reservations WHERE withdrawal_id = w.id AND status = 'active') ||
		       '/released=' || (SELECT count(*) FROM withdrawal_reservations
		                         WHERE withdrawal_id = w.id AND release_reason_code = 'failed_by_operator') ||
		       '/cases=' || (SELECT string_agg(status || ':' || COALESCE(resolution_code, '-'), ',')
		                       FROM outbound_reconciliation_cases WHERE withdrawal_id = w.id) ||
		       '/events=' || (SELECT string_agg(event_type, ',') FROM outbox_events
		                       WHERE aggregate_id = w.id::text AND event_type = 'payout.failed') ||
		       '/audited=' || (SELECT string_agg(actor_id || ':' || (metadata ->> 'spent_by'), ',') FROM audit_events
		                        WHERE target_id = w.id::text AND action = 'withdrawal.failed_by_operator')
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
	var failed ops.FailedPayout
	err := testutil.DoorBehindALockedPayoutCase(t, f.db, f.withdrawalID, func() (err error) {
		failed, err = f.failSpent(t)
		return err
	})
	if err != nil || failed.ReleasedHolds != 2 {
		t.Fatalf("door = %+v, %v; want two holds back", failed, err)
	}
	if got := f.scalar(t, `
		SELECT (SELECT string_agg(status || ':' || COALESCE(spent_by_txid, '-'), ',' ORDER BY status)
		          FROM bitcoin_utxos WHERE blockchain_id = r.blockchain_id) || '/' ||
		       r.status || ':' || r.release_reason_code
		  FROM bitcoin_utxo_reservations AS r WHERE r.id = ?`, reservation); got !=
		"available:-,spent:"+foreignSpend+"/released:failed_by_operator" {
		t.Fatalf("coins and reservation after the door: %s", got)
	}
}

// Between sends the payout is queued with its coins held, and a claim that died leaves it signing under a lapsed
// lease: the door ends it in both, but not while a live claim holds it.
func TestTheSpentCoinsDoorEndsAQueuedOrStrandedPayoutButNotOneALiveClaimHolds(t *testing.T) {
	for name, lease := range map[string]time.Duration{"queued between sends": time.Minute, "a claim that died": 2 * time.Second} {
		t.Run(name, func(t *testing.T) {
			f := newOutboundFixture(t)
			f.fund(t, nonPalindromicTxID, 0, 900_000)
			f.signAndLoseTheAnswer(t)
			f.due(t)
			// Claimed before the spend: nothing claims a payout whose coin is gone.
			claim, err := f.store.Claim(context.Background(), "worker-1", []uuid.UUID{f.blockchainID}, lease)
			if err != nil {
				t.Fatalf("claim: %v", err)
			}
			f.observeSpend(t, foreignSpend, []string{nonPalindromicTxID + ":0"})
			if name == "a claim that died" {
				f.awaitLapsedLease(t)
			} else {
				_, err := f.failSpent(t)
				var refusal *ops.DoorRefusal
				if !errors.As(err, &refusal) || refusal.Code != ops.PayoutInFlight {
					t.Fatalf("door under a live claim = %v, want %s", err, ops.PayoutInFlight)
				}
				if err := f.store.ReleaseClaim(context.Background(), claim.Lease, 0, CodeSigningFailed); err != nil {
					t.Fatalf("release: %v", err)
				}
			}
			if failed, err := f.failSpent(t); err != nil || failed.ReleasedHolds != 2 {
				t.Fatalf("door = %+v, %v", failed, err)
			}
			if got := f.scalar(t, `SELECT status || '/' || failure_code || '/' || COALESCE(lease_owner, '-')
				 FROM withdrawals WHERE id = ?`, f.withdrawalID); got != "failed/failed_by_operator/-" {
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
		name  string
		spend func(t *testing.T, f *outboundFixture, reservation uuid.UUID)
		code  string
	}{
		{name: "nothing spent its coins", code: ops.PayoutSendMayLand},
		// Even one whose transfer the scanner cannot read as paid: that is settlement's to refuse, not a foreign spend.
		{name: "its own version spent them", code: ops.PayoutSendMayLand,
			spend: func(t *testing.T, f *outboundFixture, reservation uuid.UUID) {
				f.credited = "0"
				own := f.scalar(t, `SELECT txid FROM bitcoin_transaction_intents WHERE withdrawal_id = ?`, f.withdrawalID)
				f.observeSpend(t, own, f.spentOutpoints(t, reservation))
			}},
		{name: "the spend is not ingested yet", code: ops.PayoutSendMayLand,
			spend: func(t *testing.T, f *outboundFixture, reservation uuid.UUID) {
				f.recordSpend(t, foreignSpend, f.spentOutpoints(t, reservation))
			}},
		// A version altered in flight keeps its outputs: paying the destination the amount, it is this payout.
		{name: "the spend pays the destination the amount", code: ops.FailPayoutPaidByItsCoins,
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
			_, err := opstest.Fail(t, f.db, f.withdrawalID, foreignSpend)
			opstest.RequireRefusal(t, err, tc.code, tc.name)
			// The helper's own rule, for any caller that does not ask for the paying one first.
			if tc.code == ops.FailPayoutPaidByItsCoins {
				if got := f.scalar(t, `SELECT COALESCE(public.bitcoin_payout_coin_spender(?, ?, FALSE), '-')`, f.withdrawalID,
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
		_, err := f.failSpent(t)
		opstest.RequireRefusal(t, err, ops.FailPayoutInItsLane, "a payout that never signed")
	})
	t.Run("no such payout", func(t *testing.T) {
		f := newOutboundFixture(t)
		f.withdrawalID = uuid.New()
		if _, err := f.failSpent(t); !errors.Is(err, ops.ErrConsoleDoorNotFound) {
			t.Fatalf("door = %v, want no such withdrawal", err)
		}
	})
}

// The schema's own fences: no hold and no signed coin of a failed payout goes back without the foreign spend.
func TestNothingOfAFailedPayoutGoesBackWithoutTheForeignSpend(t *testing.T) {
	for name, tc := range map[string]struct {
		release func(f *outboundFixture, reservation uuid.UUID) func(tx *gorm.DB) error
		refusal string
	}{
		"the holds": {
			release: func(f *outboundFixture, _ uuid.UUID) func(tx *gorm.DB) error {
				return func(tx *gorm.DB) error {
					return tx.Exec(`
						UPDATE withdrawal_reservations
						   SET status = 'released', release_reason_code = 'failed_by_operator',
						       released_by = 'operator@example.test', terminal_at = clock_timestamp(),
						       updated_at = clock_timestamp()
						 WHERE withdrawal_id = ? AND status = 'active'`, f.withdrawalID).Error
				}
			},
			refusal: "a payout hold is released as failed by an operator only once nothing it signed can land",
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
						   SET status = 'released', release_reason_code = 'failed_by_operator', released_by = 'operator@example.test',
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
