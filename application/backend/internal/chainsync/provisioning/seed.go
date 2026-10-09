// Package provisioning idempotently seeds each network's canonical config rows.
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

	"fiatless/internal/dbclock"
	"fiatless/internal/ledger"
	"fiatless/internal/models"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Never change these: the seeded UUIDs derive from them.
var (
	canonicalAssetNamespace     = uuid.MustParse("d5a7b3e2-1f04-4c6a-9b8d-3e2f1a0c7b64")
	confirmationPolicyNamespace = uuid.MustParse("a1b2c3d4-e5f6-4a7b-8c9d-0e1f2a3b4c5d")
)

const (
	nativeAssetKey     = "native"
	nativeIdentityJSON = `{"kind":"native"}`
	defaultOwner       = "fiatless-provisioning"
	activationReason   = "initial activation"
	seedLock           = "fiatless:canonical-provisioning"
)

type Network struct {
	BlockchainID          uuid.UUID
	Namespace             string
	Reference             string
	NativeDecimals        int
	RequiredConfirmations int64
	ProvisioningReason    string
	VerificationSource    string

	// Optional, but without it no withdrawal is admitted (an inner join in admission).
	Signer *SignerBinding

	// Every sweep claim requires chain_asset_states.sweep_enabled, which defaults to false.
	SweepEnabled bool

	// Created off and never reconciled: an operator grants it with a sweep policy.
	// Bitcoin keeps the reconcile, driven by BITCOIN_SWEEP_ENABLED.
	OperatorOwnsSweep bool
}

func (network Network) provisionedSweep() bool {
	return network.SweepEnabled && !network.OperatorOwnsSweep
}

func DeriveCanonicalAssetID(blockchainID uuid.UUID, assetKey string) uuid.UUID {
	return uuid.NewSHA1(canonicalAssetNamespace, []byte(blockchainID.String()+"|"+assetKey))
}

func deriveConfirmationPolicyID(blockchainID uuid.UUID, version int64) uuid.UUID {
	return ConfirmationPolicyID(blockchainID, version)
}

// The console uses it too; a second id convention would collide on (blockchain, version).
func ConfirmationPolicyID(blockchainID uuid.UUID, version int64) uuid.UUID {
	return uuid.NewSHA1(
		confirmationPolicyNamespace,
		[]byte(blockchainID.String()+"|v"+strconv.FormatInt(version, 10)),
	)
}

func Seed(ctx context.Context, db *gorm.DB, networks []Network, owner string) error {
	if db == nil {
		return errors.New("canonical provisioning requires a database")
	}
	owner = firstNonBlank(owner, defaultOwner)
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Replicas booting at once would each insert the rows the other checked for (createIfAbsent).
		if err := tx.Exec(`SELECT pg_advisory_xact_lock(hashtextextended(?, 0))`, seedLock).Error; err != nil {
			return fmt.Errorf("lock canonical provisioning: %w", err)
		}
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
	// Database time: readers select activated_at <= their clock.
	now, err := dbclock.Transaction(tx)
	if err != nil {
		return fmt.Errorf("read database time for provisioning: %w", err)
	}

	if err := createIfAbsent(tx, &models.ChainRuntimeIdentity{}, "blockchain_id = ?", network.BlockchainID,
		&models.ChainRuntimeIdentity{
			BlockchainID: network.BlockchainID,
			Namespace:    network.Namespace,
			Reference:    network.Reference,
			ActivatedAt:  now, CreatedBy: owner, ChangeReason: provisioningReason, CreatedAt: now,
		}); err != nil {
		return fmt.Errorf("runtime identity: %w", err)
	}

	// The manifest entry and the chain_assets row must agree or the snapshot loader refuses.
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

// Fields must match the runtime's manifestEntry exactly: the loader uses DisallowUnknownFields.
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

// Native only, from pending_validation only: a quarantined or rejected asset was someone's decision.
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

// probe must point to a zero model value. Never updates, so it is safe on immutable tables.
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

// Mirror the database CHECK constraints.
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

// Only sweep_enabled: deposit/withdraw flags belong to admission and quarantine, and a restart must
// not reopen an asset an operator closed. Active assets only (ck_chain_asset_states_capabilities).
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
