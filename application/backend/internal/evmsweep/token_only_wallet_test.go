package evmsweep

import (
	"context"
	"math/big"
	"testing"
	"time"

	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"gorm.io/gorm"
)

// Through the real writer: it names a wallet only for an asset the wallet requested.
func (f *tronTRC20SweepFixture) writeTopUpAsIngestionWould(t *testing.T, gasHash string, amountSun, feeSun int64) {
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
	treasury, deposit := f.treasury.Address(), f.deposit.Address()
	amount, err := ledger.ExactAmountFromAtomic(big.NewInt(amountSun), 6)
	if err != nil {
		t.Fatal(err)
	}
	fee, err := ledger.ExactAmountFromAtomic(big.NewInt(feeSun), 6)
	if err != nil {
		t.Fatal(err)
	}
	rawAmount, rawFee := big.NewInt(amountSun).String(), big.NewInt(feeSun).String()
	succeeded := true
	eventTime := time.Now().UTC().Truncate(time.Microsecond)
	transferKey, feeKey := "tron:"+gasHash+":native:root", "tron:"+gasHash+":fee"
	blockID := f.blockID
	if _, err := writer.Write(context.Background(), canonical.Batch{
		BlockchainID: f.blockchainID, AllowlistRevision: 1,
		Source: models.ChainEventSourceNode, Provider: "tron:test",
		Status: models.ChainEventStatusCanonical, Finality: models.ChainFinalityProvisional,
		ObservedAt:      time.Now().UTC().Truncate(time.Microsecond),
		ObservationMeta: []byte(`{"rpc":"getblockbynum","attempt":1}`),
		Transactions: []canonical.Transaction{{
			TxHash:           gasHash,
			Block:            canonical.BlockReference{ID: &blockID, Position: block.Position, Hash: block.Hash},
			TransactionIndex: 0,
			SenderAddress:    &treasury, RecipientAddress: &deposit,
			Fee: &fee, RawFee: &rawFee, Succeeded: &succeeded, Metadata: []byte(`{}`),
			Events: []canonical.Event{
				{
					EventKey: transferKey, TxID: gasHash, EventKind: "tron_native_transfer",
					ObservationKey: block.Hash + ":" + transferKey, EventTime: &eventTime, Metadata: []byte(`{}`),
					Effects: []canonical.Effect{
						{EffectKey: "from:" + treasury, EffectIndex: 0, ChainAssetID: f.nativeAsset, Address: treasury,
							Amount: amount.Neg(), RawAmount: "-" + rawAmount, Kind: models.ChainEffectKindBalanceDelta,
							Metadata: []byte(`{}`)},
						{EffectKey: "to:" + deposit, EffectIndex: 1, ChainAssetID: f.nativeAsset, Address: deposit,
							Amount: amount, RawAmount: rawAmount, Kind: models.ChainEffectKindBalanceDelta,
							Metadata: []byte(`{}`)},
					},
				},
				{
					EventKey: feeKey, TxID: gasHash, EventKind: "tron_transaction_fee",
					ObservationKey: block.Hash + ":" + feeKey, EventTime: &eventTime, Metadata: []byte(`{}`),
					Effects: []canonical.Effect{{
						EffectKey: "payer:" + treasury, EffectIndex: 0, ChainAssetID: f.nativeAsset, Address: treasury,
						Amount: fee.Neg(), RawAmount: "-" + rawFee, Kind: models.ChainEffectKindFee,
						Metadata: []byte(`{}`),
					}},
				},
			},
		}},
	}); err != nil {
		t.Fatalf("write the top-up as ingestion would: %v", err)
	}
}

// The top-up lands, is linked while detected, confirms, posts and settles; the node then holds it too.
func (f *tronTRC20SweepFixture) topUpLandsAsIngestionWould(t *testing.T, gasHash string) {
	t.Helper()
	f.advanceHead(t)
	f.writeTopUpAsIngestionWould(t, gasHash, trc20FixtureTokenCeilingSun, 100_000)
	f.settle(t)
	f.drainConfirmations(t)
	if result := f.settle(t); !result.Settled || result.ItemSettled {
		t.Fatalf("the top-up settled as %+v", result)
	}
	f.node.trx[f.deposit.Address()] = big.NewInt(trc20FixtureTokenCeilingSun)
}

// As the role the lane connects with: the lane's stores run on it, the fixture keeps the schema owner.
func (f *tronTRC20SweepFixture) asRuntime(t *testing.T, run func()) {
	t.Helper()
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store, executions := f.store.db, f.executions.db
		f.store.db, f.executions.db = runtime, runtime
		defer func() { f.store.db, f.executions.db = store, executions }()
		run()
	})
}

func (f *tronTRC20SweepFixture) signedIntents(t *testing.T, kind string) int64 {
	t.Helper()
	return f.scalar(t, `
		SELECT count(*) FROM evm_sweep_signed_transaction_intents AS intent
		  JOIN evm_sweep_leg_executions AS execution ON execution.id = intent.evm_sweep_leg_execution_id
		 WHERE execution.blockchain_id = ? AND execution.kind = ?`, f.blockchainID, kind)
}

// A deposit wallet opened for the token alone: its top-up's TRX names no wallet, and the ledger owns it by the link.
func TestATokenOnlyWalletSignsItsTokenLegOnItsTopUp(t *testing.T) {
	t.Parallel()
	for _, requestsTRX := range []bool{false, true} {
		name := "token only"
		if requestsTRX {
			name = "also requested TRX"
		}
		t.Run(name, func(t *testing.T) {
			f := newTronTRC20SweepFixture(t)
			f.reserve(t)
			if requestsTRX {
				testutil.MustExec(t, f.db, `
					INSERT INTO deposit_wallet_requested_assets (
						deposit_wallet_id, blockchain_id, chain_asset_id, allowlist_revision, created_at
					) VALUES (?, ?, ?, 1, now() - interval '3 minutes')`, f.depositID, f.blockchainID, f.nativeAsset)
			}
			gasHash := f.broadcastNext(t, "gas_top_up")
			f.topUpLandsAsIngestionWould(t, gasHash)
			named := f.scalar(t, `
				SELECT count(*) FROM chain_effects
				 WHERE address = ? AND chain_asset_id = ? AND amount > 0 AND wallet_id IS NOT NULL`,
				f.deposit.Address(), f.nativeAsset)
			if want := map[bool]int64{false: 0, true: 1}[requestsTRX]; named != want {
				t.Fatalf("%d top-up credits name the wallet, want %d, or this is not the case it names", named, want)
			}

			f.asRuntime(t, func() {
				if err := f.worker.ProcessNext(context.Background()); err != nil {
					t.Fatalf("the token leg after its top-up: %v", err)
				}
			})
			if got := f.signedIntents(t, "token_transfer"); got != 1 {
				t.Fatalf("%d token legs signed after the top-up landed, want 1", got)
			}
			if got := f.text(t, `
				SELECT confirmed_effects_native_balance_atomic::text FROM evm_sweep_erc20_balance_observations
				 WHERE blockchain_id = ? ORDER BY block_position DESC, observed_at DESC LIMIT 1`,
				f.blockchainID); got != "400420" {
				t.Fatalf("the token leg's observation counts %s SUN at the deposit, want the 400420 the ledger owns", got)
			}
		})
	}
}

// A top-up the first plan never spent still sits at the address: the next plan pays the token leg from it.
func TestATokenOnlyWalletIsNotToppedUpTwice(t *testing.T) {
	t.Parallel()
	f := newTronTRC20SweepFixture(t)
	f.reserve(t)
	first := f.itemID(t)
	gasHash := f.broadcastNext(t, "gas_top_up")
	f.topUpLandsAsIngestionWould(t, gasHash)

	// Every preparer dies holding the token leg, so the first plan ends with its top-up unspent.
	exhaustPreparation(t, f.consolidationCore)
	ctx := context.Background()
	if moved, err := movedBy(f.worker.ReleaseUnpreparableSweeps); err != nil || !moved {
		t.Fatalf("the unpreparable exit (moved %t): %v", moved, err)
	}
	if got := f.text(t, `SELECT status || '/' || COALESCE(skip_reason_code, '') FROM evm_sweep_items WHERE id = ?`,
		first); got != "skipped/preparation_attempts_exhausted" {
		t.Fatalf("the first plan's item is %s, want skipped by the unpreparable exit", got)
	}

	f.asRuntime(t, func() {
		for tick := 0; tick < 4; tick++ {
			f.advanceHead(t)
			for _, step := range []func(context.Context) error{
				f.worker.QueueSessions, f.worker.PlanNext, f.worker.ReserveNext, f.worker.ProcessNext,
			} {
				if err := step(ctx); err != nil {
					t.Fatalf("tick %d: %v", tick, err)
				}
			}
		}
	})
	if got := f.signedIntents(t, "gas_top_up"); got != 1 {
		t.Fatalf("the treasury signed %d top-ups for one token-only wallet, want 1: the first still sits there", got)
	}
	if got := f.signedIntents(t, "token_transfer"); got != 1 {
		t.Fatalf("%d token legs signed, want the next plan's", got)
	}
	if got := f.text(t, `
		SELECT string_agg(leg.kind, ',' ORDER BY leg.ordinal)
		  FROM evm_sweep_fee_reservations AS reservation
		  JOIN evm_sweep_erc20_plan_legs AS leg ON leg.erc20_plan_id = reservation.erc20_plan_id
		 WHERE reservation.blockchain_id = ? AND reservation.status = 'active' AND reservation.evm_sweep_item_id <> ?`,
		f.blockchainID, first); got != "token_transfer" {
		t.Fatalf("the next plan's legs are %q, want the token transfer alone", got)
	}
	if got := f.broadcaster.calls; got != 2 {
		t.Fatalf("%d transactions sent, want the one top-up and the token transfer", got)
	}
}

// A fee past the top-up leaves the address owing: the next sweep tops up in full, and that alone pays its token leg.
func TestAFeePastTheTopUpDoesNotStopTheNextSweep(t *testing.T) {
	t.Parallel()
	f := newTronTRC20SweepFixture(t)
	f.reserve(t)
	gasHash := f.broadcastNext(t, "gas_top_up")
	f.topUpLands(t, gasHash)
	if result := f.settle(t); !result.Settled {
		t.Fatalf("the top-up settled as %+v", result)
	}
	tokenHash := f.broadcastNext(t, "token_transfer")
	f.advanceHead(t)
	// 0.5 TRX burned against the 0.40042 sent: the rest was TRX at the address the ledger never counted.
	f.confirm(t, tokenHash, f.deposit.Address(), f.depositRowID, 500_000)
	f.principalLands(t, tokenHash, f.deposit.Address(), f.treasury.Address(), "100", f.tokenAsset)
	testutil.WithTriggersDisabled(t, f.db, "chain_effects", func(tx *gorm.DB) {
		// As ingestion names them: the wallet requested the token, not TRX.
		if err := tx.Exec(`
			UPDATE chain_effects SET wallet_id = CASE chain_asset_id WHEN ? THEN ?::uuid END
			 WHERE address = ? AND event_id IN (
			     SELECT event.id FROM chain_events AS event
			       JOIN chain_transactions AS transaction ON transaction.id = event.chain_transaction_id
			      WHERE transaction.tx_hash = ?)`,
			f.tokenAsset, f.depositRowID, f.deposit.Address(), tokenHash).Error; err != nil {
			t.Fatal(err)
		}
	})
	if result := f.settle(t); !result.Settled || !result.ItemSettled {
		t.Fatalf("the token leg settled as %+v", result)
	}

	f.creditDeposit(t, f.tokenAsset, "50")
	f.node.token[f.deposit.Address()] = big.NewInt(50_000_000)
	f.node.trx[f.deposit.Address()] = big.NewInt(0)
	// Dearer energy, so the two top-ups differ and the floor must run in block order.
	f.node.prices.EnergyPerUnit = 50_210
	ctx := context.Background()
	f.asRuntime(t, func() {
		for tick := 0; tick < 2; tick++ {
			f.advanceHead(t)
			for _, step := range []func(context.Context) error{
				f.worker.QueueSessions, f.worker.PlanNext, f.worker.ReserveNext,
			} {
				if err := step(ctx); err != nil {
					t.Fatalf("tick %d: %v", tick, err)
				}
			}
		}
	})
	if got := f.text(t, `
		SELECT COALESCE(string_agg(leg.kind || ':' || leg.value_atomic::text, ',' ORDER BY leg.ordinal), 'none')
		  FROM evm_sweep_fee_reservations AS reservation
		  JOIN evm_sweep_erc20_plan_legs AS leg ON leg.erc20_plan_id = reservation.erc20_plan_id
		 WHERE reservation.blockchain_id = ? AND reservation.status = 'active'`,
		f.blockchainID); got != "gas_top_up:500420,token_transfer:0" {
		t.Fatalf("the next sweep's legs are %q, want a full 500420 SUN top-up and the token transfer", got)
	}

	second := f.broadcastNext(t, "gas_top_up")
	f.advanceHead(t)
	f.confirm(t, second, f.treasury.Address(), f.treasuryRow, 100_000)
	f.principalLands(t, second, f.treasury.Address(), f.deposit.Address(), "0.50042", f.nativeAsset)
	f.node.trx[f.deposit.Address()] = big.NewInt(500_420)
	if result := f.settle(t); !result.Settled || result.ItemSettled {
		t.Fatalf("the second top-up settled as %+v", result)
	}
	f.asRuntime(t, func() {
		if err := f.worker.ProcessNext(ctx); err != nil {
			t.Fatalf("the token leg on its full top-up after an overrun: %v", err)
		}
	})
	if got := f.signedIntents(t, "token_transfer"); got != 2 {
		t.Fatalf("%d token legs signed, want the second one too", got)
	}
}
