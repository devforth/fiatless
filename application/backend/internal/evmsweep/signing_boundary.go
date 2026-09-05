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
	// ErrInvalidSourceSignerIdentity means the frozen wallet identity is not
	// complete, canonical, or internally consistent.
	ErrInvalidSourceSignerIdentity = errors.New("invalid EVM sweep source signer identity")
	// ErrSourceSignerMismatch means the resolver result is incomplete or its
	// signer does not control the frozen source address.
	ErrSourceSignerMismatch = errors.New("EVM sweep source signer mismatch")
	// ErrInvalidPersistedSweepTransfer means persisted transaction-driving
	// fields are incomplete or do not describe exactly one supported transfer.
	ErrInvalidPersistedSweepTransfer = errors.New("invalid persisted EVM sweep transfer")
	// ErrEVMSweepSigningFailed redacts signer and serialization errors, which
	// can contain provider or key-management details.
	ErrEVMSweepSigningFailed = errors.New("EVM sweep transaction signing failed")
)

// SignerRole names which key signs a leg: the customer's deposit wallet, or the
// treasury for a gas top-up. The zero value is invalid so an unset role fails
// closed instead of defaulting to the deposit wallet.
type SignerRole string

const (
	SignerRoleDepositWallet SignerRole = "deposit_wallet_source"
	SignerRoleTreasury      SignerRole = "treasury"
)

func (role SignerRole) valid() bool {
	return role == SignerRoleDepositWallet || role == SignerRoleTreasury
}

// SourceSignerIdentity is the exact, secret-free identity frozen before signing.
// SourceAddress is always the address that signs (the treasury for a treasury
// role); DepositWalletID and EVMSweepItemID identify the item in both roles.
// The struct is compared whole to detect drift, so every field must stay
// comparable.
type SourceSignerIdentity struct {
	Role            SignerRole
	ProjectID       uuid.UUID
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

// ResolvedSourceSigner contains a signer plus resolver-owned, secret-free key
// evidence suitable for persistence. Neither field may contain key material.
type ResolvedSourceSigner struct {
	signer             withdrawal.TransactionSigner
	signerKeyReference string
	signerKeyVersion   string
}

// NewResolvedSourceSigner validates a signer and its structured, secret-free
// key evidence. The signer remains opaque outside this package.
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

// SourceSignerResolver resolves only the exact frozen source identity. A
// production implementation must re-check every field before returning.
type SourceSignerResolver interface {
	ResolveSourceSigner(context.Context, SourceSignerIdentity) (ResolvedSourceSigner, error)
}

// PersistedNativeTransfer contains the immutable native-transfer plan loaded
// from durable storage.
type PersistedNativeTransfer struct {
	Plan models.EVMSweepNativePlan
}

// PersistedERC20Transfer is one immutable ERC-20 plan and its complete leg set
// (one leg, or two when the treasury must fund the source first). The whole set
// travels because the fee rule spans it: the legs' maximums must sum to the
// aggregate actually held. SigningOrdinal names the leg being signed.
type PersistedERC20Transfer struct {
	Plan           models.EVMSweepERC20Plan
	Legs           []models.EVMSweepERC20PlanLeg
	SigningOrdinal int16
}

// signingLeg returns the leg being signed and its sibling, if any.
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

// SweepExecutionAuthority contains current values read under the execution
// store's locks. They are compared with immutable plan values before signing.
type SweepExecutionAuthority struct {
	ProjectID            uuid.UUID
	EVMSweepItemID       uuid.UUID
	ChainAssetID         uuid.UUID
	TreasuryAddress      string
	TokenContractAddress string
}

// PersistedTransferInput must select exactly one supported persisted transfer.
type PersistedTransferInput struct {
	Authority SweepExecutionAuthority
	Native    *PersistedNativeTransfer
	ERC20     *PersistedERC20Transfer
}

// SignedPersistedTransfer is immutable through its public API. It retains only
// signed public data and secret-free resolver evidence.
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

// SignPersistedTransfer validates the frozen identity and persisted plan,
// converts lowercase destinations to EIP-55 only at the builder boundary,
// builds one signed transaction, then checks its exact protocol identity.
// It never broadcasts or persists the transaction.
func SignPersistedTransfer(
	identity SourceSignerIdentity,
	input PersistedTransferInput,
	nonce uint64,
	resolved ResolvedSourceSigner,
) (SignedPersistedTransfer, error) {
	// EIP155Profile by name: this builds an evmoutbound.Request, so it is the
	// EVM family by construction.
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

// validSourceSignerIdentity checks a frozen custody identity against the family
// it belongs to. Both the replay-fence rule and the address shape come from the
// profile; an EVM literal here refused every Tron identity after the hold and
// node calls were already spent.
func validSourceSignerIdentity(
	profile ProtocolProfile,
	identity SourceSignerIdentity,
) bool {
	if !identity.Role.valid() ||
		identity.ProjectID == uuid.Nil || identity.BlockchainID == uuid.Nil ||
		identity.EVMSweepItemID == uuid.Nil || identity.DepositWalletID == uuid.Nil ||
		identity.WalletID == uuid.Nil || identity.WalletMetaID == uuid.Nil ||
		!validReplayFenceForProfile(profile, identity.EIP155ChainID) ||
		identity.CoinType >= firstHardenedSweepBIP32Index ||
		identity.WalletIndex >= firstHardenedSweepBIP32Index ||
		!profile.canonicalStoredAddress(identity.SourceAddress) {
		return false
	}
	// The treasury is the main wallet, which is index 0 by construction. A
	// treasury identity at any other index is not the treasury.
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

// signerEvidenceComponentPattern is the shape of a key reference component or
// key version. A component that looks like a bare secret (32+ hex or 48+
// base64url characters) is refused: key evidence names a key, never is one.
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
	// The role and the leg kind must agree. Either one alone decides who signs,
	// so a disagreement means one of them is describing a different leg.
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

// persistedGasTopUpRequest builds the treasury-signed native transfer that
// funds a deposit wallet for its own token transfer. Every value is
// cross-checked against a sibling row: the recipient must be the plan's source,
// the amount must equal the shortfall recomputed from the token leg's maximum
// fee, the two legs' fees must sum to the held aggregate, and the asset
// contract must be absent or the builder rewrites the recipient and burns gas.
func persistedGasTopUpRequest(
	identity SourceSignerIdentity,
	authority SweepExecutionAuthority,
	plan models.EVMSweepERC20Plan,
	legs []models.EVMSweepERC20PlanLeg,
	nonce uint64,
) (evmoutbound.Request, evmoutbound.ProtocolIdentity, bool) {
	// The replay fence is bound before validation. A plan with no fence must
	// never reach evmoutbound: a zero chain id signs bytes replayable on every
	// EVM chain. This is where a Tron plan leaking into the EVM path is caught.
	planChainID, planCarriesFence := plan.ReplayFence()
	if len(legs) != 2 {
		return evmoutbound.Request{}, evmoutbound.ProtocolIdentity{}, false
	}
	topUp, token := legs[0], legs[1]
	destination, destinationOK := canonicalLowerSweepAddressValue(plan.SourceAddress)
	value, valueOK := positiveAtomicAmount(topUp.ValueAtomic)

	if authority.ProjectID != identity.ProjectID ||
		authority.EVMSweepItemID != identity.EVMSweepItemID ||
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
		// The treasury signs, and it pays the plan's own source wallet.
		plan.TreasuryAddress != identity.SourceAddress ||
		plan.SourceAddress == identity.SourceAddress ||
		plan.TokenContractAddress == plan.TreasuryAddress ||
		!destinationOK || !valueOK {
		return evmoutbound.Request{}, evmoutbound.ProtocolIdentity{}, false
	}

	// The top-up leg's own shape, exactly as the planner writes it.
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

	// The sibling token leg, which is not being signed here but whose fee both
	// funds this transfer and bounds it.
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
	// The sibling's fee fields must themselves be well-formed, or an inflated
	// token fee inflates this payout by exactly that amount.
	sibling := evmoutbound.Request{GasLimit: uint64(token.GasLimit)}
	if !applyPersistedFee(
		&sibling, token.FeeMode, token.LegacyGasPriceAtomic,
		token.MaxPriorityFeeAtomic, token.MaxFeePerGasAtomic,
		token.MaximumFeeAtomic,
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
		// Never a contract call: a non-nil contract makes the builder rewrite
		// the recipient and zero the value.
		AssetContract: nil,
	}
	if !applyPersistedFee(
		&request, topUp.FeeMode, topUp.LegacyGasPriceAtomic,
		topUp.MaxPriorityFeeAtomic, topUp.MaxFeePerGasAtomic,
		topUp.MaximumFeeAtomic,
	) {
		return evmoutbound.Request{}, evmoutbound.ProtocolIdentity{}, false
	}
	return request, expectedProtocolIdentity(identity.SourceAddress, request), true
}

// sweepAggregateFeeMatches requires the plan's legs to account for exactly the
// aggregate maximum that was held. One leg means the aggregate is that leg;
// two mean it is their sum.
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
	// The replay fence is bound before validation. A plan with no fence must
	// never reach evmoutbound: a zero chain id signs bytes replayable on every
	// EVM chain. This is where a Tron plan leaking into the EVM path is caught.
	planChainID, planCarriesFence := plan.ReplayFence()
	destination, destinationOK := canonicalLowerSweepAddressValue(plan.DestinationAddress)
	amount, amountOK := positiveAtomicAmount(plan.AmountAtomic)
	if authority.ProjectID != identity.ProjectID ||
		authority.EVMSweepItemID != identity.EVMSweepItemID ||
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
	// The replay fence is bound before validation. A plan with no fence must
	// never reach evmoutbound: a zero chain id signs bytes replayable on every
	// EVM chain. This is where a Tron plan leaking into the EVM path is caught.
	planChainID, planCarriesFence := plan.ReplayFence()
	treasury, treasuryOK := canonicalLowerSweepAddressValue(plan.TreasuryAddress)
	contract, contractOK := canonicalLowerSweepAddressValue(plan.TokenContractAddress)
	amount, amountOK := positiveAtomicAmount(plan.TokenAmountAtomic)
	if authority.ProjectID != identity.ProjectID ||
		authority.EVMSweepItemID != identity.EVMSweepItemID ||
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

	// The token transfer is the last leg: ordinal 0 when the deposit wallet can
	// pay for itself, ordinal 1 when a gas top-up had to fund it first.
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
		// The aggregate is what the hold was sized from, so it must be split
		// across exactly the legs that exist — never charged twice to one.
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
) bool {
	if request == nil || request.GasLimit == 0 {
		return false
	}
	maximumValue, maximumOK := positiveAtomicAmount(maximum)
	if !maximumOK {
		return false
	}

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
