package evmoutbound

import (
	"context"
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	"fiatless/internal/outbound"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A sweep follows its asset's sweeping switch and its policy, never the asset's payouts: with payouts of the asset and
// of native off it still signs, and with sweeping off or its policy removed it waits unclaimed.
func TestASweepFollowsItsAssetsSweepingAndPolicyNotItsPayouts(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		changes []string
		want    string
	}{
		"payouts off": {
			changes: []string{`UPDATE chain_asset_states SET withdraw_enabled = false WHERE blockchain_id = ?`},
			want:    "broadcast/1/"},
		// The schema takes sweeping off only with the policy.
		"sweeping off": {changes: []string{`DELETE FROM chain_sweep_policies WHERE blockchain_id = ?`,
			`UPDATE chain_asset_states SET sweep_enabled = false WHERE blockchain_id = ?`}, want: "queued/0/"},
		"its policy removed": {
			changes: []string{`DELETE FROM chain_sweep_policies WHERE blockchain_id = ?`}, want: "queued/0/"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := seedSweepFixture(t)
			source := f.source(t, 41)
			sweepID := f.sweep(t, f.db, source, f.nativeAssetID, "1", roomyFee, nil)
			if err := f.db.Transaction(func(tx *gorm.DB) error {
				for _, change := range tc.changes {
					testutil.MustExec(t, tx, change, f.blockchainID)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			f.asSweeper(t, sweepNode(ether("2"), nil), func(worker *Worker) { cycle(t, worker, 1) })
			if state := sweepState(t, f.db, sweepID); !strings.HasPrefix(state, tc.want) {
				t.Fatalf("the sweep is %s, want %s", state, tc.want)
			}
		})
	}
}

// A sweep whose fee ceiling the project's native account cannot hold waits unclaimed, spending no attempt.
func TestASweepTheProjectCannotHoldTheFeeOfWaitsUnclaimed(t *testing.T) {
	t.Parallel()
	f := seedSweepFixture(t)
	source := f.source(t, 42)
	// The fixture funds five ether.
	sweepID := f.sweep(t, f.db, source, f.nativeAssetID, "1", ether("6").String(), nil)
	node := sweepNode(ether("100"), nil)
	f.asSweeper(t, node, func(worker *Worker) { cycle(t, worker, 1) })
	if state := sweepState(t, f.db, sweepID); state != "queued/0/-/0/0/-" || len(node.sent) != 0 {
		t.Fatalf("a sweep the project cannot hold the fee of is %s with %d sent, want it waiting", state,
			len(node.sent))
	}
}

// Signing holds the fee the sweep's amount was fixed under, under the lock too: an estimate past it writes nothing.
func TestASweepIsNeverPreparedPastItsFeeCeiling(t *testing.T) {
	t.Parallel()
	f := seedSweepFixture(t)
	source := f.source(t, 43)
	f.sweep(t, f.db, source, f.nativeAssetID, "1", "20999999999999", nil)
	execution, err := f.store.claim(t.Context(), "evm-sweep-ceiling", time.Minute, []uuid.UUID{f.blockchainID}, true, "")
	if err != nil {
		t.Fatal(err)
	}
	signer, err := f.keys.Signer(t.Context(), outbound.DepositKey{
		WalletID: source.walletID, DerivationPath: source.path, Address: source.lower(),
	})
	if err != nil {
		t.Fatal(err)
	}
	// 21,000 gas at 1 gwei: one wei past the ceiling.
	if _, err := f.store.PrepareSignedAttempt(t.Context(), execution.Lease, signer, SignedAttemptEstimate{
		GasLimit: 21_000, LegacyGasPrice: big.NewInt(1_000_000_000), ProviderID: preparationProviderID,
	}); !errors.Is(err, ErrSweepFeeAboveCeiling) {
		t.Fatalf("a fee past the sweep's ceiling was prepared: %v", err)
	}
	if state := sweepState(t, f.db, execution.Lease.WithdrawalID); state != "signing/1/-/0/0/-" {
		t.Fatalf("the refused preparation left %s, want nothing written", state)
	}
}

// A payout's attempt that names no principal is refused at broadcast and at the send gate: only a sweep holds none.
func TestAPayoutsAttemptWithoutItsPrincipalIsRefused(t *testing.T) {
	t.Parallel()
	fixture, prepared := prepareCanonicalSendAuthorization(t)
	stripped := prepared
	stripped.PrincipalReservationID, stripped.PrincipalReservationToken, stripped.PrincipalAmount = uuid.Nil, uuid.Nil, ""
	if err := fixture.store.AcceptBroadcast(t.Context(), stripped, stripped.TxHash); !errors.Is(err,
		ErrBroadcastConflict) {
		t.Fatalf("a payout broadcast without its principal was accepted: %v", err)
	}
	err := fixture.store.WithCanonicalSendAuthorization(t.Context(), stripped.canonicalSendRequest(fixture.blockchainID),
		func(context.Context) error {
			t.Fatal("a payout without its principal reached the node")
			return nil
		})
	if !errors.Is(err, ErrCanonicalSendAdmissionDenied) {
		t.Fatalf("the send gate answered %v, want its admission denied", err)
	}
}

// The treasury's nonce drift names the payouts it holds back, never a sweep: a deposit address's nonce is its own.
func TestATreasuryNonceDriftNamesNoSweep(t *testing.T) {
	t.Parallel()
	f := seedSweepFixture(t)
	source := f.source(t, 44)
	sweepID := f.sweep(t, f.db, source, f.nativeAssetID, "1", roomyFee, nil)
	payoutID := createPreparationWithdrawal(t, f.preparationFixture, f.nativeAssetID, "1")
	node := &fakeOutboundNode{nonce: 1, gasPrice: big.NewInt(1_000_000_000)}
	asRuntime(t, f.preparationFixture, map[uuid.UUID]NodeRPC{f.blockchainID: node}, func(worker *Worker) {
		cycle(t, worker, 1)
	})
	if state := payoutState(t, f.preparationFixture, payoutID); state != "queued/0/"+treasuryNonceDriftCode+"/0/0" {
		t.Fatalf("premise: the payout is %s, want it held by the treasury's drift", state)
	}
	if state := sweepState(t, f.db, sweepID); state != "queued/0/-/0/0/-" {
		t.Fatalf("the treasury's drift named the sweep: %s", state)
	}
}
