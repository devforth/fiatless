// Package provisioning seeds the per-network canonical configuration every
// chain's runtime reads at startup: the CAIP-2 runtime identity, allowlist
// revision 1 with its native asset, the count-based confirmation policy and
// head, and the asset lifecycle state. Nothing here is chain-specific.
//
// Migrations create only schema; these rows are provisioned by code. The
// seeder is idempotent (deterministic IDs, check-then-insert) and the
// immutable tables are only ever created when absent.
package provisioning

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"fiatless/internal/ledger"
	"fiatless/internal/models"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Fixed namespaces make the seeded UUIDs deterministic per network.
var (
	canonicalAssetNamespace     = uuid.MustParse("d5a7b3e2-1f04-4c6a-9b8d-3e2f1a0c7b64")
	confirmationPolicyNamespace = uuid.MustParse("a1b2c3d4-e5f6-4a7b-8c9d-0e1f2a3b4c5d")
)

const (
	nativeAssetKey     = "native"
	nativeIdentityJSON = `{"kind":"native"}`
	defaultOwner       = "fiatless-provisioning"
	activationReason   = "initial activation"
)

// Network is one network to provision. Namespace and Reference are its CAIP-2
// identity ("eip155"/"1", "tron"/"0x2b6653dc"); the native coin is resolved
// from the seeded blockchain rows.
type Network struct {
	BlockchainID          uuid.UUID
	Namespace             string
	Reference             string
	NativeDecimals        int
	RequiredConfirmations int64
	ProvisioningReason    string
	VerificationSource    string

	// Signer is the custody identity this network signs with. Optional, but
	// without it withdrawals cannot be admitted: chain_signer_bindings is an
	// inner join in their admission query.
	Signer *SignerBinding

	// SweepEnabled makes the native asset eligible for consolidation. Every
	// sweep claim query requires chain_asset_states.sweep_enabled, which
	// defaults to false.
	SweepEnabled bool

	// OperatorOwnsSweep creates the native sweep capability off and never
	// reconciles it: an operator grants it with a sweep policy. Bitcoin keeps
	// the reconcile, so its lane stays driven by BITCOIN_SWEEP_ENABLED.
	OperatorOwnsSweep bool
}

// provisionedSweep is the sweep capability provisioning itself may write.
func (network Network) provisionedSweep() bool {
	return network.SweepEnabled && !network.OperatorOwnsSweep
}

// DeriveCanonicalAssetID returns the deterministic id of a network's canonical
// asset for a stable asset key ("native", or an ERC-20 contract address).
func DeriveCanonicalAssetID(blockchainID uuid.UUID, assetKey string) uuid.UUID {
	return uuid.NewSHA1(canonicalAssetNamespace, []byte(blockchainID.String()+"|"+assetKey))
}

func deriveConfirmationPolicyID(blockchainID uuid.UUID, version int64) uuid.UUID {
	return ConfirmationPolicyID(blockchainID, version)
}

// ConfirmationPolicyID is the deterministic id of one confirmation policy
// version. Exported because provisioning is no longer the only writer: an
// operator raising or lowering a network's confirmation bar adds the next
// version through the console, and a second id convention would leave two
// policies claiming the same (blockchain, version).
func ConfirmationPolicyID(blockchainID uuid.UUID, version int64) uuid.UUID {
	return uuid.NewSHA1(
		confirmationPolicyNamespace,
		[]byte(blockchainID.String()+"|v"+strconv.FormatInt(version, 10)),
	)
}

// Seed provisions the canonical config rows for every network in one
// transaction; rows that already exist are left untouched.
func Seed(ctx context.Context, db *gorm.DB, networks []Network, owner string) error {
	if db == nil {
		return errors.New("canonical provisioning requires a database")
	}
	owner = firstNonBlank(owner, defaultOwner)
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for _, network := range networks {
			if err := seedNetwork(tx, network, owner); err != nil {
				return fmt.Errorf("seed canonical network %s (%s:%s): %w",
					network.BlockchainID, network.Namespace, network.Reference, err)
			}
		}
		return nil
	})
}

func seedNetwork(tx *gorm.DB, network Network, owner string) error {
	if network.BlockchainID == uuid.Nil {
		return errors.New("blockchain ID is required")
	}
	if !caip2Namespace.MatchString(network.Namespace) ||
		!caip2Reference.MatchString(network.Reference) {
		return fmt.Errorf("invalid CAIP-2 identity %q:%q", network.Namespace, network.Reference)
	}
	if network.RequiredConfirmations <= 0 {
		return errors.New("required confirmations must be positive")
	}
	if network.NativeDecimals <= 0 || network.NativeDecimals > 38 {
		return errors.New("native decimals must be between 1 and 38")
	}
	if strings.TrimSpace(network.ProvisioningReason) == "" {
		return errors.New("provisioning reason is required")
	}
	decimals := network.NativeDecimals
	provisioningReason := network.ProvisioningReason
	coinID, err := nativeCoinID(tx, network.BlockchainID)
	if err != nil {
		return err
	}
	now := time.Now().UTC().Truncate(time.Microsecond)

	// (a) CAIP-2 runtime identity. Immutable.
	if err := createIfAbsent(tx, &models.ChainRuntimeIdentity{}, "blockchain_id = ?", network.BlockchainID,
		&models.ChainRuntimeIdentity{
			BlockchainID: network.BlockchainID,
			Namespace:    network.Namespace,
			Reference:    network.Reference,
			ActivatedAt:  now, CreatedBy: owner, ChangeReason: provisioningReason, CreatedAt: now,
		}); err != nil {
		return fmt.Errorf("runtime identity: %w", err)
	}

	// (b)+(c) Allowlist revision 1 and its canonical native asset; the manifest
	// entry and the chain_assets row must agree or the snapshot loader refuses.
	assetID := DeriveCanonicalAssetID(network.BlockchainID, nativeAssetKey)
	manifest, contentHash, err := nativeManifest(assetID, decimals)
	if err != nil {
		return err
	}
	// chain_assets.registered_revision is an FK into asset_allowlist_revisions.
	if err := createIfAbsent(tx, &models.AssetAllowlistRevision{}, "blockchain_id = ? AND revision = ?", network.BlockchainID, 1,
		&models.AssetAllowlistRevision{
			BlockchainID: network.BlockchainID, Revision: 1, Manifest: datatypes.JSON(manifest),
			AssetCount: 1, ContentHash: contentHash, CreatedBy: owner, ActivatedAt: now, CreatedAt: now,
		}); err != nil {
		return fmt.Errorf("allowlist revision: %w", err)
	}
	if err := createIfAbsent(tx, &models.CanonicalAsset{}, "id = ?", assetID,
		&models.CanonicalAsset{
			ID: assetID, CoinID: coinID, BlockchainID: network.BlockchainID,
			AssetKey: nativeAssetKey, Standard: models.AssetStandardNative,
			AmountModel: ledger.AmountModelAtomicInteger, Decimals: &decimals,
			Identity: datatypes.JSON([]byte(nativeIdentityJSON)), RegisteredRevision: 1,
			CreatedAt: now, UpdatedAt: now,
		}); err != nil {
		return fmt.Errorf("canonical native asset: %w", err)
	}

	// (d) Asset lifecycle state: the native asset is created active at genesis
	// position with deposits and withdrawals enabled.
	verifiedPosition := int64(0)
	verification := network.VerificationSource
	if strings.TrimSpace(verification) == "" {
		verification = "provisioning"
	}
	if err := createIfAbsent(tx, &models.ChainAssetState{}, "chain_asset_id = ?", assetID,
		&models.ChainAssetState{
			ChainAssetID: assetID, BlockchainID: network.BlockchainID,
			State:          models.ChainAssetStateActive,
			DepositEnabled: true, WithdrawEnabled: true,
			SweepEnabled:      network.provisionedSweep(),
			AllowlistRevision: 1, VerifiedPosition: &verifiedPosition,
			Verification: datatypes.JSON(verificationJSON(verification)),
			CreatedAt:    now, UpdatedAt: now,
		}); err != nil {
		return fmt.Errorf("asset lifecycle state: %w", err)
	}
	// An existing row keeps its sweep_enabled otherwise; see reconcileSweepCapability.
	// Skipped entirely where the operator owns the capability: see OperatorOwnsSweep.
	if !network.OperatorOwnsSweep {
		if err := reconcileSweepCapability(tx, assetID, network.SweepEnabled); err != nil {
			return fmt.Errorf("asset sweep capability: %w", err)
		}
	}
	if err := repairPinnedNativeAsset(tx, assetID, network, verifiedPosition, verification, now); err != nil {
		return fmt.Errorf("native asset lifecycle repair: %w", err)
	}

	if err := seedSignerBinding(tx, network.BlockchainID, network.Signer, owner); err != nil {
		return err
	}

	// (e)+(f) Count-based confirmation policy version 1 and its active head.
	policyID := deriveConfirmationPolicyID(network.BlockchainID, 1)
	required := network.RequiredConfirmations
	if err := createIfAbsent(tx, &models.ConfirmationPolicy{}, "blockchain_id = ? AND version = ?", network.BlockchainID, 1,
		&models.ConfirmationPolicy{
			ID: policyID, BlockchainID: network.BlockchainID, Version: 1,
			Mode: models.ConfirmationPolicyModeCount, RequiredConfirmationCount: &required,
			CreatedBy: owner, ChangeReason: provisioningReason, ActivatedAt: now, CreatedAt: now,
		}); err != nil {
		return fmt.Errorf("confirmation policy: %w", err)
	}
	if err := createIfAbsent(tx, &models.ConfirmationPolicyHead{}, "blockchain_id = ?", network.BlockchainID,
		&models.ConfirmationPolicyHead{
			BlockchainID: network.BlockchainID, PolicyID: policyID, PolicyVersion: 1,
			ActivatedBy: owner, ActivationReason: activationReason,
			ActivatedAt: now, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
		return fmt.Errorf("confirmation policy head: %w", err)
	}
	return nil
}

// nativeManifest builds the one-entry allowlist manifest for the native asset
// and its content hash. The field set must match the runtime's manifestEntry
// exactly: the loader decodes with DisallowUnknownFields.
func nativeManifest(assetID uuid.UUID, decimals int) (manifest []byte, contentHash string, err error) {
	entry := struct {
		AssetID     uuid.UUID       `json:"asset_id"`
		AssetKey    string          `json:"asset_key"`
		Standard    string          `json:"standard"`
		AmountModel string          `json:"amount_model"`
		Decimals    int             `json:"decimals"`
		Identity    json.RawMessage `json:"identity"`
	}{
		AssetID: assetID, AssetKey: nativeAssetKey,
		Standard: string(models.AssetStandardNative), AmountModel: string(ledger.AmountModelAtomicInteger),
		Decimals: decimals, Identity: json.RawMessage(nativeIdentityJSON),
	}
	manifest, err = json.Marshal([]any{entry})
	if err != nil {
		return nil, "", fmt.Errorf("marshal native manifest: %w", err)
	}
	sum := sha256.Sum256(manifest)
	return manifest, hex.EncodeToString(sum[:]), nil
}

// nativeCoinID resolves the network's native coin from the seeded
// blockchain/chain rows.
func nativeCoinID(tx *gorm.DB, blockchainID uuid.UUID) (uuid.UUID, error) {
	var blockchain models.Blockchain
	if err := tx.First(&blockchain, "id = ?", blockchainID).Error; err != nil {
		return uuid.Nil, fmt.Errorf("load blockchain: %w", err)
	}
	var chain models.Chain
	if err := tx.First(&chain, "id = ?", blockchain.ChainID).Error; err != nil {
		return uuid.Nil, fmt.Errorf("load chain: %w", err)
	}
	if chain.NativeCoinID == nil || *chain.NativeCoinID == uuid.Nil {
		return uuid.Nil, errors.New("chain has no native coin")
	}
	return *chain.NativeCoinID, nil
}

// repairPinnedNativeAsset promotes a native asset that a pre-v1 database left
// at 'pending_validation', which createIfAbsent would otherwise keep inert
// forever. It is narrow: only the NATIVE asset, only from 'pending_validation',
// and only to the state seeding would have created; a quarantined or rejected
// asset is somebody's decision.
func repairPinnedNativeAsset(
	tx *gorm.DB,
	assetID uuid.UUID,
	network Network,
	verifiedPosition int64,
	verification string,
	now time.Time,
) error {
	result := tx.Exec(`
		UPDATE chain_asset_states
		   SET state = 'active', reason_code = NULL,
		       deposit_enabled = true, withdraw_enabled = true, sweep_enabled = ?,
		       verified_position = COALESCE(verified_position, ?),
		       verification = ?::jsonb, updated_at = ?
		 WHERE chain_asset_id = ? AND blockchain_id = ?
		   AND state = 'pending_validation'
		   AND EXISTS (
		       SELECT 1 FROM chain_assets
		        WHERE id = chain_asset_states.chain_asset_id
		          AND standard = 'native'
		   )
	`, network.provisionedSweep(), verifiedPosition,
		string(verificationJSON(verification)), now,
		assetID, network.BlockchainID)
	return result.Error
}

// createIfAbsent inserts the row (the last argument) only when no record
// matches the query. probe must be a pointer to a zero value of the model type.
// It never updates, so it is safe for tables protected by immutability triggers.
func createIfAbsent(tx *gorm.DB, probe any, query string, args ...any) error {
	row := args[len(args)-1]
	whereArgs := args[:len(args)-1]
	err := tx.Where(query, whereArgs...).First(probe).Error
	if err == nil {
		return nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	return tx.Omit(clause.Associations).Create(row).Error
}

// caip2Namespace and caip2Reference mirror the database CHECK constraints.
var (
	caip2Namespace = regexp.MustCompile(`^[-a-z0-9]{3,8}$`)
	caip2Reference = regexp.MustCompile(`^[-_a-zA-Z0-9]{1,32}$`)
)

func verificationJSON(source string) []byte {
	encoded, err := json.Marshal(map[string]string{"source": source})
	if err != nil {
		return []byte(`{"source":"provisioning"}`)
	}
	return encoded
}

func firstNonBlank(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

// reconcileSweepCapability brings an existing asset state's sweep_enabled in
// line with configuration: the flag has no other writer, so leaving it alone
// would keep it false forever. deposit_enabled and withdraw_enabled are NOT
// reconciled: admission and quarantine own them, and a restart must not reopen
// an asset an operator closed. Scoped to active assets because
// ck_chain_asset_states_capabilities forbids capabilities on any other state.
func reconcileSweepCapability(tx *gorm.DB, assetID uuid.UUID, enabled bool) error {
	result := tx.Model(&models.ChainAssetState{}).
		Where("chain_asset_id = ? AND state = ? AND sweep_enabled <> ?",
			assetID, models.ChainAssetStateActive, enabled).
		Updates(map[string]any{
			"sweep_enabled": enabled,
			"updated_at":    gorm.Expr("CURRENT_TIMESTAMP"),
		})
	if result.Error != nil {
		return fmt.Errorf("set sweep_enabled=%t on asset %s: %w", enabled, assetID, result.Error)
	}
	return nil
}
