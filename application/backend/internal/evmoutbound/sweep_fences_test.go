package evmoutbound

import (
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A sweep follows its asset's sweeping switch and its policy, never the asset's payouts: with payouts of the asset and
// of native off it still signs, and with sweeping off or its policy removed it ends at once, unread and unsigned.
func TestASweepFollowsItsAssetsSweepingAndPolicyNotItsPayouts(t *testing.T) {
	t.Parallel()
	ended := "failed/0/" + outbound.SweepNotAdmittedCode + "/0/0/" + outbound.SweepNotAdmittedCode
	for name, tc := range map[string]struct {
		changes []string
		want    string
	}{
		"payouts off": {
			changes: []string{`UPDATE chain_assets SET withdraw_enabled = false WHERE blockchain_id = ?`},
			want:    "broadcast/1/"},
		// A person's off keeps the row and switches it off.
		"sweeping off": {changes: []string{`UPDATE chain_sweep_policies SET enabled = false WHERE blockchain_id = ?`},
			want: ended},
		"its policy removed": {
			changes: []string{`DELETE FROM chain_sweep_policies WHERE blockchain_id = ?`}, want: ended},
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

// Its policy's switch is read once more under the signing's lock: off since the claim, nothing is signed.
func TestASweepWhosePolicyWentOffSinceItsClaimIsNotSigned(t *testing.T) {
	t.Parallel()
	f := seedSweepFixture(t)
	sweepID := f.sweep(t, f.db, f.source(t, 43), f.nativeAssetID, "1", roomyFee, nil)
	node := &actingNode{fakeOutboundNode: sweepNode(ether("2"), nil), onHead: func() {
		if state := sweepState(t, f.db, sweepID); !strings.HasPrefix(state, "signing/1/") {
			t.Errorf("premise: the sweep is %s when its policy goes off, want it claimed", state)
		}
		testutil.MustExec(t, f.db, `UPDATE chain_sweep_policies SET enabled = false WHERE blockchain_id = ?`, f.blockchainID)
	}}
	f.asSweeper(t, node, func(worker *Worker) { cycle(t, worker, 1) })
	if state := sweepState(t, f.db, sweepID); state != "queued/1/prepare_failed/0/0/-" || len(node.sent) != 0 {
		t.Fatalf("the sweep is %s after %d sends, want nothing signed or sent", state, len(node.sent))
	}
}

// A sweep pays the treasury bound when it was planned, and only while it stays bound: re-bound by hand past the door,
// which refuses while any deposit address exists, the sweep ends unread and unsigned rather than pay the old one.
func TestASweepToATreasuryNoLongerBoundEndsUnsigned(t *testing.T) {
	t.Parallel()
	f := seedSweepFixture(t)
	sweepID := f.sweep(t, f.db, f.source(t, 42), f.nativeAssetID, "1", roomyFee, nil)
	testutil.WithTriggersDisabled(t, f.db, "chain_signer_bindings", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `UPDATE chain_signer_bindings SET main_address = ? WHERE blockchain_id = ?`,
			common.HexToAddress("0x5eed000000000000000000000000000000000042").Hex(), f.blockchainID)
	})
	node := sweepNode(ether("2"), nil)
	f.asSweeper(t, node, func(worker *Worker) { cycle(t, worker, 1) })
	if state := sweepState(t, f.db, sweepID); state != "failed/0/"+outbound.SweepNotAdmittedCode+"/0/0/"+
		outbound.SweepNotAdmittedCode || len(node.sent) != 0 || len(node.balanceReads) != 0 {
		t.Fatalf("the sweep is %s having read %d balances and sent %d, want ended unread and unsigned", state,
			len(node.balanceReads), len(node.sent))
	}
}

// A full read batch of sweeps of a token whose policy an operator removed never stands in front of the others: each
// ends unread, and the native sweep behind them is read and sent.
func TestSweepsTheirAssetNoLongerAdmitsNeverHoldTheOthersBack(t *testing.T) {
	t.Parallel()
	f := seedSweepFixture(t)
	ended := map[uuid.UUID]common.Address{}
	for index := range uint32(sweepReadBatch) {
		source := f.source(t, 50+index)
		ended[f.sweep(t, f.db, source, f.tokenAssetID, "100", roomyFee, nil)] = common.HexToAddress(source.address)
	}
	native := f.sweep(t, f.db, f.source(t, 60), f.nativeAssetID, "1", roomyFee, nil)
	testutil.MustExec(t, f.db, `DELETE FROM chain_sweep_policies WHERE chain_asset_id = ?`, f.tokenAssetID)

	node := sweepNode(ether("2"), big.NewInt(1_000_000_000))
	f.asSweeper(t, node, func(worker *Worker) { cycle(t, worker, 2) })
	if state := sweepState(t, f.db, native); !strings.HasPrefix(state, "broadcast/1/") {
		t.Fatalf("the native sweep behind them is %s, want sent", state)
	}
	for id, source := range ended {
		if state := sweepState(t, f.db, id); state != "failed/0/"+outbound.SweepNotAdmittedCode+"/0/0/"+
			outbound.SweepNotAdmittedCode {
			t.Fatalf("a sweep of the token with no policy is %s, want ended unsigned", state)
		}
		for _, read := range node.balanceReads {
			if read.account == source {
				t.Fatalf("the node was read for %s, a sweep its asset no longer admits", source.Hex())
			}
		}
	}
}

// A sweep whose fee ceiling the ledger's native account cannot hold waits unclaimed, spending no attempt.
func TestASweepTheLedgerCannotHoldTheFeeOfWaitsUnclaimed(t *testing.T) {
	t.Parallel()
	f := seedSweepFixture(t)
	source := f.source(t, 42)
	// The fixture funds five ether.
	sweepID := f.sweep(t, f.db, source, f.nativeAssetID, "1", ether("6").String(), nil)
	node := sweepNode(ether("100"), nil)
	f.asSweeper(t, node, func(worker *Worker) { cycle(t, worker, 1) })
	if state := sweepState(t, f.db, sweepID); state != "queued/0/-/0/0/-" || len(node.sent) != 0 {
		t.Fatalf("a sweep the ledger cannot hold the fee of is %s with %d sent, want it waiting", state,
			len(node.sent))
	}
}

// The native-funds gauge counts the queued sweeps the claim leaves waiting on the ledger's native account: a ceiling
// past what it can hold, never one it can hold or a sweep no longer queued, and no series where none is queued.
func TestTheNativeFundsGaugeCountsTheSweepsTheClaimLeavesWaiting(t *testing.T) {
	t.Parallel()
	f := seedSweepFixture(t)
	network := f.blockchainID.String()
	gauge := func() map[string]float64 {
		t.Helper()
		var rows []struct {
			NetworkID string  `gorm:"column:network_id"`
			Items     float64 `gorm:"column:items"`
		}
		if err := f.db.Raw(sqlfrag.SweepsWaitingForNativeFunds).Scan(&rows).Error; err != nil {
			t.Fatal(err)
		}
		counted := map[string]float64{}
		for _, row := range rows {
			counted[row.NetworkID] = row.Items
		}
		return counted
	}
	// The fixture funds five ether: the claim holds a ceiling of exactly that and leaves one past it.
	waiting := f.sweep(t, f.db, f.source(t, 44), f.nativeAssetID, "1", ether("6").String(), nil)
	fits := f.sweep(t, f.db, f.source(t, 45), f.nativeAssetID, "1", ether("5").String(), nil)
	ended := f.sweep(t, f.db, f.source(t, 46), f.nativeAssetID, "1", ether("6").String(), nil)
	if err := f.store.endUnsignedSweep(t.Context(), ended, sweepStaleCode, "ended for the gauge"); err != nil {
		t.Fatal(err)
	}
	if counted := gauge(); counted[network] != 1 {
		t.Fatalf("the gauge counts %v, want only the sweep past the five ether held", counted)
	}
	node := sweepNode(ether("100"), nil)
	f.asSweeper(t, node, func(worker *Worker) { cycle(t, worker, 2) })
	if state := sweepState(t, f.db, waiting); !strings.HasPrefix(state, "queued/0/") {
		t.Fatalf("the sweep past the held funds is %s, want it waiting", state)
	}
	if state := sweepState(t, f.db, fits); !strings.HasPrefix(state, "broadcast/1/") {
		t.Fatalf("the sweep the funds hold is %s, want it sent", state)
	}
	if counted := gauge(); counted[network] != 1 {
		t.Fatalf("after the claim the gauge counts %v, want the one sweep still waiting", counted)
	}
	if err := f.store.endUnsignedSweep(t.Context(), waiting, sweepStaleCode, "ended for the gauge"); err != nil {
		t.Fatal(err)
	}
	createPreparationWithdrawal(t, f.preparationFixture, f.nativeAssetID, "1")
	if counted, present := gauge()[network]; present {
		t.Fatalf("a network with a queued payout and no queued sweep shows %v waiting, want no series", counted)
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

// A payout's attempt that names no principal is refused at broadcast: only a sweep holds none.
func TestAPayoutsAttemptWithoutItsPrincipalIsRefused(t *testing.T) {
	t.Parallel()
	fixture, prepared := seedPreparedReconciliationBase(t)
	stripped := prepared
	stripped.PrincipalReservationID, stripped.PrincipalReservationToken, stripped.PrincipalAmount = uuid.Nil, uuid.Nil, ""
	if err := fixture.store.AcceptBroadcast(t.Context(), stripped, stripped.TxHash); !errors.Is(err,
		ErrBroadcastConflict) {
		t.Fatalf("a payout broadcast without its principal was accepted: %v", err)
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
