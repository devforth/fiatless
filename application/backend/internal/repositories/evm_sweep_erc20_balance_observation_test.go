package repositories_test

import (
	"context"
	"errors"
	"math/big"
	"strings"
	"sync"
	"testing"
	"time"

	"fiatless/internal/evmsweep"
	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type erc20ObservationFixture struct {
	db                 *gorm.DB
	asset              outboundAssetFixture
	store              *evmsweep.Store
	item               models.EVMSweepItem
	wallet             models.DepositWallet
	checkpoint         models.ChainSyncCheckpoint
	block              models.ChainBlock
	policyID           uuid.UUID
	confirmedTokenRaw  string
	confirmedNativeRaw string
}

type fakeERC20BalanceNode struct {
	chainID       *big.Int
	tokenBalance  *big.Int
	nativeBalance *big.Int
	chainErr      error
	tokenErr      error
	nativeErr     error

	chainCalls    int
	tokenCalls    int
	nativeCalls   int
	tokenHash     common.Hash
	nativeHash    common.Hash
	tokenAccount  common.Address
	nativeAccount common.Address
	contract      common.Address

	beforeBalance func()
	beforeOnce    sync.Once
}

func (node *fakeERC20BalanceNode) ChainID(context.Context) (*big.Int, error) {
	node.chainCalls++
	if node.chainErr != nil {
		return nil, node.chainErr
	}
	if node.chainID == nil {
		return nil, nil
	}
	return new(big.Int).Set(node.chainID), nil
}

func (node *fakeERC20BalanceNode) BalanceAtCanonicalHash(
	_ context.Context,
	account common.Address,
	hash common.Hash,
) (*big.Int, error) {
	node.nativeCalls++
	node.nativeAccount, node.nativeHash = account, hash
	node.runBeforeBalance()
	if node.nativeErr != nil {
		return nil, node.nativeErr
	}
	if node.nativeBalance == nil {
		return nil, nil
	}
	return new(big.Int).Set(node.nativeBalance), nil
}

func (node *fakeERC20BalanceNode) ERC20BalanceAtCanonicalHash(
	_ context.Context,
	account common.Address,
	contract common.Address,
	hash common.Hash,
) (*big.Int, error) {
	node.tokenCalls++
	node.tokenAccount, node.contract, node.tokenHash = account, contract, hash
	node.runBeforeBalance()
	if node.tokenErr != nil {
		return nil, node.tokenErr
	}
	if node.tokenBalance == nil {
		return nil, nil
	}
	return new(big.Int).Set(node.tokenBalance), nil
}

func (node *fakeERC20BalanceNode) runBeforeBalance() {
	if node.beforeBalance != nil {
		node.beforeOnce.Do(node.beforeBalance)
	}
}

func erc20ObservationNetwork(
	t *testing.T,
	fixture erc20ObservationFixture,
	provider string,
	node evmsweep.ERC20BalanceRPC,
) evmsweep.ERC20ObservationNetwork {
	t.Helper()
	network, err := evmsweep.NewERC20ObservationNetwork(
		fixture.asset.BlockchainID, 8453, provider, node,
	)
	if err != nil {
		t.Fatalf("create ERC-20 observation network: %v", err)
	}
	return network
}

func TestEVMSweepERC20BalanceObservationPersistsExactEvidenceAndReplays(t *testing.T) {
	t.Parallel()
	fixture := newERC20ObservationFixture(t, "1500.25", "0.75")
	tokenBalance := big.NewInt(1_200_000_000)
	nativeBalance := big.NewInt(500_000_000_000_000_000)
	node := &fakeERC20BalanceNode{
		chainID: big.NewInt(8453), tokenBalance: tokenBalance, nativeBalance: nativeBalance,
	}

	observed, replayed, err := fixture.store.ObserveERC20Balances(
		t.Context(), fixture.item.ID,
		erc20ObservationNetwork(t, fixture, "primary-rpc", node),
	)
	if err != nil || replayed {
		t.Fatalf("first ERC-20 observation = replayed:%t err:%v", replayed, err)
	}
	confirmedToken, _ := new(big.Int).SetString(fixture.confirmedTokenRaw, 10)
	confirmedNative, _ := new(big.Int).SetString(fixture.confirmedNativeRaw, 10)
	if observed.EVMSweepItemID != fixture.item.ID ||
		observed.BlockchainID != fixture.asset.BlockchainID ||
		observed.TokenChainAssetID != fixture.asset.TokenAssetID ||
		observed.NativeChainAssetID != fixture.asset.NativeAssetID ||
		observed.CheckpointID != fixture.checkpoint.ID ||
		observed.CheckpointVersion != fixture.checkpoint.Version ||
		observed.ConfirmationPolicyID != fixture.policyID ||
		observed.ConfirmationPolicyVersion != 1 ||
		observed.BlockID != fixture.block.ID || observed.BlockPosition != fixture.block.Position ||
		observed.BlockHash != strings.ToLower(*fixture.block.BlockHash) ||
		observed.SourceAddress != strings.ToLower(*fixture.wallet.Address) ||
		observed.TokenContractAddress != erc20ObservationContract ||
		(observed.EIP155ChainID == nil || *observed.EIP155ChainID != 8453) || observed.Provider != "primary-rpc" ||
		observed.ConfirmedEffectsTokenBalanceAtomic.Coefficient().Cmp(confirmedToken) != 0 ||
		observed.NodeTokenBalanceAtomic.Coefficient().Cmp(tokenBalance) != 0 ||
		observed.ConfirmedEffectsNativeBalanceAtomic.Coefficient().Cmp(confirmedNative) != 0 ||
		observed.NodeNativeBalanceAtomic.Coefficient().Cmp(nativeBalance) != 0 ||
		observed.ObservedAt.IsZero() {
		t.Fatalf("ERC-20 observation = %+v", observed)
	}
	wantAccount := common.HexToAddress(*fixture.wallet.Address)
	wantHash := common.HexToHash(*fixture.block.BlockHash)
	if node.chainCalls != 1 || node.tokenCalls != 1 || node.nativeCalls != 1 ||
		node.tokenAccount != wantAccount || node.nativeAccount != wantAccount ||
		node.tokenHash != wantHash || node.nativeHash != wantHash ||
		node.contract != common.HexToAddress(erc20ObservationContract) {
		t.Fatalf("ERC-20 RPC evidence = %+v", node)
	}

	result := fixture.db.Model(&models.ChainSyncCheckpoint{}).
		Where("id = ?", fixture.checkpoint.ID).
		Updates(map[string]any{"version": gorm.Expr("version + 1"), "updated_at": time.Now().UTC()})
	if result.Error != nil || result.RowsAffected != 1 {
		t.Fatalf("advance checkpoint before replay: rows=%d err=%v", result.RowsAffected, result.Error)
	}
	replayedObservation, replayed, err := fixture.store.ObserveERC20Balances(
		t.Context(), fixture.item.ID,
		erc20ObservationNetwork(t, fixture, "backup-rpc", node),
	)
	if err != nil || !replayed || replayedObservation.ID != observed.ID ||
		replayedObservation.Provider != "primary-rpc" ||
		replayedObservation.CheckpointVersion != fixture.checkpoint.Version {
		t.Fatalf("replayed ERC-20 observation = %+v replayed:%t err:%v", replayedObservation, replayed, err)
	}
	if count := erc20ObservationCount(t, fixture); count != 1 {
		t.Fatalf("ERC-20 observation count = %d, want 1", count)
	}
}

func TestEVMSweepERC20BalanceObservationConflictingReplayKeepsFirstEvidence(t *testing.T) {
	t.Parallel()
	fixture := newERC20ObservationFixture(t, "10", "1")
	firstToken := big.NewInt(9_000_000)
	first, replayed, err := fixture.store.ObserveERC20Balances(
		t.Context(), fixture.item.ID,
		erc20ObservationNetwork(t, fixture, "primary-rpc", &fakeERC20BalanceNode{
			chainID: big.NewInt(8453), tokenBalance: firstToken,
			nativeBalance: big.NewInt(1_000_000_000_000_000_000),
		}),
	)
	if err != nil || replayed {
		t.Fatalf("first ERC-20 observation = replayed:%t err:%v", replayed, err)
	}

	_, replayed, err = fixture.store.ObserveERC20Balances(
		t.Context(), fixture.item.ID,
		erc20ObservationNetwork(t, fixture, "backup-rpc", &fakeERC20BalanceNode{
			chainID: big.NewInt(8453), tokenBalance: big.NewInt(8_000_000),
			nativeBalance: big.NewInt(1_000_000_000_000_000_000),
		}),
	)
	// The node answered differently for the same block: a conflict, never back-pressure.
	if !errors.Is(err, evmsweep.ErrERC20ObservationConflict) || replayed {
		t.Fatalf("conflicting ERC-20 replay = replayed:%t err:%v", replayed, err)
	}
	var rows []models.EVMSweepERC20BalanceObservation
	if err := fixture.db.Where("evm_sweep_item_id = ?", fixture.item.ID).Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].ID != first.ID || rows[0].Provider != "primary-rpc" ||
		rows[0].NodeTokenBalanceAtomic.Coefficient().Cmp(firstToken) != 0 {
		t.Fatalf("ERC-20 observation changed after conflict: %+v", rows)
	}
}

func TestEVMSweepERC20BalanceObservationRejectsFutureCheckpointReplay(t *testing.T) {
	t.Parallel()
	fixture := newERC20ObservationFixture(t, "10", "1")
	tokenBalance := big.NewInt(9_000_000)
	nativeBalance := big.NewInt(1_000_000_000_000_000_000)
	futureVersion := fixture.checkpoint.Version + 1_000_000
	result := fixture.db.Exec(`
		INSERT INTO evm_sweep_erc20_balance_observations (
			id, evm_sweep_item_id, blockchain_id, token_chain_asset_id,
			native_chain_asset_id, checkpoint_id, checkpoint_version,
			confirmation_policy_id, confirmation_policy_version, block_id,
			block_position, block_hash, source_address, token_contract_address,
			eip155_chain_id, provider, confirmed_effects_token_balance_atomic,
			node_token_balance_atomic, confirmed_effects_native_balance_atomic,
			node_native_balance_atomic, observed_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?, ?, ?, 8453, ?, ?, ?, ?, ?, clock_timestamp())
	`, uuid.New(), fixture.item.ID, fixture.asset.BlockchainID, fixture.asset.TokenAssetID,
		fixture.asset.NativeAssetID, fixture.checkpoint.ID, futureVersion, fixture.policyID,
		fixture.block.ID, fixture.block.Position, strings.ToLower(*fixture.block.BlockHash),
		strings.ToLower(*fixture.wallet.Address), erc20ObservationContract, "poisoned-rpc",
		fixture.confirmedTokenRaw, tokenBalance.String(), fixture.confirmedNativeRaw,
		nativeBalance.String())
	if result.Error != nil || result.RowsAffected != 1 {
		t.Fatalf("seed future-version ERC-20 observation: rows=%d err=%v", result.RowsAffected, result.Error)
	}

	_, replayed, err := fixture.store.ObserveERC20Balances(
		t.Context(), fixture.item.ID,
		erc20ObservationNetwork(t, fixture, "primary-rpc", &fakeERC20BalanceNode{
			chainID: big.NewInt(8453), tokenBalance: tokenBalance, nativeBalance: nativeBalance,
		}),
	)
	if !errors.Is(err, evmsweep.ErrERC20ObservationConflict) || replayed {
		t.Fatalf("future-version ERC-20 replay = replayed:%t err:%v", replayed, err)
	}
	if count := erc20ObservationCount(t, fixture); count != 1 {
		t.Fatalf("future-version ERC-20 observation count = %d, want 1", count)
	}
}

func TestEVMSweepERC20BalanceObservationConcurrentFirstWriter(t *testing.T) {
	t.Parallel()
	fixture := newERC20ObservationFixture(t, "10", "1")
	type observationResult struct {
		observation models.EVMSweepERC20BalanceObservation
		replayed    bool
		err         error
	}
	start := make(chan struct{})
	results := make(chan observationResult, 2)
	for range 2 {
		network := erc20ObservationNetwork(t, fixture, "primary-rpc", &fakeERC20BalanceNode{
			chainID: big.NewInt(8453), tokenBalance: big.NewInt(9_000_000),
			nativeBalance: big.NewInt(1_000_000_000_000_000_000),
		})
		go func() {
			<-start
			observation, replayed, err := fixture.store.ObserveERC20Balances(
				context.Background(), fixture.item.ID, network,
			)
			results <- observationResult{observation: observation, replayed: replayed, err: err}
		}()
	}
	close(start)

	var observationID uuid.UUID
	replays := 0
	for range 2 {
		result := <-results
		if result.err != nil {
			t.Fatalf("concurrent ERC-20 observation: %v", result.err)
		}
		if result.replayed {
			replays++
		}
		if observationID == uuid.Nil {
			observationID = result.observation.ID
		} else if result.observation.ID != observationID {
			t.Fatalf("concurrent ERC-20 observation IDs = %s and %s", observationID, result.observation.ID)
		}
	}
	if replays != 1 || erc20ObservationCount(t, fixture) != 1 {
		t.Fatalf("concurrent ERC-20 replay/count = %d/%d, want 1/1", replays, erc20ObservationCount(t, fixture))
	}
}

func TestEVMSweepERC20BalanceObservationRejectsNodeFailuresWithoutEvidence(t *testing.T) {
	t.Parallel()
	overflow := new(big.Int).Lsh(big.NewInt(1), 256)
	providerSecret := errors.New("provider-secret upstream detail")
	tests := []struct {
		name        string
		node        func() *fakeERC20BalanceNode
		redactedRPC bool
	}{
		{name: "wrong chain", node: func() *fakeERC20BalanceNode {
			return &fakeERC20BalanceNode{chainID: big.NewInt(1), tokenBalance: big.NewInt(1), nativeBalance: big.NewInt(1)}
		}},
		{name: "null chain", node: func() *fakeERC20BalanceNode {
			return &fakeERC20BalanceNode{tokenBalance: big.NewInt(1), nativeBalance: big.NewInt(1)}
		}},
		{name: "overflow chain", node: func() *fakeERC20BalanceNode {
			return &fakeERC20BalanceNode{chainID: new(big.Int).Lsh(big.NewInt(1), 63), tokenBalance: big.NewInt(1), nativeBalance: big.NewInt(1)}
		}},
		{name: "null token", node: func() *fakeERC20BalanceNode {
			return &fakeERC20BalanceNode{chainID: big.NewInt(8453), nativeBalance: big.NewInt(1)}
		}},
		{name: "overflow token", node: func() *fakeERC20BalanceNode {
			return &fakeERC20BalanceNode{chainID: big.NewInt(8453), tokenBalance: overflow, nativeBalance: big.NewInt(1)}
		}},
		{name: "null native", node: func() *fakeERC20BalanceNode {
			return &fakeERC20BalanceNode{chainID: big.NewInt(8453), tokenBalance: big.NewInt(1)}
		}},
		{name: "overflow native", node: func() *fakeERC20BalanceNode {
			return &fakeERC20BalanceNode{chainID: big.NewInt(8453), tokenBalance: big.NewInt(1), nativeBalance: overflow}
		}},
		{name: "token RPC", redactedRPC: true, node: func() *fakeERC20BalanceNode {
			return &fakeERC20BalanceNode{chainID: big.NewInt(8453), tokenErr: providerSecret, nativeBalance: big.NewInt(1)}
		}},
		{name: "native RPC", redactedRPC: true, node: func() *fakeERC20BalanceNode {
			return &fakeERC20BalanceNode{chainID: big.NewInt(8453), tokenBalance: big.NewInt(1), nativeErr: providerSecret}
		}},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			fixture := newERC20ObservationFixture(t, "1", "1")
			_, _, err := fixture.store.ObserveERC20Balances(
				t.Context(), fixture.item.ID,
				erc20ObservationNetwork(t, fixture, "primary-rpc", testCase.node()),
			)
			if err == nil || testCase.redactedRPC && strings.Contains(err.Error(), "provider-secret") {
				t.Fatalf("rejected ERC-20 observation error = %T %v", err, err)
			}
			if count := erc20ObservationCount(t, fixture); count != 0 {
				t.Fatalf("failed ERC-20 observation count = %d", count)
			}
		})
	}
}

func TestEVMSweepERC20ObservationNetworkRejectsInvalidProvider(t *testing.T) {
	t.Parallel()
	fixture := newERC20ObservationFixture(t, "1", "1")
	_, err := evmsweep.NewERC20ObservationNetwork(
		fixture.asset.BlockchainID, 8453, " Provider Secret ", &fakeERC20BalanceNode{},
	)
	if err == nil {
		t.Fatal("invalid ERC-20 observation provider was accepted")
	}
}

func TestEVMSweepERC20BalanceObservationRejectsNegativeProjectionsBeforeRPC(t *testing.T) {
	t.Parallel()
	for _, testCase := range []struct {
		name, token, native string
	}{
		{name: "token", token: "-0.1", native: "1"},
		{name: "native", token: "1", native: "-0.1"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			fixture := newERC20ObservationFixture(t, testCase.token, testCase.native)
			node := &fakeERC20BalanceNode{
				chainID: big.NewInt(8453), tokenBalance: big.NewInt(1), nativeBalance: big.NewInt(1),
			}
			_, _, err := fixture.store.ObserveERC20Balances(
				t.Context(), fixture.item.ID,
				erc20ObservationNetwork(t, fixture, "primary-rpc", node),
			)
			// Only this sentinel proves the negative-amount branch; the others can come from a fixture bug.
			if !errors.Is(err, evmsweep.ErrERC20BalanceProjection) {
				t.Fatalf("%s projection error = %v, want ErrERC20BalanceProjection", testCase.name, err)
			}
			if node.chainCalls != 0 || node.tokenCalls != 0 || node.nativeCalls != 0 {
				t.Fatalf("negative projection reached node: chain=%d token=%d native=%d",
					node.chainCalls, node.tokenCalls, node.nativeCalls)
			}
			if erc20ObservationCount(t, fixture) != 0 {
				t.Fatal("negative projection persisted ERC-20 evidence")
			}
		})
	}
}

func TestEVMSweepERC20BalanceObservationRejectsCheckpointAndEffectDrift(t *testing.T) {
	t.Parallel()
	t.Run("checkpoint", func(t *testing.T) {
		fixture := newERC20ObservationFixture(t, "1", "1")
		node := &fakeERC20BalanceNode{
			chainID: big.NewInt(8453), tokenBalance: big.NewInt(1_000_000),
			nativeBalance: big.NewInt(1_000_000_000_000_000_000),
			beforeBalance: func() {
				result := fixture.db.Model(&models.ChainSyncCheckpoint{}).
					Where("id = ?", fixture.checkpoint.ID).
					Updates(map[string]any{
						"version": gorm.Expr("version + 1"), "scanner_stale": true,
						"updated_at": time.Now().UTC(),
					})
				if result.Error != nil || result.RowsAffected != 1 {
					t.Fatalf("fence ERC-20 checkpoint: rows=%d err=%v", result.RowsAffected, result.Error)
				}
			},
		}
		_, _, err := fixture.store.ObserveERC20Balances(
			t.Context(), fixture.item.ID,
			erc20ObservationNetwork(t, fixture, "primary-rpc", node),
		)
		if err == nil || erc20ObservationCount(t, fixture) != 0 {
			t.Fatalf("checkpoint-drifted ERC-20 observation = err:%v count:%d", err, erc20ObservationCount(t, fixture))
		}
	})

	t.Run("effect", func(t *testing.T) {
		fixture := newERC20ObservationFixture(t, "1", "1")
		node := &fakeERC20BalanceNode{
			chainID: big.NewInt(8453), tokenBalance: big.NewInt(1_100_000),
			nativeBalance: big.NewInt(1_000_000_000_000_000_000),
			beforeBalance: func() {
				seedERC20ObservationEffect(
					t, fixture, fixture.asset.TokenAssetID, 6, "0.1",
					models.ChainEffectKindBalanceDelta,
				)
			},
		}
		_, _, err := fixture.store.ObserveERC20Balances(
			t.Context(), fixture.item.ID,
			erc20ObservationNetwork(t, fixture, "primary-rpc", node),
		)
		if err == nil || erc20ObservationCount(t, fixture) != 0 {
			t.Fatalf("effect-drifted ERC-20 observation = err:%v count:%d", err, erc20ObservationCount(t, fixture))
		}
	})
}

// The reference moves back below its still-canonical block during the RPC: back-pressure, and nothing is written.
// Observed again, the wallet is read at the new reference.
func TestEVMSweepERC20BalanceObservationWaitsOutAReferenceRegressionDuringRPC(t *testing.T) {
	t.Parallel()
	fixture := newERC20ObservationFixture(t, "1", "1")
	advanceERC20FreshnessReference(t, fixture, 1)
	node := func(regress func()) *fakeERC20BalanceNode {
		return &fakeERC20BalanceNode{
			chainID: big.NewInt(8453), tokenBalance: big.NewInt(1_000_000),
			nativeBalance: big.NewInt(1_000_000_000_000_000_000), beforeBalance: regress,
		}
	}
	_, _, err := fixture.store.ObserveERC20Balances(t.Context(), fixture.item.ID,
		erc20ObservationNetwork(t, fixture, "primary-rpc", node(func() {
			testutil.MoveCheckpoint(t, fixture.db, fixture.asset.BlockchainID, "live:evm:canonical:v1",
				fixture.block.Position)
		})))
	if !errors.Is(err, evmsweep.ErrCheckpointUnavailable) || erc20ObservationCount(t, fixture) != 0 {
		t.Fatalf("regressed-reference ERC-20 observation = err:%v count:%d", err, erc20ObservationCount(t, fixture))
	}
	observed, _, err := fixture.store.ObserveERC20Balances(t.Context(), fixture.item.ID,
		erc20ObservationNetwork(t, fixture, "primary-rpc", node(nil)))
	if err != nil || observed.BlockID != fixture.block.ID {
		t.Fatalf("observed again = block %s, %v; want the new reference %s", observed.BlockID, err, fixture.block.ID)
	}
}

func TestEVMSweepERC20ProjectionExcludesTokenFeesAndIncludesNativeFees(t *testing.T) {
	t.Parallel()
	fixture := newERC20ObservationFixture(t, "10", "1")
	seedERC20ObservationEffect(
		t, fixture, fixture.asset.TokenAssetID, 6, "-3", models.ChainEffectKindFee,
	)
	seedERC20ObservationEffect(
		t, fixture, fixture.asset.NativeAssetID, 18, "-0.1", models.ChainEffectKindFee,
	)
	wantToken := big.NewInt(10_000_000)
	wantNative := big.NewInt(900_000_000_000_000_000)
	observed, replayed, err := fixture.store.ObserveERC20Balances(
		t.Context(), fixture.item.ID,
		erc20ObservationNetwork(t, fixture, "primary-rpc", &fakeERC20BalanceNode{
			chainID: big.NewInt(8453), tokenBalance: wantToken, nativeBalance: wantNative,
		}),
	)
	if err != nil || replayed ||
		observed.ConfirmedEffectsTokenBalanceAtomic.Coefficient().Cmp(wantToken) != 0 ||
		observed.ConfirmedEffectsNativeBalanceAtomic.Coefficient().Cmp(wantNative) != 0 {
		t.Fatalf("fee-aware ERC-20 observation = %+v replayed:%t err:%v", observed, replayed, err)
	}
}

func newERC20ObservationFixture(
	t *testing.T,
	confirmedTokenAmount string,
	confirmedNativeAmount string,
) erc20ObservationFixture {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	asset := seedOutboundAssetFixture(t, db)
	wallet := newSweepDepositWallet(t, db, asset)
	ensureSweepFixtureEnabled(t, db, asset)
	store, err := evmsweep.NewStore(db, sweepPolicySet(t, asset))
	if err != nil {
		t.Fatal(err)
	}
	session, err := store.QueueSession(t.Context(), evmsweep.QueueSessionRequest{
		BlockchainID: asset.BlockchainID,
		ChainAssetID: asset.TokenAssetID, RequestToken: uuid.New(), CreatedBy: "erc20-observation-test",
	})
	if err != nil {
		t.Fatalf("queue ERC-20 observation session: %v", err)
	}
	lease, err := store.ClaimPlanningForNetworks(
		t.Context(), "erc20-observation-planner", time.Minute, []uuid.UUID{asset.BlockchainID},
	)
	if err != nil {
		t.Fatalf("claim ERC-20 observation plan: %v", err)
	}
	page, err := store.AdvancePlanningPage(t.Context(), *lease, 10)
	if err != nil || !page.Completed || page.Enrolled != 1 {
		t.Fatalf("plan ERC-20 observation item = %+v, %v", page, err)
	}
	var item models.EVMSweepItem
	if err := db.Where("session_id = ? AND status = 'queued'", session.ID).Take(&item).Error; err != nil {
		t.Fatalf("load planned ERC-20 item: %v", err)
	}
	var checkpoint models.ChainSyncCheckpoint
	if err := db.Where("blockchain_id = ? AND stream = ?", asset.BlockchainID, "live:evm:canonical:v1").
		Take(&checkpoint).Error; err != nil {
		t.Fatalf("load ERC-20 observation checkpoint: %v", err)
	}
	var block models.ChainBlock
	if checkpoint.LastBlockID == nil || db.Where("id = ?", checkpoint.LastBlockID).Take(&block).Error != nil {
		t.Fatal("load ERC-20 observation block")
	}
	policyID := seedNativeObservationPolicy(t, db, asset.BlockchainID)
	fixture := erc20ObservationFixture{
		db: db, asset: asset, store: store, item: item, wallet: wallet,
		checkpoint: checkpoint, block: block, policyID: policyID,
	}
	fixture.confirmedTokenRaw = seedERC20ObservationEffect(
		t, fixture, asset.TokenAssetID, 6, confirmedTokenAmount,
		models.ChainEffectKindBalanceDelta,
	)
	fixture.confirmedNativeRaw = seedERC20ObservationEffect(
		t, fixture, asset.NativeAssetID, 18, confirmedNativeAmount,
		models.ChainEffectKindBalanceDelta,
	)
	return fixture
}

func seedERC20ObservationEffect(
	t *testing.T,
	fixture erc20ObservationFixture,
	chainAssetID uuid.UUID,
	decimals uint32,
	amount string,
	kind models.ChainEffectKind,
) string {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Microsecond)
	required, current, remaining := int64(1), int64(1), int64(0)
	progress, lag := int16(100), int64(0)
	position := fixture.block.Position
	confirmedAt := now
	succeeded := true
	txHash := "0x" + strings.ReplaceAll(uuid.NewString(), "-", "") + strings.Repeat("0", 32)
	transaction := models.ChainTransaction{
		ID: uuid.New(), BlockchainID: fixture.asset.BlockchainID, TxHash: txHash,
		InclusionBlockID: &fixture.block.ID, InclusionPosition: &position,
		InclusionBlockHash: fixture.block.BlockHash, State: models.ChainTransactionStateConfirmed,
		Succeeded: &succeeded, EffectivePolicyID: fixture.policyID, EffectivePolicyVersion: 1,
		ConfirmationMode:          models.ConfirmationPolicyModeCount,
		RequiredConfirmationCount: &required, CurrentConfirmationCount: &current,
		RemainingConfirmationCount: &remaining, ProgressPercent: &progress,
		RequiredPosition: &position, ProcessedPosition: &position,
		ConfirmationCalculatedAt: now, ScannerStale: false, ScannerLag: &lag,
		ConfirmedAt: &confirmedAt, Metadata: datatypes.JSON([]byte(`{}`)),
		CreatedAt: now, UpdatedAt: now,
	}
	if err := fixture.db.Omit(clause.Associations).Create(&transaction).Error; err != nil {
		t.Fatalf("create ERC-20 observation transaction: %v", err)
	}
	eventKind := "evm_native_transfer"
	if chainAssetID == fixture.asset.TokenAssetID {
		eventKind = "evm_erc20_transfer"
	}
	event := models.ChainEvent{
		ID: uuid.New(), BlockchainID: fixture.asset.BlockchainID,
		ChainTransactionID: &transaction.ID, BlockID: &fixture.block.ID,
		BlockPosition: &position, BlockHash: fixture.block.BlockHash,
		EventKey: "erc20-observation:" + uuid.NewString(), TxID: txHash,
		EventKind: eventKind, Source: models.ChainEventSourceNode,
		Status: models.ChainEventStatusCanonical, Finality: models.ChainFinalityConfirmed,
		AllowlistRevision: 1, Metadata: datatypes.JSON([]byte(`{}`)),
		CreatedAt: now, UpdatedAt: now,
	}
	if err := fixture.db.Omit(clause.Associations).Create(&event).Error; err != nil {
		t.Fatalf("create ERC-20 observation event: %v", err)
	}
	exact := testutil.MustParseExactAmount(amount)
	rawAtomic, err := exact.AtomicUnits(decimals)
	if err != nil {
		t.Fatalf("ERC-20 observation atomic amount: %v", err)
	}
	effect := models.ChainEffect{
		ID: uuid.New(), BlockchainID: fixture.asset.BlockchainID, EventID: event.ID,
		EffectKey: "recipient:" + strings.ToLower(*fixture.wallet.Address), EffectIndex: 0,
		ChainAssetID: chainAssetID, WalletID: fixture.wallet.WalletID,
		Address: strings.ToLower(*fixture.wallet.Address), Amount: exact, RawAmount: rawAtomic.String(),
		Kind: kind, Metadata: datatypes.JSON([]byte(`{}`)), CreatedAt: now,
	}
	if err := fixture.db.Omit(clause.Associations).Create(&effect).Error; err != nil {
		t.Fatalf("create ERC-20 observation effect: %v", err)
	}
	return rawAtomic.String()
}

func erc20ObservationCount(t *testing.T, fixture erc20ObservationFixture) int64 {
	t.Helper()
	var count int64
	if err := fixture.db.Model(&models.EVMSweepERC20BalanceObservation{}).
		Where("evm_sweep_item_id = ?", fixture.item.ID).Count(&count).Error; err != nil {
		t.Fatalf("count ERC-20 observations: %v", err)
	}
	return count
}
