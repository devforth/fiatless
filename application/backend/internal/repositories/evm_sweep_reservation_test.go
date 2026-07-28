package repositories_test

import (
	"context"
	"errors"
	"math/big"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"fiatless/internal/evmoutbound"
	"fiatless/internal/evmsweep"
	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

type sweepLaneRow struct {
	Address   string    `gorm:"column:address"`
	OwnerKind string    `gorm:"column:owner_kind"`
	OwnerID   uuid.UUID `gorm:"column:owner_id"`
}

func TestEVMSweepReserveLatestNativePlanHoldsExactFeeAndReplaysWithoutRPC(t *testing.T) {
	fixture := newNativeObservationFixture(t, "2")
	account := createOutboundAccount(t, fixture.db, fixture.asset, fixture.asset.NativeAssetID)
	creditOutboundAccount(t, fixture.db, account, ledger.MustParseExactAmount("1"))
	observation := observeNativePlanningBalance(
		t, fixture, big.NewInt(1_500_000_000_000_000_000),
	)
	node := &fakeNativePlanningNode{
		chainID:     big.NewInt(8453),
		header:      &types.Header{Number: big.NewInt(observation.BlockPosition)},
		gasEstimate: 21_000, gasPrice: big.NewInt(2),
	}
	network := nativePlanningNetwork(t, fixture, "reservation-native-rpc", node)
	request := evmsweep.ReservePlanRequest{
		ItemID: fixture.item.ID, ObservationID: observation.ID,
		ReservationToken: uuid.New(), ReservedBy: " native-reservation-worker ",
	}

	reserved, replayed, err := fixture.store.ReserveLatestNativePlan(
		t.Context(), request, network,
	)
	if err != nil || replayed {
		t.Fatalf("reserve native plan = %+v replayed:%t err:%v", reserved, replayed, err)
	}
	if reserved.ID == uuid.Nil || reserved.EVMSweepItemID != fixture.item.ID ||
		reserved.ProjectAssetAccountID != account.ID || reserved.NativePlanID == nil ||
		reserved.ERC20PlanID != nil || reserved.PlanGeneration != 1 ||
		reserved.Amount.String() != "0.000000000000042" ||
		reserved.RawAmount != reserved.Amount.String() || reserved.ReservedBy != "native-reservation-worker" ||
		reserved.Status != evmsweep.EVMSweepFeeReservationStatusActive ||
		reserved.ReleaseReasonCode != nil || reserved.ReleasedBy != nil || reserved.TerminalAt != nil {
		t.Fatalf("native fee reservation = %+v", reserved)
	}
	assertSweepItemStatus(t, fixture.db, fixture.item.ID, models.EVMSweepItemStatusReserved)
	assertSweepLanes(t, fixture.db, fixture.asset.BlockchainID, fixture.item.ID,
		[]string{fixture.item.SourceAddress})

	calls := node.chainCalls + node.headerCalls + node.estimateCalls + node.gasPriceCalls + node.tipCalls
	node.chainErr = errors.New("RPC is unavailable after durable reservation")
	replayedReservation, replayed, err := fixture.store.ReserveLatestNativePlan(
		t.Context(), request, network,
	)
	if err != nil || !replayed || replayedReservation.ID != reserved.ID ||
		replayedReservation.Amount.Cmp(reserved.Amount) != 0 {
		t.Fatalf("replay native reservation = %+v replayed:%t err:%v",
			replayedReservation, replayed, err)
	}
	if got := node.chainCalls + node.headerCalls + node.estimateCalls + node.gasPriceCalls + node.tipCalls; got != calls {
		t.Fatalf("durable replay made RPC calls: before=%d after=%d", calls, got)
	}

	conflict := request
	conflict.ReservationToken = uuid.New()
	if _, replayed, err = fixture.store.ReserveLatestNativePlan(t.Context(), conflict, network); !errors.Is(err, evmsweep.ErrReservationConflict) || replayed {
		t.Fatalf("different native reservation token = replayed:%t err:%v", replayed, err)
	}
	conflict = request
	conflict.ObservationID = uuid.New()
	if _, replayed, err = fixture.store.ReserveLatestNativePlan(t.Context(), conflict, network); !errors.Is(err, evmsweep.ErrReservationConflict) || replayed {
		t.Fatalf("different native reservation observation = replayed:%t err:%v", replayed, err)
	}
	assertSweepReservationCount(t, fixture, 1)

	cancellation, replayed, err := fixture.store.CancelBeforeSign(
		t.Context(), fixture.item.SessionID, " cancellation-worker ",
	)
	if err != nil || replayed || cancellation.SessionID != fixture.item.SessionID ||
		cancellation.CancelledBy != "cancellation-worker" ||
		cancellation.CancelReasonCode != "cancelled_before_sign" || cancellation.CancelledAt.IsZero() {
		t.Fatalf("cancel native reservation = %+v replayed:%t err:%v", cancellation, replayed, err)
	}
	assertSweepItemStatus(t, fixture.db, fixture.item.ID, models.EVMSweepItemStatusCancelled)
	assertSweepLanes(t, fixture.db, fixture.asset.BlockchainID, fixture.item.ID, nil)
	var released evmsweep.EVMSweepFeeReservation
	if err := fixture.db.Raw(`
		SELECT * FROM evm_sweep_fee_reservations WHERE id = ?
	`, reserved.ID).Scan(&released).Error; err != nil {
		t.Fatal(err)
	}
	if released.Status != evmsweep.EVMSweepFeeReservationStatusReleased ||
		released.ReleaseReasonCode == nil || *released.ReleaseReasonCode != "session_cancelled" ||
		released.ReleasedBy == nil || *released.ReleasedBy != "cancellation-worker" ||
		released.TerminalAt == nil || released.TerminalAt.IsZero() {
		t.Fatalf("released native fee reservation = %+v", released)
	}
	replayedCancellation, replayed, err := fixture.store.CancelBeforeSign(
		t.Context(), fixture.item.SessionID, "cancellation-worker",
	)
	if err != nil || !replayed || replayedCancellation != cancellation {
		t.Fatalf("replay cancellation = %+v replayed:%t err:%v",
			replayedCancellation, replayed, err)
	}
	if _, replayed, err = fixture.store.CancelBeforeSign(
		t.Context(), fixture.item.SessionID, "different-worker",
	); !errors.Is(err, evmsweep.ErrCancellationConflict) || replayed {
		t.Fatalf("conflicting cancellation = replayed:%t err:%v", replayed, err)
	}
	assertSweepReservationContainment(t, fixture)
}

func TestEVMSweepReserveLatestERC20PlanOwnsExactSourceAndTopUpLanes(t *testing.T) {
	for _, testCase := range []struct {
		name              string
		confirmedNative   string
		nativeCeiling     *big.Int
		gasEstimates      []uint64
		wantAmount        string
		wantLaneAddresses func(erc20ObservationFixture) []string
	}{
		{
			name: "token transfer only", confirmedNative: "1",
			nativeCeiling: big.NewInt(1_000_000_000_000_000_000),
			gasEstimates:  []uint64{65_000}, wantAmount: "0.00000000000013",
			wantLaneAddresses: func(fixture erc20ObservationFixture) []string {
				return []string{fixture.item.SourceAddress}
			},
		},
		{
			name: "treasury gas top up", confirmedNative: "0.00000000000004",
			nativeCeiling: big.NewInt(40_000), gasEstimates: []uint64{65_000, 21_000},
			wantAmount: "0.000000000000172",
			wantLaneAddresses: func(fixture erc20ObservationFixture) []string {
				return []string{fixture.item.SourceAddress, sweepTreasuryAddress}
			},
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			fixture := newERC20ObservationFixture(t, "2", testCase.confirmedNative)
			account := createOutboundAccount(t, fixture.db, fixture.asset, fixture.asset.NativeAssetID)
			creditOutboundAccount(t, fixture.db, account, ledger.MustParseExactAmount("1"))
			observation := observeERC20PlanningBalances(
				t, fixture, big.NewInt(2_000_000), testCase.nativeCeiling,
			)
			node := &fakeERC20PlanningNode{
				chainID: big.NewInt(8453), headerPosition: observation.BlockPosition,
				gasEstimates: testCase.gasEstimates, gasPrice: big.NewInt(2),
			}
			request := evmsweep.ReservePlanRequest{
				ItemID: fixture.item.ID, ObservationID: observation.ID,
				ReservationToken: uuid.New(), ReservedBy: "erc20-reservation-worker",
			}
			network := erc20PlanningNetwork(
				t, fixture, "reservation-erc20-rpc", node, erc20PlanningPolicy(),
			)
			reserved, replayed, err := fixture.store.ReserveLatestERC20Plan(
				t.Context(), request, network,
			)
			if err != nil || replayed {
				t.Fatalf("reserve ERC-20 plan = %+v replayed:%t err:%v", reserved, replayed, err)
			}
			if reserved.ProjectAssetAccountID != account.ID || reserved.NativePlanID != nil ||
				reserved.ERC20PlanID == nil || reserved.PlanGeneration != 1 ||
				reserved.Amount.String() != testCase.wantAmount ||
				reserved.Status != evmsweep.EVMSweepFeeReservationStatusActive {
				t.Fatalf("ERC-20 fee reservation = %+v", reserved)
			}
			assertSweepLanes(t, fixture.db, fixture.asset.BlockchainID, fixture.item.ID,
				testCase.wantLaneAddresses(fixture))
			assertSweepReservationCount(t, nativeObservationFixture{
				db: fixture.db, asset: fixture.asset, item: fixture.item,
			}, 1)

			rpcCalls := node.chainCalls + node.headerCalls + node.estimateCalls +
				node.gasPriceCalls + node.tipCalls + len(node.codeProbes) + len(node.callProbes)
			node.chainErr = errors.New("RPC is unavailable after durable ERC-20 reservation")
			replayedReservation, replayed, err := fixture.store.ReserveLatestERC20Plan(
				t.Context(), request, network,
			)
			if err != nil || !replayed || replayedReservation.ID != reserved.ID ||
				replayedReservation.Amount.Cmp(reserved.Amount) != 0 {
				t.Fatalf("replay ERC-20 reservation = %+v replayed:%t err:%v",
					replayedReservation, replayed, err)
			}
			if got := node.chainCalls + node.headerCalls + node.estimateCalls +
				node.gasPriceCalls + node.tipCalls + len(node.codeProbes) + len(node.callProbes); got != rpcCalls {
				t.Fatalf("durable ERC-20 replay made RPC calls: before=%d after=%d", rpcCalls, got)
			}
		})
	}
}

func TestEVMSweepReserveLatestERC20PlanRejectsWithdrawalOwnedTopUpLane(t *testing.T) {
	fixture := newERC20ObservationFixture(t, "2", "0.00000000000004")
	account := createOutboundAccount(t, fixture.db, fixture.asset, fixture.asset.NativeAssetID)
	creditOutboundAccount(t, fixture.db, account, ledger.MustParseExactAmount("1"))
	observation := observeERC20PlanningBalances(
		t, fixture, big.NewInt(2_000_000), big.NewInt(40_000),
	)
	node := &fakeERC20PlanningNode{
		chainID: big.NewInt(8453), headerPosition: observation.BlockPosition,
		gasEstimates: []uint64{65_000, 21_000}, gasPrice: big.NewInt(2),
	}
	network := erc20PlanningNetwork(
		t, fixture, "reservation-withdrawal-top-up-lane-rpc",
		node, erc20PlanningPolicy(),
	)
	plan, legs, replayed, err := fixture.store.PlanERC20Legs(
		t.Context(), fixture.item.ID, observation.ID, network,
	)
	if err != nil || replayed || len(legs) != 2 ||
		legs[0].Kind != models.EVMSweepERC20PlanLegKindGasTopUp ||
		legs[0].FromAddress != sweepTreasuryAddress ||
		legs[0].ToAddress != plan.SourceAddress {
		t.Fatalf("plan withdrawal-contended ERC-20 top-up = %+v/%+v replayed:%t err:%v",
			plan, legs, replayed, err)
	}

	now := time.Now().UTC()
	withdrawalAmount := ledger.MustParseExactAmount("1")
	withdrawal := models.Withdrawal{
		ID: uuid.New(), ProjectID: outboundDefaultProjectID,
		BlockchainID:      fixture.asset.BlockchainID,
		ChainAssetID:      fixture.asset.TokenAssetID,
		AllowlistRevision: 1, Source: "treasury",
		Amount: withdrawalAmount, RawAmount: withdrawalAmount.String(),
		DestinationType:    models.WithdrawalDestinationAddress,
		DestinationAddress: "0x52908400098527886E0F7030069857D2E4169EE7",
		FeePolicy:          models.WithdrawalFeePolicyNormal,
		Status:             models.WithdrawalStatusQueued,
		MaxAttempts:        10, NextAttemptAt: &now,
		RequestedBy: "withdrawal-top-up-lane-test",
	}
	if err := fixture.db.Create(&withdrawal).Error; err != nil {
		t.Fatalf("create withdrawal top-up lane owner: %v", err)
	}
	outboundStore, err := evmoutbound.NewStore(fixture.db)
	if err != nil {
		t.Fatalf("create withdrawal lane store: %v", err)
	}
	execution, err := outboundStore.Claim(
		t.Context(), "withdrawal-top-up-lane-owner", time.Minute,
	)
	if err != nil || execution == nil ||
		execution.Lease.WithdrawalID != withdrawal.ID {
		t.Fatalf("claim withdrawal top-up lane = %+v err:%v", execution, err)
	}
	var lane sweepLaneRow
	if err := fixture.db.Raw(`
		SELECT address, owner_kind, owner_id
		  FROM active_evm_address_lanes
		 WHERE blockchain_id = ?
		   AND address = ?
		   AND owner_kind = 'withdrawal'
		   AND owner_id = ?
	`, fixture.asset.BlockchainID, sweepTreasuryAddress, withdrawal.ID).
		Scan(&lane).Error; err != nil {
		t.Fatalf("load withdrawal-owned top-up lane: %v", err)
	}
	if lane.Address != sweepTreasuryAddress ||
		lane.OwnerKind != "withdrawal" ||
		lane.OwnerID != withdrawal.ID {
		t.Fatalf("withdrawal-owned top-up lane = %+v", lane)
	}

	reserved, replayed, err := fixture.store.ReserveLatestERC20Plan(
		t.Context(),
		reserveRequest(fixture.item.ID, observation.ID),
		network,
	)
	if !errors.Is(err, evmsweep.ErrAddressLaneBusy) ||
		replayed || reserved.ID != uuid.Nil {
		t.Fatalf("reserve over withdrawal-owned top-up lane = %+v replayed:%t err:%v",
			reserved, replayed, err)
	}
	assertReservationRejected(t, nativeObservationFixture{
		db: fixture.db, asset: fixture.asset, item: fixture.item,
	})
}

func TestEVMSweepCancelBeforeSignAcceptsQueuedAndPlanningSessions(t *testing.T) {
	for _, testCase := range []struct {
		name  string
		claim bool
	}{
		{name: "queued"},
		{name: "planning", claim: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			db := testutil.NewPostgresDB(t)
			asset := seedOutboundAssetFixture(t, db)
			ensureSweepFixtureEnabled(t, db, asset)
			store, err := evmsweep.NewStore(db, sweepPolicySet(t, asset))
			if err != nil {
				t.Fatal(err)
			}
			session, err := store.QueueSession(t.Context(), evmsweep.QueueSessionRequest{
				ProjectID: outboundDefaultProjectID, BlockchainID: asset.BlockchainID,
				ChainAssetID: asset.NativeAssetID, RequestToken: uuid.New(),
				CreatedBy: "cancellation-state-test",
			})
			if err != nil {
				t.Fatalf("queue cancellation session: %v", err)
			}
			if testCase.claim {
				lease, err := store.ClaimPlanningForNetworks(
					t.Context(), "cancellation-state-planner", time.Minute,
					[]uuid.UUID{asset.BlockchainID},
				)
				if err != nil || lease == nil || lease.SessionID != session.ID {
					t.Fatalf("claim cancellation session = %+v err:%v", lease, err)
				}
			}

			cancellation, replayed, err := store.CancelBeforeSign(
				t.Context(), session.ID, "cancellation-state-worker",
			)
			if err != nil || replayed || cancellation.SessionID != session.ID ||
				cancellation.CancelledBy != "cancellation-state-worker" ||
				cancellation.CancelReasonCode != "cancelled_before_sign" ||
				cancellation.CancelledAt.IsZero() {
				t.Fatalf("cancel %s session = %+v replayed:%t err:%v",
					testCase.name, cancellation, replayed, err)
			}
			var persisted models.EVMSweepSession
			if err := db.First(&persisted, "id = ?", session.ID).Error; err != nil {
				t.Fatal(err)
			}
			if persisted.Status != models.EVMSweepSessionStatusCancelled ||
				persisted.LeaseOwner != nil || persisted.LeaseAcquiredAt != nil ||
				persisted.LeaseExpiresAt != nil || persisted.CancelledBy == nil ||
				*persisted.CancelledBy != cancellation.CancelledBy ||
				persisted.CancelReasonCode == nil ||
				*persisted.CancelReasonCode != cancellation.CancelReasonCode ||
				persisted.CancelledAt == nil || persisted.CancelledAt.IsZero() {
				t.Fatalf("cancelled %s session = %+v", testCase.name, persisted)
			}
			assertSweepReservationContainment(t, nativeObservationFixture{db: db})
		})
	}
}

func TestEVMSweepReservationAdmissionFailsClosedWithoutMutation(t *testing.T) {
	t.Run("insufficient shared project balance", func(t *testing.T) {
		fixture := newNativeObservationFixture(t, "2")
		createOutboundAccount(t, fixture.db, fixture.asset, fixture.asset.NativeAssetID)
		observation := observeNativePlanningBalance(t, fixture, big.NewInt(1_000_000_000_000_000_000))
		node := &fakeNativePlanningNode{
			chainID: big.NewInt(8453), header: &types.Header{Number: big.NewInt(observation.BlockPosition)},
			gasEstimate: 21_000, gasPrice: big.NewInt(2),
		}
		_, replayed, err := fixture.store.ReserveLatestNativePlan(
			t.Context(), reserveRequest(fixture.item.ID, observation.ID),
			nativePlanningNetwork(t, fixture, "insufficient-reservation-rpc", node),
		)
		if !errors.Is(err, evmoutbound.ErrInsufficientBalance) || replayed {
			t.Fatalf("insufficient reservation = replayed:%t err:%T %v", replayed, err, err)
		}
		assertReservationRejected(t, fixture)
	})

	t.Run("contract source", func(t *testing.T) {
		fixture := newNativeObservationFixture(t, "2")
		fundSweepNativeAccount(t, fixture)
		observation := observeNativePlanningBalance(t, fixture, big.NewInt(1_000_000_000_000_000_000))
		node := &fakeNativePlanningNode{
			chainID: big.NewInt(8453), header: &types.Header{Number: big.NewInt(observation.BlockPosition)},
			gasEstimate: 21_000, gasPrice: big.NewInt(2),
			accountCode: map[common.Address][]byte{
				common.HexToAddress(fixture.item.SourceAddress): {0x60, 0x00},
			},
		}
		_, replayed, err := fixture.store.ReserveLatestNativePlan(
			t.Context(), reserveRequest(fixture.item.ID, observation.ID),
			nativePlanningNetwork(t, fixture, "contract-reservation-rpc", node),
		)
		if !errors.Is(err, evmsweep.ErrUnsupportedSweepAccount) || replayed {
			t.Fatalf("contract reservation = replayed:%t err:%v", replayed, err)
		}
		assertReservationRejected(t, fixture)
	})

	t.Run("current policy disabled", func(t *testing.T) {
		fixture := newNativeObservationFixture(t, "2")
		fundSweepNativeAccount(t, fixture)
		observation := observeNativePlanningBalance(t, fixture, big.NewInt(1_000_000_000_000_000_000))
		disableSweepFixture(t, fixture.db, fixture.asset)
		node := &fakeNativePlanningNode{
			chainID: big.NewInt(8453), header: &types.Header{Number: big.NewInt(observation.BlockPosition)},
			gasEstimate: 21_000, gasPrice: big.NewInt(2),
		}
		_, replayed, err := fixture.store.ReserveLatestNativePlan(
			t.Context(), reserveRequest(fixture.item.ID, observation.ID),
			nativePlanningNetwork(t, fixture, "policy-reservation-rpc", node),
		)
		if !errors.Is(err, evmsweep.ErrPolicyDrift) || replayed {
			t.Fatalf("policy-disabled reservation = replayed:%t err:%T %v", replayed, err, err)
		}
		assertReservationRejected(t, fixture)
	})
}

func TestEVMSweepReservationRejectsOlderGenerationAndExpiredQuote(t *testing.T) {
	t.Run("older generation", func(t *testing.T) {
		fixture := newNativeObservationFixture(t, "1")
		fundSweepNativeAccount(t, fixture)
		firstObservation := observeNativePlanningBalance(
			t, fixture, big.NewInt(1_000_000_000_000_000_000),
		)
		first := planNativeGeneration(t, fixture, firstObservation, "reservation-generation-one-rpc")
		secondBlock := advanceNativeFreshnessReference(t, fixture, 1)
		secondObservation, replayed, err := fixture.store.ObserveNativeBalance(
			t.Context(), fixture.item.ID,
			nativeObservationNetwork(t, fixture, "reservation-generation-balance-rpc", &fakeNativeBalanceNode{
				chainID: big.NewInt(8453), balance: big.NewInt(1_000_000_000_000_000_000),
				wantHash: common.HexToHash(*secondBlock.BlockHash),
			}),
		)
		if err != nil || replayed {
			t.Fatalf("new generation observation = replayed:%t err:%v", replayed, err)
		}
		second := planNativeGeneration(t, fixture, secondObservation, "reservation-generation-two-rpc")
		if first.PlanGeneration != 1 || second.PlanGeneration != 2 {
			t.Fatalf("reservation plan generations = %d/%d", first.PlanGeneration, second.PlanGeneration)
		}
		unused := &fakeNativePlanningNode{chainErr: errors.New("stale generation must not call RPC")}
		_, replayed, err = fixture.store.ReserveLatestNativePlan(
			t.Context(), reserveRequest(fixture.item.ID, firstObservation.ID),
			nativePlanningNetwork(t, fixture, "reservation-stale-generation-rpc", unused),
		)
		if !errors.Is(err, evmsweep.ErrReservationStale) || replayed || unused.chainCalls != 0 {
			t.Fatalf("older generation reservation = replayed:%t calls:%d err:%T %v",
				replayed, unused.chainCalls, err, err)
		}
		assertReservationRejected(t, fixture)
	})

	t.Run("expired fee quote", func(t *testing.T) {
		policy := evmsweep.AssetPolicy{
			ChainID: 8453, AssetKey: "native", MinimumSweepAmount: "0.01", RetainAmount: "0",
			ObservationMaxAge:    evmsweep.MinimumObservationMaxAge,
			ReferenceMaxBlockGap: evmsweep.MinimumReferenceMaxBlockGap,
			ProviderQuoteMaxAge:  evmsweep.MinimumProviderQuoteMaxAge,
		}
		fixture := newNativeFreshnessFixture(t, "1", policy)
		fundSweepNativeAccount(t, fixture)
		observation := observeNativePlanningBalance(
			t, fixture, big.NewInt(1_000_000_000_000_000_000),
		)
		planNativeGeneration(t, fixture, observation, "reservation-expiring-plan-rpc")
		time.Sleep(evmsweep.MinimumProviderQuoteMaxAge + 100*time.Millisecond)
		unused := &fakeNativePlanningNode{chainErr: errors.New("expired quote must not call RPC")}
		_, replayed, err := fixture.store.ReserveLatestNativePlan(
			t.Context(), reserveRequest(fixture.item.ID, observation.ID),
			nativePlanningNetwork(t, fixture, "reservation-expired-quote-rpc", unused),
		)
		if !errors.Is(err, evmsweep.ErrReservationStale) || replayed || unused.chainCalls != 0 {
			t.Fatalf("expired reservation = replayed:%t calls:%d err:%T %v",
				replayed, unused.chainCalls, err, err)
		}
		assertReservationRejected(t, fixture)
	})
}

func TestEVMSweepReservationRechecksFreshnessAfterBlockingLocks(t *testing.T) {
	t.Run("native account lock", func(t *testing.T) {
		policy := evmsweep.AssetPolicy{
			ChainID: 8453, AssetKey: "native", MinimumSweepAmount: "0.01", RetainAmount: "0",
			ObservationMaxAge:    evmsweep.MinimumObservationMaxAge,
			ReferenceMaxBlockGap: evmsweep.MinimumReferenceMaxBlockGap,
			ProviderQuoteMaxAge:  evmsweep.MinimumProviderQuoteMaxAge,
		}
		fixture := newNativeFreshnessFixture(t, "1", policy)
		account := fundSweepNativeAccount(t, fixture)
		observation := observeNativePlanningBalance(
			t, fixture, big.NewInt(1_000_000_000_000_000_000),
		)
		plan := planNativeGeneration(t, fixture, observation, "reservation-lock-native-plan")
		if plan.FeeQuoteStartedAt == nil {
			t.Fatal("native blocking-lock plan has no fee quote")
		}
		network := nativePlanningNetwork(t, fixture, "reservation-lock-native-rpc",
			&fakeNativePlanningNode{
				chainID:     big.NewInt(8453),
				header:      &types.Header{Number: big.NewInt(observation.BlockPosition)},
				gasEstimate: 21_000, gasPrice: big.NewInt(2),
			},
		)
		request := reserveRequest(fixture.item.ID, observation.ID)

		holder := fixture.db.Begin()
		if holder.Error != nil {
			t.Fatal(holder.Error)
		}
		t.Cleanup(func() { _ = holder.Rollback().Error })
		var locked struct {
			ID uuid.UUID `gorm:"column:id"`
		}
		if err := holder.Raw(`
			SELECT id FROM project_asset_accounts WHERE id = ? FOR UPDATE
		`, account.ID).Scan(&locked).Error; err != nil || locked.ID != account.ID {
			t.Fatalf("hold native reservation account = %s err:%v", locked.ID, err)
		}

		done := make(chan nativeReservationResult, 1)
		go func() {
			reservation, replayed, err := fixture.store.ReserveLatestNativePlan(
				context.Background(), request, network,
			)
			done <- nativeReservationResult{
				reservation: reservation, replayed: replayed, err: err,
			}
		}()
		waitForSweepReservationLockWait(t, fixture.db, "FROM project_asset_accounts AS account")
		waitUntilSweepQuoteExpires(t, *plan.FeeQuoteStartedAt)
		if err := holder.Rollback().Error; err != nil {
			t.Fatalf("release native reservation account: %v", err)
		}

		result := awaitSweepReservationResult(t, done)
		if !errors.Is(result.err, evmsweep.ErrReservationStale) || result.replayed {
			t.Fatalf("native lock-expired reservation = %+v", result)
		}
		assertReservationRejected(t, fixture)
	})

	t.Run("ERC-20 address lane lock", func(t *testing.T) {
		policy := evmsweep.AssetPolicy{
			ChainID: 8453, AssetKey: "evm:erc20:" + erc20ObservationContract,
			MinimumSweepAmount: "1", RetainAmount: "0",
			ObservationMaxAge:    evmsweep.MinimumObservationMaxAge,
			ReferenceMaxBlockGap: evmsweep.MinimumReferenceMaxBlockGap,
			ProviderQuoteMaxAge:  evmsweep.MinimumProviderQuoteMaxAge,
		}
		fixture := newERC20FreshnessFixture(t, "2", "1", policy)
		account := createOutboundAccount(t, fixture.db, fixture.asset, fixture.asset.NativeAssetID)
		creditOutboundAccount(t, fixture.db, account, ledger.MustParseExactAmount("1"))
		observation := observeERC20PlanningBalances(
			t, fixture, big.NewInt(2_000_000), big.NewInt(1_000_000_000_000_000_000),
		)
		plan := planERC20Generation(t, fixture, observation, "reservation-lock-erc20-plan")
		if plan.FeeQuoteStartedAt == nil {
			t.Fatal("ERC-20 blocking-lock plan has no fee quote")
		}
		network := erc20PlanningNetwork(
			t, fixture, "reservation-lock-erc20-rpc",
			&fakeERC20PlanningNode{chainID: big.NewInt(8453)}, erc20PlanningPolicy(),
		)
		request := reserveRequest(fixture.item.ID, observation.ID)

		holder := fixture.db.Begin()
		if holder.Error != nil {
			t.Fatal(holder.Error)
		}
		t.Cleanup(func() { _ = holder.Rollback().Error })
		if err := holder.Exec(
			`SELECT acquire_evm_address_lane_lock(?, ?)`,
			fixture.asset.BlockchainID, fixture.item.SourceAddress,
		).Error; err != nil {
			t.Fatalf("hold ERC-20 reservation address lane: %v", err)
		}

		done := make(chan nativeReservationResult, 1)
		go func() {
			reservation, replayed, err := fixture.store.ReserveLatestERC20Plan(
				context.Background(), request, network,
			)
			done <- nativeReservationResult{
				reservation: reservation, replayed: replayed, err: err,
			}
		}()
		waitForSweepReservationLockWait(t, fixture.db, "acquire_evm_address_lane_lock")
		waitUntilSweepQuoteExpires(t, *plan.FeeQuoteStartedAt)
		if err := holder.Rollback().Error; err != nil {
			t.Fatalf("release ERC-20 reservation address lane: %v", err)
		}

		result := awaitSweepReservationResult(t, done)
		if !errors.Is(result.err, evmsweep.ErrReservationStale) || result.replayed {
			t.Fatalf("ERC-20 lock-expired reservation = %+v", result)
		}
		assertReservationRejected(t, nativeObservationFixture{
			db: fixture.db, asset: fixture.asset, item: fixture.item,
		})
	})
}

// TestEVMSweepReservedSourceLaneAdmitsOtherAssetsAndHoldsTheSigningMutex is the
// cross-asset half of the lane rules.
//
// It asserted that a reserved source lane BLOCKS another asset's planning, which
// was the defect migration 71 removes: the enrolment index carried no asset, so
// the loser of the race was written off terminally for the whole round. What
// must still hold is the SIGNING mutex — one account, one live hold — and that
// lives on active_evm_address_lanes, which releases when the hold does.
func TestEVMSweepReservedSourceLaneAdmitsOtherAssetsAndHoldsTheSigningMutex(t *testing.T) {
	fixture := newNativeObservationFixture(t, "2")
	fundSweepNativeAccount(t, fixture)
	observation := observeNativePlanningBalance(
		t, fixture, big.NewInt(1_000_000_000_000_000_000),
	)
	if _, replayed, err := fixture.store.ReserveLatestNativePlan(
		t.Context(), reserveRequest(fixture.item.ID, observation.ID),
		nativePlanningNetwork(t, fixture, "reservation-retained-lane-rpc", &fakeNativePlanningNode{
			chainID:     big.NewInt(8453),
			header:      &types.Header{Number: big.NewInt(observation.BlockPosition)},
			gasEstimate: 21_000, gasPrice: big.NewInt(2),
		}),
	); err != nil || replayed {
		t.Fatalf("reserve source lane = replayed:%t err:%v", replayed, err)
	}

	blocked, err := fixture.store.QueueSession(t.Context(), evmsweep.QueueSessionRequest{
		ProjectID: outboundDefaultProjectID, BlockchainID: fixture.asset.BlockchainID,
		ChainAssetID: fixture.asset.TokenAssetID, RequestToken: uuid.New(),
		CreatedBy: "reserved-lane-blocked-session",
	})
	if err != nil {
		t.Fatalf("queue blocked cross-asset session: %v", err)
	}
	blockedLease, err := fixture.store.ClaimPlanningForNetworks(
		t.Context(), "reserved-lane-blocked-planner", time.Minute,
		[]uuid.UUID{fixture.asset.BlockchainID},
	)
	if err != nil || blockedLease == nil || blockedLease.SessionID != blocked.ID {
		t.Fatalf("claim blocked cross-asset session = %+v err:%v", blockedLease, err)
	}
	blockedPage, err := fixture.store.AdvancePlanningPage(t.Context(), *blockedLease, 10)
	if err != nil || !blockedPage.Completed || blockedPage.Enrolled != 1 ||
		blockedPage.Skipped != 0 {
		t.Fatalf("plan beside reserved source = %+v err:%v", blockedPage, err)
	}
	var busy models.EVMSweepItem
	if err := fixture.db.Where(
		"session_id = ? AND deposit_wallet_id = ?", blocked.ID, fixture.item.DepositWalletID,
	).Take(&busy).Error; err != nil || busy.Status != models.EVMSweepItemStatusQueued ||
		busy.SkipReasonCode != nil {
		t.Fatalf("cross-asset item beside a reserved source = %+v err:%v", busy, err)
	}
	// The signing mutex is what still separates them, and it names the address
	// for exactly as long as the native hold is active.
	source := strings.ToLower(*fixture.wallet.Address)
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM active_evm_address_lanes
		 WHERE blockchain_id = ? AND address = ? AND owner_kind = 'sweep'
	`, fixture.asset.BlockchainID, source); got != 1 {
		t.Fatalf("sweep-owned address lanes = %d while a hold is active, want 1", got)
	}
	if _, _, err := fixture.store.CancelBeforeSign(
		t.Context(), blocked.ID, "reserved-lane-blocked-canceller",
	); err != nil {
		t.Fatalf("cancel blocked cross-asset session: %v", err)
	}
	if _, _, err := fixture.store.CancelBeforeSign(
		t.Context(), fixture.item.SessionID, "reserved-lane-owner-canceller",
	); err != nil {
		t.Fatalf("cancel reserved source owner: %v", err)
	}

	replacement, err := fixture.store.QueueSession(t.Context(), evmsweep.QueueSessionRequest{
		ProjectID: outboundDefaultProjectID, BlockchainID: fixture.asset.BlockchainID,
		ChainAssetID: fixture.asset.TokenAssetID, RequestToken: uuid.New(),
		CreatedBy: "reserved-lane-replacement-session",
	})
	if err != nil {
		t.Fatalf("queue cross-asset replacement: %v", err)
	}
	replacementLease, err := fixture.store.ClaimPlanningForNetworks(
		t.Context(), "reserved-lane-replacement-planner", time.Minute,
		[]uuid.UUID{fixture.asset.BlockchainID},
	)
	if err != nil || replacementLease == nil || replacementLease.SessionID != replacement.ID {
		t.Fatalf("claim cross-asset replacement = %+v err:%v", replacementLease, err)
	}
	replacementPage, err := fixture.store.AdvancePlanningPage(
		t.Context(), *replacementLease, 10,
	)
	if err != nil || !replacementPage.Completed ||
		replacementPage.Enrolled != 1 || replacementPage.Skipped != 0 {
		t.Fatalf("plan after reserved source cancellation = %+v err:%v", replacementPage, err)
	}
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM active_evm_address_lanes
		 WHERE blockchain_id = ? AND address = ?
	`, fixture.asset.BlockchainID, source); got != 0 {
		t.Fatalf("address lanes after cancellation = %d, want 0", got)
	}
}

func TestEVMSweepCancellationReplayRejectsCorruptTerminalState(t *testing.T) {
	fixture := newNativeObservationFixture(t, "2")
	fundSweepNativeAccount(t, fixture)
	observation := observeNativePlanningBalance(
		t, fixture, big.NewInt(1_000_000_000_000_000_000),
	)
	_, replayed, err := fixture.store.ReserveLatestNativePlan(
		t.Context(), reserveRequest(fixture.item.ID, observation.ID),
		nativePlanningNetwork(t, fixture, "reservation-cancel-corruption-rpc", &fakeNativePlanningNode{
			chainID:     big.NewInt(8453),
			header:      &types.Header{Number: big.NewInt(observation.BlockPosition)},
			gasEstimate: 21_000, gasPrice: big.NewInt(2),
		}),
	)
	if err != nil || replayed {
		t.Fatalf("reserve before cancellation corruption = replayed:%t err:%v", replayed, err)
	}
	const actor = "cancellation-corruption-worker"
	if _, replayed, err = fixture.store.CancelBeforeSign(
		t.Context(), fixture.item.SessionID, actor,
	); err != nil || replayed {
		t.Fatalf("cancel before corruption = replayed:%t err:%v", replayed, err)
	}

	if err := fixture.db.Exec(`ALTER TABLE evm_sweep_items DISABLE TRIGGER USER`).Error; err != nil {
		t.Fatalf("disable item terminal guards: %v", err)
	}
	t.Cleanup(func() {
		_ = fixture.db.Exec(`ALTER TABLE evm_sweep_items ENABLE TRIGGER USER`).Error
	})
	result := fixture.db.Exec(`
		UPDATE evm_sweep_items
		   SET status = 'queued', updated_at = clock_timestamp()
		 WHERE id = ? AND status = 'cancelled'
	`, fixture.item.ID)
	if result.Error != nil || result.RowsAffected != 1 {
		t.Fatalf("create corrupt cancellation evidence: rows=%d err:%v",
			result.RowsAffected, result.Error)
	}
	if err := fixture.db.Exec(`ALTER TABLE evm_sweep_items ENABLE TRIGGER USER`).Error; err != nil {
		t.Fatalf("restore item terminal guards: %v", err)
	}

	if _, replayed, err = fixture.store.CancelBeforeSign(
		t.Context(), fixture.item.SessionID, actor,
	); !errors.Is(err, evmsweep.ErrCancellationConflict) || replayed {
		t.Fatalf("corrupt cancellation replay = replayed:%t err:%v", replayed, err)
	}
}

func TestEVMSweepReservationReplayLocksSessionRelationBeforeItem(t *testing.T) {
	fixture := newNativeObservationFixture(t, "2")
	fundSweepNativeAccount(t, fixture)
	observation := observeNativePlanningBalance(
		t, fixture, big.NewInt(1_000_000_000_000_000_000),
	)
	node := &fakeNativePlanningNode{
		chainID:     big.NewInt(8453),
		header:      &types.Header{Number: big.NewInt(observation.BlockPosition)},
		gasEstimate: 21_000, gasPrice: big.NewInt(2),
	}
	network := nativePlanningNetwork(t, fixture, "reservation-relation-order-rpc", node)
	request := reserveRequest(fixture.item.ID, observation.ID)
	reserved, replayed, err := fixture.store.ReserveLatestNativePlan(
		t.Context(), request, network,
	)
	if err != nil || replayed || reserved.ID == uuid.Nil {
		t.Fatalf("reserve before relation-order replay = %+v replayed:%t err:%v",
			reserved, replayed, err)
	}

	holder := fixture.db.Begin()
	if holder.Error != nil {
		t.Fatal(holder.Error)
	}
	t.Cleanup(func() { _ = holder.Rollback().Error })
	if err := holder.Exec(`SET LOCAL lock_timeout = '500ms'`).Error; err != nil {
		t.Fatal(err)
	}
	if err := holder.Exec(`LOCK TABLE evm_sweep_sessions IN ACCESS EXCLUSIVE MODE`).Error; err != nil {
		t.Fatalf("hold sweep session relation: %v", err)
	}

	done := make(chan nativeReservationResult, 1)
	go func() {
		reservation, replayed, err := fixture.store.ReserveLatestNativePlan(
			context.Background(), request, network,
		)
		done <- nativeReservationResult{
			reservation: reservation, replayed: replayed, err: err,
		}
	}()
	waitForSweepReservationLockWait(t, fixture.db, "LOCK TABLE evm_sweep_sessions IN ROW SHARE MODE")
	if err := holder.Exec(`LOCK TABLE evm_sweep_items IN ACCESS EXCLUSIVE MODE`).Error; err != nil {
		t.Fatalf("replay locked item relation before session relation: %v", err)
	}
	if err := holder.Rollback().Error; err != nil {
		t.Fatalf("release reservation relation locks: %v", err)
	}

	result := awaitSweepReservationResult(t, done)
	if result.err != nil || !result.replayed || result.reservation.ID != reserved.ID {
		t.Fatalf("relation-order replay = %+v", result)
	}
}

func TestEVMSweepReservationAndCancellationRacesRemainSingleOwner(t *testing.T) {
	t.Run("same token replay", func(t *testing.T) {
		fixture := newNativeObservationFixture(t, "2")
		fundSweepNativeAccount(t, fixture)
		observation := observeNativePlanningBalance(t, fixture, big.NewInt(1_000_000_000_000_000_000))
		request := reserveRequest(fixture.item.ID, observation.ID)
		results := runConcurrentNativeReservations(t, fixture, observation, []evmsweep.ReservePlanRequest{
			request, request,
		})
		var fresh, replay int
		for _, result := range results {
			if result.err != nil {
				t.Fatalf("same-token concurrent reservation: %v", result.err)
			}
			if result.replayed {
				replay++
			} else {
				fresh++
			}
		}
		if fresh != 1 || replay != 1 || results[0].reservation.ID != results[1].reservation.ID {
			t.Fatalf("same-token results = fresh:%d replay:%d %#v", fresh, replay, results)
		}
		assertSweepReservationCount(t, fixture, 1)
	})

	t.Run("different token conflict", func(t *testing.T) {
		fixture := newNativeObservationFixture(t, "2")
		fundSweepNativeAccount(t, fixture)
		observation := observeNativePlanningBalance(t, fixture, big.NewInt(1_000_000_000_000_000_000))
		results := runConcurrentNativeReservations(t, fixture, observation, []evmsweep.ReservePlanRequest{
			reserveRequest(fixture.item.ID, observation.ID),
			reserveRequest(fixture.item.ID, observation.ID),
		})
		var succeeded, conflicted int
		for _, result := range results {
			switch {
			case result.err == nil && !result.replayed:
				succeeded++
			case errors.Is(result.err, evmsweep.ErrReservationConflict) && !result.replayed:
				conflicted++
			default:
				t.Fatalf(
					"different-token concurrent result: err=%T %v replayed=%v reservation=%+v",
					result.err, result.err, result.replayed, result.reservation,
				)
			}
		}
		if succeeded != 1 || conflicted != 1 {
			t.Fatalf("different-token results = success:%d conflict:%d", succeeded, conflicted)
		}
		assertSweepReservationCount(t, fixture, 1)
	})

	t.Run("reserve versus cancel", func(t *testing.T) {
		fixture := newNativeObservationFixture(t, "2")
		fundSweepNativeAccount(t, fixture)
		observation := observeNativePlanningBalance(t, fixture, big.NewInt(1_000_000_000_000_000_000))
		node := &fakeNativePlanningNode{
			chainID: big.NewInt(8453), header: &types.Header{Number: big.NewInt(observation.BlockPosition)},
			gasEstimate: 21_000, gasPrice: big.NewInt(2),
		}
		start := make(chan struct{})
		reserveErr := make(chan error, 1)
		cancelErr := make(chan error, 1)
		go func() {
			<-start
			_, _, err := fixture.store.ReserveLatestNativePlan(
				context.Background(), reserveRequest(fixture.item.ID, observation.ID),
				nativePlanningNetwork(t, fixture, "reservation-cancel-race-rpc", node),
			)
			reserveErr <- err
		}()
		go func() {
			<-start
			_, _, err := fixture.store.CancelBeforeSign(
				context.Background(), fixture.item.SessionID, "race-canceller",
			)
			cancelErr <- err
		}()
		close(start)
		if err := <-cancelErr; err != nil {
			t.Fatalf("race cancellation: %v", err)
		}
		if err := <-reserveErr; err != nil &&
			!errors.Is(err, evmsweep.ErrNoReservablePlan) {
			t.Fatalf("race reservation: %T %v", err, err)
		}
		var session models.EVMSweepSession
		if err := fixture.db.First(&session, "id = ?", fixture.item.SessionID).Error; err != nil {
			t.Fatal(err)
		}
		if session.Status != models.EVMSweepSessionStatusCancelled {
			t.Fatalf("reserve/cancel race session = %+v", session)
		}
		var active int64
		if err := fixture.db.Raw(`
			SELECT count(*) FROM evm_sweep_fee_reservations
			 WHERE evm_sweep_item_id = ? AND status = 'active'
		`, fixture.item.ID).Scan(&active).Error; err != nil || active != 0 {
			t.Fatalf("reserve/cancel active holds = %d err:%v", active, err)
		}
		assertSweepLanes(t, fixture.db, fixture.asset.BlockchainID, fixture.item.ID, nil)
	})
}

type nativeReservationResult struct {
	reservation evmsweep.EVMSweepFeeReservation
	replayed    bool
	err         error
}

func waitForSweepReservationLockWait(t *testing.T, db *gorm.DB, queryFragment string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var waiting bool
		if err := db.Raw(`
			SELECT EXISTS (
				SELECT 1
				  FROM pg_stat_activity
				 WHERE datname = current_database()
				   AND pid <> pg_backend_pid()
				   AND state = 'active'
				   AND wait_event_type = 'Lock'
				   AND query LIKE ?
			)
		`, "%"+queryFragment+"%").Scan(&waiting).Error; err != nil {
			t.Fatalf("inspect sweep reservation lock waiter: %v", err)
		}
		if waiting {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("sweep reservation query containing %q did not wait on a lock", queryFragment)
}

func waitUntilSweepQuoteExpires(t *testing.T, quoteStartedAt time.Time) {
	t.Helper()
	delay := time.Until(
		quoteStartedAt.Add(evmsweep.MinimumProviderQuoteMaxAge + 200*time.Millisecond),
	)
	if delay > 0 {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		<-timer.C
	}
}

func awaitSweepReservationResult(
	t *testing.T,
	done <-chan nativeReservationResult,
) nativeReservationResult {
	t.Helper()
	select {
	case result := <-done:
		return result
	case <-time.After(5 * time.Second):
		t.Fatal("sweep reservation did not finish after lock release")
		return nativeReservationResult{}
	}
}

func runConcurrentNativeReservations(
	t *testing.T,
	fixture nativeObservationFixture,
	observation models.EVMSweepBalanceObservation,
	requests []evmsweep.ReservePlanRequest,
) []nativeReservationResult {
	t.Helper()
	start := make(chan struct{})
	results := make(chan nativeReservationResult, len(requests))
	var workers sync.WaitGroup
	for _, request := range requests {
		workers.Add(1)
		go func(request evmsweep.ReservePlanRequest) {
			defer workers.Done()
			<-start
			node := &fakeNativePlanningNode{
				chainID:     big.NewInt(8453),
				header:      &types.Header{Number: big.NewInt(observation.BlockPosition)},
				gasEstimate: 21_000, gasPrice: big.NewInt(2),
			}
			network, err := evmsweep.NewNativePlanningNetwork(
				fixture.asset.BlockchainID, 8453, "reservation-race-rpc",
				node, evmoutbound.NetworkPolicy{
					GasHeadroomBPS: 10_000, BaseFeeHeadroomBPS: 10_000,
					SlowFeeMultiplierBPS: 10_000, NormalFeeMultiplierBPS: 10_000,
					FastFeeMultiplierBPS: 10_000, MaximumGasLimit: 100_000,
					MaximumFeePerGasAtomic: big.NewInt(1_000),
					MaximumTotalFeeAtomic:  big.NewInt(100_000_000),
				}, models.WithdrawalFeePolicyNormal,
			)
			if err != nil {
				results <- nativeReservationResult{err: err}
				return
			}
			reservation, replayed, err := fixture.store.ReserveLatestNativePlan(
				context.Background(), request, network,
			)
			results <- nativeReservationResult{
				reservation: reservation, replayed: replayed, err: err,
			}
		}(request)
	}
	close(start)
	workers.Wait()
	close(results)
	got := make([]nativeReservationResult, 0, len(requests))
	for result := range results {
		got = append(got, result)
	}
	return got
}

func reserveRequest(itemID, observationID uuid.UUID) evmsweep.ReservePlanRequest {
	return evmsweep.ReservePlanRequest{
		ItemID: itemID, ObservationID: observationID,
		ReservationToken: uuid.New(), ReservedBy: "reservation-test-worker",
	}
}

func fundSweepNativeAccount(t *testing.T, fixture nativeObservationFixture) models.ProjectAssetAccount {
	t.Helper()
	account := createOutboundAccount(t, fixture.db, fixture.asset, fixture.asset.NativeAssetID)
	creditOutboundAccount(t, fixture.db, account, ledger.MustParseExactAmount("1"))
	return account
}

func assertSweepReservationCount(t *testing.T, fixture nativeObservationFixture, want int64) {
	t.Helper()
	var count int64
	if err := fixture.db.Raw(`
		SELECT count(*) FROM evm_sweep_fee_reservations WHERE evm_sweep_item_id = ?
	`, fixture.item.ID).Scan(&count).Error; err != nil || count != want {
		t.Fatalf("EVM sweep reservation count = %d, want %d, err:%v", count, want, err)
	}
}

func assertSweepItemStatus(
	t *testing.T,
	db *gorm.DB,
	itemID uuid.UUID,
	want models.EVMSweepItemStatus,
) {
	t.Helper()
	var item models.EVMSweepItem
	if err := db.First(&item, "id = ?", itemID).Error; err != nil {
		t.Fatal(err)
	}
	if item.Status != want {
		t.Fatalf("EVM sweep item status = %s, want %s", item.Status, want)
	}
}

func assertSweepLanes(
	t *testing.T,
	db *gorm.DB,
	blockchainID, itemID uuid.UUID,
	wantAddresses []string,
) {
	t.Helper()
	var lanes []sweepLaneRow
	if err := db.Raw(`
		SELECT address, owner_kind, owner_id
		  FROM active_evm_address_lanes
		 WHERE blockchain_id = ? AND owner_kind = 'sweep' AND owner_id = ?
		 ORDER BY address
	`, blockchainID, itemID).Scan(&lanes).Error; err != nil {
		t.Fatal(err)
	}
	want := append([]string(nil), wantAddresses...)
	sort.Strings(want)
	if len(lanes) != len(want) {
		t.Fatalf("EVM sweep lanes = %+v, want %v", lanes, want)
	}
	for index := range want {
		if lanes[index].Address != want[index] || lanes[index].OwnerKind != "sweep" ||
			lanes[index].OwnerID != itemID {
			t.Fatalf("EVM sweep lane %d = %+v, want %s/sweep/%s",
				index, lanes[index], want[index], itemID)
		}
	}
}

func assertReservationRejected(t *testing.T, fixture nativeObservationFixture) {
	t.Helper()
	assertSweepReservationCount(t, fixture, 0)
	assertSweepItemStatus(t, fixture.db, fixture.item.ID, models.EVMSweepItemStatusQueued)
	assertSweepLanes(t, fixture.db, fixture.asset.BlockchainID, fixture.item.ID, nil)
}

func assertSweepReservationContainment(t *testing.T, fixture nativeObservationFixture) {
	t.Helper()
	for _, relation := range []string{
		"evm_nonce_allocations", "signed_transaction_intents", "outbound_broadcast_attempts",
	} {
		var count int64
		if err := fixture.db.Raw("SELECT count(*) FROM " + relation).Scan(&count).Error; err != nil || count != 0 {
			t.Fatalf("reservation containment %s count = %d err:%v", relation, count, err)
		}
	}
	var debits int64
	if err := fixture.db.Raw(`
		SELECT count(*) FROM project_asset_postings WHERE direction = 'debit'
	`).Scan(&debits).Error; err != nil || debits != 0 {
		t.Fatalf("reservation containment debit postings = %d err:%v", debits, err)
	}
}
