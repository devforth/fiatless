package evmsweep

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"

	"fiatless/internal/models"

	"github.com/google/uuid"
)

func TestVerifySweepBroadcastEvidenceAssetsAndFees(t *testing.T) {
	tests := []struct {
		name  string
		input func(*testing.T, SourceSignerIdentity) PersistedTransferInput
	}{
		{
			name: "native legacy",
			input: func(_ *testing.T, identity SourceSignerIdentity) PersistedTransferInput {
				return boundaryNativeInput(identity, models.EVMSweepFeeModeLegacy)
			},
		},
		{
			name: "native EIP-1559",
			input: func(_ *testing.T, identity SourceSignerIdentity) PersistedTransferInput {
				return boundaryNativeInput(identity, models.EVMSweepFeeModeEIP1559)
			},
		},
		{
			name: "ERC-20 legacy",
			input: func(t *testing.T, identity SourceSignerIdentity) PersistedTransferInput {
				return boundaryERC20Input(t, identity, models.EVMSweepFeeModeLegacy)
			},
		},
		{
			name: "ERC-20 EIP-1559",
			input: func(t *testing.T, identity SourceSignerIdentity) PersistedTransferInput {
				return boundaryERC20Input(t, identity, models.EVMSweepFeeModeEIP1559)
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			state, prepared := broadcastEvidenceFixture(t, test.input)
			if err := verifySweepBroadcastEvidence(state); err != nil {
				t.Fatalf("verifySweepBroadcastEvidence() error = %v", err)
			}
			if err := state.matchesPrepared(prepared); err != nil {
				t.Fatalf("matchesPrepared() error = %v", err)
			}
			wire := prepared.SignedTransactionBytes()
			wire[0] ^= 0xff
			if bytes.Equal(wire, prepared.SignedTransactionBytes()) ||
				bytes.Equal(wire, state.Intent.WireBytes) {
				t.Fatal("prepared transaction bytes were not defensive")
			}
		})
	}
}

func TestVerifySweepBroadcastEvidenceRejectsTamperingAndOversize(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*sweepBroadcastState)
	}{
		{
			name: "wire",
			mutate: func(state *sweepBroadcastState) {
				state.Intent.WireBytes[0] ^= 0xff
			},
		},
		{
			name: "one MiB plus one",
			mutate: func(state *sweepBroadcastState) {
				state.Intent.WireBytes = make([]byte, (1<<20)+1)
			},
		},
		{
			name: "digest",
			mutate: func(state *sweepBroadcastState) {
				state.Intent.Digest[0] ^= 0xff
			},
		},
		{
			name: "hash",
			mutate: func(state *sweepBroadcastState) {
				state.Intent.TxHash = "0x" + strings.Repeat("0", 64)
			},
		},
		{
			name: "nonce",
			mutate: func(state *sweepBroadcastState) {
				state.Allocation.Nonce = "20"
			},
		},
		{
			name: "protocol amount",
			mutate: func(state *sweepBroadcastState) {
				state.Intent.ProtocolIdentity.AmountAtomic = "12346"
			},
		},
		{
			name: "source",
			mutate: func(state *sweepBroadcastState) {
				state.Custody.SourceAddress =
					"0x1111111111111111111111111111111111111111"
			},
		},
		{
			name: "destination",
			mutate: func(state *sweepBroadcastState) {
				state.Evidence.nativePlan.DestinationAddress =
					"0x1111111111111111111111111111111111111111"
			},
		},
		{
			name: "gas",
			mutate: func(state *sweepBroadcastState) {
				state.Evidence.nativePlan.GasLimit++
			},
		},
		{
			name: "fee",
			mutate: func(state *sweepBroadcastState) {
				state.Evidence.nativePlan.LegacyGasPriceAtomic =
					boundaryAtomic("3")
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			state, _ := broadcastEvidenceFixture(
				t,
				func(_ *testing.T, identity SourceSignerIdentity) PersistedTransferInput {
					return boundaryNativeInput(
						identity,
						models.EVMSweepFeeModeLegacy,
					)
				},
			)
			state.Intent.WireBytes = bytes.Clone(state.Intent.WireBytes)
			state.Intent.Digest = bytes.Clone(state.Intent.Digest)
			plan := *state.Evidence.nativePlan
			state.Evidence.nativePlan = &plan
			test.mutate(&state)
			if err := verifySweepBroadcastEvidence(state); !errors.Is(err, ErrInitialBroadcastConflict) {
				t.Fatalf("verifySweepBroadcastEvidence() error = %v", err)
			}
		})
	}
}

func TestSweepBroadcastValidationUsesExactSQLContract(t *testing.T) {
	if sweepBroadcastAcceptedContext !=
		`{"exact_persisted_bytes":true,"network_send_attempted":true,"phase":"accepted"}` ||
		sweepBroadcastRejectedContext !=
			`{"exact_persisted_bytes":true,"network_send_attempted":false,"phase":"rejected"}` ||
		sweepBroadcastAmbiguousContext !=
			`{"exact_persisted_bytes":true,"phase":"ambiguous","send_outcome":"unknown"}` {
		t.Fatal("Go terminal safe contexts drifted from migration 27")
	}

	for _, valid := range []string{
		"a", "initial_send_failed", "provider_hash_mismatch",
		strings.Repeat("a", 100),
	} {
		if !validSweepBroadcastCode(valid) {
			t.Fatalf("valid safe code %q was rejected", valid)
		}
	}
	for _, invalid := range []string{
		"", "_leading", "Upper", "dash-not-allowed", "space not allowed",
		strings.Repeat("a", 101),
	} {
		if validSweepBroadcastCode(invalid) {
			t.Fatalf("invalid safe code %q was accepted", invalid)
		}
	}

	for _, test := range []struct {
		lease, callback time.Duration
		valid           bool
	}{
		{time.Minute, 30 * time.Second, true},
		{time.Minute, 55 * time.Second, false},
		{5 * time.Second, time.Microsecond, false},
		{maxExecutionLeaseDuration, time.Minute, true},
		{maxExecutionLeaseDuration + time.Microsecond, time.Second, false},
		{time.Minute, 0, false},
	} {
		if got := validInitialBroadcastBudget(test.lease, test.callback); got != test.valid {
			t.Fatalf(
				"validInitialBroadcastBudget(%s,%s) = %t, want %t",
				test.lease,
				test.callback,
				got,
				test.valid,
			)
		}
	}

	_, prepared := broadcastEvidenceFixture(
		t,
		func(_ *testing.T, identity SourceSignerIdentity) PersistedTransferInput {
			return boundaryNativeInput(identity, models.EVMSweepFeeModeLegacy)
		},
	)
	prepared.signedTransactionBytes = make([]byte, 1<<20)
	if !validInitialBroadcastAttempt(prepared) {
		t.Fatal("exact 1 MiB initial wire boundary was rejected")
	}
	prepared.signedTransactionBytes = append(
		prepared.signedTransactionBytes,
		0,
	)
	if validInitialBroadcastAttempt(prepared) {
		t.Fatal("1 MiB plus one initial wire boundary was accepted")
	}
}

func TestVerifySweepBroadcastTerminalReplay(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Microsecond)
	tests := []struct {
		status string
		mutate func(*sweepBroadcastState)
	}{
		{
			status: "accepted",
			mutate: func(state *sweepBroadcastState) {
				state.Attempt.Status = "accepted"
				state.Attempt.PreparedContext = false
				state.Attempt.AcceptedContext = true
				state.Attempt.ProviderReference = &state.Intent.TxHash
				state.Attempt.CompletedAt = &now
				state.Execution.Status = "broadcast"
				state.Execution.LeaseOwner = nil
				state.Execution.LeaseAcquiredAt = nil
				state.Execution.LeaseExpiresAt = nil
				state.Allocation.Status = "broadcast"
				state.Allocation.BroadcastAt = &now
			},
		},
		{
			status: "rejected",
			mutate: func(state *sweepBroadcastState) {
				terminalizeBroadcastReconciliationFixture(
					state,
					"rejected",
					sweepBroadcastAuthorizationRejectedCode,
					now,
				)
				state.Attempt.RejectedContext = true
			},
		},
		{
			status: "ambiguous",
			mutate: func(state *sweepBroadcastState) {
				terminalizeBroadcastReconciliationFixture(
					state,
					"ambiguous",
					sweepBroadcastSendFailedCode,
					now,
				)
				state.Attempt.AmbiguousContext = true
			},
		},
	}
	for _, test := range tests {
		t.Run(test.status, func(t *testing.T) {
			state, _ := broadcastEvidenceFixture(
				t,
				func(_ *testing.T, identity SourceSignerIdentity) PersistedTransferInput {
					return boundaryNativeInput(
						identity,
						models.EVMSweepFeeModeEIP1559,
					)
				},
			)
			test.mutate(&state)
			if err := verifySweepBroadcastTerminalReplay(state); err != nil {
				t.Fatalf("verifySweepBroadcastTerminalReplay() error = %v", err)
			}
			state.Attempt.AcceptedContext = false
			state.Attempt.RejectedContext = false
			state.Attempt.AmbiguousContext = false
			if err := verifySweepBroadcastTerminalReplay(state); !errors.Is(err, ErrInitialBroadcastConflict) {
				t.Fatalf("invalid terminal context error = %v", err)
			}
		})
	}
}

func TestExpiredInitialReadinessUsesSuppliedDatabaseTime(t *testing.T) {
	state, _ := broadcastEvidenceFixture(
		t,
		func(_ *testing.T, identity SourceSignerIdentity) PersistedTransferInput {
			return boundaryNativeInput(identity, models.EVMSweepFeeModeLegacy)
		},
	)
	expires := state.Execution.LeaseExpiresAt.UTC()
	if state.expiredInitialReady(expires.Add(-time.Microsecond)) {
		t.Fatal("live locked lease was classified expired")
	}
	if !state.expiredInitialReady(expires) ||
		!state.expiredInitialReady(expires.Add(time.Microsecond)) {
		t.Fatal("database-time expired lease was not recoverable")
	}
}

func terminalizeBroadcastReconciliationFixture(
	state *sweepBroadcastState,
	status string,
	safeCode string,
	now time.Time,
) {
	state.Attempt.Status = status
	state.Attempt.PreparedContext = false
	state.Attempt.SafeErrorCode = &safeCode
	state.Attempt.CompletedAt = &now
	state.Execution.Status = "reconciliation_required"
	state.Execution.LeaseOwner = nil
	state.Execution.LeaseAcquiredAt = nil
	state.Execution.LeaseExpiresAt = nil
	state.Allocation.Status = "reconciliation_required"
	state.Reconciliation = &sweepBroadcastReconciliationRow{
		ID:           deterministicInitialBroadcastCaseID(state.Intent.ID),
		ProjectID:    state.Session.ProjectID,
		BlockchainID: state.Session.BlockchainID,
		ExecutionID:  state.Execution.ExecutionID,
		IntentID:     state.Intent.ID,
		AttemptID:    state.Attempt.ID,
		Generation:   1,
		ReasonCode:   "fixture",
		Status:       "pending",
		MaxAttempts:  20,
		CreatedBy:    state.Attempt.WorkerID,
		CreatedAt:    now,
		UpdatedAt:    now,
	}
}

func broadcastEvidenceFixture(
	t *testing.T,
	inputFactory func(*testing.T, SourceSignerIdentity) PersistedTransferInput,
) (sweepBroadcastState, PreparedSweepAttempt) {
	t.Helper()
	signer := boundaryTestWallet(t, strings.Repeat("7", 64))
	identity := boundaryTestIdentity(signer)
	input := inputFactory(t, identity)
	signed, err := SignPersistedTransfer(
		identity,
		input,
		19,
		boundaryTestResolved(t, signer),
	)
	if err != nil {
		t.Fatalf("SignPersistedTransfer() error = %v", err)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	leaseAcquired := now.Add(-time.Minute)
	leaseExpires := now.Add(time.Minute)
	owner := "broadcast-fixture-worker"
	accountID := uuid.New()
	executionID := uuid.New()
	nonceStateID := uuid.New()
	allocationID := uuid.New()
	intentID := uuid.New()
	attemptID := uuid.New()
	attemptToken := uuid.New()

	var (
		chainAssetID  uuid.UUID
		nativeAssetID uuid.UUID
		treasury      string
		kind          string
		nativePlanID  *uuid.UUID
		erc20PlanID   *uuid.UUID
		erc20LegID    *uuid.UUID
		tokenContract *string
		evidence      executionPlanEvidence
	)
	if input.Native != nil {
		plan := input.Native.Plan
		plan.PlanGeneration = 1
		input.Native.Plan = plan
		chainAssetID, nativeAssetID = plan.ChainAssetID, plan.ChainAssetID
		treasury, kind = plan.DestinationAddress, "native_transfer"
		nativePlanID = &plan.ID
		evidence.nativePlan = &plan
		evidence.feeReservation.Amount = plan.MaximumFeeAtomic
	} else {
		plan := input.ERC20.Plan
		plan.PlanGeneration = 1
		input.ERC20.Plan = plan
		leg := input.ERC20.Legs[0]
		chainAssetID, nativeAssetID = plan.TokenChainAssetID, plan.NativeChainAssetID
		treasury, kind = plan.TreasuryAddress, "token_transfer"
		erc20PlanID, erc20LegID = &plan.ID, &leg.ID
		contract := plan.TokenContractAddress
		tokenContract = &contract
		evidence.erc20Plan, evidence.erc20Leg = &plan, &leg
		evidence.feeReservation.Amount = plan.AggregateMaximumFeeAtomic
	}
	reservationID := uuid.New()
	evidence.feeReservation.ID = reservationID
	evidence.feeReservation.EVMSweepItemID = identity.EVMSweepItemID
	evidence.feeReservation.ProjectID = identity.ProjectID
	evidence.feeReservation.BlockchainID = identity.BlockchainID
	evidence.feeReservation.NativeChainAssetID = nativeAssetID
	evidence.feeReservation.ProjectAssetAccountID = accountID
	evidence.feeReservation.NativePlanID = nativePlanID
	evidence.feeReservation.ERC20PlanID = erc20PlanID
	evidence.feeReservation.PlanGeneration = 1
	evidence.feeReservation.ReservationToken = uuid.New()
	evidence.feeReservation.ReservedBy = owner
	evidence.feeReservation.Status = EVMSweepFeeReservationStatusActive

	digest := signed.SHA256()
	intentDigest := bytes.Clone(digest[:])
	session := reservationSessionRow{
		SessionID:         uuid.New(),
		ProjectID:         identity.ProjectID,
		BlockchainID:      identity.BlockchainID,
		ChainAssetID:      chainAssetID,
		AllowlistRevision: 1,
		SweepPolicyDigest: "fixture-policy",
		TreasuryAddress:   treasury,
		Status:            models.EVMSweepSessionStatusPlanned,
	}
	item := lockedExecutionItem{
		ItemID: identity.EVMSweepItemID, SessionID: session.SessionID,
		ProjectID: identity.ProjectID, BlockchainID: identity.BlockchainID,
		ChainAssetID: chainAssetID, DepositWalletID: identity.DepositWalletID,
		SourceAddress: identity.SourceAddress, DerivationPath: identity.DerivationPath,
		Status: string(models.EVMSweepItemStatusReserved),
	}
	execution := preparationExecutionRow{
		ExecutionID: executionID, ItemID: item.ItemID, SessionID: session.SessionID,
		ProjectID: identity.ProjectID, BlockchainID: identity.BlockchainID,
		ChainAssetID: chainAssetID, FeeReservationID: reservationID,
		NativePlanID: nativePlanID, ERC20PlanID: erc20PlanID,
		ERC20PlanLegID: erc20LegID, PlanGeneration: 1, Kind: kind,
		SourceAddress: identity.SourceAddress, DestinationAddress: treasury,
		Status: "signing", LeaseOwner: &owner, LeaseAcquiredAt: &leaseAcquired,
		LeaseExpiresAt: &leaseExpires, FencingToken: 1,
		AttemptCount: 1, MaxAttempts: 20,
	}
	state := sweepBroadcastState{
		Locator: sweepBroadcastLocator{
			ExecutionID: executionID, ItemID: item.ItemID,
			SessionID: session.SessionID, ProjectID: identity.ProjectID,
			BlockchainID: identity.BlockchainID, ChainAssetID: chainAssetID,
			NonceStateID: nonceStateID, AllocationID: allocationID,
			IntentID: intentID, AttemptID: attemptID,
			AttemptToken: attemptToken, AttemptStatus: "started",
		},
		Session: session, Item: item,
		Execution: execution, Evidence: evidence,
		Custody: executionCustodyRow{
			ItemID: item.ItemID, DepositWalletID: identity.DepositWalletID,
			WalletID: identity.WalletID, WalletMetaID: identity.WalletMetaID,
			WalletIndex:          int64(identity.WalletIndex),
			SourceAddress:        identity.SourceAddress,
			WalletAddress:        identity.SourceAddress,
			TreasuryAddress:      treasury,
			DerivationPath:       identity.DerivationPath,
			WalletDerivationPath: identity.DerivationPath,
			TokenContractAddress: tokenContract, ChainID: identity.EIP155ChainID,
			// The family, which readExecutionCustody reads from
			// chain_runtime_identities and this hand-built row used to omit. The
			// signing identity is now validated against its own family's rules,
			// so a blank namespace is a refusal rather than an implied 'eip155'.
			Namespace: EIP155Profile.Namespace,
		},
		NonceState: sweepBroadcastNonceStateRow{
			ID: nonceStateID, BlockchainID: identity.BlockchainID,
			Address: identity.SourceAddress, NextNonce: "20", Version: 1,
		},
		Allocation: sweepBroadcastAllocationRow{
			ID: allocationID, NonceStateID: nonceStateID,
			BlockchainID: identity.BlockchainID, Address: identity.SourceAddress,
			ExecutionID: executionID, ExecutionFence: 1, Generation: 1,
			Nonce: "19", AllocationFence: 1, AllocatedBy: owner,
			Status: "signed", SignedAt: &now,
		},
		Intent: sweepBroadcastIntentRow{
			ID: intentID, ExecutionID: executionID, AllocationID: allocationID,
			ItemID: item.ItemID, BlockchainID: identity.BlockchainID,
			Generation: 1, ExecutionFence: 1, Protocol: "evm",
			TxHash: signed.TxHash(), WireBytes: signed.WireBytes(),
			Digest: intentDigest, Serializer: evmSweepSerializer,
			KeyReference: signed.SignerKeyReference(),
			KeyVersion:   signed.SignerKeyVersion(), SignedBy: owner,
			SignedAt: now, CreatedAt: now,
			ProtocolIdentity: signed.ProtocolIdentity(),
		},
		Attempt: sweepBroadcastAttemptRow{
			ID: attemptID, IntentID: intentID, ExecutionID: executionID,
			BlockchainID: identity.BlockchainID, AttemptNumber: 1,
			AttemptToken: attemptToken, ExecutionFence: 1,
			Provider: "broadcast-fixture-provider", WorkerID: owner,
			Status: "started", PreparedContext: true,
			StartedAt: now, CreatedAt: now, UpdatedAt: now,
		},
		Account: sweepBroadcastAccountRow{
			ID: accountID, ProjectID: identity.ProjectID,
			BlockchainID: identity.BlockchainID, ChainAssetID: nativeAssetID,
			Status: "active",
		},
	}
	state.Attempts = []sweepBroadcastAttemptRow{state.Attempt}
	prepared := PreparedSweepAttempt{
		ExecutionID: executionID, ExecutionFencingToken: 1,
		NonceStateID: nonceStateID, NonceAllocationID: allocationID,
		AllocationFencingToken: 1, Nonce: 19,
		SignedIntentID: intentID, BroadcastAttemptID: attemptID,
		BroadcastAttemptToken: attemptToken, AttemptNumber: 1,
		ProviderID: state.Attempt.Provider, TxHash: signed.TxHash(),
		SignedTransactionSHA256: digest,
		ProtocolIdentity:        signed.ProtocolIdentity(),
		SignerKeyReference:      signed.SignerKeyReference(),
		SignerKeyVersion:        signed.SignerKeyVersion(),
		SignedAt:                now, BroadcastStartedAt: now,
		signedTransactionBytes: signed.WireBytes(),
	}
	return state, prepared
}
