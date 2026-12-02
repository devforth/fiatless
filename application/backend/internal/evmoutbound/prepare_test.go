package evmoutbound

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"math/big"
	"strings"
	"sync"
	"testing"
	"time"

	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

const preparationProviderID = "evm-json-rpc-primary"

type preparationFixture struct {
	storeFixture
	signerAddress string
}

func seedPreparationFixture(t *testing.T) preparationFixture {
	t.Helper()
	return seedPreparationNetwork(t, testutil.NewPostgresDB(t), "8453")
}

// A whole EIP-155 network in db: chain, assets, runtime identity, signer binding and checkpoint.
func seedPreparationNetwork(t *testing.T, db *gorm.DB, reference string) preparationFixture {
	t.Helper()
	now := databaseTime(t, db)
	createdAt := now.Add(-2 * time.Minute)
	signer := testWallet(t, strings.Repeat("1", 64))
	signerAddress := strings.ToLower(signer.GetAddress().Hex())

	nativeCoinID := uuid.New()
	createModel(t, db, &models.Coin{
		ID: nativeCoinID, Code: "prepare-native-" + uuid.NewString(), Name: "Prepare Ether",
		Symbol: "PETH",
	})
	chainID := uuid.New()
	createModel(t, db, &models.Chain{
		ID: chainID, Code: "evm-" + reference, Name: "Prepare EVM", Symbol: "PETH",
		NativeCoinID: &nativeCoinID, IsActive: true,
	})
	blockchainID := uuid.New()
	createModel(t, db, &models.Blockchain{
		ID: blockchainID, ChainID: chainID, Name: "Prepare EVM Test", Symbol: "PETH",
		Network: models.BlockchainNetwork("PREPARE_TEST"),
	})
	createModel(t, db, &models.AssetAllowlistRevision{
		BlockchainID: blockchainID, Revision: 1,
		Manifest:    datatypes.JSON([]byte(`[]`)),
		ContentHash: "sha256:prepare-" + blockchainID.String(), CreatedBy: "evm-prepare-test",
		ActivatedAt: createdAt,
	})

	nativeDecimals := 18
	nativeAssetID := uuid.New()
	createModel(t, db, &models.CanonicalAsset{
		ID: nativeAssetID, CoinID: nativeCoinID, BlockchainID: blockchainID,
		AssetKey: "native", Standard: models.AssetStandardNative,
		AmountModel: ledger.AmountModelAtomicInteger, Decimals: &nativeDecimals,
		Identity: datatypes.JSON([]byte(`{"kind":"native"}`)), RegisteredRevision: 1,
	})
	tokenCoinID := uuid.New()
	createModel(t, db, &models.Coin{
		ID: tokenCoinID, Code: "prepare-token-" + uuid.NewString(), Name: "Prepare Token",
		Symbol: "PTKN",
	})
	tokenDecimals := 6
	tokenAssetID := uuid.New()
	createModel(t, db, &models.CanonicalAsset{
		ID: tokenAssetID, CoinID: tokenCoinID, BlockchainID: blockchainID,
		AssetKey: "evm:erc20:" + storeContract, Standard: models.AssetStandardEVMERC20,
		AmountModel: ledger.AmountModelAtomicInteger, Decimals: &tokenDecimals,
		Identity:           datatypes.JSON([]byte(`{"contract_address":"` + storeContract + `"}`)),
		RegisteredRevision: 1,
	})
	verifiedPosition := int64(1)
	for _, assetID := range []uuid.UUID{nativeAssetID, tokenAssetID} {
		createModel(t, db, &models.ChainAssetState{
			ChainAssetID: assetID, BlockchainID: blockchainID,
			State: models.ChainAssetStateActive, DepositEnabled: true,
			WithdrawEnabled:  true,
			VerifiedPosition: &verifiedPosition,
			Verification:     datatypes.JSON([]byte(`{"test":true}`)),
		})
	}
	createModel(t, db, &models.ChainRuntimeIdentity{
		BlockchainID: blockchainID, Namespace: "eip155", Reference: reference,
		ActivatedAt: now.Add(-time.Minute), CreatedBy: "evm-prepare-test",
		ChangeReason: "test runtime identity",
	})
	createModel(t, db, &models.ChainSignerBinding{
		BlockchainID: blockchainID, SignerProfile: "evm-prepare-test",
		// EIP-55, as the runtime binds it: the lanes compare it lowercased.
		DerivationScheme: "bip44", CoinType: 60, MainAddress: signer.GetAddress().Hex(),
		MainDerivationPath: "m/44'/60'/0'/0/0", ActivatedAt: now.Add(-time.Minute),
		CreatedBy: "evm-prepare-test", ChangeReason: "test signer binding", CreatedAt: createdAt,
	})
	seedHealthyEVMCheckpoint(t, db, blockchainID, 1, now)
	store, err := NewStore(db)
	if err != nil {
		t.Fatalf("create EVM preparation store: %v", err)
	}
	return preparationFixture{
		storeFixture: storeFixture{
			db: db, store: store, blockchainID: blockchainID,
			nativeAssetID: nativeAssetID, tokenAssetID: tokenAssetID,
			runtimeActive: now.Add(-time.Minute), signerActive: now.Add(-time.Minute),
		},
		signerAddress: signerAddress,
	}
}

func createPreparationWithdrawal(
	t *testing.T,
	fixture preparationFixture,
	assetID uuid.UUID,
	amount string,
) uuid.UUID {
	t.Helper()
	readyAt := databaseTime(t, fixture.db).Add(-time.Minute)
	exact := testutil.MustParseExactAmount(amount)
	row := models.Withdrawal{
		ExternalID:   testutil.NewExternalID(),
		ID:           uuid.New(),
		BlockchainID: fixture.blockchainID, ChainAssetID: assetID,
		Amount: exact, RawAmount: exact.String(),
		DestinationType: models.WithdrawalDestinationAddress, DestinationAddress: storeDestination,
		FeePolicy: models.WithdrawalFeePolicyNormal, Status: models.WithdrawalStatusQueued,
		MaxAttempts: 10, NextAttemptAt: &readyAt, RequestedBy: "evm-prepare-test",
	}
	createModel(t, fixture.db, &row)
	return row.ID
}

func fundPreparationAccount(
	t *testing.T,
	fixture preparationFixture,
	assetID uuid.UUID,
	amount string,
) uuid.UUID {
	t.Helper()
	account := models.ProjectAssetAccount{
		ID:           uuid.New(),
		BlockchainID: fixture.blockchainID, ChainAssetID: assetID,
		Status:   models.ProjectAssetAccountStatusActive,
		Metadata: datatypes.JSON([]byte(`{"test":true}`)),
	}
	createModel(t, fixture.db, &account)
	now := databaseTime(t, fixture.db)
	audit := models.AuditEvent{
		ID:        uuid.New(),
		ActorType: models.AuditActorTypeAdminUser, ActorID: "operator@example.test",
		Action: "evm.prepare.balance.adjustment", TargetType: "project_asset_account",
		TargetID: account.ID.String(), Metadata: datatypes.JSON([]byte(`{"safe":true}`)),
		OccurredAt: now,
	}
	createModel(t, fixture.db, &audit)
	exact := testutil.MustParseExactAmount(amount)
	posting := models.ProjectAssetPosting{
		ID: uuid.New(), ProjectAssetAccountID: account.ID,
		BlockchainID: fixture.blockchainID, ChainAssetID: assetID,
		Direction: models.ProjectAssetPostingDirectionCredit,
		Amount:    exact, RawAmount: exact.String(), Role: models.ProjectAssetPostingRoleAdjustment,
		SourceType:   models.ProjectAssetPostingSourceOperatorAdjustment,
		AuditEventID: &audit.ID, CreatedBy: "operator@example.test", EffectiveAt: now,
	}
	createModel(t, fixture.db, &posting)
	return account.ID
}

func claimPreparationWithdrawal(t *testing.T, fixture preparationFixture, withdrawalID uuid.UUID, duration time.Duration) *Execution {
	t.Helper()
	execution, err := fixture.store.claimAllNetworks(t.Context(), "evm-prepare-worker", duration)
	if err != nil {
		t.Fatalf("claim EVM preparation withdrawal %s: %v", withdrawalID, err)
	}
	if execution.Lease.WithdrawalID != withdrawalID {
		t.Fatalf("claimed withdrawal = %s, want %s", execution.Lease.WithdrawalID, withdrawalID)
	}
	return execution
}

func TestStorePrepareSignedAttemptERC20EIP1559PersistsExactBoundary(t *testing.T) {
	t.Parallel()
	fixture := seedPreparationFixture(t)
	withdrawalID := createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "1.25")
	principalAccountID := fundPreparationAccount(t, fixture, fixture.tokenAssetID, "100")
	feeAccountID := fundPreparationAccount(t, fixture, fixture.nativeAssetID, "2")
	execution := claimPreparationWithdrawal(t, fixture, withdrawalID, 2*time.Minute)
	signer := testWallet(t, strings.Repeat("1", 64))
	seedNonceCursor(t, fixture, 7)

	before := databaseTime(t, fixture.db)
	prepared, err := fixture.store.PrepareSignedAttempt(t.Context(), execution.Lease, signer, SignedAttemptEstimate{
		ObservedPendingNonce: 7,
		GasLimit:             65_000, MaxPriorityFeePerGas: big.NewInt(1_000_000_000),
		MaxFeePerGas: big.NewInt(3_000_000_000), ProviderID: preparationProviderID,
	})
	if err != nil {
		t.Fatalf("prepare signed ERC-20 attempt: %v", err)
	}
	after := databaseTime(t, fixture.db)
	if prepared.WithdrawalID != withdrawalID || prepared.Nonce != 7 ||
		prepared.AllocationFencingToken != 2 || prepared.AttemptNumber != 1 ||
		prepared.ProviderID != preparationProviderID || prepared.PrincipalAmount != "1.25" ||
		prepared.PrincipalAmountAtomic != "1250000" || prepared.MaximumFeeAtomic != "195000000000000" ||
		prepared.MaximumFeeAmount != "0.000195" {
		t.Fatalf("prepared EVM identity = %+v", prepared)
	}
	for name, value := range map[string]uuid.UUID{
		"principal reservation": prepared.PrincipalReservationID,
		"principal token":       prepared.PrincipalReservationToken,
		"fee reservation":       prepared.FeeReservationID,
		"fee token":             prepared.FeeReservationToken,
		"nonce state":           prepared.NonceStateID,
		"nonce allocation":      prepared.NonceAllocationID,
		"signed intent":         prepared.SignedTransactionIntentID,
		"broadcast attempt":     prepared.BroadcastAttemptID,
		"broadcast token":       prepared.BroadcastAttemptToken,
	} {
		if value == uuid.Nil {
			t.Fatalf("%s ID/token is nil", name)
		}
	}
	if prepared.SignedAt.Before(before) || prepared.BroadcastStartedAt.Before(prepared.SignedAt) ||
		prepared.BroadcastStartedAt.After(after) {
		t.Fatalf("database timestamps signed=%s started=%s bounds=[%s,%s]",
			prepared.SignedAt, prepared.BroadcastStartedAt, before, after)
	}

	var reservations []WithdrawalReservation
	if err := fixture.db.Where("withdrawal_id = ?", withdrawalID).
		Order("purpose").Find(&reservations).Error; err != nil {
		t.Fatalf("load prepared reservations: %v", err)
	}
	if len(reservations) != 2 {
		t.Fatalf("reservation count = %d, want 2", len(reservations))
	}
	reservationByPurpose := make(map[models.WithdrawalReservationPurpose]WithdrawalReservation)
	for _, reservation := range reservations {
		reservationByPurpose[reservation.Purpose] = reservation
		if reservation.Status != models.WithdrawalReservationStatusActive ||
			reservation.WithdrawalFencingToken != execution.Lease.FencingToken ||
			reservation.ReservedBy != execution.Lease.Owner || reservation.Generation != int64(execution.Lease.AttemptCount) {
			t.Fatalf("reservation lifecycle = %+v", reservation)
		}
	}
	principal := reservationByPurpose[models.WithdrawalReservationPurposePrincipal]
	fee := reservationByPurpose[models.WithdrawalReservationPurposeNetworkFee]
	if principal.ID != prepared.PrincipalReservationID || principal.ReservationToken != prepared.PrincipalReservationToken ||
		principal.ProjectAssetAccountID != principalAccountID || principal.ChainAssetID != fixture.tokenAssetID ||
		principal.Amount.String() != "1.25" || principal.RawAmount != "1.25" {
		t.Fatalf("principal reservation = %+v", principal)
	}
	if fee.ID != prepared.FeeReservationID || fee.ReservationToken != prepared.FeeReservationToken ||
		fee.ProjectAssetAccountID != feeAccountID || fee.ChainAssetID != fixture.nativeAssetID ||
		fee.Amount.String() != "0.000195" || fee.RawAmount != "0.000195" {
		t.Fatalf("fee reservation = %+v", fee)
	}

	var state EVMAccountNonceState
	if err := fixture.db.First(&state, "id = ?", prepared.NonceStateID).Error; err != nil {
		t.Fatalf("load nonce state: %v", err)
	}
	if state.Address != fixture.signerAddress || state.NextNonce.String() != "8" || state.Version != 2 {
		t.Fatalf("nonce state = %+v", state)
	}
	var allocation EVMNonceAllocation
	if err := fixture.db.First(&allocation, "id = ?", prepared.NonceAllocationID).Error; err != nil {
		t.Fatalf("load nonce allocation: %v", err)
	}
	if allocation.NonceStateID != state.ID || allocation.Nonce.String() != "7" ||
		allocation.AllocationFencingToken != 2 || allocation.Status != EVMNonceAllocationStatusSigned ||
		allocation.SignedAt == nil || !allocation.SignedAt.Equal(prepared.SignedAt) {
		t.Fatalf("nonce allocation = %+v", allocation)
	}

	var intent SignedTransactionIntent
	if err := fixture.db.First(&intent, "id = ?", prepared.SignedTransactionIntentID).Error; err != nil {
		t.Fatalf("load signed intent: %v", err)
	}
	wire := prepared.SignedTransactionBytes()
	digest := sha256.Sum256(wire)
	if intent.WithdrawalID != withdrawalID || intent.EVMNonceAllocationID == nil ||
		*intent.EVMNonceAllocationID != prepared.NonceAllocationID || intent.TxHash != prepared.TxHash ||
		!bytes.Equal(intent.SignedTransactionBytes, wire) || !bytes.Equal(intent.SignedTransactionSHA256, digest[:]) ||
		prepared.SignedTransactionSHA256 != digest ||
		intent.SignerKeyReference != "local-chain-signer-binding-v1:"+fixture.blockchainID.String() ||
		intent.SignedBy != execution.Lease.Owner ||
		!intent.SignedAt.Equal(prepared.SignedAt) {
		t.Fatalf("signed intent = %+v", intent)
	}
	var identity ProtocolIdentity
	if err := json.Unmarshal(intent.ProtocolIdentity, &identity); err != nil {
		t.Fatalf("decode persisted protocol identity: %v", err)
	}
	if identity.Nonce != 7 || identity.From != fixture.signerAddress || identity.ChainID != "8453" ||
		identity.AssetContract != storeContract || identity.AmountAtomic != "1250000" ||
		identity.FeeMode != FeeModeEIP1559 || identity.MaxPriorityFeePerGas != "1000000000" ||
		identity.MaxFeePerGas != "3000000000" {
		t.Fatalf("protocol identity = %+v", identity)
	}
	var transaction types.Transaction
	if err := transaction.UnmarshalBinary(wire); err != nil {
		t.Fatalf("decode persisted EVM wire bytes: %v", err)
	}
	if transaction.Type() != types.DynamicFeeTxType || transaction.Nonce() != 7 ||
		transaction.To() == nil || *transaction.To() != common.HexToAddress(storeContract) {
		t.Fatalf("persisted transaction = type=%d nonce=%d to=%v", transaction.Type(), transaction.Nonce(), transaction.To())
	}

	var attempt OutboundBroadcastAttempt
	if err := fixture.db.First(&attempt, "id = ?", prepared.BroadcastAttemptID).Error; err != nil {
		t.Fatalf("load broadcast attempt: %v", err)
	}
	if attempt.SignedTransactionIntentID != intent.ID || attempt.AttemptToken != prepared.BroadcastAttemptToken ||
		attempt.AttemptNumber != 1 || attempt.Provider != preparationProviderID ||
		attempt.WorkerID != execution.Lease.Owner || attempt.Status != OutboundBroadcastAttemptStatusStarted ||
		attempt.CompletedAt != nil || !attempt.StartedAt.Equal(prepared.BroadcastStartedAt) {
		t.Fatalf("broadcast attempt = %+v", attempt)
	}

	wire[0] ^= 0xff
	if bytes.Equal(wire, prepared.SignedTransactionBytes()) ||
		bytes.Equal(wire, intent.SignedTransactionBytes) {
		t.Fatal("mutating returned wire bytes changed retained or persisted bytes")
	}
}

func TestStorePrepareSignedAttemptNativeLegacyUsesOneAccountAndConservativeNonce(t *testing.T) {
	t.Parallel()
	fixture := seedPreparationFixture(t)
	withdrawalID := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "1.5")
	accountID := fundPreparationAccount(t, fixture, fixture.nativeAssetID, "2")
	// The node's pending count below the cursor: the cursor wins, never a nonce the gateway signed already.
	state := EVMAccountNonceState{
		ID: uuid.New(), BlockchainID: fixture.blockchainID, Address: fixture.signerAddress,
		NextNonce: testutil.MustParseExactAmount("9"),
	}
	createModel(t, fixture.db, &state)
	execution := claimPreparationWithdrawal(t, fixture, withdrawalID, 2*time.Minute)
	prepared, err := fixture.store.PrepareSignedAttempt(
		t.Context(), execution.Lease, testWallet(t, strings.Repeat("1", 64)),
		SignedAttemptEstimate{
			ObservedPendingNonce: 7,
			GasLimit:             21_000, LegacyGasPrice: big.NewInt(1_000_000_000),
			ProviderID: preparationProviderID,
		},
	)
	if err != nil {
		t.Fatalf("prepare native legacy attempt: %v", err)
	}
	if prepared.Nonce != 9 || prepared.AllocationFencingToken != 2 ||
		prepared.MaximumFeeAtomic != "21000000000000" || prepared.MaximumFeeAmount != "0.000021" {
		t.Fatalf("native prepared identity = %+v", prepared)
	}
	var reloaded EVMAccountNonceState
	if err := fixture.db.First(&reloaded, "id = ?", state.ID).Error; err != nil {
		t.Fatalf("reload conservative nonce state: %v", err)
	}
	if prepared.NonceStateID != state.ID || reloaded.NextNonce.String() != "10" || reloaded.Version != 2 {
		t.Fatalf("conservative nonce state = %+v", reloaded)
	}
	var reservations []WithdrawalReservation
	if err := fixture.db.Where("withdrawal_id = ?", withdrawalID).Find(&reservations).Error; err != nil {
		t.Fatalf("load same-account reservations: %v", err)
	}
	if len(reservations) != 2 {
		t.Fatalf("same-account reservations = %d, want 2", len(reservations))
	}
	for _, reservation := range reservations {
		if reservation.ProjectAssetAccountID != accountID || reservation.ChainAssetID != fixture.nativeAssetID {
			t.Fatalf("reservation did not use the one native account: %+v", reservation)
		}
	}
	var held ledger.ExactAmount
	if err := fixture.db.Raw(`
		SELECT sum(amount) FROM withdrawal_reservations
		 WHERE withdrawal_id = ? AND status = 'active'
	`, withdrawalID).Scan(&held).Error; err != nil {
		t.Fatalf("sum same-account holds: %v", err)
	}
	if held.String() != "1.500021" {
		t.Fatalf("same-account active hold = %s, want 1.500021", held.String())
	}
	var transaction types.Transaction
	if err := transaction.UnmarshalBinary(prepared.SignedTransactionBytes()); err != nil {
		t.Fatalf("decode native legacy transaction: %v", err)
	}
	if transaction.Type() != types.LegacyTxType || transaction.Nonce() != 9 ||
		transaction.To() == nil || *transaction.To() != common.HexToAddress(storeDestination) ||
		transaction.Value().String() != "1500000000000000000" || len(transaction.Data()) != 0 {
		t.Fatalf("native legacy transaction = type=%d nonce=%d to=%v value=%s data=%x",
			transaction.Type(), transaction.Nonce(), transaction.To(), transaction.Value(), transaction.Data())
	}
}

func TestStorePrepareSignedAttemptSignerFailureRollsBackEverything(t *testing.T) {
	t.Parallel()
	fixture := seedPreparationFixture(t)
	withdrawalID := createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "1")
	fundPreparationAccount(t, fixture, fixture.tokenAssetID, "10")
	fundPreparationAccount(t, fixture, fixture.nativeAssetID, "1")
	execution := claimPreparationWithdrawal(t, fixture, withdrawalID, 2*time.Minute)
	validSigner := testWallet(t, strings.Repeat("1", 64))
	secretError := "kms://must-not-escape/private-key"
	failingSigner := signerStub{
		address: validSigner.GetAddress(),
		sign: func(*types.Transaction, *big.Int) (*types.Transaction, error) {
			return nil, errors.New(secretError)
		},
	}

	_, err := fixture.store.PrepareSignedAttempt(t.Context(), execution.Lease, failingSigner, SignedAttemptEstimate{
		ObservedPendingNonce: 0, GasLimit: 65_000,
		MaxPriorityFeePerGas: big.NewInt(1), MaxFeePerGas: big.NewInt(2),
		ProviderID: preparationProviderID,
	})
	if !errors.Is(err, ErrSigningFailed) || strings.Contains(err.Error(), secretError) {
		t.Fatalf("signing error = %v, want redacted ErrSigningFailed", err)
	}
	assertNoPreparationEvidence(t, fixture, withdrawalID)
}

func TestStorePrepareSignedAttemptInsufficientCombinedNativeBalanceRollsBack(t *testing.T) {
	t.Parallel()
	fixture := seedPreparationFixture(t)
	withdrawalID := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "1")
	fundPreparationAccount(t, fixture, fixture.nativeAssetID, "1")
	execution := claimPreparationWithdrawal(t, fixture, withdrawalID, 2*time.Minute)

	_, err := fixture.store.PrepareSignedAttempt(
		t.Context(), execution.Lease, testWallet(t, strings.Repeat("1", 64)),
		SignedAttemptEstimate{
			ObservedPendingNonce: 0, GasLimit: 21_000,
			LegacyGasPrice: big.NewInt(1_000_000_000), ProviderID: preparationProviderID,
		},
	)
	if !errors.Is(err, ErrInsufficientBalance) {
		t.Fatalf("combined native balance error = %v, want ErrInsufficientBalance", err)
	}
	assertNoPreparationEvidence(t, fixture, withdrawalID)
}

func TestStorePrepareSignedAttemptExpiredAndStaleLeasesRollBack(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func(*testing.T, preparationFixture, Lease) Lease
	}{
		{
			name: "stale fence",
			mutate: func(_ *testing.T, _ preparationFixture, lease Lease) Lease {
				lease.FencingToken++
				return lease
			},
		},
		{
			// Waits out the rest of the lease: the schema refuses shortening one.
			name: "expired database lease",
			mutate: func(t *testing.T, fixture preparationFixture, lease Lease) Lease {
				if err := fixture.db.Exec(`
					SELECT pg_sleep(
						GREATEST(EXTRACT(EPOCH FROM lease_expires_at - clock_timestamp()) + 0.05, 0)::double precision
					)
					FROM withdrawals WHERE id = ?
				`, lease.WithdrawalID).Error; err != nil {
					t.Fatalf("expire preparation lease: %v", err)
				}
				return lease
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := seedPreparationFixture(t)
			withdrawalID := createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "1")
			fundPreparationAccount(t, fixture, fixture.tokenAssetID, "10")
			fundPreparationAccount(t, fixture, fixture.nativeAssetID, "1")
			duration := 2 * time.Minute
			if test.name == "expired database lease" {
				// Long enough that the seed's claim cannot lose it under load, short enough to wait out in seconds.
				duration = 3 * time.Second
			}
			execution := claimPreparationWithdrawal(t, fixture, withdrawalID, duration)
			lease := test.mutate(t, fixture, execution.Lease)
			_, err := fixture.store.PrepareSignedAttempt(
				t.Context(), lease, testWallet(t, strings.Repeat("1", 64)),
				SignedAttemptEstimate{
					ObservedPendingNonce: 0, GasLimit: 65_000,
					MaxPriorityFeePerGas: big.NewInt(1), MaxFeePerGas: big.NewInt(2),
					ProviderID: preparationProviderID,
				},
			)
			if !errors.Is(err, ErrLeaseLost) {
				t.Fatalf("lease preparation error = %v, want ErrLeaseLost", err)
			}
			assertNoPreparationEvidence(t, fixture, withdrawalID)
		})
	}
}

// A payout whose token, or the native coin that pays its fee, was switched off since its claim is not prepared.
func TestStorePrepareSignedAttemptRefusesAnAssetSwitchedOffSinceItsClaim(t *testing.T) {
	t.Parallel()
	for name, asset := range map[string]func(preparationFixture) uuid.UUID{
		"token":    func(f preparationFixture) uuid.UUID { return f.tokenAssetID },
		"fee coin": func(f preparationFixture) uuid.UUID { return f.nativeAssetID },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fixture := seedPreparationFixture(t)
			withdrawalID := createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "1")
			fundPreparationAccount(t, fixture, fixture.tokenAssetID, "10")
			fundPreparationAccount(t, fixture, fixture.nativeAssetID, "1")
			execution := claimPreparationWithdrawal(t, fixture, withdrawalID, 2*time.Minute)
			switchOffPayouts(t, fixture, asset(fixture))
			_, err := fixture.store.PrepareSignedAttempt(
				t.Context(), execution.Lease, testWallet(t, strings.Repeat("1", 64)),
				SignedAttemptEstimate{
					ObservedPendingNonce: 0, GasLimit: 65_000,
					MaxPriorityFeePerGas: big.NewInt(1), MaxFeePerGas: big.NewInt(2),
					ProviderID: preparationProviderID,
				},
			)
			if !errors.Is(err, ErrLeaseLost) {
				t.Fatalf("preparing a payout whose %s was switched off = %v, want it not admitted", name, err)
			}
			assertNoPreparationEvidence(t, fixture, withdrawalID)
		})
	}
}

func switchOffPayouts(t *testing.T, fixture preparationFixture, assetID uuid.UUID) {
	t.Helper()
	testutil.MustExec(t, fixture.db, `UPDATE chain_asset_states SET withdraw_enabled = false, updated_at = clock_timestamp()
		WHERE chain_asset_id = ? AND blockchain_id = ?`, assetID, fixture.blockchainID)
}

func TestStorePrepareSignedAttemptBlocksReservationsAfterCheckpointFence(t *testing.T) {
	t.Parallel()
	fixture := seedPreparationFixture(t)
	withdrawalID := createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "1")
	fundPreparationAccount(t, fixture, fixture.tokenAssetID, "10")
	fundPreparationAccount(t, fixture, fixture.nativeAssetID, "1")
	execution := claimPreparationWithdrawal(t, fixture, withdrawalID, 2*time.Minute)

	result := fixture.db.Model(&models.ChainSyncCheckpoint{}).
		Where("blockchain_id = ? AND stream = ?", fixture.blockchainID, "live:evm:canonical:v1").
		Updates(map[string]any{
			"scanner_stale": true, "scanner_lag": nil,
			"last_error": "reorg_projection_pending", "updated_at": databaseTime(t, fixture.db),
		})
	if result.Error != nil || result.RowsAffected != 1 {
		t.Fatalf("fence checkpoint after claim: rows=%d err=%v", result.RowsAffected, result.Error)
	}

	_, err := fixture.store.PrepareSignedAttempt(
		t.Context(), execution.Lease, testWallet(t, strings.Repeat("1", 64)),
		SignedAttemptEstimate{
			ObservedPendingNonce: 0, GasLimit: 65_000,
			MaxPriorityFeePerGas: big.NewInt(1), MaxFeePerGas: big.NewInt(2),
			ProviderID: preparationProviderID,
		},
	)
	if err == nil || !strings.Contains(err.Error(), "canonical EVM checkpoint is unavailable") {
		t.Fatalf("checkpoint-fenced preparation error = %v", err)
	}
	assertNoPreparationEvidence(t, fixture, withdrawalID)
}

func TestStorePrepareSignedAttemptBlocksReservationsWhileScannerCatchesUp(t *testing.T) {
	t.Parallel()
	fixture := seedPreparationFixture(t)
	withdrawalID := createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "1")
	fundPreparationAccount(t, fixture, fixture.tokenAssetID, "10")
	fundPreparationAccount(t, fixture, fixture.nativeAssetID, "1")
	execution := claimPreparationWithdrawal(t, fixture, withdrawalID, 2*time.Minute)
	result := fixture.db.Model(&models.ChainSyncCheckpoint{}).
		Where("blockchain_id = ? AND stream = ?", fixture.blockchainID, "live:evm:canonical:v1").
		Update("scanner_lag", int64(1))
	if result.Error != nil || result.RowsAffected != 1 {
		t.Fatalf("make preparation checkpoint lag: rows=%d err=%v", result.RowsAffected, result.Error)
	}
	_, err := fixture.store.PrepareSignedAttempt(
		t.Context(), execution.Lease, testWallet(t, strings.Repeat("1", 64)),
		SignedAttemptEstimate{
			ObservedPendingNonce: 0, GasLimit: 65_000,
			MaxPriorityFeePerGas: big.NewInt(1), MaxFeePerGas: big.NewInt(2),
			ProviderID: preparationProviderID,
		},
	)
	if err == nil || !strings.Contains(err.Error(), "canonical EVM checkpoint is unavailable") {
		t.Fatalf("lagging-checkpoint preparation error = %v", err)
	}
	assertNoPreparationEvidence(t, fixture, withdrawalID)
}

func TestStorePrepareSignedAttemptSerializesAssetDisableBehindAdmissionLocks(t *testing.T) {
	t.Parallel()
	fixture := seedPreparationFixture(t)
	withdrawalID := createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "1")
	fundPreparationAccount(t, fixture, fixture.tokenAssetID, "10")
	fundPreparationAccount(t, fixture, fixture.nativeAssetID, "1")
	execution := claimPreparationWithdrawal(t, fixture, withdrawalID, 2*time.Minute)
	validSigner := testWallet(t, strings.Repeat("1", 64))
	signingReached := make(chan struct{})
	releaseSigning := make(chan struct{})
	var once sync.Once
	blockingSigner := signerStub{
		address: validSigner.GetAddress(),
		sign: func(transaction *types.Transaction, chainID *big.Int) (*types.Transaction, error) {
			once.Do(func() { close(signingReached) })
			<-releaseSigning
			return validSigner.SignTransaction(transaction, chainID)
		},
	}
	type preparationResult struct {
		attempt PreparedSignedAttempt
		err     error
	}
	prepared := make(chan preparationResult, 1)
	go func() {
		attempt, err := fixture.store.PrepareSignedAttempt(
			t.Context(), execution.Lease, blockingSigner,
			SignedAttemptEstimate{
				ObservedPendingNonce: 0, GasLimit: 65_000,
				MaxPriorityFeePerGas: big.NewInt(1), MaxFeePerGas: big.NewInt(2),
				ProviderID: preparationProviderID,
			},
		)
		prepared <- preparationResult{attempt: attempt, err: err}
	}()
	select {
	case <-signingReached:
	case result := <-prepared:
		t.Fatalf("preparation ended before signing lock point: %v", result.err)
	case <-time.After(5 * time.Second):
		t.Fatal("preparation did not reach signing lock point")
	}

	disableStarted := make(chan struct{})
	disableDone := make(chan error, 1)
	go func() {
		close(disableStarted)
		disableDone <- fixture.db.Exec(`
			UPDATE chain_asset_states
			   SET withdraw_enabled = false, updated_at = clock_timestamp()
			 WHERE chain_asset_id = ? AND blockchain_id = ?
		`, fixture.tokenAssetID, fixture.blockchainID).Error
	}()
	<-disableStarted
	select {
	case err := <-disableDone:
		close(releaseSigning)
		t.Fatalf("asset disable committed ahead of prepared attempt: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(releaseSigning)

	result := <-prepared
	if result.err != nil {
		t.Fatalf("prepare while disable waited: %v", result.err)
	}
	if result.attempt.BroadcastAttemptID == uuid.Nil {
		t.Fatal("serialized preparation returned no durable broadcast attempt")
	}
	if err := <-disableDone; err != nil {
		t.Fatalf("disable asset after preparation commit: %v", err)
	}
	var withdrawEnabled bool
	if err := fixture.db.Raw(`
		SELECT withdraw_enabled FROM chain_asset_states
		 WHERE chain_asset_id = ? AND blockchain_id = ?
	`, fixture.tokenAssetID, fixture.blockchainID).Scan(&withdrawEnabled).Error; err != nil {
		t.Fatalf("reload disabled asset state: %v", err)
	}
	if withdrawEnabled {
		t.Fatal("asset disable did not commit after prepared attempt")
	}
}

func TestValidateSignedAttemptEstimateRejectsUnsafeOrAmbiguousValues(t *testing.T) {
	t.Parallel()
	tooLarge := new(big.Int).Lsh(big.NewInt(1), 256)
	const oneFeeMode = "exactly one EVM fee mode is required"
	tests := []struct {
		name     string
		estimate SignedAttemptEstimate
		want     string
	}{
		{
			name:     "missing fee mode",
			estimate: SignedAttemptEstimate{GasLimit: 1, ProviderID: "provider"},
			want:     oneFeeMode,
		},
		{name: "both fee modes", estimate: SignedAttemptEstimate{
			GasLimit: 1, LegacyGasPrice: big.NewInt(1), MaxPriorityFeePerGas: big.NewInt(1),
			MaxFeePerGas: big.NewInt(2), ProviderID: "provider",
		}, want: oneFeeMode},
		// Half a dynamic pair is a dynamic estimate: it passes the mode test and is refused for the missing tip.
		{name: "partial dynamic fee", estimate: SignedAttemptEstimate{
			GasLimit: 1, MaxFeePerGas: big.NewInt(2), ProviderID: "provider",
		}, want: "maximum priority fee per gas must be positive"},
		{name: "oversized price", estimate: SignedAttemptEstimate{
			GasLimit: 1, LegacyGasPrice: tooLarge, ProviderID: "provider",
		}, want: "gas price exceeds 256 bits"},
		{name: "maximum fee overflow", estimate: SignedAttemptEstimate{
			GasLimit: 2, LegacyGasPrice: new(big.Int).Sub(tooLarge, big.NewInt(1)), ProviderID: "provider",
		}, want: "maximum EVM fee exceeds uint256"},
		{name: "provider URL forbidden", estimate: SignedAttemptEstimate{
			GasLimit: 1, LegacyGasPrice: big.NewInt(1), ProviderID: "https://user:secret@example.test",
		}, want: "invalid safe EVM provider ID"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := validateSignedAttemptEstimate(test.estimate)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("%s: err = %v, want %q", test.name, err, test.want)
			}
		})
	}
}

func assertNoPreparationEvidence(t *testing.T, fixture preparationFixture, withdrawalID uuid.UUID) {
	t.Helper()
	for table, where := range map[string]string{
		"withdrawal_reservations":     "withdrawal_id = ?",
		"evm_account_nonce_states":    "blockchain_id = ?",
		"evm_nonce_allocations":       "withdrawal_id = ?",
		"signed_transaction_intents":  "withdrawal_id = ?",
		"outbound_broadcast_attempts": "withdrawal_id = ?",
	} {
		argument := any(withdrawalID)
		if table == "evm_account_nonce_states" {
			argument = fixture.blockchainID
		}
		var count int64
		if err := fixture.db.Table(table).Where(where, argument).Count(&count).Error; err != nil {
			t.Fatalf("count rollback rows in %s: %v", table, err)
		}
		if count != 0 {
			t.Fatalf("rollback left %d rows in %s", count, table)
		}
	}
}
