package repositories_test

import (
	"bytes"
	"math/big"
	"strings"
	"testing"
	"time"

	"fiatless/internal/evmsweep"
	"fiatless/internal/ledger"
	"fiatless/internal/testutil"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
	"gorm.io/gorm/clause"
)

func TestEVMSweepSignedPreparationOneLegERC20(t *testing.T) {
	fixture := newERC20ObservationFixture(t, "2", "1")
	account := createOutboundAccount(t, fixture.db, fixture.asset, fixture.asset.NativeAssetID)
	creditOutboundAccount(t, fixture.db, account, testutil.MustParseExactAmount("1"))
	observation := observeERC20PlanningBalances(
		t, fixture, big.NewInt(2_000_000), big.NewInt(1_000_000_000_000_000_000),
	)
	node := &fakeERC20PlanningNode{
		chainID: big.NewInt(8453), headerPosition: observation.BlockPosition,
		gasEstimates: []uint64{65_000}, gasPrice: big.NewInt(2),
	}
	network := erc20PlanningNetwork(
		t, fixture, "erc20-preparation-rpc", node, erc20PlanningPolicy(),
	)
	reserved, replayed, err := fixture.store.ReserveLatestERC20Plan(
		t.Context(), reserveRequest(fixture.item.ID, observation.ID), network,
	)
	if err != nil || replayed || reserved.ERC20PlanID == nil {
		t.Fatalf("reserve one-leg ERC-20 plan = %+v replayed:%t err:%v", reserved, replayed, err)
	}

	resolver := &preparationResolver{
		signer: sweepFixtureSignerForWallet(t, fixture.db, *fixture.wallet.WalletID),
	}
	store, err := evmsweep.NewExecutionStore(
		fixture.db, sweepPolicySet(t, fixture.asset), resolver,
	)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := store.ClaimPreparation(
		t.Context(), "erc20-preparation-worker", time.Minute,
		[]uuid.UUID{fixture.asset.BlockchainID},
	)
	if err != nil {
		t.Fatalf("ClaimPreparation() error = %v", err)
	}
	if lease.PlanID != *reserved.ERC20PlanID || lease.PlanLegID == uuid.Nil ||
		lease.LegOrdinal != 0 ||
		lease.SourceAddress != strings.ToLower(*fixture.wallet.Address) {
		t.Fatalf("unexpected ERC-20 lease: %+v", lease)
	}

	attempt, err := store.PrepareSignedAttempt(
		t.Context(), *lease,
		nativeNonceObservation(t, fixture.db, *lease, 0),
	)
	if err != nil {
		t.Fatalf("PrepareSignedAttempt() error = %v", err)
	}
	var signed types.Transaction
	if err := signed.UnmarshalBinary(attempt.SignedTransactionBytes()); err != nil {
		t.Fatal(err)
	}
	wantData := expectedERC20TransferCalldata(t, sweepTreasuryAddress, big.NewInt(2_000_000))
	if signed.To() == nil ||
		strings.ToLower(signed.To().Hex()) != erc20ObservationContract ||
		signed.Value().Sign() != 0 || !bytes.Equal(signed.Data(), wantData) ||
		len(wantData) != 68 || signed.Gas() != 65_000 ||
		signed.Type() != types.LegacyTxType ||
		signed.GasPrice().Cmp(big.NewInt(2)) != 0 ||
		signed.ChainId().Cmp(big.NewInt(8453)) != 0 || signed.Nonce() != 0 {
		t.Fatalf("unexpected signed ERC-20 transaction: to=%v value=%s gas=%d type=%d data=%x",
			signed.To(), signed.Value(), signed.Gas(), signed.Type(), signed.Data())
	}
	sender, err := types.Sender(types.LatestSignerForChainID(signed.ChainId()), &signed)
	if err != nil {
		t.Fatal(err)
	}
	if strings.ToLower(sender.Hex()) != lease.SourceAddress {
		t.Fatalf("sender = %s want %s", sender.Hex(), lease.SourceAddress)
	}
	if resolver.calls != 1 ||
		resolver.lastIdentity.SourceAddress != lease.SourceAddress ||
		resolver.lastIdentity.DerivationPath != fixture.item.DerivationPath ||
		resolver.lastIdentity.EIP155ChainID != 8453 ||
		resolver.lastIdentity.CoinType != 60 ||
		attempt.ProtocolIdentity.AssetContract != erc20ObservationContract ||
		attempt.ProtocolIdentity.To != sweepTreasuryAddress ||
		attempt.ProtocolIdentity.AmountAtomic != "2000000" {
		t.Fatalf("resolver/identity = %+v / %+v", resolver.lastIdentity, attempt.ProtocolIdentity)
	}

	var row struct {
		Kind          string `gorm:"column:kind"`
		Destination   string `gorm:"column:destination_address"`
		AssetContract string `gorm:"column:asset_contract"`
		IdentityTo    string `gorm:"column:identity_to"`
		Amount        string `gorm:"column:amount_atomic"`
	}
	if err := fixture.db.Raw(`
		SELECT execution.kind, execution.destination_address,
		       intent.protocol_identity->>'asset_contract' AS asset_contract,
		       intent.protocol_identity->>'to' AS identity_to,
		       intent.protocol_identity->>'amount_atomic' AS amount_atomic
		  FROM evm_sweep_leg_executions AS execution
		  JOIN evm_sweep_signed_transaction_intents AS intent
		    ON intent.evm_sweep_leg_execution_id = execution.id
		 WHERE execution.id = ?
	`, lease.ExecutionID).Scan(&row).Error; err != nil {
		t.Fatal(err)
	}
	if row.Kind != "token_transfer" || row.Destination != sweepTreasuryAddress ||
		row.AssetContract != erc20ObservationContract ||
		row.IdentityTo != sweepTreasuryAddress || row.Amount != "2000000" {
		t.Fatalf("unexpected persisted ERC-20 evidence: %+v", row)
	}
}

// TestEVMSweepClaimPreparationOrdersTwoLegPlansByAge proves a two-leg plan
// takes its turn by age like any other work.
//
// It used to be sorted last on purpose, because a plan needing a gas top-up was
// refused outright and trying it only wasted claim cycles. Now that its top-up
// is executable it is ordinary work, and the older reservation goes first.
func TestEVMSweepClaimPreparationOrdersTwoLegPlansByAge(t *testing.T) {
	fixture := newMigration25ERC20Fixture(t, "1")
	fixture.reservation.CreatedAt = time.Now().UTC().
		Add(-2 * time.Minute).
		Truncate(time.Microsecond)
	fixture.reservation.UpdatedAt = fixture.reservation.CreatedAt
	if err := reserveMigration25(
		fixture.db,
		fixture.item.SessionID,
		fixture.item.ID,
		fixture.reservation,
	); err != nil {
		t.Fatalf("reserve older deferred ERC-20 item: %v", err)
	}

	session := fixture.session
	wallet := newSweepDepositWallet(t, fixture.db, fixture.asset)
	item := newSweepItem(session, wallet)
	if err := fixture.db.Omit(clause.Associations).Create(&item).Error; err != nil {
		t.Fatalf("create later eligible ERC-20 item: %v", err)
	}

	observation := fixture.observation
	observation.ID = uuid.New()
	observation.EVMSweepItemID = item.ID
	observation.SourceAddress = strings.ToLower(*wallet.Address)
	observation.ObservedAt = time.Now().UTC().Truncate(time.Microsecond)
	if err := fixture.db.Omit(clause.Associations).Create(&observation).Error; err != nil {
		t.Fatalf("create later eligible ERC-20 observation: %v", err)
	}
	plan := fixture.plan
	plan.ID = uuid.New()
	plan.EVMSweepItemID = item.ID
	plan.ERC20BalanceObservationID = observation.ID
	plan.SourceAddress = observation.SourceAddress
	plan.AggregateMaximumFeeAtomic = fixture.transfer.MaximumFeeAtomic
	plannedAt := time.Now().UTC().Truncate(time.Microsecond)
	quoteStartedAt := plannedAt.Add(-time.Second)
	plan.FeeQuoteStartedAt = &quoteStartedAt
	plan.PlannedAt = plannedAt
	if err := fixture.db.Omit(clause.Associations).Create(&plan).Error; err != nil {
		t.Fatalf("create later eligible ERC-20 plan: %v", err)
	}
	leg := fixture.transfer
	leg.ID = uuid.New()
	leg.ERC20PlanID = plan.ID
	leg.Ordinal = 0
	leg.DependsOnLegID = nil
	leg.FromAddress = plan.SourceAddress
	if err := fixture.db.Omit(clause.Associations).Create(&leg).Error; err != nil {
		t.Fatalf("create later eligible ERC-20 leg: %v", err)
	}
	amount, err := ledger.ExactAmountFromAtomic(
		leg.MaximumFeeAtomic.Coefficient(),
		18,
	)
	if err != nil {
		t.Fatal(err)
	}
	reservation := newMigration25Reservation(
		item,
		fixture.account,
		amount,
		nil,
		&plan.ID,
		plan.PlanGeneration,
	)
	if err := reserveMigration25(
		fixture.db,
		session.ID,
		item.ID,
		reservation,
	); err != nil {
		t.Fatalf("reserve later eligible ERC-20 item: %v", err)
	}

	resolver := &preparationResolver{
		signer: sweepFixtureSignerForWallet(t, fixture.db, *wallet.WalletID),
	}
	store, err := evmsweep.NewExecutionStore(
		fixture.db,
		sweepPolicySet(t, fixture.asset),
		resolver,
	)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := store.ClaimPreparation(
		t.Context(),
		"eligible-erc20-worker",
		time.Minute,
		[]uuid.UUID{fixture.asset.BlockchainID},
	)
	if err != nil {
		t.Fatalf("ClaimPreparation() error = %v", err)
	}
	// The two-leg item's reservation is two minutes older, so it goes first,
	// and the leg it yields is its gas top-up.
	if lease.ItemID != fixture.item.ID || lease.Kind != "gas_top_up" ||
		lease.LegOrdinal != 0 {
		t.Fatalf("claimed wrong preparation: %+v", lease)
	}
	// The later one-leg item is untouched: one claim materializes one leg.
	var laterExecutions int64
	if err := fixture.db.Table("evm_sweep_leg_executions").
		Where("evm_sweep_item_id = ?", item.ID).
		Count(&laterExecutions).Error; err != nil {
		t.Fatal(err)
	}
	if laterExecutions != 0 {
		t.Fatalf("later item materialized executions = %d, want 0", laterExecutions)
	}
	_ = plan
	_ = leg
	_ = observation
}
