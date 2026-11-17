package evmsweep

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"

	"fiatless/internal/models"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

type identifiedKey struct{}

// Reservation asks each network's identity once a burst: the burst ends at any failed run, and the next asks again.
// Signing paths never carry it, so every leg that signs asks.
func identifyOncePerBurst(ctx context.Context) context.Context {
	return context.WithValue(ctx, identifiedKey{}, ctx.Value(burstKey{}))
}

// Runs check unless this burst's reservation already saw the network's node answer as itself.
func onceABurst(ctx context.Context, network uuid.UUID, check func() error) error {
	seen, _ := ctx.Value(identifiedKey{}).(*sync.Map)
	if seen != nil {
		if _, ok := seen.Load(network); ok {
			return nil
		}
	}
	if err := check(); err != nil {
		return err
	}
	if seen != nil {
		seen.Store(network, true)
	}
	return nil
}

// Selected, not filtered on: as WHERE clauses a family mismatch would read as zero rows.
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

// The treasury is selected raw: lower() on a base58 address matches nothing.
const networkIdentityColumns = `runtime.namespace AS namespace,
			       runtime.reference AS reference,
			       chain.code AS chain_code,
			       checkpoint.stream AS checkpoint_stream,
			       signer.main_address AS treasury_address`

// The only read-path check that the address family matches the network: the tables accept either.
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

// Constants emitted as literals, not bound: a variable row count would shift the argument list.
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

// Must match the CASE active_evm_address_lanes uses.
func familyAddressExpression(alias, column string) string {
	return "CASE WHEN " + alias + ".fold_case THEN lower(" + column +
		") ELSE " + column + " END"
}

func quoteSQLLiteral(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}

func (profile ProtocolProfile) custodyAddressColumns() string {
	const indent = "\n\t\t       "
	return profile.addressExpression("item.source_address") + " AS source_address," +
		indent + profile.addressExpression("wallet.address") + " AS wallet_address," +
		indent + profile.addressExpression("metadata.main_wallet") + " AS treasury_address"
}

// Takes no lock: callers that need the runtime identity stable take FOR SHARE in their main query.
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
	// Per family, not a flat list: an ERC-20 policy on Tron would encode a call the chain cannot run.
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

type sweepChainIDObservationNetwork[N any] struct {
	blockchainID uuid.UUID
	chainID      int64
	provider     string
	node         N
}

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

type sweepReferenceObservationNetwork[N any] struct {
	blockchainID uuid.UUID
	reference    string
	provider     string
	node         N
}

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
