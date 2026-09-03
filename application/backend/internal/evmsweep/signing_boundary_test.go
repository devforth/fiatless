package evmsweep

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"testing"

	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/testutil"
	ethaddress "fiatless/pkg/blockchains/ethereum/utils/address"
	"fiatless/pkg/blockchains/ethereum/utils/wallet"
	"fiatless/pkg/blockchains/ethereum/utils/withdrawal"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
)

const (
	signingDestinationLower = "0x52908400098527886e0f7030069857d2e4169ee7"
	signingTreasuryLower    = "0x8617e340b3d01fa5f11f306f4090fd50e238070d"
	signingContractLower    = "0xa0b86991c6218b36c1d19d4a2e9eb0ce3606eb48"
)

func TestSignPersistedTransferAssetsAndFees(t *testing.T) {
	signer := boundaryTestWallet(t, strings.Repeat("4", 64))
	identity := boundaryTestIdentity(signer)
	resolved := boundaryTestResolved(t, signer)

	tests := []struct {
		name            string
		input           PersistedTransferInput
		transactionType uint8
		wantTo          common.Address
		wantValue       *big.Int
		wantData        []byte
		wantFeeMode     string
	}{
		{
			name:            "native legacy",
			input:           boundaryNativeInput(identity, models.EVMSweepFeeModeLegacy),
			transactionType: types.LegacyTxType,
			wantTo:          common.HexToAddress(signingDestinationLower),
			wantValue:       big.NewInt(12_345),
			wantFeeMode:     "legacy",
		},
		{
			name:            "native EIP-1559",
			input:           boundaryNativeInput(identity, models.EVMSweepFeeModeEIP1559),
			transactionType: types.DynamicFeeTxType,
			wantTo:          common.HexToAddress(signingDestinationLower),
			wantValue:       big.NewInt(12_345),
			wantFeeMode:     "eip1559",
		},
		{
			name:            "ERC-20 legacy",
			input:           boundaryERC20Input(t, identity, models.EVMSweepFeeModeLegacy),
			transactionType: types.LegacyTxType,
			wantTo:          common.HexToAddress(signingContractLower),
			wantValue:       new(big.Int),
			wantData:        boundaryERC20Calldata(t),
			wantFeeMode:     "legacy",
		},
		{
			name:            "ERC-20 EIP-1559",
			input:           boundaryERC20Input(t, identity, models.EVMSweepFeeModeEIP1559),
			transactionType: types.DynamicFeeTxType,
			wantTo:          common.HexToAddress(signingContractLower),
			wantValue:       new(big.Int),
			wantData:        boundaryERC20Calldata(t),
			wantFeeMode:     "eip1559",
		},
	}

	if common.HexToAddress(signingDestinationLower).Hex() == signingDestinationLower ||
		common.HexToAddress(signingTreasuryLower).Hex() == signingTreasuryLower {
		t.Fatal("fixtures do not exercise lowercase-to-EIP-55 conversion")
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			signed, err := SignPersistedTransfer(identity, test.input, 19, resolved)
			if err != nil {
				t.Fatalf("SignPersistedTransfer() error = %v", err)
			}
			var transaction types.Transaction
			if err := transaction.UnmarshalBinary(signed.WireBytes()); err != nil {
				t.Fatalf("decode signed transaction: %v", err)
			}
			if transaction.Type() != test.transactionType || transaction.Nonce() != 19 ||
				transaction.ChainId().Cmp(big.NewInt(56)) != 0 ||
				transaction.To() == nil || *transaction.To() != test.wantTo ||
				transaction.Value().Cmp(test.wantValue) != 0 ||
				!bytes.Equal(transaction.Data(), test.wantData) {
				t.Fatalf("unexpected signed transaction: type=%d nonce=%d chain=%s to=%v value=%s data=%x",
					transaction.Type(), transaction.Nonce(), transaction.ChainId(),
					transaction.To(), transaction.Value(), transaction.Data())
			}
			protocol := signed.ProtocolIdentity()
			wantDestination := signingDestinationLower
			if test.wantData != nil {
				wantDestination = signingTreasuryLower
			}
			if protocol.Nonce != 19 || protocol.From != identity.SourceAddress ||
				protocol.To != wantDestination || protocol.ChainID != "56" ||
				string(protocol.FeeMode) != test.wantFeeMode {
				t.Fatalf("protocol identity = %#v", protocol)
			}
			if signed.SignerKeyReference() != "kms://fiatless/evm/sweep" ||
				signed.SignerKeyVersion() != "version-7" {
				t.Fatalf("signer evidence = %q/%q", signed.SignerKeyReference(), signed.SignerKeyVersion())
			}

			wire := signed.WireBytes()
			wire[0] ^= 0xff
			if bytes.Equal(wire, signed.WireBytes()) {
				t.Fatal("WireBytes did not return a defensive copy")
			}
		})
	}
}

func TestSignPersistedTransferRejectsIdentityAndSignerMismatches(t *testing.T) {
	signer := boundaryTestWallet(t, strings.Repeat("4", 64))
	otherSigner := boundaryTestWallet(t, strings.Repeat("5", 64))
	identity := boundaryTestIdentity(signer)
	input := boundaryNativeInput(identity, models.EVMSweepFeeModeLegacy)
	plan := input.Native.Plan

	t.Run("derivation path index", func(t *testing.T) {
		candidate := identity
		candidate.DerivationPath = "m/44'/60'/0'/0/8"
		_, err := SignPersistedTransfer(
			candidate,
			input,
			1,
			boundaryTestResolved(t, signer),
		)
		if !errors.Is(err, ErrInvalidSourceSignerIdentity) {
			t.Fatalf("SignPersistedTransfer() error = %v", err)
		}
	})

	t.Run("persisted source", func(t *testing.T) {
		candidate := plan
		candidate.SourceAddress = strings.ToLower(otherSigner.GetAddress().Hex())
		candidateInput := input
		candidateInput.Native = &PersistedNativeTransfer{Plan: candidate}
		_, err := SignPersistedTransfer(
			identity,
			candidateInput,
			1,
			boundaryTestResolved(t, signer),
		)
		if !errors.Is(err, ErrInvalidPersistedSweepTransfer) {
			t.Fatalf("SignPersistedTransfer() error = %v", err)
		}
	})

	t.Run("resolved signer", func(t *testing.T) {
		_, err := SignPersistedTransfer(
			identity,
			input,
			1,
			boundaryTestResolved(t, otherSigner),
		)
		if !errors.Is(err, ErrSourceSignerMismatch) {
			t.Fatalf("SignPersistedTransfer() error = %v", err)
		}
	})

	t.Run("resolver evidence", func(t *testing.T) {
		resolved := boundaryTestResolved(t, signer)
		resolved.signerKeyReference += "\nsecret"
		_, err := SignPersistedTransfer(
			identity,
			input,
			1,
			resolved,
		)
		if !errors.Is(err, ErrSourceSignerMismatch) {
			t.Fatalf("SignPersistedTransfer() error = %v", err)
		}
	})

	t.Run("signer error is redacted", func(t *testing.T) {
		secret := "provider-secret-payload"
		resolved := boundaryTestResolved(t, signer)
		resolved.signer = boundarySignerStub{
			address: signer.GetAddress(),
			sign: func(*types.Transaction, *big.Int) (*types.Transaction, error) {
				return nil, errors.New(secret)
			},
		}
		_, err := SignPersistedTransfer(
			identity,
			input,
			1,
			resolved,
		)
		if !errors.Is(err, ErrEVMSweepSigningFailed) ||
			err.Error() != ErrEVMSweepSigningFailed.Error() ||
			strings.Contains(err.Error(), secret) {
			t.Fatalf("SignPersistedTransfer() error = %v", err)
		}
	})
}

func TestSignPersistedOneLegERC20RejectsPersistedShapeTampering(t *testing.T) {
	signer := boundaryTestWallet(t, strings.Repeat("4", 64))
	identity := boundaryTestIdentity(signer)

	tests := []struct {
		name   string
		mutate func(*PersistedERC20Transfer)
	}{
		{
			name: "calldata",
			mutate: func(input *PersistedERC20Transfer) {
				input.Legs[0].Calldata[0] ^= 0x01
			},
		},
		{
			name: "calldata digest",
			mutate: func(input *PersistedERC20Transfer) {
				input.Legs[0].CalldataDigest = "sha256:" + strings.Repeat("0", 64)
			},
		},
		{
			name: "two legs",
			mutate: func(input *PersistedERC20Transfer) {
				second := input.Legs[0]
				second.ID = uuid.New()
				input.Legs = append(input.Legs, second)
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture := boundaryERC20Input(t, identity, models.EVMSweepFeeModeLegacy)
			test.mutate(fixture.ERC20)
			_, err := SignPersistedTransfer(
				identity,
				fixture,
				3,
				boundaryTestResolved(t, signer),
			)
			if !errors.Is(err, ErrInvalidPersistedSweepTransfer) {
				t.Fatalf("SignPersistedTransfer() error = %v", err)
			}
		})
	}
}

func TestNewResolvedSourceSignerRequiresStructuredSecretFreeEvidence(t *testing.T) {
	signer := boundaryTestWallet(t, strings.Repeat("4", 64))
	if _, err := NewResolvedSourceSigner(
		signer,
		"local://evm-deposit-wallet/11111111-1111-1111-1111-111111111111/60/7",
		"evm-address-v1",
	); err != nil {
		t.Fatalf("valid local signer evidence rejected: %v", err)
	}

	tests := []struct {
		name      string
		signer    withdrawal.TransactionSigner
		reference string
		version   string
	}{
		{name: "nil signer", reference: "kms://fiatless/evm/sweep", version: "version-7"},
		{
			name: "unstructured reference", signer: signer,
			reference: "local-evm-wallet:123", version: "version-7",
		},
		{
			name: "unapproved scheme", signer: signer,
			reference: "https://fiatless/evm/sweep", version: "version-7",
		},
		{
			name: "userinfo", signer: signer,
			reference: "kms://user-password@fiatless/evm/sweep", version: "version-7",
		},
		{
			name: "query", signer: signer,
			reference: "kms://fiatless/evm/sweep?credential=value", version: "version-7",
		},
		{
			name: "fragment", signer: signer,
			reference: "kms://fiatless/evm/sweep#fragment", version: "version-7",
		},
		{
			name: "percent escape", signer: signer,
			reference: "kms://fiatless/evm/%73weep", version: "version-7",
		},
		{
			name: "secret marker", signer: signer,
			reference: "kms://fiatless/private-key/material", version: "version-7",
		},
		{
			name: "secret-shaped hex", signer: signer,
			reference: "kms://fiatless/evm/" + strings.Repeat("a", 64), version: "version-7",
		},
		{
			name: "missing path", signer: signer,
			reference: "kms://fiatless", version: "version-7",
		},
		{
			name: "noncanonical uppercase", signer: signer,
			reference: "kms://Fiatless/evm/sweep", version: "version-7",
		},
		{
			name: "secret version", signer: signer,
			reference: "kms://fiatless/evm/sweep", version: "private-key-v1",
		},
		{
			name: "unstructured version", signer: signer,
			reference: "kms://fiatless/evm/sweep", version: "version:7",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := NewResolvedSourceSigner(
				test.signer,
				test.reference,
				test.version,
			)
			if !errors.Is(err, ErrSourceSignerMismatch) {
				t.Fatalf("NewResolvedSourceSigner() error = %v", err)
			}
		})
	}
}

func TestSignPersistedTransferRejectsPoisonedAuthorityAndPlanBindings(t *testing.T) {
	signer := boundaryTestWallet(t, strings.Repeat("4", 64))

	tests := []struct {
		name      string
		token     bool
		mutate    func(*SourceSignerIdentity, *PersistedTransferInput)
		wantError error
	}{
		{
			name: "project authority",
			mutate: func(identity *SourceSignerIdentity, _ *PersistedTransferInput) {
				identity.ProjectID = uuid.New()
			},
			wantError: ErrInvalidPersistedSweepTransfer,
		},
		{
			name: "item authority",
			mutate: func(identity *SourceSignerIdentity, _ *PersistedTransferInput) {
				identity.EVMSweepItemID = uuid.New()
			},
			wantError: ErrInvalidPersistedSweepTransfer,
		},
		{
			name: "EIP-155 chain",
			mutate: func(identity *SourceSignerIdentity, _ *PersistedTransferInput) {
				identity.EIP155ChainID++
			},
			wantError: ErrInvalidPersistedSweepTransfer,
		},
		{
			name: "coin path",
			mutate: func(identity *SourceSignerIdentity, _ *PersistedTransferInput) {
				identity.CoinType++
			},
			wantError: ErrInvalidSourceSignerIdentity,
		},
		{
			name: "native plan item",
			mutate: func(_ *SourceSignerIdentity, input *PersistedTransferInput) {
				input.Native.Plan.EVMSweepItemID = uuid.New()
			},
			wantError: ErrInvalidPersistedSweepTransfer,
		},
		{
			name: "native item asset",
			mutate: func(_ *SourceSignerIdentity, input *PersistedTransferInput) {
				input.Authority.ChainAssetID = uuid.New()
			},
			wantError: ErrInvalidPersistedSweepTransfer,
		},
		{
			name: "native current treasury",
			mutate: func(_ *SourceSignerIdentity, input *PersistedTransferInput) {
				input.Authority.TreasuryAddress = signingTreasuryLower
			},
			wantError: ErrInvalidPersistedSweepTransfer,
		},
		{
			name: "native unexpected token contract",
			mutate: func(_ *SourceSignerIdentity, input *PersistedTransferInput) {
				input.Authority.TokenContractAddress = signingContractLower
			},
			wantError: ErrInvalidPersistedSweepTransfer,
		},
		{
			name:  "ERC-20 plan item",
			token: true,
			mutate: func(_ *SourceSignerIdentity, input *PersistedTransferInput) {
				input.ERC20.Plan.EVMSweepItemID = uuid.New()
			},
			wantError: ErrInvalidPersistedSweepTransfer,
		},
		{
			name:  "ERC-20 item asset",
			token: true,
			mutate: func(_ *SourceSignerIdentity, input *PersistedTransferInput) {
				input.Authority.ChainAssetID = uuid.New()
			},
			wantError: ErrInvalidPersistedSweepTransfer,
		},
		{
			name:  "ERC-20 current treasury",
			token: true,
			mutate: func(_ *SourceSignerIdentity, input *PersistedTransferInput) {
				input.Authority.TreasuryAddress = signingDestinationLower
			},
			wantError: ErrInvalidPersistedSweepTransfer,
		},
		{
			name:  "ERC-20 current contract",
			token: true,
			mutate: func(_ *SourceSignerIdentity, input *PersistedTransferInput) {
				input.Authority.TokenContractAddress =
					"0x0000000000000000000000000000000000000001"
			},
			wantError: ErrInvalidPersistedSweepTransfer,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			identity := boundaryTestIdentity(signer)
			input := boundaryNativeInput(identity, models.EVMSweepFeeModeLegacy)
			if test.token {
				input = boundaryERC20Input(t, identity, models.EVMSweepFeeModeLegacy)
			}
			test.mutate(&identity, &input)
			_, err := SignPersistedTransfer(
				identity,
				input,
				9,
				boundaryTestResolved(t, signer),
			)
			if !errors.Is(err, test.wantError) {
				t.Fatalf("SignPersistedTransfer() error = %v, want %v", err, test.wantError)
			}
		})
	}
}

func TestSweepSignerAndSignedTransactionFormattingIsRedacted(t *testing.T) {
	const (
		privateKeyMarker = "private-key-marker-should-never-escape"
		mnemonicMarker   = "mnemonic marker should never escape"
	)
	walletSigner := boundaryTestWallet(t, strings.Repeat("4", 64))
	leakySigner := &boundaryLeakySigner{
		privateKey: privateKeyMarker,
		mnemonic:   mnemonicMarker,
		wallet:     walletSigner,
	}
	resolved, err := NewResolvedSourceSigner(
		leakySigner,
		"kms://fiatless/evm/sweep",
		"version-7",
	)
	if err != nil {
		t.Fatalf("NewResolvedSourceSigner() error = %v", err)
	}
	identity := boundaryTestIdentity(walletSigner)
	signed, err := SignPersistedTransfer(
		identity,
		boundaryNativeInput(identity, models.EVMSweepFeeModeLegacy),
		11,
		resolved,
	)
	if err != nil {
		t.Fatalf("SignPersistedTransfer() error = %v", err)
	}

	for name, value := range map[string]any{
		"resolved signer": resolved,
		"signed transfer": signed,
	} {
		assertBoundaryRedacted(
			t,
			name,
			value,
			[]string{privateKeyMarker, mnemonicMarker},
			signed.WireBytes(),
		)
	}
}

func assertBoundaryRedacted(
	t *testing.T,
	name string,
	value any,
	secrets []string,
	wire []byte,
) {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("%s JSON error = %v", name, err)
	}
	outputs := []string{
		fmt.Sprintf("%v", value),
		fmt.Sprintf("%+v", value),
		fmt.Sprintf("%#v", value),
		string(encoded),
	}
	markers := append([]string(nil), secrets...)
	if len(wire) != 0 {
		markers = append(
			markers,
			string(wire),
			fmt.Sprintf("%v", wire),
			fmt.Sprintf("%#v", wire),
			hex.EncodeToString(wire),
		)
	}
	for _, output := range outputs {
		for _, marker := range markers {
			if marker != "" && strings.Contains(output, marker) {
				t.Fatalf("%s formatting leaked marker %q in %q", name, marker, output)
			}
		}
	}
}

type boundarySignerStub struct {
	address *ethaddress.EthereumAddress
	sign    func(*types.Transaction, *big.Int) (*types.Transaction, error)
}

type boundaryLeakySigner struct {
	privateKey string
	mnemonic   string
	wallet     *wallet.BaseEthereumWallet
}

func (s *boundaryLeakySigner) GetAddress() *ethaddress.EthereumAddress {
	return s.wallet.GetAddress()
}

func (s *boundaryLeakySigner) SignTransaction(
	transaction *types.Transaction,
	chainID *big.Int,
) (*types.Transaction, error) {
	return s.wallet.SignTransaction(transaction, chainID)
}

func (s boundarySignerStub) GetAddress() *ethaddress.EthereumAddress {
	return s.address
}

func (s boundarySignerStub) SignTransaction(
	transaction *types.Transaction,
	chainID *big.Int,
) (*types.Transaction, error) {
	return s.sign(transaction, chainID)
}

func boundaryTestWallet(t *testing.T, privateKeyHex string) *wallet.BaseEthereumWallet {
	t.Helper()
	privateKey, err := crypto.HexToECDSA(privateKeyHex)
	if err != nil {
		t.Fatalf("parse private key fixture: %v", err)
	}
	return wallet.NewBaseEthereumWallet(privateKey)
}

func boundaryTestIdentity(signer *wallet.BaseEthereumWallet) SourceSignerIdentity {
	return SourceSignerIdentity{
		Role:            SignerRoleDepositWallet,
		ProjectID:       uuid.New(),
		BlockchainID:    uuid.New(),
		EVMSweepItemID:  uuid.New(),
		DepositWalletID: uuid.New(),
		WalletID:        uuid.New(),
		WalletMetaID:    uuid.New(),
		EIP155ChainID:   56,
		CoinType:        60,
		WalletIndex:     7,
		DerivationPath:  "m/44'/60'/0'/0/7",
		SourceAddress:   strings.ToLower(signer.GetAddress().Hex()),
	}
}

func boundaryTestResolved(
	t *testing.T,
	signer *wallet.BaseEthereumWallet,
) ResolvedSourceSigner {
	t.Helper()
	resolved, err := NewResolvedSourceSigner(
		signer,
		"kms://fiatless/evm/sweep",
		"version-7",
	)
	if err != nil {
		t.Fatalf("NewResolvedSourceSigner() error = %v", err)
	}
	return resolved
}

func boundaryNativeInput(
	identity SourceSignerIdentity,
	mode models.EVMSweepFeeMode,
) PersistedTransferInput {
	plan := models.EVMSweepNativePlan{
		ID:                   uuid.New(),
		EVMSweepItemID:       identity.EVMSweepItemID,
		BalanceObservationID: uuid.New(),
		BlockchainID:         identity.BlockchainID,
		ChainAssetID:         uuid.New(),
		Outcome:              models.EVMSweepNativePlanOutcomeTransfer,
		SourceAddress:        identity.SourceAddress,
		DestinationAddress:   signingDestinationLower,
		EIP155ChainID:        eip155Fence(56),
		GasLimit:             21_000,
		AmountAtomic:         boundaryAtomic("12345"),
		FeeMode:              mode,
	}
	if mode == models.EVMSweepFeeModeLegacy {
		plan.LegacyGasPriceAtomic = boundaryAtomic("2")
		plan.MaximumFeeAtomic = boundaryAtomic("42000")
	} else {
		plan.MaxPriorityFeeAtomic = boundaryAtomic("1")
		plan.MaxFeePerGasAtomic = boundaryAtomic("3")
		plan.MaximumFeeAtomic = boundaryAtomic("63000")
	}
	return PersistedTransferInput{
		Authority: SweepExecutionAuthority{
			ProjectID:       identity.ProjectID,
			EVMSweepItemID:  identity.EVMSweepItemID,
			ChainAssetID:    plan.ChainAssetID,
			TreasuryAddress: plan.DestinationAddress,
		},
		Native: &PersistedNativeTransfer{Plan: plan},
	}
}

func boundaryERC20Input(
	t *testing.T,
	identity SourceSignerIdentity,
	mode models.EVMSweepFeeMode,
) PersistedTransferInput {
	t.Helper()
	planID := uuid.New()
	plan := models.EVMSweepERC20Plan{
		ID:                        planID,
		EVMSweepItemID:            identity.EVMSweepItemID,
		ERC20BalanceObservationID: uuid.New(),
		BlockchainID:              identity.BlockchainID,
		TokenChainAssetID:         uuid.New(),
		NativeChainAssetID:        uuid.New(),
		TokenContractAddress:      signingContractLower,
		SourceAddress:             identity.SourceAddress,
		TreasuryAddress:           signingTreasuryLower,
		EIP155ChainID:             eip155Fence(56),
		TokenAmountAtomic:         boundaryAtomic("9876"),
		Outcome:                   models.EVMSweepERC20PlanOutcomeTransfer,
	}
	calldata := boundaryERC20Calldata(t)
	leg := models.EVMSweepERC20PlanLeg{
		ID:             uuid.New(),
		ERC20PlanID:    planID,
		BlockchainID:   identity.BlockchainID,
		Ordinal:        0,
		Kind:           models.EVMSweepERC20PlanLegKindTokenTransfer,
		FromAddress:    identity.SourceAddress,
		ToAddress:      signingContractLower,
		ValueAtomic:    boundaryAtomic("0"),
		Calldata:       calldata,
		CalldataDigest: calldataDigest(calldata),
		FeeMode:        mode,
		GasLimit:       65_000,
	}
	if mode == models.EVMSweepFeeModeLegacy {
		leg.LegacyGasPriceAtomic = boundaryAtomic("4")
		leg.MaximumFeeAtomic = boundaryAtomic("260000")
	} else {
		leg.MaxPriorityFeeAtomic = boundaryAtomic("2")
		leg.MaxFeePerGasAtomic = boundaryAtomic("5")
		leg.MaximumFeeAtomic = boundaryAtomic("325000")
	}
	plan.AggregateMaximumFeeAtomic = leg.MaximumFeeAtomic
	return PersistedTransferInput{
		Authority: SweepExecutionAuthority{
			ProjectID:            identity.ProjectID,
			EVMSweepItemID:       identity.EVMSweepItemID,
			ChainAssetID:         plan.TokenChainAssetID,
			TreasuryAddress:      plan.TreasuryAddress,
			TokenContractAddress: plan.TokenContractAddress,
		},
		ERC20: &PersistedERC20Transfer{
			Plan: plan,
			Legs: []models.EVMSweepERC20PlanLeg{leg},
		},
	}
}

func boundaryERC20Calldata(t *testing.T) []byte {
	t.Helper()
	calldata, err := erc20TransferCalldata(
		common.HexToAddress(signingTreasuryLower),
		big.NewInt(9_876),
	)
	if err != nil {
		t.Fatalf("build ERC-20 calldata fixture: %v", err)
	}
	return calldata
}

func boundaryAtomic(value string) ledger.ExactAmount {
	return testutil.MustParseExactAmount(value)
}

func eip155Fence(chainID int64) *int64 { return &chainID }
