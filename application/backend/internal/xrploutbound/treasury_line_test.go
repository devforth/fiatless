package xrploutbound

import (
	"context"
	"errors"
	"math/big"
	"testing"
	"time"

	"fiatless/internal/testutil"
	"fiatless/internal/treasurycustody"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The treasury's wallet rows, which the overview reads the treasury's address from.
func (f *fixture) treasuryWallet(t *testing.T) {
	t.Helper()
	metaID := uuid.New()
	mustExec(t, f.db, `INSERT INTO wallet_meta (id, main_wallet, blockchain_id) VALUES (?, ?, ?)`,
		metaID, treasuryAddress, f.blockchainID)
	mustExec(t, f.db, `
		INSERT INTO wallets (id, address, meta_id, "index", derivation_path, created_at, updated_at)
		VALUES (?, ?, ?, 0, 'm/44h/144h/0h/0/0', now(), now())`, uuid.New(), treasuryAddress, metaID)
}

// What Home's "Ready to pay out" and New Withdrawal's "Available" show, read as the runtime role.
func (f *fixture) payableOf(t *testing.T, assetID uuid.UUID) string {
	t.Helper()
	payable := "not listed"
	fee := big.NewInt(testFeeDrops)
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		networks, err := treasurycustody.Overview(context.Background(), runtime,
			map[uuid.UUID]treasurycustody.PayoutCeiling{f.blockchainID: {Fee: fee, TokenFee: fee, LedgerFee: fee}})
		if err != nil {
			t.Fatalf("overview: %v", err)
		}
		for _, network := range networks {
			for _, asset := range network.Assets {
				if asset.AssetID == assetID {
					payable = asset.Payable
				}
			}
		}
	})
	return payable
}

// The issuer froze the treasury's line (Individual Freeze): no retry or funding can send it, so the payout fails by
// name at once, however much the line holds.
func TestAPayoutFromATreasuryLineTheIssuerFrozeFailsOnItsFirstAttempt(t *testing.T) {
	for name, balance := range map[string]string{"enough on the line": exactIssuedAmount, "too little": "1"} {
		t.Run(name, func(t *testing.T) {
			newIssuedFixture(t, false).frozenLinePayoutFailsAtOnce(t, balance)
		})
	}
}

func (f *issuedFixture) frozenLinePayoutFailsAtOnce(t *testing.T, balance string) {
	t.Helper()
	mustExec(t, f.db, `UPDATE withdrawals SET next_attempt_at = now() + interval '10 years' WHERE id = ?`,
		f.fixture.withdrawalID)
	node := &issuedNode{
		account: AccountState{Sequence: 7, ValidatedLedger: 900, BalanceDrops: 50_000_000, OwnerCount: 1},
		line: TrustLine{
			Present: true, Balance: balance, Limit: exactIssuedAmount,
			PeerFrozen: true, Authorized: true, ObservedLedger: 900,
		},
	}

	lastErr := f.runLane(t, node, 3)

	if got := f.scalar(t, `
		SELECT status || '/' || COALESCE(failure_code, '-') || '/' || COALESCE(failure_retryable::text, '-') || '/' ||
		       attempt_count || '/' ||
		       (SELECT count(*) FROM withdrawal_reservations WHERE withdrawal_id = w.id) || '/' ||
		       (SELECT count(*) FROM signed_transaction_intents WHERE withdrawal_id = w.id) || '/' ||
		       COALESCE((SELECT string_agg(event_type, ',') FROM outbox_events
		                  WHERE aggregate_id = w.id::text
		                    AND event_type IN ('withdrawal.confirmed', 'withdrawal.failed',
		                                       'withdrawal.attempts_exhausted')), '-')
		  FROM withdrawals AS w WHERE id = ?`, f.withdrawalID); got !=
		"failed/"+RefusalIssuerFroze+"/false/1/0/0/withdrawal.failed" {
		t.Fatalf("status/failure/retryable/attempts/holds/intents/events = %s (last cycle answered %v), want failed "+
			"by the issuer's freeze on its first attempt, nothing held or signed", got, lastErr)
	}
	if lastErr != nil {
		t.Fatalf("a cycle after the payout failed: %v", lastErr)
	}
}

// A treasury with no line of the currency holds none of it: the payout waits to be funded, spending no attempt.
func TestAnIssuedPayoutWaitsWhileTheTreasuryHasNoLine(t *testing.T) {
	f := newIssuedFixture(t, false)
	mustExec(t, f.db, `UPDATE withdrawals SET next_attempt_at = now() + interval '10 years' WHERE id = ?`,
		f.fixture.withdrawalID)
	node := &issuedNode{
		account: AccountState{Sequence: 7, ValidatedLedger: 900, BalanceDrops: 50_000_000, OwnerCount: 1},
		line:    TrustLine{ObservedLedger: 900},
	}

	lastErr := f.runLane(t, node, 3)

	if got := f.payoutState(t, f.withdrawalID); got != "queued/0/"+fundsHeldBackCode+"/0/0/fence=0" {
		t.Fatalf("payout = %s (last cycle answered %v), want waiting unclaimed for the treasury's funds", got, lastErr)
	}
}

// The gate admitted the payout on its line, and the line was gone by signing: still a wait for funds, never a failure.
func TestATreasuryLineGoneBySigningIsAWaitForFunds(t *testing.T) {
	f := newIssuedFixture(t, false)
	f.payable(t)
	execution := f.claimIssued(t)
	f.trustLine(t, treasuryAddress, "0", "0", false, false, true)

	_, err := f.prepare(t, execution)

	var refused treasuryLineRefused
	if !errors.Is(err, ErrIssuedFundsUnmet) || errors.As(err, &refused) {
		t.Fatalf("prepare answered %v, want the missing treasury line read as funds to wait for", err)
	}
}

// A line the gate refuses for anything but its balance sends nothing; a balance below the probe's unit still counts.
func TestNothingIsPayableFromATreasuryLineThatRefusesToSend(t *testing.T) {
	for name, testCase := range map[string]struct {
		requiresAuthorization, frozen, peerFrozen, authorized bool
		balance, want                                         string
	}{
		"a line that sends":            {authorized: true, balance: "100", want: "100"},
		"a balance below one unit":     {authorized: true, balance: "0.5", want: "0.5"},
		"frozen by its issuer":         {peerFrozen: true, authorized: true, balance: "100", want: "0"},
		"frozen by this deployment":    {frozen: true, authorized: true, balance: "100", want: "0"},
		"not authorized by its issuer": {requiresAuthorization: true, balance: "100", want: "0"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newIssuedFixture(t, testCase.requiresAuthorization)
			f.treasuryWallet(t)
			f.trustLine(t, treasuryAddress, "1000", testCase.balance,
				testCase.frozen, testCase.peerFrozen, testCase.authorized)
			f.reserve(t, treasuryAddress, 20_000_000)

			if got := f.payableOf(t, f.issuedAssetID); got != testCase.want {
				t.Fatalf("USD payable = %s, want %s", got, testCase.want)
			}
		})
	}
}

// Read at ledger 1000 with 100 USD; a 40 USD payout settles at 1007. The line still says 100 until it is read again.
func TestTheIssuedPayableLeavesOutWhatAPayoutTookAfterTheLineWasRead(t *testing.T) {
	f := newIssuedFixture(t, false)
	f.treasuryWallet(t)
	f.trustLine(t, treasuryAddress, "1000", "100", false, false, true)
	f.trustLine(t, destinationAddress, "10000000000000000", "0", false, false, true)
	f.reserve(t, treasuryAddress, 20_000_000)
	mustExec(t, f.db, `UPDATE withdrawals SET next_attempt_at = now() + interval '10 years' WHERE id IN (?, ?)`,
		f.withdrawalID, f.fixture.withdrawalID)
	f.withdrawalID = f.seedIssuedWithdrawal(t, "40")
	if got := f.payableOf(t, f.issuedAssetID); got != "100" {
		t.Fatalf("premise: USD payable before the payout = %s, want the line's 100", got)
	}

	execution := f.claimIssued(t)
	prepared, err := f.store.PrepareSignedTransaction(context.Background(), execution.Lease, f.signer, f.request(7, 1000))
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if _, err := f.store.Broadcast(context.Background(), prepared, time.Second,
		func(context.Context, string) (SendOutcome, string, error) { return SendAccepted, "rippled-1", nil }); err != nil {
		t.Fatalf("broadcast: %v", err)
	}
	f.observeOutcomeAt(t, prepared.TxHash, prepared.FeeDrops, true, 1007)
	if err := f.store.SettleNext(context.Background(), "settler-1"); err != nil {
		t.Fatalf("settle: %v", err)
	}
	if got := f.payableOf(t, f.issuedAssetID); got != "60" {
		t.Fatalf("USD payable after the payout settled above the reading = %s, want 100 less the 40 it took", got)
	}

	// A reading at the payout's own ledger already shows it gone: nothing comes off twice.
	f.trustLineAt(t, treasuryAddress, "60", 1007)
	if got := f.payableOf(t, f.issuedAssetID); got != "60" {
		t.Fatalf("USD payable at a reading at the payout's own ledger = %s, want the line's 60", got)
	}
}

func (f *issuedFixture) trustLineAt(t *testing.T, address, balance string, ledger uint32) {
	t.Helper()
	if err := f.store.RecordTrustLine(context.Background(), TrustLineObservation{
		BlockchainID: f.blockchainID, Address: address, ChainAssetID: f.issuedAssetID,
		Limit: "1000", Balance: balance, Authorized: true, ObservedLedger: ledger,
	}); err != nil {
		t.Fatalf("record the trust line of %s: %v", address, err)
	}
}
