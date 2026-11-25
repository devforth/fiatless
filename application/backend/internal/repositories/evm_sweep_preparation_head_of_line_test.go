package repositories_test

import (
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	"fiatless/internal/evmsweep"
	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// The gas top-up of a two-leg fixture: its execution and the chain transaction its link names.
type topUpLeg struct {
	ExecutionID   uuid.UUID `gorm:"column:execution_id"`
	TransactionID uuid.UUID `gorm:"column:transaction_id"`
}

func linkedTopUp(t *testing.T, fixture twoLegSigningFixture) topUpLeg {
	t.Helper()
	var leg topUpLeg
	if err := fixture.db.Raw(`
		SELECT execution.id AS execution_id, link.chain_transaction_id AS transaction_id
		  FROM evm_sweep_leg_executions AS execution
		  JOIN evm_sweep_transaction_links AS link ON link.evm_sweep_leg_execution_id = execution.id
		 WHERE execution.evm_sweep_item_id = ? AND execution.kind = 'gas_top_up'`, fixture.item.ID).
		Scan(&leg).Error; err != nil || leg.ExecutionID == uuid.Nil || leg.TransactionID == uuid.Nil {
		t.Fatalf("load the top-up leg: %+v %v", leg, err)
	}
	return leg
}

// The scanner's rewind of the settled top-up's block. The case also fences the token's project account.
func reorgTopUp(t *testing.T, fixture twoLegSigningFixture) topUpLeg {
	t.Helper()
	leg := linkedTopUp(t, fixture)
	if sweepScalar(t, fixture.db, `SELECT count(*) FROM project_asset_accounts WHERE blockchain_id = ?
		AND chain_asset_id = ?`, fixture.asset.BlockchainID, fixture.asset.TokenAssetID) == 0 {
		createOutboundAccount(t, fixture.db, fixture.asset, fixture.asset.TokenAssetID)
	}
	reorgSweepTransaction(t, sweepReorgFixture{
		db: fixture.db, blockchainID: fixture.asset.BlockchainID, transactionID: leg.TransactionID,
		executionID: leg.ExecutionID, checkpointID: fixture.checkpoint.ID,
	})
	if status := sweepScalarText(t, fixture.db, `SELECT status FROM evm_sweep_leg_executions WHERE id = ?`,
		leg.ExecutionID); status != "reorg_pending" {
		t.Fatalf("the reorged top-up is %s, want reorg_pending", status)
	}
	return leg
}

func sweepScalarText(t *testing.T, db *gorm.DB, query string, args ...any) string {
	t.Helper()
	var value string
	if err := db.Raw(query, args...).Scan(&value).Error; err != nil {
		t.Fatal(err)
	}
	return value
}

// A two-leg plan whose top-up settled and whose token leg a worker claimed and lost before it signed. A second wallet is
// created first: settling adopts allowlist revision 2, and a wallet's requested assets are pinned at creation.
func twoLegPlanWithAnUnsignedTokenLeg(
	t *testing.T, beside func(twoLegSigningFixture, models.DepositWallet, models.ChainBlock),
) twoLegSigningFixture {
	t.Helper()
	fixture := newTwoLegSigningFixture(t)
	wallet := newSweepDepositWallet(t, fixture.db, fixture.asset)
	block := settleTwoLegGasTopUp(t, fixture)
	token, err := fixture.store.ClaimPreparation(t.Context(), "lost-token-worker", 200*time.Millisecond,
		[]uuid.UUID{fixture.asset.BlockchainID})
	if err != nil || token.Kind != "token_transfer" {
		t.Fatalf("claim the token leg: %+v %v", token, err)
	}
	beside(fixture, wallet, block)
	time.Sleep(300 * time.Millisecond)
	return fixture
}

// A native sweep of a second wallet on the fixture's network, reserved after the two-leg plan.
func reserveNativeSweepBeside(
	t *testing.T, fixture twoLegSigningFixture, wallet models.DepositWallet, block models.ChainBlock,
) uuid.UUID {
	t.Helper()
	db, asset := fixture.db, fixture.asset
	session := newQueuedSweepSessionForAsset(t, db, asset, asset.NativeAssetID)
	planner := fixture.erc20ObservationFixture.store
	lease, err := planner.ClaimPlanningForNetworks(t.Context(), "native-planner", time.Minute,
		[]uuid.UUID{asset.BlockchainID})
	if err != nil || lease == nil || lease.SessionID != session.ID {
		t.Fatalf("claim the native session's planning = %+v %v", lease, err)
	}
	if page, err := planner.AdvancePlanningPage(t.Context(), *lease, 10); err != nil || !page.Completed {
		t.Fatalf("plan the native session = %+v %v", page, err)
	}
	var item models.EVMSweepItem
	if err := db.Where("session_id = ? AND deposit_wallet_id = ? AND status = 'queued'", session.ID, wallet.ID).
		Take(&item).Error; err != nil {
		t.Fatalf("load the native item: %v", err)
	}
	var checkpoint models.ChainSyncCheckpoint
	if err := db.Where("id = ?", fixture.checkpoint.ID).Take(&checkpoint).Error; err != nil {
		t.Fatal(err)
	}
	native := nativeObservationFixture{db: db, asset: asset, store: planner, item: item, wallet: wallet,
		checkpoint: checkpoint, block: block, policyID: fixture.policyID}
	native.confirmedRaw = seedNativeObservationEffect(t, db, asset, wallet, block, fixture.policyID, "2")
	observation := observeNativePlanningBalance(t, native, big.NewInt(1_500_000_000_000_000_000))
	node := &fakeNativePlanningNode{
		chainID: big.NewInt(8453), header: &types.Header{Number: big.NewInt(observation.BlockPosition)},
		gasEstimate: 21_000, gasPrice: big.NewInt(2),
	}
	reservation, replayed, err := planner.ReserveLatestNativePlan(t.Context(), evmsweep.ReservePlanRequest{
		ItemID: item.ID, ObservationID: observation.ID, ReservationToken: uuid.New(), ReservedBy: "native",
	}, nativePlanningNetwork(t, native, "native-rpc", node))
	if err != nil || replayed || reservation.ID == uuid.Nil {
		t.Fatalf("reserve the native plan = %+v replayed:%t err:%v", reservation, replayed, err)
	}
	return item.ID
}

// The claims of every network as the runtime role: the item and kind each one took.
func claimPreparationsAsRuntime(
	t *testing.T, db *gorm.DB, policies evmsweep.PolicySet, resolver evmsweep.SourceSignerResolver,
	networks []uuid.UUID, n int,
) []*evmsweep.PreparationLease {
	t.Helper()
	var leases []*evmsweep.PreparationLease
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store, err := evmsweep.NewExecutionStore(runtime, policies, resolver)
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < n; i++ {
			lease, err := store.ClaimPreparation(t.Context(), "head-of-line-worker", time.Minute, networks)
			if err != nil && !errors.Is(err, evmsweep.ErrNoPreparation) {
				t.Fatalf("claim %d: %v", i, err)
			}
			leases = append(leases, lease)
		}
	})
	return leases
}

// R2 (specula reorg-freeze-sweep C1b). The reorged plan's token leg is not the leg its claim selects, so the plan is
// no preparation candidate while its top-up waits on its case: the native sweep reserved after it is prepared.
func TestAReorgedTopUpUnderAnUnsignedTokenLegDoesNotHeadThePreparationQueue(t *testing.T) {
	var victim uuid.UUID
	fixture := twoLegPlanWithAnUnsignedTokenLeg(t,
		func(fixture twoLegSigningFixture, wallet models.DepositWallet, block models.ChainBlock) {
			victim = reserveNativeSweepBeside(t, fixture, wallet, block)
		})
	reorgTopUp(t, fixture)

	leases := claimPreparationsAsRuntime(t, fixture.db, sweepPolicySet(t, fixture.asset), fixture.resolver,
		[]uuid.UUID{fixture.asset.BlockchainID}, 1)
	if leases[0] == nil || leases[0].ItemID != victim || leases[0].Kind != "native_transfer" {
		t.Fatalf("the first claim after the reorg = %+v, want the native sweep reserved after the reorged plan",
			leases[0])
	}
}

const secondSweepChainID = 84532

// A second EVM network in the same database, as one worker serves every composed network.
func seedSecondSweepNetwork(t *testing.T, db *gorm.DB) (outboundAssetFixture, models.ChainBlock, uuid.UUID) {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Microsecond)
	coin := func(name string) uuid.UUID {
		id := uuid.New()
		if err := db.Omit(clause.Associations).Create(&models.Coin{
			ID: id, Code: name + "-" + uuid.NewString(), Name: name, Symbol: "S", IsActive: true,
		}).Error; err != nil {
			t.Fatalf("seed coin: %v", err)
		}
		return id
	}
	nativeCoinID := coin("second-native")
	chainID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.Chain{
		ID: chainID, Code: "evm-84532", Name: "Second EVM", Symbol: "SETH", NativeCoinID: &nativeCoinID,
		IsActive: true,
	}).Error; err != nil {
		t.Fatalf("seed the second chain: %v", err)
	}
	blockchainID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.Blockchain{
		ID: blockchainID, ChainID: chainID, Name: "Second EVM Test", Symbol: "SETH",
		Network: models.BlockchainNetwork("SECOND_TEST"),
	}).Error; err != nil {
		t.Fatalf("seed the second network: %v", err)
	}
	addSweepAllowlistRevision(t, db, blockchainID, 1, now)
	decimals18, decimals6 := 18, 6
	asset := outboundAssetFixture{BlockchainID: blockchainID, NativeAssetID: uuid.New(), TokenAssetID: uuid.New()}
	for _, seeded := range []models.CanonicalAsset{
		{ID: asset.NativeAssetID, CoinID: nativeCoinID, AssetKey: "native", Standard: models.AssetStandardNative,
			Decimals: &decimals18, Identity: datatypes.JSON([]byte(`{"kind":"native"}`))},
		{ID: asset.TokenAssetID, CoinID: coin("second-token"),
			AssetKey: "evm:erc20:0x1111111111111111111111111111111111111111", Standard: models.AssetStandardEVMERC20,
			Decimals: &decimals6,
			Identity: datatypes.JSON([]byte(`{"contract_address":"0x1111111111111111111111111111111111111111"}`))},
	} {
		seeded.BlockchainID, seeded.AmountModel, seeded.RegisteredRevision = blockchainID, ledger.AmountModelAtomicInteger, 1
		if err := db.Omit(clause.Associations).Create(&seeded).Error; err != nil {
			t.Fatalf("seed the second network's asset: %v", err)
		}
		verified := int64(1)
		if err := db.Omit(clause.Associations).Create(&models.ChainAssetState{
			ChainAssetID: seeded.ID, BlockchainID: blockchainID, State: models.ChainAssetStateActive,
			DepositEnabled: true, WithdrawEnabled: true, SweepEnabled: true, AllowlistRevision: 1,
			VerifiedPosition: &verified, Verification: datatypes.JSON([]byte(`{"test":true}`)),
		}).Error; err != nil {
			t.Fatalf("activate the second network's asset: %v", err)
		}
	}
	checkpointID := seedHealthyOutboundCheckpoint(t, db, blockchainID)
	if err := db.Omit(clause.Associations).Create(&models.ChainRuntimeIdentity{
		BlockchainID: blockchainID, Namespace: "eip155", Reference: "84532", ActivatedAt: now,
		CreatedBy: "two-network-test", ChangeReason: "test fixture", CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed the second runtime identity: %v", err)
	}
	if err := db.Omit(clause.Associations).Create(&models.ChainSignerBinding{
		BlockchainID: blockchainID, SignerProfile: "sweep-foundation", DerivationScheme: "bip44", CoinType: 60,
		MainAddress: sweepTreasuryAddress, MainDerivationPath: "m/44'/60'/0'/0/0", ActivatedAt: now,
		CreatedBy: "two-network-test", ChangeReason: "test fixture", CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed the second signer binding: %v", err)
	}
	policyID := seedNativeObservationPolicy(t, db, blockchainID)
	var block models.ChainBlock
	if err := db.Raw(`SELECT block.* FROM chain_blocks AS block JOIN chain_sync_checkpoints AS checkpoint
		ON checkpoint.last_block_id = block.id WHERE checkpoint.id = ?`, checkpointID).Scan(&block).Error; err != nil ||
		block.ID == uuid.Nil {
		t.Fatalf("load the second network's block: %v", err)
	}
	account := createOutboundAccount(t, db, asset, asset.NativeAssetID)
	creditOutboundAccount(t, db, account, testutil.MustParseExactAmount("1"))
	return asset, block, policyID
}

// The policies of both fixture networks.
func twoNetworkPolicies(t *testing.T) evmsweep.PolicySet {
	t.Helper()
	var policies []evmsweep.AssetPolicy
	for _, chainID := range []int64{8453, secondSweepChainID} {
		policies = append(policies,
			evmsweep.AssetPolicy{ChainID: chainID, AssetKey: "native", MinimumSweepAmount: "0.01", RetainAmount: "0"},
			evmsweep.AssetPolicy{ChainID: chainID, AssetKey: "evm:erc20:0x1111111111111111111111111111111111111111",
				MinimumSweepAmount: "1", RetainAmount: "0"})
	}
	set, err := evmsweep.NewPolicySet(policies)
	if err != nil {
		t.Fatal(err)
	}
	return set
}

// A native sweep reserved on the second network through its own planner, observation and plan.
func reserveSecondNetworkNativeSweep(
	t *testing.T, db *gorm.DB, asset outboundAssetFixture, block models.ChainBlock, policyID uuid.UUID,
) uuid.UUID {
	t.Helper()
	planner, err := evmsweep.NewStore(db, twoNetworkPolicies(t))
	if err != nil {
		t.Fatal(err)
	}
	wallet := newSweepDepositWallet(t, db, asset)
	session, err := planner.QueueSession(t.Context(), evmsweep.QueueSessionRequest{
		BlockchainID: asset.BlockchainID, ChainAssetID: asset.NativeAssetID, RequestToken: uuid.New(),
		CreatedBy: "second-network-test",
	})
	if err != nil {
		t.Fatalf("queue the second network's session: %v", err)
	}
	lease, err := planner.ClaimPlanningForNetworks(t.Context(), "second-network-planner", time.Minute,
		[]uuid.UUID{asset.BlockchainID})
	if err != nil || lease == nil || lease.SessionID != session.ID {
		t.Fatalf("claim the second network's planning = %+v %v", lease, err)
	}
	if page, err := planner.AdvancePlanningPage(t.Context(), *lease, 10); err != nil || !page.Completed {
		t.Fatalf("plan the second network's session = %+v %v", page, err)
	}
	var item models.EVMSweepItem
	if err := db.Where("session_id = ? AND deposit_wallet_id = ?", session.ID, wallet.ID).Take(&item).Error; err != nil {
		t.Fatalf("load the second network's item: %v", err)
	}
	seedNativeObservationEffect(t, db, asset, wallet, block, policyID, "2")
	observing, err := evmsweep.NewNativeObservationNetwork(asset.BlockchainID, secondSweepChainID, "second-rpc",
		&fakeNativeBalanceNode{chainID: big.NewInt(secondSweepChainID),
			balance: big.NewInt(1_500_000_000_000_000_000), wantHash: common.HexToHash(*block.BlockHash)})
	if err != nil {
		t.Fatal(err)
	}
	observation, _, err := planner.ObserveNativeBalance(t.Context(), item.ID, observing)
	if err != nil {
		t.Fatalf("observe the second network's wallet: %v", err)
	}
	planning, err := evmsweep.NewNativePlanningNetwork(asset.BlockchainID, secondSweepChainID, "second-rpc",
		&fakeNativePlanningNode{chainID: big.NewInt(secondSweepChainID),
			header: &types.Header{Number: big.NewInt(observation.BlockPosition)}, gasEstimate: 21_000,
			gasPrice: big.NewInt(2)},
		testSweepFeePolicy(), models.WithdrawalFeePolicyNormal)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := planner.ReserveLatestNativePlan(t.Context(), evmsweep.ReservePlanRequest{
		ItemID: item.ID, ObservationID: observation.ID, ReservationToken: uuid.New(), ReservedBy: "second",
	}, planning); err != nil {
		t.Fatalf("reserve the second network's native plan: %v", err)
	}
	return item.ID
}

// U1. One worker claims for every network it serves: a reorged plan on the first network leaves the second's
// sweep, reserved after it, to be prepared.
func TestAReorgedTopUpOnOneNetworkDoesNotStarveAnother(t *testing.T) {
	var victim uuid.UUID
	fixture := twoLegPlanWithAnUnsignedTokenLeg(t,
		func(fixture twoLegSigningFixture, _ models.DepositWallet, _ models.ChainBlock) {
			asset, block, policyID := seedSecondSweepNetwork(t, fixture.db)
			victim = reserveSecondNetworkNativeSweep(t, fixture.db, asset, block, policyID)
		})
	reorgTopUp(t, fixture)
	second := sweepIDScalar(t, fixture.db, `SELECT blockchain_id AS id FROM evm_sweep_items WHERE id = ?`, victim)

	leases := claimPreparationsAsRuntime(t, fixture.db, twoNetworkPolicies(t), fixture.resolver,
		[]uuid.UUID{fixture.asset.BlockchainID, second}, 1)
	if leases[0] == nil || leases[0].ItemID != victim || leases[0].BlockchainID != second {
		t.Fatalf("the first claim over both networks = %+v, want the second network's sweep", leases[0])
	}
}

// A network whose scanner is not current would refuse its claim at the checkpoint: its sweep, reserved first, waits
// while another network's sweep is prepared.
func TestAStaleNetworkDoesNotHeadThePreparationQueue(t *testing.T) {
	t.Parallel()
	fixture := newTwoLegSigningFixture(t)
	asset, block, policyID := seedSecondSweepNetwork(t, fixture.db)
	victim := reserveSecondNetworkNativeSweep(t, fixture.db, asset, block, policyID)
	testutil.MustExec(t, fixture.db, `UPDATE chain_sync_checkpoints SET scanner_stale = TRUE, scanner_lag = NULL
		WHERE id = ?`, fixture.checkpoint.ID)

	leases := claimPreparationsAsRuntime(t, fixture.db, twoNetworkPolicies(t), fixture.resolver,
		[]uuid.UUID{fixture.asset.BlockchainID, asset.BlockchainID}, 1)
	if leases[0] == nil || leases[0].ItemID != victim {
		t.Fatalf("the first claim over both networks = %+v, want the current network's sweep", leases[0])
	}
	if strings.TrimSpace(sweepScalarText(t, fixture.db, `SELECT status FROM evm_sweep_items WHERE id = ?`,
		fixture.item.ID)) != "reserved" {
		t.Fatal("the stale network's plan left reserved")
	}
}
