package evmoutbound

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// What EVM alone asks of the settlement it shares with the other families: an id of its own for each posting, exactly
// its two holds, and a link only to a broadcast row's own, still unlinked hash.
func TestAnEVMSettlementPostsUnderTheIDsItsPayoutFixes(t *testing.T) {
	t.Parallel()
	fixture := seedCanonicalSettlementFixture(t, models.ChainTransactionStateConfirmed, true, true, true, testSignerAddress)
	if _, err := fixture.broadcast.store.processNextCanonicalWithdrawalAllNetworks(t.Context(), "settlement-worker"); err != nil {
		t.Fatalf("settle: %v", err)
	}
	var postings []struct{ ID, Role string }
	if err := fixture.broadcast.db.Raw(`SELECT id::text AS id, role FROM ledger_postings WHERE withdrawal_id = ?
		ORDER BY role DESC`, fixture.broadcast.prepared.WithdrawalID).Scan(&postings).Error; err != nil {
		t.Fatal(err)
	}
	if len(postings) != 2 || postings[0].Role != "principal" || postings[1].Role != "network_fee" {
		t.Fatalf("postings = %+v, want the principal and the fee", postings)
	}
	for _, posting := range postings {
		want := uuid.NewSHA1(uuid.NameSpaceOID, []byte(
			"fiatless:evm:settlement:"+posting.Role+":"+fixture.broadcast.prepared.WithdrawalID.String())).String()
		if posting.ID != want {
			t.Errorf("the %s posting is %s, want %s", posting.Role, posting.ID, want)
		}
	}
}

func TestAnEVMPayoutWithoutItsTwoExactHoldsIsRefused(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]string{
		"its fee's hold gone": `status = 'released', release_reason_code = 'test', released_by = 'test',
			terminal_at = clock_timestamp() WHERE purpose = 'network_fee'`,
		"its principal's hold gone": `status = 'released', release_reason_code = 'test', released_by = 'test',
			terminal_at = clock_timestamp() WHERE purpose = 'principal'`,
		"its principal's hold one unit short": `amount = amount - 0.000001 WHERE purpose = 'principal'`,
		"its principal's hold of another asset": `chain_asset_id = fee.chain_asset_id,
			ledger_account_id = fee.ledger_account_id
			FROM (SELECT chain_asset_id, ledger_account_id, withdrawal_id AS paid FROM withdrawal_reservations
			       WHERE purpose = 'network_fee') AS fee WHERE purpose = 'principal' AND fee.paid = withdrawal_id`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fixture := seedCanonicalSettlementFixture(
				t, models.ChainTransactionStateConfirmed, true, true, true, testSignerAddress)
			payout := fixture.broadcast.prepared.WithdrawalID
			testutil.WithTriggersDisabled(t, fixture.broadcast.db, "withdrawal_reservations", func(tx *gorm.DB) {
				testutil.MustExec(t, tx, `UPDATE withdrawal_reservations SET `+change+` AND withdrawal_id = ?`, payout)
			})
			_, err := fixture.broadcast.store.processNextCanonicalWithdrawalAllNetworks(t.Context(), "settlement-worker")
			if !errors.Is(err, ErrCanonicalSettlementConflict) {
				t.Fatalf("settle = %v, want ErrCanonicalSettlementConflict", err)
			}
			var state string
			if err := fixture.broadcast.db.Raw(`SELECT status || '/' ||
				(SELECT count(*) FROM ledger_postings WHERE withdrawal_id = payout.id)
				FROM withdrawals AS payout WHERE id = ?`, payout).Scan(&state).Error; err != nil {
				t.Fatal(err)
			}
			if state != "broadcast/0" {
				t.Fatalf("the refused payout is %s, want broadcast with no posting", state)
			}
		})
	}
}

// Tron, Solana and XRPL release a free fee's hold; an EVM transaction always pays, so a zero is a misread receipt.
func TestAnEVMPayoutWithAFeeOfZeroIsRefused(t *testing.T) {
	t.Parallel()
	fixture := seedCanonicalSettlementFixtureCharging(t, models.ChainTransactionStateConfirmed,
		true, true, false, testSignerAddress, "0", "0")
	_, err := fixture.broadcast.store.processNextCanonicalWithdrawalAllNetworks(t.Context(), "settlement-worker")
	if !errors.Is(err, ErrCanonicalSettlementConflict) {
		t.Fatalf("settle = %v, want ErrCanonicalSettlementConflict", err)
	}
	assertCanonicalSettlementState(t, fixture, models.WithdrawalStatusBroadcast, 0, 0, 0, 0)
}

func TestAnEVMPayoutIsLinkedOnceAndOnlyToItsOwnHash(t *testing.T) {
	t.Parallel()
	fixture := seedCanonicalSettlementFixture(t, models.ChainTransactionStateConfirmed, true, true, true, testSignerAddress)
	db, payout, landed := fixture.broadcast.db, fixture.broadcast.prepared.WithdrawalID, fixture.transaction
	now := databaseTime(t, db)
	link := func(tx *gorm.DB, hash string) error {
		return outbound.LinkConfirming(tx, payout, landed.ID, hash, true, now)
	}
	for name, probe := range map[string]struct {
		want error
		run  func(tx *gorm.DB) error
	}{
		"its own hash":   {nil, func(tx *gorm.DB) error { return link(tx, landed.TxHash) }},
		"another's hash": {outbound.ErrStateConflict, func(tx *gorm.DB) error { return link(tx, "0x"+strings.Repeat("9", 64)) }},
		"again": {outbound.ErrStateConflict, func(tx *gorm.DB) error {
			if err := link(tx, landed.TxHash); err != nil {
				return err
			}
			return link(tx, landed.TxHash)
		}},
		"finished on its transaction": {nil, func(tx *gorm.DB) error {
			if err := link(tx, landed.TxHash); err != nil {
				return err
			}
			return outbound.FinishWithdrawal(tx, payout, landed.ID, true, "", now)
		}},
		"finished on another transaction": {outbound.ErrStateConflict, func(tx *gorm.DB) error {
			if err := link(tx, landed.TxHash); err != nil {
				return err
			}
			return outbound.FinishWithdrawal(tx, payout, uuid.New(), true, "", now)
		}},
		"failed on another transaction": {outbound.ErrStateConflict, func(tx *gorm.DB) error {
			if err := link(tx, landed.TxHash); err != nil {
				return err
			}
			return outbound.FinishWithdrawal(tx, payout, uuid.New(), false, "reverted", now)
		}},
	} {
		tx := db.Begin()
		if err := probe.run(tx); !errors.Is(err, probe.want) {
			t.Errorf("%s = %v, want %v", name, err, probe.want)
		}
		tx.Rollback()
	}

	// The schema lets a broadcast row carry a link already; settlement takes no such row for its own.
	testutil.WithTriggersDisabled(t, db, "withdrawals", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `UPDATE withdrawals SET chain_transaction_id = ? WHERE id = ?`, landed.ID, payout)
	})
	_, err := fixture.broadcast.store.processNextCanonicalWithdrawalAllNetworks(t.Context(), "settlement-worker")
	if !errors.Is(err, ErrCanonicalSettlementConflict) {
		t.Fatalf("settle a row linked already = %v, want ErrCanonicalSettlementConflict", err)
	}
	assertCanonicalSettlementState(t, fixture, models.WithdrawalStatusBroadcast, 0, 0, 0, 0)
}

// The shared requeue and failure ask for the fence alone: whose claim it is, the EVM lane asks before them.
func TestAnEVMClaimEndsOnlyForTheWorkerThatHoldsIt(t *testing.T) {
	t.Parallel()
	fixture := seedStoreFixture(t, fixtureOptions{withdrawals: 1, runtimeActivate: -time.Minute, signerActivate: -time.Minute})
	execution, err := fixture.store.claimAllNetworks(t.Context(), "worker", time.Minute)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	otherOwner, otherFence := execution.Lease, execution.Lease
	otherOwner.Owner = "another-worker"
	otherFence.FencingToken++
	for name, lease := range map[string]Lease{"another worker": otherOwner, "another fence": otherFence} {
		if err := fixture.store.RetryPreBroadcast(t.Context(), lease, 0, "retryable"); !errors.Is(err, ErrLeaseLost) {
			t.Errorf("a retry of %s = %v, want ErrLeaseLost", name, err)
		}
		if err := fixture.store.FailPreBroadcast(t.Context(), lease, "failed", "It failed"); !errors.Is(err, ErrLeaseLost) {
			t.Errorf("a failure of %s = %v, want ErrLeaseLost", name, err)
		}
	}
	if err := fixture.store.FailPreBroadcast(t.Context(), execution.Lease, "failed", "It failed"); err != nil {
		t.Fatalf("the claim's own failure: %v", err)
	}
}
