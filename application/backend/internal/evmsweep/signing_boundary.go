package evmsweep

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"math/big"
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
	// ErrEVMSweepSigningFailed deliberately redacts signer and serialization
	// errors, which can contain provider or key-management details.
	ErrEVMSweepSigningFailed = errors.New("EVM sweep transaction signing failed")
)

// SignerRole names which key signs a leg. Almost every sweep leg is signed by
// the customer's deposit wallet; a gas top-up is signed by the treasury, which
// is a different key at a different derivation index.
//
// The zero value is deliberately invalid. If "" meant "deposit wallet", any
// construction site that was not updated would keep working and look correct,
// and the role check would silently never fire.
type SignerRole string

const (
	SignerRoleDepositWallet SignerRole = "deposit_wallet_source"
	SignerRoleTreasury      SignerRole = "treasury"
)

func (role SignerRole) valid() bool {
	return role == SignerRoleDepositWallet || role == SignerRoleTreasury
}

// SourceSignerIdentity is the exact, secret-free source identity frozen before
// signing. SourceAddress is a canonical lowercase EVM address, and it is always
// the address that signs — for a treasury role that is the treasury, not the
// deposit wallet. DepositWalletID and EVMSweepItemID stay populated in both
// roles: they identify which item the leg belongs to, not who signs it.
//
// The struct is compared whole (execution_prepare.go) to detect drift between
// the identity a key was resolved for and the identity being signed against, so
// every field here must remain comparable.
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

// PersistedERC20Transfer contains one immutable ERC-20 plan and its COMPLETE
// persisted leg set — one leg when the deposit wallet can pay for its own
// transfer, two when the treasury must fund it first.
//
// The whole set is carried even though only one leg is being signed, because
// the fee rule spans it: each leg's maximum must sum to the plan's aggregate,
// which is the amount actually held. Checking a leg in isolation would let the
// two legs split the aggregate arbitrarily and overdraw the hold between them.
//
// SigningOrdinal names the leg this signing is for.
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
	// EIP155Profile by name, not by lookup: this function builds an
	// evmoutbound.Request and signs it with an EVM key, so it is the EVM family
	// by construction and a profile parameter would only invite a caller to pass
	// a different one.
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
// it belongs to.
//
// # Why the profile is a parameter
//
// It used to demand `EIP155ChainID > 0` and a lowercase 0x address, both of
// which are false for every Tron identity that exists. Migrations 34-36 made the
// sweep tables chain-neutral and readExecutionCustody learned the family rule
// (`(ChainID > 0) == (namespace is eip155)`), but this last gate kept the EVM
// assumption — so every Tron sweep signing attempt was refused here, as
// ErrExecutionSigning, after the reservation had already taken a fee hold and a
// node round trip. The lane ran its full schedule, planned, reserved, and swept
// nothing, forever.
//
// It was invisible for the usual reason: the failure arrives as an ordinary
// worker error, and a lane that refuses every leg looks exactly like a lane with
// nothing to sign.
//
// Both rules are now asked of the profile. On EIP-155 the answers are identical
// to the old literals — validReplayFenceForProfile returns `chainID > 0`, and
// EIP155Profile.canonicalStoredAddress is canonicalLowerSweepAddress plus a burn
// -address refusal — so nothing about the EVM path moves.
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

func validSignerEvidenceComponent(value string) bool {
	if value == "" || len(value) > 64 || value == "." || value == ".." ||
		!asciiAlphaNumeric(value[0]) || !asciiAlphaNumeric(value[len(value)-1]) {
		return false
	}
	for index := range len(value) {
		character := value[index]
		if !asciiAlphaNumeric(character) && character != '-' &&
			character != '_' && character != '.' {
			return false
		}
	}
	lower := strings.ToLower(value)
	for _, marker := range []string{
		"secret", "private-key", "privatekey", "mnemonic", "seed-phrase",
		"seedphrase", "passphrase", "password", "credential", "api-key",
		"apikey", "access-token",
	} {
		if strings.Contains(lower, marker) {
			return false
		}
	}
	if len(value) >= 32 && allASCII(value, asciiHexadecimal) {
		return false
	}
	return len(value) < 48 || !allASCII(value, asciiBase64URL)
}

func asciiAlphaNumeric(character byte) bool {
	return character >= 'a' && character <= 'z' ||
		character >= '0' && character <= '9'
}

func asciiHexadecimal(character byte) bool {
	return character >= '0' && character <= '9' ||
		character >= 'a' && character <= 'f'
}

func asciiBase64URL(character byte) bool {
	return asciiAlphaNumeric(character) || character == '-' || character == '_'
}

func allASCII(value string, allowed func(byte) bool) bool {
	for index := range len(value) {
		if !allowed(value[index]) {
			return false
		}
	}
	return true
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
// funds a deposit wallet so it can pay for its own token transfer.
//
// Every value comes from immutable persisted rows and is cross-checked against
// a sibling, because each of them is a way to lose money quietly:
//
//   - the recipient must be the plan's source wallet, or the treasury pays a
//     stranger and the transaction still verifies;
//   - the amount must be exactly the shortfall recomputed from the token leg's
//     own maximum fee, so a tampered value_atomic cannot drain the treasury
//     into a deposit wallet;
//   - the two legs' maximum fees must sum to the plan aggregate, which is what
//     was actually held — checking a leg alone lets the pair overdraw the hold;
//   - the asset contract must be absent, or the builder rewrites the recipient
//     to the token contract, burns the gas, delivers no wei, and still produces
//     a transaction that every downstream verifier accepts.
func persistedGasTopUpRequest(
	identity SourceSignerIdentity,
	authority SweepExecutionAuthority,
	plan models.EVMSweepERC20Plan,
	legs []models.EVMSweepERC20PlanLeg,
	nonce uint64,
) (evmoutbound.Request, evmoutbound.ProtocolIdentity, bool) {
	// The EVM signer's replay fence, bound before validation so the comparison
	// below is a plain int64 one and the request cannot be built without it.
	//
	// A plan carrying NO fence is not an EVM plan and must never reach
	// evmoutbound. Its Request.ChainID would be zero, and a zero-chain-id
	// EIP-155 signature is valid on every EVM chain at once -- so the signed
	// bytes would be replayable across chains, which is the single worst outcome
	// available at this boundary. This is where a Tron plan that leaked into the
	// EVM signing path is caught.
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
	// The EVM signer's replay fence, bound before validation so the comparison
	// below is a plain int64 one and the request cannot be built without it.
	//
	// A plan carrying NO fence is not an EVM plan and must never reach
	// evmoutbound. Its Request.ChainID would be zero, and a zero-chain-id
	// EIP-155 signature is valid on every EVM chain at once -- so the signed
	// bytes would be replayable across chains, which is the single worst outcome
	// available at this boundary. This is where a Tron plan that leaked into the
	// EVM signing path is caught.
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
	// The EVM signer's replay fence, bound before validation so the comparison
	// below is a plain int64 one and the request cannot be built without it.
	//
	// A plan carrying NO fence is not an EVM plan and must never reach
	// evmoutbound. Its Request.ChainID would be zero, and a zero-chain-id
	// EIP-155 signature is valid on every EVM chain at once -- so the signed
	// bytes would be replayable across chains, which is the single worst outcome
	// available at this boundary. This is where a Tron plan that leaked into the
	// EVM signing path is caught.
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
