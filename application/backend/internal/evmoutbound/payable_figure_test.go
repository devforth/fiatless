package evmoutbound

import (
	"math/big"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/treasurycustody"

	"github.com/google/uuid"
)

// Home's "ready to pay out" and the payout form's "Available": a payout of exactly that amount must pass the fee hold
// preparation places on the ledger, which is priced up to the network's fee ceiling.
func TestAPayoutOfThePayableFigurePassesPreparation(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name         string
		token        bool
		nativeLedger string
		wantPayable  string
	}{
		// The treasury holds more ETH than the ledger counts, as before the first Count.
		{name: "ETH, ledger-bound", nativeLedger: "0.3", wantPayable: "0.2"},
		// The ETH ledger holds less than the fee ceiling, though more than the priced fee.
		{name: "ERC-20, fee ledger below the ceiling", token: true, nativeLedger: "0.00001", wantPayable: "0"},
		{name: "ERC-20, fee ledger at the ceiling", token: true, nativeLedger: "0.1", wantPayable: "100"},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := seedPreparationFixture(t)
			fundPreparationAccount(t, fixture, fixture.nativeAssetID, test.nativeLedger)
			nativeCustody, tokenCustody := big.NewInt(5*oneEther), big.NewInt(100_000_000)
			if test.token {
				fundPreparationAccount(t, fixture, fixture.tokenAssetID, "100")
			}
			metaID := uuid.New()
			treasury := testWallet(t, strings.Repeat("1", 64)).GetAddress().Hex()
			testutil.SeedCustodyRoot(t, fixture.db, metaID, fixture.blockchainID, treasury)
			if err := fixture.db.Exec(`
				INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path, created_at, updated_at)
				VALUES (?, ?, ?, 0, 'm/44h/60h/0h/0/0', now(), now())`, uuid.New(), treasury, metaID).Error; err != nil {
				t.Fatal(err)
			}
			record := func(asset uuid.UUID, atomic *big.Int, decimals int32) {
				balance := new(big.Float).Quo(new(big.Float).SetInt(atomic),
					new(big.Float).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(decimals)), nil)))
				if err := treasurycustody.Record(t.Context(), fixture.db, treasurycustody.Reading{
					BlockchainID: fixture.blockchainID, ChainAssetID: asset, Position: 0, BlockHash: checkpointBlock,
					Source: treasurycustody.SourceNode, TreasuryBalance: balance.Text('f', int(decimals)),
				}); err != nil {
					t.Fatalf("record custody: %v", err)
				}
			}
			record(fixture.nativeAssetID, nativeCustody, 18)
			if test.token {
				record(fixture.tokenAssetID, tokenCustody, 6)
			}

			node := &fakeOutboundNode{gasPrice: big.NewInt(1_000_000_000), native: nativeCustody, tokens: tokenCustody}
			networks, err := treasurycustody.Overview(t.Context(), fixture.db, nativeWorker(t, fixture, node).PayoutCeilings())
			if err != nil {
				t.Fatalf("overview: %v", err)
			}
			asset := fixture.nativeAssetID
			if test.token {
				asset = fixture.tokenAssetID
			}
			payable := ""
			for _, network := range networks {
				for _, row := range network.Assets {
					if row.AssetID == asset {
						payable = row.Payable
					}
				}
			}
			// A payout of whatever it reads is tried either way.
			if payable != test.wantPayable {
				t.Errorf("ready to pay out = %q, want %q: the ledger holds the fee ceiling", payable, test.wantPayable)
			}
			if payable == "0" || payable == "" {
				return
			}

			withdrawalID := createPreparationWithdrawal(t, fixture, asset, payable)
			asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node},
				func(worker *Worker) { cycle(t, worker, 1) })
			if got := payoutState(t, fixture, withdrawalID); got != "broadcast/1/-/1/2" {
				t.Fatalf("a payout of the payable %s = %s, want broadcast/1/-/1/2", payable, got)
			}
			if len(node.sent) != 1 {
				t.Fatalf("sent %d times, want 1", len(node.sent))
			}
		})
	}
}
