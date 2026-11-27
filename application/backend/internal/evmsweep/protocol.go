package evmsweep

import (
	"fiatless/internal/models"
	"fiatless/internal/sweeps"
)

// The engine's view of the sweep families internal/sweeps holds; each method is the family fact it names there.
type ProtocolProfile sweeps.ProtocolProfile

var (
	EIP155Profile = ProtocolProfile(sweeps.EIP155Profile)
	TronProfile   = ProtocolProfile(sweeps.TronProfile)
	SolanaProfile = ProtocolProfile(sweeps.SolanaProfile)
	XRPLProfile   = ProtocolProfile(sweeps.XRPLProfile)
)

var supportedProfiles = map[string]ProtocolProfile{
	EIP155Profile.Namespace: EIP155Profile,
	TronProfile.Namespace:   TronProfile,
	SolanaProfile.Namespace: SolanaProfile,
	XRPLProfile.Namespace:   XRPLProfile,
}

func profileFor(namespace string) (ProtocolProfile, error) {
	profile, err := sweeps.ProfileFor(namespace)
	return ProtocolProfile(profile), err
}

func (profile ProtocolProfile) family() sweeps.ProtocolProfile {
	return sweeps.ProtocolProfile(profile)
}

func validReplayFenceForProfile(profile ProtocolProfile, chainID int64) bool {
	if profile.Namespace == EIP155Profile.Namespace {
		return chainID > 0
	}
	return chainID == 0
}

func (profile ProtocolProfile) tokenAssetKey(contractAddress string) string {
	return profile.family().TokenAssetKey(contractAddress)
}

func (profile ProtocolProfile) canonicalAssetKey(assetKey string) bool {
	return profile.family().CanonicalAssetKey(assetKey)
}

func tokenStandardFor(profile ProtocolProfile) models.AssetStandard {
	return sweeps.TokenStandardFor(profile.family())
}

func (profile ProtocolProfile) addressExpression(column string) string {
	return profile.family().AddressExpression(column)
}

func (profile ProtocolProfile) canonicalStoredAddress(address string) bool {
	return profile.family().CanonicalStoredAddress(address)
}

func (profile ProtocolProfile) sameAddress(left, right string) bool {
	return profile.family().SameAddress(left, right)
}

func (profile ProtocolProfile) comparableAddress(address string) string {
	return profile.family().ComparableAddress(address)
}

func (profile ProtocolProfile) chainIDFrom(reference string) (int64, error) {
	return profile.family().ChainIDFrom(reference)
}

// Zero is stored as NULL: the column's CHECK is `> 0` and the pairing trigger keys on IS NULL.
func storedReplayFence(chainID int64) *int64 {
	if chainID == 0 {
		return nil
	}
	return &chainID
}

// By value: `left == right` on two *int64 compiles and compares addresses.
func sameOptionalFence(left, right *int64) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

// A deref-or-zero comparison would accept a NULL fence on an EVM row.
func sameReplayFence(stored *int64, derived int64) bool {
	if derived == 0 {
		return stored == nil
	}
	return stored != nil && *stored == derived
}

func (profile ProtocolProfile) validateChainCode(code, reference string) error {
	return profile.family().ValidateChainCode(code, reference)
}

func matchesPOSIX(pattern, value string) bool { return sweeps.MatchesPOSIX(pattern, value) }

func (profile ProtocolProfile) validAddress(address string) bool {
	return profile.family().ValidAddress(address)
}
