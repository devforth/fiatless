package bitcoinoutbound

import (
	"context"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/bitcoinutxo"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/treasurycustody"

	"github.com/google/uuid"
)

// Home's "ready to pay out" for Bitcoin: preparation holds the principal and the fee on one ledger account, the fee
// with a change output, or with the dust change a miner takes. A payout of exactly that figure must pass it.
func TestABitcoinPayoutOfThePayableFigurePassesPreparation(t *testing.T) {
	t.Parallel()
	// The ledger holds 0.005. One taproot coin to a taproot destination at 10 sat/vB: 10 * (12 + 58 + 43) = 1130
	// without change, 1560 with it; the change dust is 330.
	for name, coinSat := range map[string]int64{
		// The payout leaves change.
		"change": 900_000,
		// 1560 held with change but no dust term would leave 200 sat of change, which the miner takes.
		"dust change": 500_200,
	} {
		t.Run(name, func(t *testing.T) {
			f := newOutboundFixture(t)
			f.fund(t, nonPalindromicTxID, 0, coinSat)
			f.adjust(t, "debit", "0.995")
			metaID := uuid.New()
			testutil.SeedCustodyRoot(t, f.db, metaID, f.blockchainID, f.treasury)
			mustExec(t, f.db, `
				INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path, created_at, updated_at)
				VALUES (?, ?, ?, 0, 'm/86h/1h/0h/0/0', now(), now())`, uuid.New(), f.treasury, metaID)

			// The ceiling rate is the rate the payout pays: the worst case the figure must cover.
			fees, err := NewPolicyFeeSource(staticEstimator(0.0001), bitcoinutxo.FeeRatePolicy{
				ConfirmationTarget: 6, MinimumSatPerVByte: 1, MaximumSatPerVByte: 10,
			})
			if err != nil {
				t.Fatal(err)
			}
			worker, err := NewWorker(f.store, &stubNode{outcome: SendAccepted}, fees, f.signer, WorkerConfig{
				Owner: "bitcoin-payable", NetworkIDs: []uuid.UUID{f.blockchainID},
				LeaseDuration: 5 * time.Minute, CoinLeaseDuration: 10 * time.Minute,
				RetryDelay: time.Second, ProviderID: "bitcoin-core",
			})
			if err != nil {
				t.Fatal(err)
			}
			networks, err := treasurycustody.Overview(context.Background(), f.db, worker.PayoutCeilings())
			if err != nil {
				t.Fatalf("overview: %v", err)
			}
			payable := ""
			for _, network := range networks {
				for _, asset := range network.Assets {
					if asset.AssetID == f.assetID {
						payable = asset.Payable
					}
				}
			}
			// 500_000 less 1560 and 330; a payout of whatever it reads is tried either way.
			if payable != "0.0049811" {
				t.Errorf("ready to pay out = %q, want 0.0049811", payable)
			}
			if payable == "" || payable == "0" {
				return
			}

			mustExec(t, f.db, `UPDATE withdrawals SET next_attempt_at = now() + interval '1 hour' WHERE id = ?`,
				f.withdrawalID)
			f.withdrawalID = f.seedWithdrawal(t, payable)
			node := &stubNode{outcome: SendAccepted}
			f.asRuntime(t, node, fees, func(worker *Worker) { f.cycles(t, worker, 2) })
			if got := f.outcome(t); got != "broadcast/1/-/-/2/1/1" {
				t.Fatalf("a payout of the payable %s = %s, want broadcast/1/-/-/2/1/1", payable, got)
			}
			if node.calls != 1 {
				t.Fatalf("sent %d times, want 1", node.calls)
			}
		})
	}
}
