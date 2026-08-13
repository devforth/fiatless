package evmsweep

import (
	"fmt"
	"sort"
	"strings"

	"fiatless/internal/models"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// NetworkIdentity is the chain-family evidence every candidate query now selects
// instead of filtering on.
//
// The distinction matters. `runtime.namespace = 'eip155'` and
// `lower(signer.main_address) ~ '^0x[0-9a-f]{40}$'` were written as WHERE
// clauses, but neither of them chooses WHICH row to read -- the bound
// blockchain_id does that. They only assert that the row found has the expected
// shape. As WHERE clauses, a mismatch returns zero rows, and every caller then
// reports the same generic policy-drift error whatever actually went wrong: a
// halted scanner, a disabled asset, a stale allowlist revision, or a network
// from the wrong family. Selecting the values and checking them here means a
// family mismatch says so.
//
// The one predicate that genuinely selects is the checkpoint stream, since a
// blockchain could in principle carry more than one. It is handled the same way
// on purpose: reading it and asserting it matches the profile fails closed
// (two streams yield two rows and the caller's RowsAffected check refuses)
// while still naming the fault when the stream is simply the wrong one.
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

// networkIdentityColumns is the SELECT list fragment every candidate query
// shares. Holding it in one place is what stops the nine queries drifting into
// nine slightly different ideas of what identifies a network.
//
// Note that the treasury address is selected RAW. Folding it in SQL was the
// original bug: `lower()` on a base58check address yields a string that is not
// an address and that no other predicate can ever equal, so the fold does not
// fail loudly, it matches nothing.
const networkIdentityColumns = `runtime.namespace AS namespace,
			       runtime.reference AS reference,
			       chain.code AS chain_code,
			       checkpoint.stream AS checkpoint_stream,
			       signer.main_address AS treasury_address`

// resolveProfile validates the selected identity against its family and returns
// the profile plus the EIP-155 replay fence (zero off EIP-155).
//
// Every check here was previously a SQL predicate. None of them is redundant
// with the schema: the sweep tables accept an address of either family since
// migration 34, so nothing in the database stops a Tron address being written
// into a plan for an EVM network. This is the only place that pairing is
// checked on the read path.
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

// treasury returns the treasury address in this chain's canonical comparison
// form, having first proved it is a valid address of the family.
//
// The order is deliberate: validate the raw stored value, THEN fold. Folding
// first would turn an invalid mixed-case value into a valid-looking lowercase
// one on EVM, and on Tron would corrupt a valid address into an invalid one
// before the check could catch it.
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

// familyJoinSQL renders a join against every supported family's facts, so one
// query can be correct across families in a single pass.
//
// Some queries scan sessions across networks and cannot resolve a single profile
// up front. Their family predicates were fixed literals, which did not merely
// skip a foreign-family row -- in finalizeOneAuthoritativeDriftSession the
// literals sit inside a NOT EXISTS testing whether a session's authority still
// holds, so a Tron session would look like it had LOST its authority and be
// failed for policy drift. Failing sessions on the wrong chain is worse than
// ignoring them.
//
// The values are this package's own compile-time constants, never caller input.
// They are emitted as literals rather than bound because the row count varies
// with the number of supported families and interleaving that with each query's
// own arguments is how an argument list silently shifts by one.
func familyJoinSQL(alias string) string {
	names := make([]string, 0, len(supportedProfiles))
	for namespace := range supportedProfiles {
		names = append(names, namespace)
	}
	// Sorted so the emitted SQL is byte-stable: an unstable query string defeats
	// PostgreSQL's plan cache and makes the statement unrecognisable in logs.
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
// joined family dictates. This is the same CASE the schema itself uses in
// active_evm_address_lanes, deliberately: one shape of solution for one problem
// means a reader who has understood the view has understood this too.
func familyAddressExpression(alias, column string) string {
	return "CASE WHEN " + alias + ".fold_case THEN lower(" + column +
		") ELSE " + column + " END"
}

// quoteSQLLiteral single-quotes a literal. The inputs are package constants, so
// this exists to keep the emitted SQL well-formed rather than to defend a trust
// boundary -- but it doubles the quote anyway, because a constant that later
// grows an apostrophe should break loudly at the wrong place, not silently.
func quoteSQLLiteral(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}

// custodyAddressColumns renders the three-address SELECT list that every
// custody-reading query in this package shares, in this chain's comparison form.
//
// These were written as `lower(item.source_address) AS source_address` and so on.
// The fold was correct for EVM and is silent corruption for Tron: it does not
// produce a differently-cased address, it produces a string that is not an
// address at all -- so the value would be written into a plan, compared against
// the ledger's exact spelling, and never match. Unlike a folded WHERE clause,
// which at least returns no rows, a folded SELECT returns a row carrying a
// wrong value.
func (profile ProtocolProfile) custodyAddressColumns() string {
	const indent = "\n\t\t       "
	return profile.addressExpression("item.source_address") + " AS source_address," +
		indent + profile.addressExpression("wallet.address") + " AS wallet_address," +
		indent + profile.addressExpression("metadata.main_wallet") + " AS treasury_address"
}

// readNetworkProfile resolves a blockchain's family before a query that has to
// be BUILT differently per family.
//
// Most identity checks can be done after the fact, on selected columns. A
// predicate that genuinely selects -- `<treasury column> = ?`, where the fold
// applied to the column must match the fold applied to the parameter -- cannot,
// because the SQL text itself depends on the answer. Those callers resolve the
// profile first and then build the predicate through
// ProtocolProfile.addressExpression, so the two sides can never disagree.
//
// It deliberately does NOT lock. Callers that need the runtime identity held
// stable across their transaction already take FOR SHARE on it in their main
// query; this read only decides which SQL to emit.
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
	// Exactly one, not "at least one". A blockchain carrying two runtime
	// identities has no single family, and picking either would decide the
	// address fold by row order.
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
	// The asset standard was `asset.standard IN ('native','evm_erc20')` in SQL.
	// It is checked here against the FAMILY, not against a flat list: an ERC-20
	// policy on Tron would encode an EVM contract call for a chain that cannot
	// execute it.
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
//
// NativeObservationNetwork and ERC20ObservationNetwork are aliases of this
// generic, instantiated on their own read-only RPC interface: the two were
// two byte-identical struct definitions and constructors, verified field by
// field before being collapsed. Tron, Solana and XRPL do NOT share this shape
// -- none of the three has a chain id -- so they are not folded in here; see
// sweepReferenceObservationNetwork.
type sweepChainIDObservationNetwork[N any] struct {
	blockchainID uuid.UUID
	chainID      int64
	provider     string
	node         N
}

// newSweepChainIDObservationNetwork validates and builds the shape above. The
// caller supplies its own "invalid network" error so NativeObservationNetwork
// and ERC20ObservationNetwork keep their existing exact wording.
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
// identified by its CAIP-2 reference rather than a chain id, to one
// provider/read-only-node pair.
//
// TronObservationNetwork, SolanaObservationNetwork and XRPLObservationNetwork
// are aliases of this generic, instantiated on their own read-only RPC
// interface: the three were verified field by field to be the same shape --
// none of the three families has a chain id, so identity is checked against
// the reference the node itself reports at read time, matched here at
// construction against the profile's own pattern.
type sweepReferenceObservationNetwork[N any] struct {
	blockchainID uuid.UUID
	reference    string
	provider     string
	node         N
}

// newSweepReferenceObservationNetwork validates and builds the shape above,
// reading the reference pattern from the passed profile instead of a
// per-chain constant so Tron, Solana and XRPL construction all run the
// identical check.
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
