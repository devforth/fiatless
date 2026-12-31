package confirmationworker

import (
	"context"
	"errors"
	"testing"
	"time"

	chaintron "github.com/devforth/fiatless/application/backend/internal/chainsync/tron"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/solanaoutbound"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/tronoutbound"
	"github.com/devforth/fiatless/application/backend/internal/xrploutbound"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The merchant's repeat of the payout: a new one of the same asset, amount, address and tag.
func repeatPayout(t *testing.T, db *gorm.DB, payout uuid.UUID) (repeat, network uuid.UUID) {
	t.Helper()
	repeat = uuid.New()
	mustExec(t, db, `
		INSERT INTO withdrawals (id, blockchain_id, chain_asset_id, amount, destination_type, destination_address,
			destination_tag, fee_policy, status, next_attempt_at, requested_by, external_id)
		SELECT ?, blockchain_id, chain_asset_id, amount, destination_type, destination_address, destination_tag,
		       fee_policy, 'queued', clock_timestamp(), 'repeat-test', gen_random_uuid()::text
		  FROM withdrawals WHERE id = ?`, repeat, payout)
	if err := db.Raw(`SELECT blockchain_id FROM withdrawals WHERE id = ?`, payout).Row().Scan(&network); err != nil {
		t.Fatal(err)
	}
	return repeat, network
}

func requireMayLandAgain(t *testing.T, db *gorm.DB, payout uuid.UUID, want bool) {
	t.Helper()
	var state string
	var may bool
	if err := db.Raw(`SELECT w.status, `+outbound.MayLandAgain("w")+` FROM withdrawals AS w WHERE w.id = ?`, payout).
		Row().Scan(&state, &may); err != nil || state != "failed" || may != want {
		t.Fatalf("premise: the payout is %s, may land again %t (%v); want failed, %t", state, may, err, want)
	}
}

// The lane that claims, whatever its family's execution type is.
type repeatClaim func(network uuid.UUID) (uuid.UUID, error)

func claimed[E any](claim func(context.Context, string, []uuid.UUID, time.Duration) (E, error), lease func(E) outbound.Lease) repeatClaim {
	return func(network uuid.UUID) (uuid.UUID, error) {
		execution, err := claim(context.Background(), "repeat-worker", []uuid.UUID{network}, time.Minute)
		if err != nil {
			return uuid.Nil, err
		}
		return lease(execution).WithdrawalID, nil
	}
}

func requireRepeatHeld(t *testing.T, db *gorm.DB, payout uuid.UUID, claim repeatClaim) (repeat uuid.UUID) {
	t.Helper()
	repeat, network := repeatPayout(t, db, payout)
	if got, err := claim(network); !errors.Is(err, outbound.ErrNoWork) {
		t.Errorf("the lane claimed %s (%v), want the repeat %s left for a person", got, err, repeat)
	}
	return repeat
}

// On the claim Tron, Solana, XRPL and Bitcoin share: a payout the chain failed, whose block a reorg took, may land
// again and pay, so its merchant's repeat waits for a person.
func TestARepeatOfAFailedPayoutAReorgTookWaitsOnTheSharedClaim(t *testing.T) {
	t.Parallel()
	tron := func(f tronReorgFixture) repeatClaim {
		return claimed(f.store.Claim, func(e *tronoutbound.Execution) outbound.Lease { return e.Lease })
	}
	t.Run("tron, off chain", func(t *testing.T) {
		t.Parallel()
		f := seedTronNetwork(t)
		f.rewind(t, settleTronPayout(t, &f, 42, 420_000, false).Block)
		requireMayLandAgain(t, f.db, f.withdrawalID, true)
		requireRepeatHeld(t, f.db, f.withdrawalID, tron(f))
	})
	// The bytes are back in a block and pay this time; no incident names them until they confirm.
	t.Run("tron, landed again and not confirmed", func(t *testing.T) {
		t.Parallel()
		f := seedTronNetwork(t)
		landed := settleTronPayout(t, &f, 42, 420_000, false)
		seedTreasuryWalletOf(t, f.db, f.transactionID, "m/44h/195h/0h/0/0")
		f.rewind(t, landed.Block)
		writeAsScanner(t, f.db, f.blockchainID, f.payoutAt(t, 70, 420_000, true))
		requireMayLandAgain(t, f.db, f.withdrawalID, false)
		repeat := requireRepeatHeld(t, f.db, f.withdrawalID, tron(f))
		f.confirmAt(t, 70)
		if got := payoutState(t, f.db, f.withdrawalID); got !=
			"failed/protocol_execution_failed off_chain=false confirmed=0 failed=1 incidents=failed_payout_landed:-2.5" {
			t.Fatalf("premise: the first payout is %q, want it landed and paid", got)
		}
		var status string
		if err := f.db.Raw(`SELECT status FROM withdrawals WHERE id = ?`, repeat).Row().Scan(&status); err != nil ||
			status != "queued" {
			t.Errorf("the first payout paid the customer and the repeat is %q (%v), want it still queued", status, err)
		}
	})
	t.Run("solana, off chain", func(t *testing.T) {
		t.Parallel()
		orphan := settleSolanaLane(t, true, false, 0)
		projectCanonicalOrphan(t, orphan.db, orphan.transactionID, "repeat-reorg")
		requireMayLandAgain(t, orphan.db, orphan.withdrawalID, true)
		store, err := solanaoutbound.NewStore(orphan.db)
		if err != nil {
			t.Fatal(err)
		}
		requireRepeatHeld(t, orphan.db, orphan.withdrawalID,
			claimed(store.Claim, func(e *solanaoutbound.Execution) outbound.Lease { return e.Lease }))
	})
	t.Run("xrpl, off chain", func(t *testing.T) {
		t.Parallel()
		orphan := settleXRPLLane(t, false, false)
		projectCanonicalOrphan(t, orphan.db, orphan.transactionID, "repeat-reorg")
		requireMayLandAgain(t, orphan.db, orphan.withdrawalID, true)
		store, err := xrploutbound.NewStore(orphan.db)
		if err != nil {
			t.Fatal(err)
		}
		requireRepeatHeld(t, orphan.db, orphan.withdrawalID,
			claimed(store.Claim, func(e *xrploutbound.Execution) outbound.Lease { return e.Lease }))
	})
}

// The last look before money can leave: a repeat its lane had claimed when the reorg took the first payout's failure is
// not signed.
func TestARepeatClaimedBeforeTheReorgIsNotSigned(t *testing.T) {
	t.Parallel()
	f := seedTronNetwork(t)
	landed := settleTronPayout(t, &f, 42, 420_000, false)
	repeat, network := repeatPayout(t, f.db, f.withdrawalID)
	execution, err := f.store.Claim(context.Background(), "repeat-worker", []uuid.UUID{network}, time.Minute)
	if err != nil || execution.Lease.WithdrawalID != repeat {
		t.Fatalf("premise: claim = %+v, %v; want the repeat %s", execution, err, repeat)
	}
	f.rewind(t, landed.Block)
	_, err = f.store.PrepareSignedTransaction(context.Background(), execution.Lease, f.signer, tronSigningRequest(2*time.Second))
	testutil.RequireRefusal(t, err, "55000", "payout_repeats_outflow", "sign the repeat")
}

// The scanner has read past the expiration of what the payout signed, so nothing of it can land.
func (f tronReorgFixture) closeTheWindow(t *testing.T) {
	t.Helper()
	var expiration time.Time
	if err := f.db.Raw(`SELECT tron_expiration FROM signed_transaction_intents WHERE withdrawal_id = ?`,
		f.withdrawalID).Row().Scan(&expiration); err != nil {
		t.Fatal(err)
	}
	testutil.BuryCheckpointBlock(t, f.db, f.blockchainID, chaintron.Stream, chaintron.AbsenceProofDepth)
	mustExec(t, f.db, `UPDATE chain_blocks SET block_time = ? WHERE blockchain_id = ?`, expiration.Add(time.Hour),
		f.blockchainID)
	requireMayLandAgain(t, f.db, f.withdrawalID, false)
}

// The other side: a payout the chain failed and holds, and one whose window closed after the reorg, hold no repeat.
func TestARepeatOfAFailedPayoutThatCanLandNoMoreIsSentOnTheSharedClaim(t *testing.T) {
	t.Parallel()
	for name, end := range map[string]func(*testing.T, tronReorgFixture, func()){
		"the chain holds its failure": func(*testing.T, tronReorgFixture, func()) {},
		"its expiration is past": func(t *testing.T, f tronReorgFixture, rewind func()) {
			rewind()
			f.closeTheWindow(t)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := seedTronNetwork(t)
			landed := settleTronPayout(t, &f, 42, 420_000, false)
			end(t, f, func() { f.rewind(t, landed.Block) })
			repeat, network := repeatPayout(t, f.db, f.withdrawalID)
			execution, err := f.store.Claim(context.Background(), "repeat-worker", []uuid.UUID{network}, time.Minute)
			if err != nil || execution.Lease.WithdrawalID != repeat {
				t.Fatalf("claim = %+v, %v; want the repeat %s", execution, err, repeat)
			}
		})
	}
}

// While the scanner cannot read the network nothing proves a failed payout dead: its repeat's merchant reads that the
// network is unavailable, not that a person must act.
func TestTheRepeatOfADeadPayoutWaitsForTheNetworkWhileTheScannerFails(t *testing.T) {
	t.Parallel()
	f := seedTronNetwork(t)
	landed := settleTronPayout(t, &f, 42, 420_000, false)
	f.rewind(t, landed.Block)
	f.closeTheWindow(t)
	repeat, _ := repeatPayout(t, f.db, f.withdrawalID)
	store, err := repositories.NewSQLExternalAPIStore(f.db, []uuid.UUID{f.blockchainID}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	reads := func(when, want string) {
		t.Helper()
		record, err := store.GetWithdrawal(t.Context(), repeat)
		if err != nil {
			t.Fatal(err)
		}
		got := "nothing"
		if record.WaitingReason != nil {
			got = string(*record.WaitingReason)
		}
		if got != want {
			t.Errorf("%s: the merchant reads %s, want %s", when, got, want)
		}
	}
	reads("the scanner reads", "nothing")
	mustExec(t, f.db, `UPDATE chain_sync_checkpoints SET last_error = 'node_request_failed' WHERE blockchain_id = ?`,
		f.blockchainID)
	reads("one node request failed", "network_unavailable")
}
