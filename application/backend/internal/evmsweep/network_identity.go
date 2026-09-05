package evmsweep

import (
	"fmt"
	"sort"
	"strings"

	"fiatless/internal/models"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// NetworkIdentity is the chain-family evidence a candidate query selects rather
// than filters on. The bound blockchain_id chooses the row; family predicates
// only assert its shape, and as WHERE clauses a mismatch returned zero rows and
// one generic policy-drift error whatever went wrong. Checked here, a family
// mismatch says so. The checkpoint stream is handled the same way: two streams
// yield two rows and the caller's RowsAffected check refuses.
type NetworkIdentity struct {
	Namespace         string               `gorm:"column:namespace"`
	Reference         string               `gorm:"column:reference"`
	ChainCode         string               `gorm:"column:chain_code"`
	CheckpointStream  string               `gorm:"column:checkpoint_stream"`
	TreasuryAddress   string               `gorm:"column:treasury_address"`
	AssetStandard     models.AssetStandard `gorm:"column:standard"`
	AssetDecimals     *int                 `gorm:"column:decimals"`
	AssetKey          string               `gorm:"column:asset_key"`
	AllowlistRevision int64                `gorm:"column:allowlist_revision"`
}

// networkIdentityColumns is the SELECT list fragment a candidate query shares.
// The treasury address is selected raw: lower() on a base58check address yields
// a string no address equals, so a folded value matches nothing.
const networkIdentityColumns = `runtime.namespace AS namespace,
			       runtime.reference AS reference,
			       chain.code AS chain_code,
			       checkpoint.stream AS checkpoint_stream,
			       signer.main_address AS treasury_address`

// resolveProfile validates the selected identity against its family and returns
// the profile plus the EIP-155 replay fence (zero off EIP-155). The sweep tables
// accept an address of either family, so this is the only read-path check that
// the address family matches the network.
func (identity NetworkIdentity) resolveProfile() (ProtocolProfile, int64, error) {
	profile, err := profileFor(identity.Namespace)
	if err != nil {
		return ProtocolProfile{}, 0, err
	}
	if !matchesPOSIX(profile.ReferencePattern, identity.Reference) {
		return ProtocolProfile{}, 0, fmt.Errorf(
			"%w: runtime reference %q is not a %s reference",
			ErrPolicyDrift, identity.Reference, profile.Namespace,
		)
	}
	if err := profile.validateChainCode(identity.ChainCode, identity.Reference); err != nil {
		return ProtocolProfile{}, 0, err
	}
	if identity.CheckpointStream != profile.CheckpointStream {
		return ProtocolProfile{}, 0, fmt.Errorf(
			"%w: %s network is gated on checkpoint stream %q, not %q",
			ErrPolicyDrift, profile.Namespace,
			profile.CheckpointStream, identity.CheckpointStream,
		)
	}
	chainID, err := profile.chainIDFrom(identity.Reference)
	if err != nil {
		return ProtocolProfile{}, 0, err
	}
	return profile, chainID, nil
}

// treasury returns the treasury address in this chain's comparison form after
// validating the raw stored value. Validate first, then fold: folding first
// would launder an invalid mixed-case EVM value and corrupt a valid Tron one.
func (identity NetworkIdentity) treasury(profile ProtocolProfile) (string, error) {
	folded := profile.comparableAddress(identity.TreasuryAddress)
	if !profile.validAddress(folded) {
		return "", fmt.Errorf(
			"%w: treasury address is not a valid %s address",
			ErrPolicyDrift, profile.Namespace,
		)
	}
	if folded == profile.BurnAddress {
		return "", fmt.Errorf(
			"%w: treasury address is the %s burn address",
			ErrPolicyDrift, profile.Namespace,
		)
	}
	return folded, nil
}

// familyJoinSQL renders a join against every supported family's facts, for the
// queries that scan sessions across networks and cannot resolve one profile up
// front; a fixed-literal predicate there would fail a foreign-family session for
// policy drift. The values are package constants emitted as literals: the row
// count varies with the family set, and interleaving them with bound arguments
// is how an argument list shifts by one.
func familyJoinSQL(alias string) string {
	names := make([]string, 0, len(supportedProfiles))
	for namespace := range supportedProfiles {
		names = append(names, namespace)
	}
	// Sorted so the emitted SQL is byte-stable for the plan cache.
	sort.Strings(names)
	rows := make([]string, 0, len(names))
	for _, namespace := range names {
		profile := supportedProfiles[namespace]
		rows = append(rows, fmt.Sprintf("(%s, %s, %s, %s, %t)",
			quoteSQLLiteral(profile.Namespace),
			quoteSQLLiteral(profile.ReferencePattern),
			quoteSQLLiteral(profile.ChainCodePattern),
			quoteSQLLiteral(profile.BurnAddress),
			profile.FoldAddressCase,
		))
	}
	return "JOIN (VALUES\n\t\t              " +
		strings.Join(rows, ",\n\t\t              ") +
		"\n\t\t          ) AS " + alias +
		"(namespace, reference_pattern, chain_code_pattern, burn_address, fold_case)\n" +
		"\t\t            ON " + alias + ".namespace = runtime.namespace"
}

// familyStreamJoinSQL is familyJoinSQL for the one subquery that needs only the
// checkpoint stream and joins its runtime identity under a different alias.
func familyStreamJoinSQL(alias, runtimeAlias string) string {
	names := make([]string, 0, len(supportedProfiles))
	for namespace := range supportedProfiles {
		names = append(names, namespace)
	}
	sort.Strings(names)
	rows := make([]string, 0, len(names))
	for _, namespace := range names {
		profile := supportedProfiles[namespace]
		rows = append(rows, fmt.Sprintf("(%s, %s)",
			quoteSQLLiteral(profile.Namespace),
			quoteSQLLiteral(profile.CheckpointStream),
		))
	}
	return "JOIN (VALUES\n\t\t              " +
		strings.Join(rows, ",\n\t\t              ") +
		"\n\t\t          ) AS " + alias + "(namespace, checkpoint_stream)\n" +
		"\t\t            ON " + alias + ".namespace = " + runtimeAlias + ".namespace"
}

// familyAddressExpression renders an address column in the comparison form the
// joined family dictates, the same CASE active_evm_address_lanes uses.
func familyAddressExpression(alias, column string) string {
	return "CASE WHEN " + alias + ".fold_case THEN lower(" + column +
		") ELSE " + column + " END"
}

// quoteSQLLiteral single-quotes a package constant, doubling any apostrophe so
// a constant that grows one breaks loudly.
func quoteSQLLiteral(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}

// custodyAddressColumns renders the three-address SELECT list every
// custody-reading query shares, in this chain's comparison form. A folded
// SELECT is worse than a folded WHERE: it returns a row carrying a value that
// is not an address, which is then written into a plan and never matches.
func (profile ProtocolProfile) custodyAddressColumns() string {
	const indent = "\n\t\t       "
	return profile.addressExpression("item.source_address") + " AS source_address," +
		indent + profile.addressExpression("wallet.address") + " AS wallet_address," +
		indent + profile.addressExpression("metadata.main_wallet") + " AS treasury_address"
}

// readNetworkProfile resolves a blockchain's family before a query whose SQL
// text depends on it: a predicate like `<treasury column> = ?` must fold both
// sides the same way, so callers build it through
// ProtocolProfile.addressExpression. It takes no lock; callers that need the
// runtime identity held stable take FOR SHARE on it in their main query.
func readNetworkProfile(
	tx *gorm.DB, blockchainID uuid.UUID,
) (ProtocolProfile, string, error) {
	var row struct {
		Namespace string `gorm:"column:namespace"`
		Reference string `gorm:"column:reference"`
	}
	result := tx.Raw(`
		SELECT runtime.namespace, runtime.reference
		  FROM chain_runtime_identities AS runtime
		 WHERE runtime.blockchain_id = ?
	`, blockchainID).Scan(&row)
	if result.Error != nil {
		return ProtocolProfile{}, "", fmt.Errorf(
			"read sweep network runtime identity: %w", result.Error,
		)
	}
	// Exactly one: a blockchain with two runtime identities has no single family.
	if result.RowsAffected != 1 {
		return ProtocolProfile{}, "", fmt.Errorf(
			"%w: blockchain has %d runtime identities, want exactly 1",
			ErrPolicyDrift, result.RowsAffected,
		)
	}
	profile, err := profileFor(row.Namespace)
	if err != nil {
		return ProtocolProfile{}, "", err
	}
	if !matchesPOSIX(profile.ReferencePattern, row.Reference) {
		return ProtocolProfile{}, "", fmt.Errorf(
			"%w: runtime reference %q is not a %s reference",
			ErrPolicyDrift, row.Reference, profile.Namespace,
		)
	}
	return profile, row.Reference, nil
}

// resolvePolicy is the whole read-path check in one call: family, shapes,
// treasury, asset sweepability, and the deployment policy for the pair.
func (identity NetworkIdentity) resolvePolicy(
	policies PolicySet,
) (ProtocolProfile, AssetPolicy, string, string, error) {
	profile, _, err := identity.resolveProfile()
	if err != nil {
		return ProtocolProfile{}, AssetPolicy{}, "", "", err
	}
	treasury, err := identity.treasury(profile)
	if err != nil {
		return ProtocolProfile{}, AssetPolicy{}, "", "", err
	}
	// Checked against the family, not a flat list: an ERC-20 policy on Tron
	// would encode a contract call the chain cannot execute.
	if !sweepableStandards[identity.AssetStandard][profile.Namespace] {
		return ProtocolProfile{}, AssetPolicy{}, "", "", fmt.Errorf(
			"%w: asset standard %q is not sweepable on %s",
			ErrPolicyUnavailable, identity.AssetStandard, profile.Namespace,
		)
	}
	policy, digest, err := policies.resolve(
		profile.Namespace, identity.Reference, identity.AssetKey,
		identity.AssetStandard, identity.AssetDecimals,
	)
	if err != nil {
		return ProtocolProfile{}, AssetPolicy{}, "", "", err
	}
	return profile, policy, digest, treasury, nil
}

// sweepChainIDObservationNetwork binds one admitted database network,
// identified by its EIP-155 chain id, to one provider/read-only-node pair.
// NativeObservationNetwork and ERC20ObservationNetwork are aliases of it; the
// account-model chains have no chain id, see sweepReferenceObservationNetwork.
type sweepChainIDObservationNetwork[N any] struct {
	blockchainID uuid.UUID
	chainID      int64
	provider     string
	node         N
}

// newSweepChainIDObservationNetwork validates and builds the shape above; the
// caller supplies its own "invalid network" error.
func newSweepChainIDObservationNetwork[N any](
	blockchainID uuid.UUID, chainID int64, provider string, node N, invalid error,
) (sweepChainIDObservationNetwork[N], error) {
	provider = strings.TrimSpace(provider)
	if blockchainID == uuid.Nil || chainID <= 0 || nilInterface(node) ||
		!validObservationProvider(provider) {
		return sweepChainIDObservationNetwork[N]{}, invalid
	}
	return sweepChainIDObservationNetwork[N]{
		blockchainID: blockchainID, chainID: chainID, provider: provider, node: node,
	}, nil
}

// sweepReferenceObservationNetwork binds one admitted database network,
// identified by its CAIP-2 reference, to one provider/read-only-node pair. The
// Tron, Solana and XRPL observation networks are aliases of it: identity is
// checked against the reference the node reports at read time.
type sweepReferenceObservationNetwork[N any] struct {
	blockchainID uuid.UUID
	reference    string
	provider     string
	node         N
}

// newSweepReferenceObservationNetwork validates and builds the shape above
// against the profile's reference pattern.
func newSweepReferenceObservationNetwork[N any](
	blockchainID uuid.UUID, profile ProtocolProfile, reference, provider string, node N,
) (sweepReferenceObservationNetwork[N], error) {
	provider = strings.TrimSpace(provider)
	if blockchainID == uuid.Nil || nilInterface(node) || !validObservationProvider(provider) {
		return sweepReferenceObservationNetwork[N]{}, fmt.Errorf(
			"invalid %s sweep observation network", profile.Namespace,
		)
	}
	if !matchesPOSIX(profile.ReferencePattern, reference) {
		return sweepReferenceObservationNetwork[N]{}, fmt.Errorf(
			"%q is not a valid %s runtime reference", reference, profile.Namespace,
		)
	}
	return sweepReferenceObservationNetwork[N]{
		blockchainID: blockchainID, reference: reference, provider: provider, node: node,
	}, nil
}
