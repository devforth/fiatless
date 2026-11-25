package evmsweep

import (
	"context"
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/depositrecon"
	"fiatless/internal/ledger"
	"fiatless/internal/models"
)

type ingestedMove struct {
	address string
	atomic  int64 // signed, in sun
}

// One TRX transaction at the head block through the real canonical writer: its transfer effects, then the payer's fee.
func (f *tronTRC20SweepFixture) landTRXAsIngestion(
	t *testing.T, txHash, sender, recipient, kind string, moves []ingestedMove, payer string, feeSun int64,
) {
	t.Helper()
	var block struct {
		Position int64  `gorm:"column:position"`
		Hash     string `gorm:"column:block_hash"`
	}
	if err := f.db.Raw(`SELECT position, block_hash FROM chain_blocks WHERE id = ?`, f.blockID).
		Scan(&block).Error; err != nil || block.Hash == "" {
		t.Fatalf("read the head block: %v", err)
	}
	writer, err := canonical.NewWriter(f.db, canonical.WithAddressMode(f.blockchainID, canonical.AddressExact))
	if err != nil {
		t.Fatal(err)
	}
	amountOf := func(atomic int64) ledger.ExactAmount {
		amount, err := ledger.ExactAmountFromAtomic(big.NewInt(atomic), 6)
		if err != nil {
			t.Fatal(err)
		}
		return amount
	}
	eventTime := time.Now().UTC().Truncate(time.Microsecond)
	transferKey, feeKey := "tron:"+txHash+":"+kind, "tron:"+txHash+":fee"
	var effects []canonical.Effect
	for index, move := range moves {
		amount := amountOf(move.atomic)
		if move.atomic < 0 {
			amount = amountOf(-move.atomic).Neg()
		}
		effects = append(effects, canonical.Effect{
			EffectKey: kind + ":" + move.address, EffectIndex: index, ChainAssetID: f.nativeAsset,
			Address: move.address, Amount: amount, RawAmount: big.NewInt(move.atomic).String(),
			Kind: models.ChainEffectKindBalanceDelta, Metadata: []byte(`{}`)})
	}
	var events []canonical.Event
	if len(effects) > 0 {
		events = append(events, canonical.Event{EventKey: transferKey, TxID: txHash, EventKind: kind,
			ObservationKey: block.Hash + ":" + transferKey, EventTime: &eventTime, Metadata: []byte(`{}`),
			Effects: effects})
	}
	fee, rawFee := amountOf(feeSun), big.NewInt(feeSun).String()
	if feeSun > 0 {
		events = append(events, canonical.Event{EventKey: feeKey, TxID: txHash, EventKind: "tron_transaction_fee",
			ObservationKey: block.Hash + ":" + feeKey, EventTime: &eventTime, Metadata: []byte(`{}`),
			Effects: []canonical.Effect{{EffectKey: "payer:" + payer, EffectIndex: 0, ChainAssetID: f.nativeAsset,
				Address: payer, Amount: fee.Neg(), RawAmount: "-" + rawFee, Kind: models.ChainEffectKindFee,
				Metadata: []byte(`{}`)}}})
	}
	succeeded, blockID := true, f.blockID
	if _, err := writer.Write(context.Background(), canonical.Batch{
		BlockchainID: f.blockchainID, AllowlistRevision: 1, Source: models.ChainEventSourceNode, Provider: "tron:test",
		Status: models.ChainEventStatusCanonical, Finality: models.ChainFinalityProvisional,
		ObservedAt: time.Now().UTC().Truncate(time.Microsecond), ObservationMeta: []byte(`{"rpc":"gap-request"}`),
		Transactions: []canonical.Transaction{{
			TxHash: txHash, Block: canonical.BlockReference{ID: &blockID, Position: block.Position, Hash: block.Hash},
			SenderAddress: &sender, RecipientAddress: &recipient, Fee: &fee, RawFee: &rawFee, Succeeded: &succeeded,
			Metadata: []byte(`{}`), Events: events,
		}},
	}); err != nil {
		t.Fatalf("write %s as ingestion would: %v", kind, err)
	}
}

// 0.3 TRX no decoder recorded reaches the USDT-only deposit and an operator credits the gap: the coin is requested
// there from then on. A USDT sweep's top-up that counted the credit lands 0.3 short of its token leg's fee, the fee
// spends the credited coin, and a stranger's 10 TRX arrives. Every TRX movement after the credit names the wallet, so
// the native sweep's figure (named and credited) is what the address holds, and the 10 is planned rather than refused
// as behind the ledger forever.
func TestACreditedNativeGapRequestsTheCoinSoTheFeeThatSpendsItIsCounted(t *testing.T) {
	t.Parallel()
	f := newTronTRC20SweepFixture(t)
	deposit, treasury := f.deposit.Address(), f.treasury.Address()
	ctx := context.Background()

	f.node.trx[deposit] = big.NewInt(300_000)
	f.reconcilePair(t, f.headPosition, f.heldOnChain)
	gap, delta := f.openGap(t, f.nativeAsset, depositrecon.KindDepositGap)
	if delta != "0.3" {
		t.Fatalf("premise: the native gap is %s, want 0.3", delta)
	}
	f.creditGap(t, gap, delta)
	if requested := f.scalar(t, `SELECT count(*) FROM deposit_wallet_requested_assets
	                             WHERE deposit_wallet_id = ? AND chain_asset_id = ?`, f.depositID, f.nativeAsset); requested != 1 {
		t.Fatalf("the credit requested the coin %d times, want once", requested)
	}

	// The token leg's two transactions as ingestion records them: the top-up the credit shrank, then the leg's fee.
	topUpSun := int64(trc20FixtureTokenCeilingSun - 300_000)
	f.advanceHead(t)
	f.landTRXAsIngestion(t, strings.Repeat("5a", 32), treasury, deposit, "tron_native_transfer",
		[]ingestedMove{{treasury, -topUpSun}, {deposit, topUpSun}}, treasury, 100_000)
	f.advanceHead(t)
	f.landTRXAsIngestion(t, strings.Repeat("5b", 32), deposit, treasury, "tron_trc20_transfer", nil, deposit,
		trc20FixtureTokenCeilingSun)
	f.node.token[deposit] = big.NewInt(0)

	f.advanceHead(t)
	stranger := newTronSweepKey(t).Address()
	f.landTRXAsIngestion(t, strings.Repeat("5c", 32), stranger, deposit, "tron_native_transfer",
		[]ingestedMove{{stranger, -10_000_000}, {deposit, 10_000_000}}, stranger, 0)
	f.drainConfirmations(t)
	f.node.trx[deposit] = big.NewInt(300_000 + topUpSun - trc20FixtureTokenCeilingSun + 10_000_000)

	if unnamed := f.scalar(t, `SELECT count(*) FROM chain_effects WHERE address = ? AND chain_asset_id = ?
	                          AND wallet_id IS NULL`, deposit, f.nativeAsset); unnamed != 0 {
		t.Fatalf("%d TRX movements at the deposit since the credit name no wallet", unnamed)
	}
	if open := f.scalar(t, `SELECT count(*) FROM unrequested_arrival_incidents
	                       WHERE deposit_wallet_id = ? AND status = 'open'`, f.depositID); open != 0 {
		t.Fatalf("the stranger's TRX opened %d incidents at an address that requests the coin", open)
	}
	if figure := f.text(t, `
		SELECT trim_scale(COALESCE(sum(amount), 0) + 0.3)::text FROM chain_effects
		 WHERE address = ? AND chain_asset_id = ? AND wallet_id IS NOT NULL`, deposit, f.nativeAsset); figure != "10" {
		t.Fatalf("the native sweep's figure is %s TRX (named and credited), want the 10 the address holds", figure)
	}

	var behind []string
	for tick := 0; tick < 20; tick++ {
		f.advanceHead(t)
		for _, step := range []func(context.Context) error{
			f.worker.ProcessNext, f.worker.QueueSessions, f.worker.PlanNext, f.worker.ReserveNext,
		} {
			if err := step(ctx); errors.Is(err, ErrTronBalanceBehindLedger) {
				behind = append(behind, err.Error())
			}
		}
	}
	plans := f.scalar(t, `
		SELECT count(*) FROM evm_sweep_native_plans AS plan
		  JOIN evm_sweep_items AS item ON item.id = plan.evm_sweep_item_id
		 WHERE item.deposit_wallet_id = ? AND item.chain_asset_id = ? AND plan.outcome = 'native_transfer'`,
		f.depositID, f.nativeAsset)
	nativeRefusals := f.scalar(t, `
		SELECT COALESCE(sum(attempt_count), 0) FROM evm_sweep_items WHERE deposit_wallet_id = ? AND chain_asset_id = ?`,
		f.depositID, f.nativeAsset)
	if plans == 0 || nativeRefusals > 0 {
		t.Fatalf("the native item made %d plans and spent %d attempts (behind-ledger refusals %q); want the 10 planned",
			plans, nativeRefusals, behind)
	}
}
