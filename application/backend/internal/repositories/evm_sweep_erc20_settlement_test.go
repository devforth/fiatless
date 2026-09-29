package repositories_test

import (
	"context"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	"fiatless/internal/chainsync/canonical"
	chainevm "fiatless/internal/chainsync/evm"
	"fiatless/internal/chainsync/scan"
	"fiatless/internal/confirmationworker"
	"fiatless/internal/evmsweep"
	"fiatless/internal/ledger"
	"fiatless/internal/models"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Well under the shared hold, which a charge past it would turn into an overrun incident.
const (
	erc20SweepTopUpFeeAtomic = "21000"
	erc20SweepTokenFeeAtomic = "65000"
)

type erc20SweepLeg struct {
	ID          uuid.UUID          `gorm:"column:id"`
	Kind        string             `gorm:"column:kind"`
	Ordinal     int16              `gorm:"column:ordinal"`
	FromAddress string             `gorm:"column:from_address"`
	ToAddress   string             `gorm:"column:to_address"`
	ValueAtomic ledger.ExactAmount `gorm:"column:value_atomic"`
}

func erc20SweepPlanLegs(t *testing.T, fixture twoLegSigningFixture) []erc20SweepLeg {
	t.Helper()
	var legs []erc20SweepLeg
	if err := fixture.db.Raw(`
		SELECT id, kind, ordinal, from_address, to_address, value_atomic
		  FROM evm_sweep_erc20_plan_legs
		 WHERE erc20_plan_id = ? ORDER BY ordinal
	`, fixture.planID).Scan(&legs).Error; err != nil {
		t.Fatal(err)
	}
	if len(legs) != 2 {
		t.Fatalf("plan has %d legs, want 2", len(legs))
	}
	return legs
}

// Not the leg's value_atomic: a token transfer's native value is zero; the amount is in calldata.
func erc20SweepTokenAmount(t *testing.T, fixture twoLegSigningFixture) *big.Int {
	t.Helper()
	var raw string
	if err := fixture.db.Raw(`
		SELECT token_amount_atomic::text FROM evm_sweep_erc20_plans WHERE id = ?
	`, fixture.planID).Scan(&raw).Error; err != nil {
		t.Fatal(err)
	}
	amount, ok := new(big.Int).SetString(raw, 10)
	if !ok || amount.Sign() <= 0 {
		t.Fatalf("the plan sweeps %q tokens, so this test would prove nothing", raw)
	}
	return amount
}

func erc20SweepTokenContract(t *testing.T, fixture twoLegSigningFixture) string {
	t.Helper()
	var contract string
	if err := fixture.db.Raw(`
		SELECT identity->>'contract_address' FROM chain_assets WHERE id = ?
	`, fixture.asset.TokenAssetID).Scan(&contract).Error; err != nil {
		t.Fatal(err)
	}
	if contract == "" {
		t.Fatal("the fixture's token asset carries no contract address")
	}
	return contract
}

func publishSweepERC20AllowlistRevision(
	t *testing.T, fixture twoLegSigningFixture, contract string,
) int64 {
	t.Helper()
	const revision = int64(2)
	manifest := fmt.Sprintf(`[
		{"asset_id":"%s","asset_key":"native","standard":"native","amount_model":"atomic_integer","decimals":18,"identity":{"kind":"native"}},
		{"asset_id":"%s","asset_key":"evm:erc20:%s","standard":"evm_erc20","amount_model":"atomic_integer","decimals":6,"identity":{"contract_address":"%s"}}
	]`, fixture.asset.NativeAssetID, fixture.asset.TokenAssetID, contract, contract)
	now := time.Now().UTC().Truncate(time.Microsecond)
	if err := fixture.db.Omit(clause.Associations).Create(
		&models.AssetAllowlistRevision{
			BlockchainID: fixture.asset.BlockchainID, Revision: revision,
			Manifest: datatypes.JSON([]byte(manifest)), AssetCount: 2,
			ContentHash: "sha256:" + uuid.NewString(),
			CreatedBy:   "erc20-sweep-settlement-test",
			ActivatedAt: now, CreatedAt: now,
		},
	).Error; err != nil {
		t.Fatalf("publish the two-asset allowlist revision: %v", err)
	}

	// Adopt in the same transaction: a published but unadopted revision refuses every claim on the chain.
	if err := fixture.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`
			UPDATE chain_asset_states SET allowlist_revision = ?,
			       updated_at = clock_timestamp()
			 WHERE blockchain_id = ?
		`, revision, fixture.asset.BlockchainID).Error; err != nil {
			return err
		}
		if err := tx.Exec(`
			UPDATE chain_sync_checkpoints SET allowlist_revision = ?,
			       updated_at = clock_timestamp()
			 WHERE blockchain_id = ?
		`, revision, fixture.asset.BlockchainID).Error; err != nil {
			return err
		}
		return tx.Exec(`
			UPDATE evm_sweep_sessions SET allowlist_revision = ?,
			       updated_at = clock_timestamp()
			 WHERE blockchain_id = ? AND status = 'planned'
		`, revision, fixture.asset.BlockchainID).Error
	}); err != nil {
		t.Fatalf("adopt the two-asset allowlist revision: %v", err)
	}
	return revision
}

func writeSweepCanonicalEVMTransaction(
	t *testing.T,
	fixture twoLegSigningFixture,
	block models.ChainBlock,
	revision int64,
	contract string,
	observation chainevm.Observation,
) {
	t.Helper()
	nativeDecimals, tokenDecimals := uint8(18), uint8(6)
	decoder, err := chainevm.NewDecoder(
		chainevm.Asset{ChainAssetID: fixture.asset.NativeAssetID, Decimals: nativeDecimals},
		map[string]chainevm.Asset{
			contract: {ChainAssetID: fixture.asset.TokenAssetID, Decimals: tokenDecimals},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := decoder.Decode(observation)
	if err != nil {
		t.Fatalf("decode the sweep observation: %v", err)
	}
	eventTime := time.Now().UTC().Truncate(time.Microsecond)
	transaction, err := scan.CanonicalTransaction(
		decoded, &block.ID, &eventTime, "node:geth:test")
	if err != nil {
		t.Fatal(err)
	}
	writer, err := canonical.NewWriter(
		fixture.db,
		canonical.WithAddressMode(
			fixture.asset.BlockchainID, canonical.AddressCaseInsensitive),
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Write(context.Background(), canonical.Batch{
		BlockchainID: fixture.asset.BlockchainID, AllowlistRevision: revision,
		Source: models.ChainEventSourceNode, Provider: "geth:test",
		Status:          models.ChainEventStatusCanonical,
		Finality:        models.ChainFinalityProvisional,
		ObservedAt:      time.Now().UTC().Truncate(time.Microsecond),
		ObservationMeta: []byte(`{"rpc":"eth_getBlockByNumber","attempt":1}`),
		Transactions:    []canonical.Transaction{transaction},
	}); err != nil {
		t.Fatalf("write the canonical sweep transaction: %v", err)
	}
}

func erc20SweepUint256(value *big.Int) string {
	return evmConvergenceUint256Word(value.Text(16))
}

// The nonce must name the current checkpoint, which every confirmation drain bumps.
func liveSweepNonceObservation(
	t *testing.T, fixture twoLegSigningFixture, lease evmsweep.PreparationLease,
) evmsweep.PendingNonceObservation {
	t.Helper()
	return currentReferenceNonceObservation(t, fixture, lease, 0)
}

func broadcastNextSweepLeg(
	t *testing.T, fixture twoLegSigningFixture, wantKind string,
) evmsweep.PreparedSweepAttempt {
	t.Helper()
	lease, err := fixture.store.ClaimPreparation(
		t.Context(), "erc20-settlement-worker", time.Minute,
		[]uuid.UUID{fixture.asset.BlockchainID},
	)
	if err != nil {
		t.Fatalf("claim the %s leg: %v", wantKind, err)
	}
	if lease.Kind != wantKind {
		t.Fatalf("claimed a %s leg, want %s", lease.Kind, wantKind)
	}
	prepared, err := fixture.store.PrepareSignedAttempt(
		t.Context(), *lease, liveSweepNonceObservation(t, fixture, *lease),
	)
	if err != nil {
		t.Fatalf("sign the %s leg: %v", wantKind, err)
	}
	if err := fixture.store.BroadcastInitial(
		t.Context(), *prepared, 30*time.Second, time.Second,
		func(context.Context, []byte) (string, error) { return prepared.TxHash, nil },
	); err != nil {
		t.Fatalf("broadcast the %s leg: %v", wantKind, err)
	}
	return *prepared
}

func confirmSweepChain(t *testing.T, fixture twoLegSigningFixture, position int64) {
	t.Helper()
	// Keep the checkpoint usable for the next leg: observed = next - 1, and the reference block must exist.
	advanceConfirmationCheckpoint(
		t, fixture.db, fixture.checkpoint.ID, position+1, position)
	processor, err := confirmationworker.NewProcessor(
		fixture.db, "erc20-sweep-confirmation-worker")
	if err != nil {
		t.Fatal(err)
	}
	for range 8 {
		err := processor.ProcessNext(
			context.Background(), fixture.asset.BlockchainID, confirmationTestStream)
		if err != nil {
			return
		}
	}
}

// Two passes are normal: ingestion posts only once settlement grants ownership, then the hold is consumed.
func settleSweepLeg(
	t *testing.T, fixture twoLegSigningFixture, leg string, position int64,
) evmsweep.SweepSettlementResult {
	t.Helper()
	var result evmsweep.SweepSettlementResult
	for range 4 {
		confirmSweepChain(t, fixture, position)
		settled, err := fixture.store.SettleNextCanonicalSweep(
			t.Context(), "erc20-settlement-worker",
			[]uuid.UUID{fixture.asset.BlockchainID},
		)
		if err != nil {
			t.Fatalf("settle the %s leg: %v", leg, err)
		}
		result.Linked = result.Linked || settled.Linked
		result.ExecutionID, result.ChainTransactionID = settled.ExecutionID, settled.ChainTransactionID
		if settled.Settled {
			result.Settled = true
			return result
		}
	}
	t.Fatalf("the %s leg never settled: %+v", leg, result)
	return result
}

func TestEVMSweepERC20SettlesBothLegsIncludingItsGasTopUp(t *testing.T) {
	fixture := newTwoLegSigningFixture(t)
	contract := erc20SweepTokenContract(t, fixture)
	revision := publishSweepERC20AllowlistRevision(t, fixture, contract)
	legs := erc20SweepPlanLegs(t, fixture)
	source := strings.ToLower(*fixture.wallet.Address)
	treasury := sweepTreasuryAddress
	createOutboundAccount(t, fixture.db, fixture.asset, fixture.asset.TokenAssetID)

	topUp := broadcastNextSweepLeg(t, fixture, "gas_top_up")
	topUpTo := source
	writeSweepCanonicalEVMTransaction(t, fixture, fixture.block, revision, contract, chainevm.Observation{
		TxHash: topUp.TxHash, BlockHash: *fixture.block.BlockHash,
		BlockNumber: uint64(fixture.block.Position), TransactionIndex: 0,
		From: treasury, To: &topUpTo,
		ValueAtomic: legs[0].ValueAtomic.Coefficient().String(),
		FeeAtomic:   erc20SweepTopUpFeeAtomic, Input: "0x", Succeeded: true,
	})
	settled := settleSweepLeg(t, fixture, "gas top-up", fixture.block.Position)
	if !settled.Linked {
		t.Fatalf("gas top-up settlement = %+v, want linked", settled)
	}
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_fee_reservations
		 WHERE evm_sweep_item_id = ? AND status = 'active'
	`, fixture.item.ID); got != 1 {
		t.Fatal("the shared fee hold was closed before the token leg ran")
	}

	tokenBlock := advanceERC20FreshnessReference(t, fixture.erc20ObservationFixture, 1)
	if _, _, err := fixture.erc20ObservationFixture.store.ObserveERC20Balances(
		t.Context(), fixture.item.ID,
		erc20ObservationNetwork(
			t, fixture.erc20ObservationFixture, "erc20-settlement-rpc",
			&fakeERC20BalanceNode{
				chainID:       big.NewInt(8453),
				tokenBalance:  big.NewInt(2_000_000),
				nativeBalance: new(big.Int).SetUint64(1_000_000_000_000_000_000),
			},
		),
	); err != nil {
		t.Fatalf("re-observe the source after its top-up settled: %v", err)
	}

	transfer := broadcastNextSweepLeg(t, fixture, "token_transfer")
	tokenAmount := erc20SweepTokenAmount(t, fixture)
	transferTo := contract
	writeSweepCanonicalEVMTransaction(t, fixture, tokenBlock, revision, contract, chainevm.Observation{
		TxHash: transfer.TxHash, BlockHash: *tokenBlock.BlockHash,
		BlockNumber: uint64(tokenBlock.Position), TransactionIndex: 1,
		From: source, To: &transferTo, ValueAtomic: "0",
		FeeAtomic: erc20SweepTokenFeeAtomic, Input: "0x", Succeeded: true,
		Logs: []chainevm.LogObservation{{
			ContractAddress: contract, LogIndex: 0,
			Topics: []string{
				chainevm.ERC20TransferTopic,
				evmConvergenceAddressTopic(source),
				evmConvergenceAddressTopic(treasury),
			},
			Data: erc20SweepUint256(tokenAmount),
		}},
	})
	settleSweepLeg(t, fixture, "token transfer", tokenBlock.Position)
	// One more drain: the treasury credit posts only after the settlement link that just landed.
	confirmSweepChain(t, fixture, tokenBlock.Position)

	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_leg_executions
		 WHERE evm_sweep_item_id = ? AND status = 'settled'
	`, fixture.item.ID); got != 2 {
		t.Fatalf("settled leg executions = %d, want both", got)
	}
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_fee_reservations
		 WHERE evm_sweep_item_id = ? AND status = 'consumed'
		   AND settlement_posting_id IS NOT NULL
	`, fixture.item.ID); got != 1 {
		t.Fatal("the shared fee hold was not consumed against its exact posting")
	}
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_fee_settlements AS settlement
		  JOIN evm_sweep_fee_reservations AS reservation
		    ON reservation.id = settlement.fee_reservation_id
		 WHERE reservation.evm_sweep_item_id = ?
	`, fixture.item.ID); got != 2 {
		t.Fatalf("fee settlements = %d, want one per leg", got)
	}

	assertSweepPostingsNet(t, fixture, topUp.TxHash, transfer.TxHash, tokenAmount)
}

// One hold covers both legs: the leg whose charge takes the pair past it names the excess, and only that leg.
func TestATwoLegSweepNamesTheExcessOnTheLegThatTookItsHoldPast(t *testing.T) {
	fixture := newTwoLegSigningFixture(t)
	contract := erc20SweepTokenContract(t, fixture)
	revision := publishSweepERC20AllowlistRevision(t, fixture, contract)
	legs := erc20SweepPlanLegs(t, fixture)
	source := strings.ToLower(*fixture.wallet.Address)
	createOutboundAccount(t, fixture.db, fixture.asset, fixture.asset.TokenAssetID)
	var maxima []string
	if err := fixture.db.Raw(`
		SELECT maximum_fee_atomic::text FROM evm_sweep_erc20_plan_legs WHERE erc20_plan_id = ? ORDER BY ordinal`,
		fixture.planID).Scan(&maxima).Error; err != nil || len(maxima) != 2 {
		t.Fatalf("leg maxima = %v, %v", maxima, err)
	}
	// The top-up runs 7 wei past its own share and the token leg charges all of its own: 7 wei past the hold.
	topUpFee, ok := new(big.Int).SetString(maxima[0], 10)
	if !ok {
		t.Fatalf("top-up maximum %q", maxima[0])
	}
	topUpFee.Add(topUpFee, big.NewInt(7))

	topUp := broadcastNextSweepLeg(t, fixture, "gas_top_up")
	topUpTo := source
	writeSweepCanonicalEVMTransaction(t, fixture, fixture.block, revision, contract, chainevm.Observation{
		TxHash: topUp.TxHash, BlockHash: *fixture.block.BlockHash,
		BlockNumber: uint64(fixture.block.Position), TransactionIndex: 0,
		From: sweepTreasuryAddress, To: &topUpTo,
		ValueAtomic: legs[0].ValueAtomic.Coefficient().String(),
		FeeAtomic:   topUpFee.String(), Input: "0x", Succeeded: true,
	})
	settleSweepLeg(t, fixture, "gas top-up", fixture.block.Position)

	tokenBlock := advanceERC20FreshnessReference(t, fixture.erc20ObservationFixture, 1)
	if _, _, err := fixture.erc20ObservationFixture.store.ObserveERC20Balances(
		t.Context(), fixture.item.ID,
		erc20ObservationNetwork(
			t, fixture.erc20ObservationFixture, "erc20-settlement-rpc",
			&fakeERC20BalanceNode{
				chainID:       big.NewInt(8453),
				tokenBalance:  big.NewInt(2_000_000),
				nativeBalance: new(big.Int).SetUint64(1_000_000_000_000_000_000),
			},
		),
	); err != nil {
		t.Fatalf("re-observe the source after its top-up settled: %v", err)
	}
	transfer := broadcastNextSweepLeg(t, fixture, "token_transfer")
	transferTo := contract
	writeSweepCanonicalEVMTransaction(t, fixture, tokenBlock, revision, contract, chainevm.Observation{
		TxHash: transfer.TxHash, BlockHash: *tokenBlock.BlockHash,
		BlockNumber: uint64(tokenBlock.Position), TransactionIndex: 1,
		From: source, To: &transferTo, ValueAtomic: "0",
		FeeAtomic: maxima[1], Input: "0x", Succeeded: true,
		Logs: []chainevm.LogObservation{{
			ContractAddress: contract, LogIndex: 0,
			Topics: []string{
				chainevm.ERC20TransferTopic,
				evmConvergenceAddressTopic(source),
				evmConvergenceAddressTopic(sweepTreasuryAddress),
			},
			Data: erc20SweepUint256(erc20SweepTokenAmount(t, fixture)),
		}},
	})
	settleSweepLeg(t, fixture, "token transfer", tokenBlock.Position)

	var incidents []struct {
		TxHash   string    `gorm:"column:tx_hash"`
		WalletID uuid.UUID `gorm:"column:wallet_id"`
		Excess   bool      `gorm:"column:excess"`
	}
	if err := fixture.db.Raw(`
		SELECT spent.tx_hash, incident.wallet_id, incident.amount = -7 / power(10::numeric, 18) AS excess
		  FROM treasury_incidents AS incident
		  JOIN chain_transactions AS spent ON spent.id = incident.chain_transaction_id
		 WHERE incident.blockchain_id = ? AND incident.kind = 'fee_hold_overrun'`,
		fixture.asset.BlockchainID).Scan(&incidents).Error; err != nil {
		t.Fatal(err)
	}
	if len(incidents) != 1 || incidents[0].TxHash != transfer.TxHash ||
		incidents[0].WalletID != *fixture.wallet.WalletID || !incidents[0].Excess {
		t.Fatalf("overrun incidents = %+v, want one of 7 wei on the token leg %s at the deposit wallet",
			incidents, transfer.TxHash)
	}
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_fee_reservations WHERE evm_sweep_item_id = ? AND status = 'consumed'`,
		fixture.item.ID); got != 1 {
		t.Fatal("the shared hold was not consumed by both legs' charges")
	}
}

func assertSweepPostingsNet(
	t *testing.T,
	fixture twoLegSigningFixture,
	topUpHash, transferHash string,
	tokenAmount *big.Int,
) {
	t.Helper()
	var rows []struct {
		ChainAssetID uuid.UUID `gorm:"column:chain_asset_id"`
		Direction    string    `gorm:"column:direction"`
		Role         string    `gorm:"column:role"`
		Amount       string    `gorm:"column:amount"`
	}
	if err := fixture.db.Raw(`
		SELECT posting.chain_asset_id, posting.direction, posting.role,
		       posting.amount::text AS amount
		  FROM project_asset_postings AS posting
		  JOIN chain_effects AS effect ON effect.id = posting.chain_effect_id
		  JOIN chain_events AS event
		    ON event.id = effect.event_id AND event.blockchain_id = effect.blockchain_id
		  JOIN chain_transactions AS transaction
		    ON transaction.id = event.chain_transaction_id
		 WHERE transaction.tx_hash IN (?, ?)
	`, topUpHash, transferHash).Scan(&rows).Error; err != nil {
		t.Fatal(err)
	}

	// Atomic units scaled by the token's six decimals.
	wantToken := new(big.Rat).SetFrac(
		tokenAmount, new(big.Int).Exp(big.NewInt(10), big.NewInt(6), nil))

	native := new(big.Rat)
	token := new(big.Rat)
	fees, tokenDebits, tokenCredits := 0, 0, 0
	for _, row := range rows {
		value, ok := new(big.Rat).SetString(row.Amount)
		if !ok {
			t.Fatalf("unparsable posting amount %q", row.Amount)
		}
		debit := row.Direction == string(models.ProjectAssetPostingDirectionDebit)
		if debit {
			value.Neg(value)
		}
		if row.Role == string(models.ProjectAssetPostingRoleNetworkFee) {
			fees++
		}
		if row.ChainAssetID == fixture.asset.TokenAssetID {
			if new(big.Rat).Abs(value).Cmp(wantToken) != 0 {
				t.Fatalf("token posting of %s, want the swept %s",
					value.RatString(), wantToken.RatString())
			}
			if debit {
				tokenDebits++
			} else {
				tokenCredits++
			}
			token.Add(token, value)
			continue
		}
		native.Add(native, value)
	}
	if fees != 2 {
		t.Fatalf("network fee postings = %d, want one per leg", fees)
	}
	// Counted, not just netted: zero postings also net to zero.
	if tokenDebits != 1 || tokenCredits != 1 {
		t.Fatalf("token postings = %d debit / %d credit, want 1 and 1 (the "+
			"treasury credit is the side that silently vanishes)",
			tokenDebits, tokenCredits)
	}
	if token.Sign() != 0 {
		t.Fatalf("token principal netted %s, want 0", token.RatString())
	}

	want := new(big.Rat)
	for _, atomic := range []string{erc20SweepTopUpFeeAtomic, erc20SweepTokenFeeAtomic} {
		fee, ok := new(big.Rat).SetString(atomic)
		if !ok {
			t.Fatalf("unparsable fee %q", atomic)
		}
		want.Sub(want, fee.Quo(fee, new(big.Rat).SetInt(
			new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil))))
	}
	if native.Cmp(want) != 0 {
		t.Fatalf("native movement = %s, want %s (minus both fees only)",
			native.RatString(), want.RatString())
	}
	if tokenAmount.Sign() <= 0 {
		t.Fatal("the fixture swept no tokens, so this proves nothing")
	}
}
