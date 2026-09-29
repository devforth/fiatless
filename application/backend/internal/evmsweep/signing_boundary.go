package evmsweep

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"math/big"
	"regexp"
	"strconv"
	"strings"

	"fiatless/internal/evmoutbound"
	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/pkg/blockchains/ethereum/utils/withdrawal"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
)

const firstHardenedSweepBIP32Index = uint32(1 << 31)

var (
	ErrInvalidSourceSignerIdentity   = errors.New("invalid EVM sweep source signer identity")
	ErrSourceSignerMismatch          = errors.New("EVM sweep source signer mismatch")
	ErrInvalidPersistedSweepTransfer = errors.New("invalid persisted EVM sweep transfer")
	// Redacts signer and serialization errors, which can carry provider or key-management details.
	ErrEVMSweepSigningFailed = errors.New("EVM sweep transaction signing failed")
)

// The zero value is invalid, so an unset role fails closed instead of defaulting to the deposit wallet.
type SignerRole string

const (
	SignerRoleDepositWallet SignerRole = "deposit_wallet_source"
	SignerRoleTreasury      SignerRole = "treasury"
)

func (role SignerRole) valid() bool {
	return role == SignerRoleDepositWallet || role == SignerRoleTreasury
}

// SourceAddress is always the signing address (the treasury's for the treasury role).
// Compared whole to detect drift, so every field must stay comparable.
type SourceSignerIdentity struct {
	Role            SignerRole
	BlockchainID    uuid.UUID
	EVMSweepItemID  uuid.UUID
	DepositWalletID uuid.UUID
	WalletID        uuid.UUID
	WalletMetaID    uuid.UUID
	EIP155ChainID   int64
	CoinType        uint32
	WalletIndex     uint32
	DerivationPath  string
	SourceAddress   string
}

// The key evidence is persisted: neither field may contain key material.
type ResolvedSourceSigner struct {
	signer             withdrawal.TransactionSigner
	signerKeyReference string
	signerKeyVersion   string
}

func NewResolvedSourceSigner(
	signer withdrawal.TransactionSigner,
	keyReference string,
	keyVersion string,
) (ResolvedSourceSigner, error) {
	if nilInterface(signer) || !validSignerKeyReference(keyReference) ||
		!validSignerKeyVersion(keyVersion) {
		return ResolvedSourceSigner{}, ErrSourceSignerMismatch
	}
	address := signer.GetAddress()
	if address == nil || *address == (common.Address{}) {
		return ResolvedSourceSigner{}, ErrSourceSignerMismatch
	}
	return ResolvedSourceSigner{
		signer:             signer,
		signerKeyReference: keyReference,
		signerKeyVersion:   keyVersion,
	}, nil
}

func (s ResolvedSourceSigner) SignerKeyReference() string {
	return s.signerKeyReference
}

func (s ResolvedSourceSigner) SignerKeyVersion() string {
	return s.signerKeyVersion
}

// Implementations must re-check every identity field before returning a signer.
type SourceSignerResolver interface {
	ResolveSourceSigner(context.Context, SourceSignerIdentity) (ResolvedSourceSigner, error)
}

type PersistedNativeTransfer struct {
	Plan models.EVMSweepNativePlan
}

// Carries every leg, not just the signed one: the leg maximums must sum to the held aggregate.
type PersistedERC20Transfer struct {
	Plan           models.EVMSweepERC20Plan
	Legs           []models.EVMSweepERC20PlanLeg
	SigningOrdinal int16
}

func (transfer PersistedERC20Transfer) signingLeg() (
	models.EVMSweepERC20PlanLeg, bool,
) {
	for _, leg := range transfer.Legs {
		if leg.Ordinal == transfer.SigningOrdinal {
			return leg, true
		}
	}
	return models.EVMSweepERC20PlanLeg{}, false
}

type SweepExecutionAuthority struct {
	EVMSweepItemID       uuid.UUID
	ChainAssetID         uuid.UUID
	TreasuryAddress      string
	TokenContractAddress string
}

type PersistedTransferInput struct {
	Authority SweepExecutionAuthority
	Native    *PersistedNativeTransfer
	ERC20     *PersistedERC20Transfer
}

type SignedPersistedTransfer struct {
	transaction        evmoutbound.SignedTransaction
	signerKeyReference string
	signerKeyVersion   string
}

func (s SignedPersistedTransfer) WireBytes() []byte {
	return s.transaction.WireBytes()
}

func (s SignedPersistedTransfer) TxHash() string {
	return s.transaction.TxHash()
}

func (s SignedPersistedTransfer) SHA256() [sha256.Size]byte {
	return s.transaction.SHA256()
}

func (s SignedPersistedTransfer) ProtocolIdentity() evmoutbound.ProtocolIdentity {
	return s.transaction.ProtocolIdentity()
}

func (s SignedPersistedTransfer) SignerKeyReference() string {
	return s.signerKeyReference
}

func (s SignedPersistedTransfer) SignerKeyVersion() string {
	return s.signerKeyVersion
}

func SignPersistedTransfer(
	identity SourceSignerIdentity,
	input PersistedTransferInput,
	nonce uint64,
	resolved ResolvedSourceSigner,
) (SignedPersistedTransfer, error) {
	if !validSourceSignerIdentity(EIP155Profile, identity) {
		return SignedPersistedTransfer{}, ErrInvalidSourceSignerIdentity
	}
	if !validResolvedSourceSigner(resolved, identity.SourceAddress) {
		return SignedPersistedTransfer{}, ErrSourceSignerMismatch
	}

	request, expected, ok := persistedTransferRequest(identity, input, nonce)
	if !ok {
		return SignedPersistedTransfer{}, ErrInvalidPersistedSweepTransfer
	}
	signed, err := evmoutbound.BuildSignedTransaction(resolved.signer, request)
	if err != nil {
		return SignedPersistedTransfer{}, ErrEVMSweepSigningFailed
	}
	if signed.ProtocolIdentity() != expected {
		return SignedPersistedTransfer{}, ErrEVMSweepSigningFailed
	}
	return SignedPersistedTransfer{
		transaction:        signed,
		signerKeyReference: resolved.signerKeyReference,
		signerKeyVersion:   resolved.signerKeyVersion,
	}, nil
}

func validSourceSignerIdentity(
	profile ProtocolProfile,
	identity SourceSignerIdentity,
) bool {
	if !identity.Role.valid() ||
		identity.BlockchainID == uuid.Nil ||
		identity.EVMSweepItemID == uuid.Nil || identity.DepositWalletID == uuid.Nil ||
		identity.WalletID == uuid.Nil || identity.WalletMetaID == uuid.Nil ||
		!validReplayFenceForProfile(profile, identity.EIP155ChainID) ||
		identity.CoinType >= firstHardenedSweepBIP32Index ||
		identity.WalletIndex >= firstHardenedSweepBIP32Index ||
		!profile.canonicalStoredAddress(identity.SourceAddress) {
		return false
	}
	// The treasury is the main wallet, index 0 by construction.
	if identity.Role == SignerRoleTreasury && identity.WalletIndex != 0 {
		return false
	}
	expectedPath := "m/44'/" + strconv.FormatUint(uint64(identity.CoinType), 10) +
		"'/0'/0/" + strconv.FormatUint(uint64(identity.WalletIndex), 10)
	return identity.DerivationPath == expectedPath
}

func validResolvedSourceSigner(resolved ResolvedSourceSigner, expectedSource string) bool {
	if nilInterface(resolved.signer) ||
		!validSignerKeyReference(resolved.signerKeyReference) ||
		!validSignerKeyVersion(resolved.signerKeyVersion) {
		return false
	}
	address := resolved.signer.GetAddress()
	return address != nil && *address != (common.Address{}) &&
		strings.ToLower(address.Hex()) == expectedSource
}

func validSignerKeyReference(value string) bool {
	if len(value) == 0 || len(value) > 512 || value != strings.ToLower(value) {
		return false
	}
	scheme, remainder, found := strings.Cut(value, "://")
	if !found || (scheme != "local" && scheme != "kms" && scheme != "hsm") {
		return false
	}
	components := strings.Split(remainder, "/")
	if len(components) < 2 {
		return false
	}
	for _, component := range components {
		if !validSignerEvidenceComponent(component) {
			return false
		}
	}
	return true
}

func validSignerKeyVersion(value string) bool {
	return len(value) <= 64 && validSignerEvidenceComponent(value)
}

// Components that look like bare secrets are refused: key evidence names a key, never is one.
var (
	signerEvidenceComponentPattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9._-]{0,62}[a-z0-9])?$`)
	signerEvidenceHexPattern       = regexp.MustCompile(`^[0-9a-f]{32,}$`)
	signerEvidenceBase64URLPattern = regexp.MustCompile(`^[a-z0-9_-]{48,}$`)
)

func validSignerEvidenceComponent(value string) bool {
	if !signerEvidenceComponentPattern.MatchString(value) {
		return false
	}
	for _, marker := range []string{
		"secret", "private-key", "privatekey", "mnemonic", "seed-phrase",
		"seedphrase", "passphrase", "password", "credential", "api-key",
		"apikey", "access-token",
	} {
		if strings.Contains(value, marker) {
			return false
		}
	}
	return !signerEvidenceHexPattern.MatchString(value) &&
		!signerEvidenceBase64URLPattern.MatchString(value)
}

func persistedTransferRequest(
	identity SourceSignerIdentity,
	input PersistedTransferInput,
	nonce uint64,
) (evmoutbound.Request, evmoutbound.ProtocolIdentity, bool) {
	if (input.Native == nil) == (input.ERC20 == nil) {
		return evmoutbound.Request{}, evmoutbound.ProtocolIdentity{}, false
	}
	if input.Native != nil {
		if identity.Role != SignerRoleDepositWallet {
			return evmoutbound.Request{}, evmoutbound.ProtocolIdentity{}, false
		}
		return persistedNativeRequest(identity, input.Authority, input.Native.Plan, nonce)
	}
	legs := append([]models.EVMSweepERC20PlanLeg(nil), input.ERC20.Legs...)
	for index := range legs {
		legs[index].Calldata = bytes.Clone(legs[index].Calldata)
	}
	signing, found := input.ERC20.signingLeg()
	if !found {
		return evmoutbound.Request{}, evmoutbound.ProtocolIdentity{}, false
	}
	// Role and leg kind must agree: each alone decides who signs.
	if signing.Kind == models.EVMSweepERC20PlanLegKindGasTopUp {
		if identity.Role != SignerRoleTreasury {
			return evmoutbound.Request{}, evmoutbound.ProtocolIdentity{}, false
		}
		return persistedGasTopUpRequest(
			identity, input.Authority, input.ERC20.Plan, legs, nonce)
	}
	if identity.Role != SignerRoleDepositWallet {
		return evmoutbound.Request{}, evmoutbound.ProtocolIdentity{}, false
	}
	return persistedERC20Request(identity, input.Authority, input.ERC20.Plan, legs, nonce)
}

func persistedGasTopUpRequest(
	identity SourceSignerIdentity,
	authority SweepExecutionAuthority,
	plan models.EVMSweepERC20Plan,
	legs []models.EVMSweepERC20PlanLeg,
	nonce uint64,
) (evmoutbound.Request, evmoutbound.ProtocolIdentity, bool) {
	// A zero chain id signs bytes replayable on every EVM chain; a fenceless (non-EVM) plan stops here.
	planChainID, planCarriesFence := plan.ReplayFence()
	if len(legs) != 2 {
		return evmoutbound.Request{}, evmoutbound.ProtocolIdentity{}, false
	}
	topUp, token := legs[0], legs[1]
	destination, destinationOK := canonicalLowerSweepAddressValue(plan.SourceAddress)
	value, valueOK := positiveAtomicAmount(topUp.ValueAtomic)

	if authority.EVMSweepItemID != identity.EVMSweepItemID ||
		authority.ChainAssetID == uuid.Nil ||
		authority.ChainAssetID != plan.TokenChainAssetID ||
		authority.TreasuryAddress != plan.TreasuryAddress ||
		authority.TokenContractAddress != plan.TokenContractAddress ||
		plan.ID == uuid.Nil || plan.EVMSweepItemID != identity.EVMSweepItemID ||
		plan.ERC20BalanceObservationID == uuid.Nil ||
		plan.BlockchainID == uuid.Nil ||
		plan.BlockchainID != identity.BlockchainID ||
		plan.TokenChainAssetID == uuid.Nil || plan.NativeChainAssetID == uuid.Nil ||
		plan.Outcome != models.EVMSweepERC20PlanOutcomeTransfer ||
		!planCarriesFence || planChainID != identity.EIP155ChainID ||
		plan.TreasuryAddress != identity.SourceAddress ||
		plan.SourceAddress == identity.SourceAddress ||
		plan.TokenContractAddress == plan.TreasuryAddress ||
		!destinationOK || !valueOK {
		return evmoutbound.Request{}, evmoutbound.ProtocolIdentity{}, false
	}

	if topUp.ID == uuid.Nil || topUp.ERC20PlanID != plan.ID ||
		topUp.BlockchainID != plan.BlockchainID || topUp.Ordinal != 0 ||
		topUp.Kind != models.EVMSweepERC20PlanLegKindGasTopUp ||
		topUp.DependsOnLegID != nil ||
		topUp.FromAddress != plan.TreasuryAddress ||
		topUp.ToAddress != plan.SourceAddress ||
		len(topUp.Calldata) != 0 ||
		topUp.CalldataDigest != calldataDigest(nil) ||
		topUp.GasLimit <= 0 {
		return evmoutbound.Request{}, evmoutbound.ProtocolIdentity{}, false
	}

	tokenFee, tokenFeeOK := positiveAtomicAmount(token.MaximumFeeAtomic)
	if token.ID == uuid.Nil || token.ERC20PlanID != plan.ID ||
		token.BlockchainID != plan.BlockchainID || token.Ordinal != 1 ||
		token.Kind != models.EVMSweepERC20PlanLegKindTokenTransfer ||
		token.DependsOnLegID == nil || *token.DependsOnLegID != topUp.ID ||
		token.FromAddress != plan.SourceAddress ||
		token.ToAddress != plan.TokenContractAddress ||
		token.GasLimit <= 0 || !tokenFeeOK {
		return evmoutbound.Request{}, evmoutbound.ProtocolIdentity{}, false
	}
	// Validate the sibling's fee too: an inflated token fee inflates this payout by the same amount.
	sibling := evmoutbound.Request{GasLimit: uint64(token.GasLimit)}
	if !applyPersistedFee(
		&sibling, token.FeeMode, token.LegacyGasPriceAtomic,
		token.MaxPriorityFeeAtomic, token.MaxFeePerGasAtomic,
		token.MaximumFeeAtomic, token.RollupFeeAtomic,
	) {
		return evmoutbound.Request{}, evmoutbound.ProtocolIdentity{}, false
	}

	if !sweepAggregateFeeMatches(plan, legs) {
		return evmoutbound.Request{}, evmoutbound.ProtocolIdentity{}, false
	}
	// Recompute the shortfall rather than trusting the stored value.
	ceiling, ceilingOK := nonNegativeAtomicAmount(plan.NativeBalanceCeilingAtomic)
	if !ceilingOK {
		return evmoutbound.Request{}, evmoutbound.ProtocolIdentity{}, false
	}
	shortfall := new(big.Int).Sub(tokenFee, ceiling)
	if shortfall.Sign() <= 0 || shortfall.Cmp(value) != 0 {
		return evmoutbound.Request{}, evmoutbound.ProtocolIdentity{}, false
	}

	request := evmoutbound.Request{
		ChainID:      big.NewInt(planChainID),
		Nonce:        nonce,
		Destination:  destination.Hex(),
		AmountAtomic: value,
		GasLimit:     uint64(topUp.GasLimit),
		// Never a contract call: a non-nil contract makes the builder rewrite the recipient and zero the value.
		AssetContract: nil,
	}
	if !applyPersistedFee(
		&request, topUp.FeeMode, topUp.LegacyGasPriceAtomic,
		topUp.MaxPriorityFeeAtomic, topUp.MaxFeePerGasAtomic,
		topUp.MaximumFeeAtomic, topUp.RollupFeeAtomic,
	) {
		return evmoutbound.Request{}, evmoutbound.ProtocolIdentity{}, false
	}
	return request, expectedProtocolIdentity(identity.SourceAddress, request), true
}

func sweepAggregateFeeMatches(
	plan models.EVMSweepERC20Plan,
	legs []models.EVMSweepERC20PlanLeg,
) bool {
	aggregate, ok := positiveAtomicAmount(plan.AggregateMaximumFeeAtomic)
	if !ok {
		return false
	}
	total := new(big.Int)
	for _, leg := range legs {
		legFee, legOK := positiveAtomicAmount(leg.MaximumFeeAtomic)
		if !legOK {
			return false
		}
		total.Add(total, legFee)
	}
	return total.Cmp(aggregate) == 0
}

func nonNegativeAtomicAmount(amount ledger.ExactAmount) (*big.Int, bool) {
	value := amount.Coefficient()
	return value, amount.Exponent() == 0 && value.Sign() >= 0 &&
		value.BitLen() <= 256
}

func persistedNativeRequest(
	identity SourceSignerIdentity,
	authority SweepExecutionAuthority,
	plan models.EVMSweepNativePlan,
	nonce uint64,
) (evmoutbound.Request, evmoutbound.ProtocolIdentity, bool) {
	// A zero chain id signs bytes replayable on every EVM chain; a fenceless (non-EVM) plan stops here.
	planChainID, planCarriesFence := plan.ReplayFence()
	destination, destinationOK := canonicalLowerSweepAddressValue(plan.DestinationAddress)
	amount, amountOK := positiveAtomicAmount(plan.AmountAtomic)
	if authority.EVMSweepItemID != identity.EVMSweepItemID ||
		authority.ChainAssetID == uuid.Nil ||
		authority.ChainAssetID != plan.ChainAssetID ||
		authority.TreasuryAddress != plan.DestinationAddress ||
		authority.TokenContractAddress != "" ||
		plan.ID == uuid.Nil || plan.EVMSweepItemID != identity.EVMSweepItemID ||
		plan.BalanceObservationID == uuid.Nil || plan.BlockchainID == uuid.Nil ||
		plan.ChainAssetID == uuid.Nil || plan.BlockchainID != identity.BlockchainID ||
		plan.Outcome != models.EVMSweepNativePlanOutcomeTransfer ||
		plan.SourceAddress != identity.SourceAddress || !destinationOK ||
		plan.DestinationAddress == identity.SourceAddress ||
		!planCarriesFence || planChainID != identity.EIP155ChainID ||
		!amountOK || plan.GasLimit <= 0 {
		return evmoutbound.Request{}, evmoutbound.ProtocolIdentity{}, false
	}

	request := evmoutbound.Request{
		ChainID:      big.NewInt(planChainID),
		Nonce:        nonce,
		Destination:  destination.Hex(),
		AmountAtomic: amount,
		GasLimit:     uint64(plan.GasLimit),
	}
	if !applyPersistedFee(
		&request,
		plan.FeeMode,
		plan.LegacyGasPriceAtomic,
		plan.MaxPriorityFeeAtomic,
		plan.MaxFeePerGasAtomic,
		plan.MaximumFeeAtomic,
		plan.RollupFeeAtomic,
	) {
		return evmoutbound.Request{}, evmoutbound.ProtocolIdentity{}, false
	}
	return request, expectedProtocolIdentity(identity.SourceAddress, request), true
}

func persistedERC20Request(
	identity SourceSignerIdentity,
	authority SweepExecutionAuthority,
	plan models.EVMSweepERC20Plan,
	legs []models.EVMSweepERC20PlanLeg,
	nonce uint64,
) (evmoutbound.Request, evmoutbound.ProtocolIdentity, bool) {
	// A zero chain id signs bytes replayable on every EVM chain; a fenceless (non-EVM) plan stops here.
	planChainID, planCarriesFence := plan.ReplayFence()
	treasury, treasuryOK := canonicalLowerSweepAddressValue(plan.TreasuryAddress)
	contract, contractOK := canonicalLowerSweepAddressValue(plan.TokenContractAddress)
	amount, amountOK := positiveAtomicAmount(plan.TokenAmountAtomic)
	if authority.EVMSweepItemID != identity.EVMSweepItemID ||
		authority.ChainAssetID == uuid.Nil ||
		authority.ChainAssetID != plan.TokenChainAssetID ||
		authority.TreasuryAddress != plan.TreasuryAddress ||
		authority.TokenContractAddress != plan.TokenContractAddress ||
		plan.ID == uuid.Nil || plan.EVMSweepItemID != identity.EVMSweepItemID ||
		plan.ERC20BalanceObservationID == uuid.Nil || plan.BlockchainID == uuid.Nil ||
		plan.TokenChainAssetID == uuid.Nil || plan.NativeChainAssetID == uuid.Nil ||
		plan.BlockchainID != identity.BlockchainID ||
		plan.Outcome != models.EVMSweepERC20PlanOutcomeTransfer ||
		plan.SourceAddress != identity.SourceAddress || !treasuryOK || !contractOK ||
		plan.TreasuryAddress == identity.SourceAddress ||
		plan.TokenContractAddress == identity.SourceAddress ||
		plan.TokenContractAddress == plan.TreasuryAddress ||
		!planCarriesFence || planChainID != identity.EIP155ChainID ||
		!amountOK || len(legs) < 1 || len(legs) > 2 {
		return evmoutbound.Request{}, evmoutbound.ProtocolIdentity{}, false
	}

	leg := legs[len(legs)-1]
	expectedOrdinal := int16(len(legs) - 1)
	var expectedDependency *uuid.UUID
	if len(legs) == 2 {
		topUp := legs[0]
		if topUp.Ordinal != 0 ||
			topUp.Kind != models.EVMSweepERC20PlanLegKindGasTopUp ||
			topUp.ERC20PlanID != plan.ID || topUp.ID == uuid.Nil {
			return evmoutbound.Request{}, evmoutbound.ProtocolIdentity{}, false
		}
		expectedDependency = &topUp.ID
	}
	expectedCalldata, calldataErr := erc20TransferCalldata(treasury, amount)
	if calldataErr != nil || leg.ID == uuid.Nil || leg.ERC20PlanID != plan.ID ||
		leg.BlockchainID != plan.BlockchainID || leg.Ordinal != expectedOrdinal ||
		leg.Kind != models.EVMSweepERC20PlanLegKindTokenTransfer ||
		!equalOptionalUUID(leg.DependsOnLegID, expectedDependency) ||
		leg.FromAddress != identity.SourceAddress ||
		leg.ToAddress != plan.TokenContractAddress || !zeroAtomicAmount(leg.ValueAtomic) ||
		!bytes.Equal(leg.Calldata, expectedCalldata) ||
		leg.CalldataDigest != calldataDigest(expectedCalldata) ||
		leg.GasLimit <= 0 ||
		!sweepAggregateFeeMatches(plan, legs) {
		return evmoutbound.Request{}, evmoutbound.ProtocolIdentity{}, false
	}

	contractAddress := strings.ToLower(contract.Hex())
	request := evmoutbound.Request{
		ChainID:       big.NewInt(planChainID),
		Nonce:         nonce,
		Destination:   treasury.Hex(),
		AmountAtomic:  amount,
		GasLimit:      uint64(leg.GasLimit),
		AssetContract: &contractAddress,
	}
	if !applyPersistedFee(
		&request,
		leg.FeeMode,
		leg.LegacyGasPriceAtomic,
		leg.MaxPriorityFeeAtomic,
		leg.MaxFeePerGasAtomic,
		leg.MaximumFeeAtomic,
		leg.RollupFeeAtomic,
	) {
		return evmoutbound.Request{}, evmoutbound.ProtocolIdentity{}, false
	}
	return request, expectedProtocolIdentity(identity.SourceAddress, request), true
}

func applyPersistedFee(
	request *evmoutbound.Request,
	mode models.EVMSweepFeeMode,
	legacy ledger.ExactAmount,
	tip ledger.ExactAmount,
	cap ledger.ExactAmount,
	maximum ledger.ExactAmount,
	rollup ledger.ExactAmount,
) bool {
	if request == nil || request.GasLimit == 0 {
		return false
	}
	maximumValue, maximumOK := positiveAtomicAmount(maximum)
	rollupValue := rollup.Coefficient()
	if !maximumOK || rollup.Exponent() != 0 || rollupValue.Sign() < 0 {
		return false
	}
	// The gas the transaction signs for; the L1 fee is held beside it.
	maximumValue.Sub(maximumValue, rollupValue)

	switch mode {
	case models.EVMSweepFeeModeLegacy:
		price, ok := positiveAtomicAmount(legacy)
		if !ok || !zeroAtomicAmount(tip) || !zeroAtomicAmount(cap) ||
			new(big.Int).Mul(new(big.Int).SetUint64(request.GasLimit), price).Cmp(maximumValue) != 0 {
			return false
		}
		request.LegacyFee = &evmoutbound.LegacyFee{GasPrice: price}
	case models.EVMSweepFeeModeEIP1559:
		tipValue, tipOK := positiveAtomicAmount(tip)
		capValue, capOK := positiveAtomicAmount(cap)
		if !tipOK || !capOK || !zeroAtomicAmount(legacy) ||
			capValue.Cmp(tipValue) < 0 ||
			new(big.Int).Mul(new(big.Int).SetUint64(request.GasLimit), capValue).Cmp(maximumValue) != 0 {
			return false
		}
		request.EIP1559Fee = &evmoutbound.EIP1559Fee{
			MaxPriorityFeePerGas: tipValue,
			MaxFeePerGas:         capValue,
		}
	default:
		return false
	}
	return true
}

func positiveAtomicAmount(amount ledger.ExactAmount) (*big.Int, bool) {
	value := amount.Coefficient()
	return value, amount.Exponent() == 0 && value.Sign() > 0 && value.BitLen() <= 256
}

func zeroAtomicAmount(amount ledger.ExactAmount) bool {
	return amount.Exponent() == 0 && amount.IsZero()
}

func canonicalLowerSweepAddress(value string) bool {
	_, ok := canonicalLowerSweepAddressValue(value)
	return ok
}

func canonicalLowerSweepAddressValue(value string) (common.Address, bool) {
	if len(value) != 42 || !strings.HasPrefix(value, "0x") || !common.IsHexAddress(value) {
		return common.Address{}, false
	}
	address := common.HexToAddress(value)
	return address, address != (common.Address{}) && value == strings.ToLower(address.Hex())
}

func expectedProtocolIdentity(
	source string,
	request evmoutbound.Request,
) evmoutbound.ProtocolIdentity {
	identity := evmoutbound.ProtocolIdentity{
		Nonce:        request.Nonce,
		From:         source,
		To:           strings.ToLower(request.Destination),
		ChainID:      request.ChainID.String(),
		AmountAtomic: request.AmountAtomic.String(),
		GasLimit:     request.GasLimit,
	}
	if request.AssetContract != nil {
		identity.AssetContract = *request.AssetContract
	}
	if request.LegacyFee != nil {
		identity.FeeMode = evmoutbound.FeeModeLegacy
		identity.GasPrice = request.LegacyFee.GasPrice.String()
	} else {
		identity.FeeMode = evmoutbound.FeeModeEIP1559
		identity.MaxPriorityFeePerGas = request.EIP1559Fee.MaxPriorityFeePerGas.String()
		identity.MaxFeePerGas = request.EIP1559Fee.MaxFeePerGas.String()
	}
	return identity
}
