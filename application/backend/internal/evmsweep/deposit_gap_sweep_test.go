package evmsweep

import (
	"context"
	"math/big"
	"testing"

	"fiatless/internal/confirmationworker"
	"fiatless/internal/depositrecon"
	"fiatless/internal/ledger"
	"fiatless/internal/ops"
	"fiatless/internal/testutil"
	"fiatless/internal/treasurycustody"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// What the chain holds at an address, in atomic units, for the native asset or the token.
type heldOnChain func(address string, native bool) *big.Int

// A reading and its partner a day after the wallet's last, as the binary runs the cycles, at position.
func (c *consolidationCore) reconcilePair(t *testing.T, position int64, held heldOnChain) {
	t.Helper()
	read := func(_ context.Context, wallets []depositrecon.Wallet) ([]depositrecon.Reading, error) {
		var readings []depositrecon.Reading
		for _, wallet := range wallets {
			for _, asset := range wallet.Assets {
				balance, err := ledger.ExactAmountFromAtomic(held(wallet.Address, asset.Native), *asset.Decimals)
				if err != nil {
					return nil, err
				}
				readings = append(readings, depositrecon.Reading{
					DepositWalletID: wallet.DepositWalletID, ChainAssetID: asset.ID, From: position, To: position,
					Balance: balance,
				})
			}
		}
		return readings, nil
	}
	for _, age := range []string{"1 day", "2 minutes"} {
		testutil.MustExec(t, c.db, `UPDATE deposit_balance_readings SET read_at = read_at - ?::interval`, age)
		testutil.WithPostgresRole(t, c.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
			if err := depositrecon.Run(context.Background(), runtime, c.blockchainID, read); err != nil {
				t.Fatalf("reconcile: %v", err)
			}
		})
	}
}

// The asset's one open incident of kind: its id and delta.
func (c *consolidationCore) openGap(t *testing.T, asset uuid.UUID, kind string) (uuid.UUID, string) {
	t.Helper()
	var open []struct {
		ID    uuid.UUID `gorm:"column:id"`
		Delta string    `gorm:"column:delta"`
	}
	if err := c.db.Raw(`
		SELECT id, trim_scale(delta)::text AS delta FROM deposit_gap_incidents
		 WHERE deposit_wallet_id = ? AND chain_asset_id = ? AND kind = ? AND status = 'open'`,
		c.depositID, asset, kind).Scan(&open).Error; err != nil || len(open) != 1 {
		t.Fatalf("open %s incidents = %+v (%v), want one", kind, open, err)
	}
	return open[0].ID, open[0].Delta
}

// The console's door: the person's audit row, then the backend's credit as the API server runs it.
func (c *consolidationCore) creditGap(t *testing.T, incident uuid.UUID, delta string) {
	t.Helper()
	const reason = "an internal transfer the explorer shows"
	audit := uuid.New()
	testutil.MustExec(t, c.db, `
		INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, after_state, occurred_at)
		VALUES (?, 'admin_user', 'owner@example.test', 'admin_console.deposit_gaps.credit', 'deposit_gap_incident', ?,
		        jsonb_build_object('expected_delta', ?::text, 'reason', ?::text), clock_timestamp())`,
		audit, incident.String(), delta, reason)
	testutil.WithPostgresRole(t, c.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		_, credited, err := ops.CreditDepositGap(context.Background(), runtime, ops.CreditDepositGapRequest{
			IncidentID: incident, ExpectedDelta: delta, Reason: reason, ConsoleAuditEventID: audit,
			Operator: "operator:test",
		})
		if err != nil || !credited {
			t.Fatalf("credit the gap: credited %v, %v", credited, err)
		}
	})
}

// What custody counts at the deposit addresses for asset, as Home shows it.
func (c *consolidationCore) custodyDeposits(t *testing.T, asset uuid.UUID) string {
	t.Helper()
	networks, err := treasurycustody.Overview(t.Context(), c.db, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, network := range networks {
		for _, listed := range network.Assets {
			if listed.AssetID == asset && listed.Custody != nil {
				return listed.Custody.Deposits
			}
		}
	}
	t.Fatal("the overview lists no custody for the asset")
	return ""
}

func (f *tronTRC20SweepFixture) heldOnChain(address string, native bool) *big.Int {
	held := f.node.token
	if native {
		held = f.node.trx
	}
	if atomic, ok := held[address]; ok {
		return atomic
	}
	return new(big.Int)
}

// A transfer no decoder understood left 50 beside the 100 decoded. Credited, the next sweep moves all 150 and the
// treasury is credited 150; the wallet then reads 0 on chain and in the ledger. If a decoder later records the same
// 50, the ledger counts it twice, and the reconciliation raises that as the ledger above the chain.
func TestACreditedDepositGapIsSweptWholeAndTheTreasuryCreditEqualsIt(t *testing.T) {
	t.Parallel()
	f := newTronTRC20SweepFixture(t)
	firstBlock := f.blockID
	f.node.token[f.deposit.Address()] = big.NewInt(150_000_000)
	f.reconcilePair(t, f.headPosition, f.heldOnChain)
	incident, delta := f.openGap(t, f.tokenAsset, depositrecon.KindDepositGap)
	if delta != "50" {
		t.Fatalf("the gap is %s, want the 50 no decoder recorded", delta)
	}
	f.creditGap(t, incident, delta)
	// Home's custody counts the credited 50 at the deposit address beside the decoded 100.
	if err := treasurycustody.Record(t.Context(), f.db, treasurycustody.Reading{
		BlockchainID: f.blockchainID, ChainAssetID: f.tokenAsset, Position: 1,
		Source: treasurycustody.SourceNode, TreasuryBalance: "0",
	}); err != nil {
		t.Fatal(err)
	}
	if got := f.custodyDeposits(t, f.tokenAsset); got != "150" {
		t.Fatalf("custody counts %s at the deposit addresses, want the 150 there", got)
	}

	f.reserve(t)
	if got := f.text(t, `
		SELECT token_amount_atomic::text FROM evm_sweep_erc20_plans WHERE blockchain_id = ?`, f.blockchainID); got != "150000000" {
		t.Fatalf("the token plan moves %s, want all 150000000 the chain holds", got)
	}
	gasHash := f.broadcastNext(t, "gas_top_up")
	f.topUpLands(t, gasHash)
	if result := f.settle(t); !result.Settled {
		t.Fatalf("the top-up settled as %+v", result)
	}
	tokenHash := f.broadcastNext(t, "token_transfer")
	f.advanceHead(t)
	f.confirm(t, tokenHash, f.deposit.Address(), f.depositRowID, trc20FixtureTokenCeilingSun)
	f.principalLands(t, tokenHash, f.deposit.Address(), f.treasury.Address(), "150", f.tokenAsset)
	if result := f.settle(t); !result.Settled || !result.ItemSettled {
		t.Fatalf("the token leg settled as %+v", result)
	}
	f.drainConfirmations(t)
	if got := f.text(t, `
		SELECT COALESCE(sum(posting.amount), 0)::text FROM project_asset_postings AS posting
		  JOIN chain_effects AS effect ON effect.id = posting.chain_effect_id
		 WHERE posting.chain_asset_id = ? AND posting.direction = 'credit' AND effect.address = ?`,
		f.tokenAsset, f.treasury.Address()); got != "150" {
		t.Fatalf("the treasury was credited %s, want the 150 swept", got)
	}
	// The gap's credit is the deposit wallet's: counted for the treasury too, a Count would see 200 against 150.
	var evaluation treasurycustody.Evaluation
	if err := f.db.Transaction(func(tx *gorm.DB) error {
		var err error
		evaluation, err = treasurycustody.Evaluate(
			tx, confirmationworker.PostingPaths(), f.blockchainID, f.tokenAsset, f.headPosition, "")
		return err
	}); err != nil || !evaluation.Settled() || evaluation.TreasuryCounted.String() != "150" {
		t.Fatalf("the treasury counts %s (%q, %v), want the 150 it holds", evaluation.TreasuryCounted,
			evaluation.Reason, err)
	}

	f.node.token[f.deposit.Address()] = new(big.Int)
	f.node.trx[f.deposit.Address()] = new(big.Int)
	f.reconcilePair(t, f.headPosition, f.heldOnChain)
	if got := f.scalar(t, `SELECT count(*) FROM deposit_gap_incidents WHERE status = 'open'`); got != 0 {
		t.Fatalf("%d incidents open after the sweep, want the swept wallet at 0 on chain and in the ledger", got)
	}

	// A fixed decoder records the 50 where it landed: counted beside its credit, the ledger holds 50 the chain does not.
	head := f.blockID
	f.blockID = firstBlock
	f.creditDeposit(t, f.tokenAsset, "50")
	f.blockID = head
	f.reconcilePair(t, f.headPosition, f.heldOnChain)
	if _, above := f.openGap(t, f.tokenAsset, depositrecon.KindLedgerAboveChain); above != "-50" {
		t.Fatalf("the ledger stands %s against the chain, want -50", above)
	}
}

// The native leg moves a credited gap too: its ceiling is the whole balance, not the decoded part.
func TestACreditedNativeGapIsInTheSweepsCeiling(t *testing.T) {
	t.Parallel()
	f := newTronSweepFixture(t)
	// 10 decoded at block 1; the node holds 20.
	f.reconcilePair(t, 1, func(address string, native bool) *big.Int {
		if native && address == f.deposit.Address() {
			return big.NewInt(20_000_000)
		}
		return new(big.Int)
	})
	incident, delta := f.openGap(t, f.nativeAsset, depositrecon.KindDepositGap)
	f.creditGap(t, incident, delta)
	f.sweepToBroadcast(t)
	if got := f.text(t, `
		SELECT balance_ceiling_atomic::text FROM evm_sweep_native_plans WHERE blockchain_id = ?`,
		f.blockchainID); got != "20000000" {
		t.Fatalf("the native plan's ceiling is %s, want all 20000000 the chain holds", got)
	}
}
