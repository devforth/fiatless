package provisioning

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"fiatless/internal/assets"
	"fiatless/internal/chainsync/runtimeassets"
	"fiatless/internal/ledger"
	"fiatless/internal/models"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// maximumAllowlistAssets bounds one network's manifest, which every runtime
// reads in full at startup.
const maximumAllowlistAssets = 512

var (
	// ErrAssetAlreadyAdmitted means this exact asset is already in the live
	// manifest; admission is idempotent.
	ErrAssetAlreadyAdmitted = errors.New("asset is already in the live allowlist")
	ErrInvalidAdmission     = errors.New("invalid canonical asset admission")
	// ErrAllowlistRaced means another admission published a revision while this
	// one was building its manifest. The caller retries against the new head.
	ErrAllowlistRaced = errors.New("asset allowlist revision was superseded concurrently")
)

// AdmitAsset is one asset to add to a network's canonical allowlist. Asset
// carries key, standard and identity as one value built by internal/assets:
// the runtime re-derives the key from the identity and refuses a manifest
// where they disagree, and a published manifest cannot be corrected.
type AdmitAsset struct {
	BlockchainID uuid.UUID
	Asset        assets.CanonicalAsset
	AmountModel  ledger.AmountModel
	Decimals     int
	// CoinID is the ledger coin this asset settles as. It must already exist.
	CoinID uuid.UUID
	// Owner is recorded as the revision's author. Audit evidence, not authority.
	Owner string
	// ActivateAt is when the new revision becomes visible. Zero means the
	// database clock at commit. A future time stages the change.
	ActivateAt time.Time
}

// AdmissionResult is the durable outcome, safe to log.
type AdmissionResult struct {
	ChainAssetID uuid.UUID
	Revision     int64
	AssetCount   int
	ContentHash  string
	ActivatedAt  time.Time
	// AlreadyAdmitted is true when the asset was already live and no new
	// revision was published.
	AlreadyAdmitted bool
	// Adoption records the live state re-pointed at the new revision in the
	// same transaction.
	Adoption AdoptionResult
}

// AdmitCanonicalAsset adds one asset to a network's allowlist by publishing a
// superseding revision, in a single transaction. A manifest is a complete
// snapshot, not a delta; revisions are immutable and undeletable by trigger;
// and chain_assets.registered_revision is an FK into the revision, so the
// revision is written first, already naming the asset whose ID is derived
// from (blockchain, asset_key). The asset is admitted inert: decodable, with
// deposit, withdraw and sweep disabled.
func AdmitCanonicalAsset(
	ctx context.Context,
	db *gorm.DB,
	asset AdmitAsset,
	bindings ...runtimeassets.TokenBinding,
) (AdmissionResult, error) {
	if db == nil || ctx == nil {
		return AdmissionResult{}, ErrInvalidAdmission
	}
	normalized, err := normalizeAdmission(asset)
	if err != nil {
		return AdmissionResult{}, err
	}

	var result AdmissionResult
	err = db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		now, err := admissionDatabaseTime(tx)
		if err != nil {
			return err
		}
		activateAt := normalized.ActivateAt
		if activateAt.IsZero() {
			activateAt = now
		}

		// Serialize concurrent admissions on one network; without the lock the
		// loser fails on the primary key instead of retrying cleanly.
		if err := lockAdmissionNetwork(tx, normalized.BlockchainID); err != nil {
			return err
		}

		head, err := liveAllowlistHead(tx, normalized.BlockchainID, now)
		if err != nil {
			return err
		}
		entries, err := decodeManifestEntries(head.Manifest)
		if err != nil {
			return err
		}

		assetKey := normalized.Asset.Key().String()
		chainAssetID := DeriveCanonicalAssetID(normalized.BlockchainID, assetKey)
		for _, entry := range entries {
			if entry.AssetID == chainAssetID || entry.AssetKey == assetKey {
				result = AdmissionResult{
					ChainAssetID: chainAssetID, Revision: head.Revision,
					AssetCount: len(entries), ContentHash: head.ContentHash,
					ActivatedAt: head.ActivatedAt, AlreadyAdmitted: true,
				}
				return nil
			}
		}
		if len(entries)+1 > maximumAllowlistAssets {
			return fmt.Errorf(
				"%w: network already carries %d assets, the ceiling is %d",
				ErrInvalidAdmission, len(entries), maximumAllowlistAssets)
		}

		entries = append(entries, manifestEntry{
			AssetID:     chainAssetID,
			AssetKey:    assetKey,
			Standard:    normalized.Asset.Standard().String(),
			AmountModel: string(normalized.AmountModel),
			Decimals:    admittedDecimals(normalized),
			Identity:    normalized.Asset.IdentityJSON(),
		})
		// The order is part of the bytes the content hash covers.
		sort.Slice(entries, func(i, j int) bool {
			return entries[i].AssetKey < entries[j].AssetKey
		})

		manifest, contentHash, err := marshalManifest(entries)
		if err != nil {
			return err
		}
		revision := head.Revision + 1

		if err := insertAllowlistRevision(tx, allowlistRevisionRow{
			BlockchainID: normalized.BlockchainID, Revision: revision,
			Manifest: manifest, AssetCount: len(entries), ContentHash: contentHash,
			CreatedBy: normalized.Owner, ActivatedAt: activateAt, Now: now,
		}); err != nil {
			return err
		}
		if err := insertAdmittedAsset(
			tx, normalized, chainAssetID, revision, now,
		); err != nil {
			return err
		}

		// A revision cannot be edited or deleted, so the runtime load is proved
		// inside the transaction and a bad manifest rolls back.
		if activateAt.After(now) {
			// Staged: the loader reads the live head, so there is nothing to prove yet.
			result = AdmissionResult{
				ChainAssetID: chainAssetID, Revision: revision,
				AssetCount: len(entries), ContentHash: contentHash,
				ActivatedAt: activateAt.UTC(),
			}
			return nil
		}
		// Adopt in the SAME transaction: a published-but-unadopted revision is a
		// chain-wide outage that a restart cannot repair.
		adoption, err := adoptWithinTransaction(tx, normalized.BlockchainID, now)
		if err != nil {
			return err
		}
		if adoption.Revision != revision {
			return fmt.Errorf(
				"%w: adopted revision %d after publishing %d",
				ErrAllowlistRaced, adoption.Revision, revision)
		}

		snapshot, err := runtimeassets.Load(
			ctx, tx, normalized.BlockchainID, bindings...)
		if err != nil {
			return fmt.Errorf(
				"%w: the published manifest would not load: %w",
				ErrInvalidAdmission, err)
		}
		if snapshot.Revision != revision {
			return fmt.Errorf(
				"%w: runtime resolved revision %d after publishing %d",
				ErrInvalidAdmission, snapshot.Revision, revision)
		}

		result = AdmissionResult{
			ChainAssetID: chainAssetID, Revision: revision,
			AssetCount: len(entries), ContentHash: contentHash,
			ActivatedAt: activateAt.UTC(), Adoption: adoption,
		}
		return nil
	})
	if err != nil {
		return AdmissionResult{}, err
	}
	return result, nil
}

// manifestEntry mirrors the runtime loader's decode target exactly; the loader
// uses DisallowUnknownFields, so an extra key here breaks every runtime.
type manifestEntry struct {
	AssetID       uuid.UUID  `json:"asset_id"`
	LegacyTokenID *uuid.UUID `json:"legacy_token_id,omitempty"`
	AssetKey      string     `json:"asset_key"`
	Standard      string     `json:"standard"`
	AmountModel   string     `json:"amount_model"`
	// A pointer: an xrpl_decimal asset stores NULL decimals, and the loader
	// compares the manifest to the row field by field.
	Decimals *int            `json:"decimals"`
	Identity json.RawMessage `json:"identity"`
}

type allowlistHead struct {
	Revision    int64          `gorm:"column:revision"`
	Manifest    datatypes.JSON `gorm:"column:manifest"`
	ContentHash string         `gorm:"column:content_hash"`
	ActivatedAt time.Time      `gorm:"column:activated_at"`
}

// liveAllowlistHead reads the newest activated revision. A revision staged for
// the future is not the head but still occupies its number.
func liveAllowlistHead(
	tx *gorm.DB, blockchainID uuid.UUID, now time.Time,
) (allowlistHead, error) {
	var head allowlistHead
	result := tx.Raw(`
		SELECT revision, manifest, content_hash, activated_at
		  FROM asset_allowlist_revisions
		 WHERE blockchain_id = ? AND activated_at <= ?
		 ORDER BY revision DESC
		 LIMIT 1
	`, blockchainID, now).Scan(&head)
	if result.Error != nil {
		return allowlistHead{}, fmt.Errorf("read live allowlist head: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return allowlistHead{}, fmt.Errorf(
			"%w: network has no activated allowlist revision", ErrInvalidAdmission)
	}

	var maximum int64
	if err := tx.Raw(`
		SELECT COALESCE(max(revision), 0) FROM asset_allowlist_revisions
		 WHERE blockchain_id = ?
	`, blockchainID).Scan(&maximum).Error; err != nil {
		return allowlistHead{}, fmt.Errorf("read allowlist ceiling: %w", err)
	}
	if maximum != head.Revision {
		return allowlistHead{}, fmt.Errorf(
			"%w: revision %d is staged ahead of the live head %d",
			ErrAllowlistRaced, maximum, head.Revision)
	}
	return head, nil
}

func decodeManifestEntries(manifest datatypes.JSON) ([]manifestEntry, error) {
	var entries []manifestEntry
	decoder := json.NewDecoder(strings.NewReader(string(manifest)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&entries); err != nil {
		return nil, fmt.Errorf("decode live allowlist manifest: %w", err)
	}
	return entries, nil
}

func marshalManifest(entries []manifestEntry) (datatypes.JSON, string, error) {
	encoded, err := json.Marshal(entries)
	if err != nil {
		return nil, "", fmt.Errorf("marshal allowlist manifest: %w", err)
	}
	sum := sha256.Sum256(encoded)
	return datatypes.JSON(encoded), hex.EncodeToString(sum[:]), nil
}

type allowlistRevisionRow struct {
	BlockchainID uuid.UUID
	Revision     int64
	Manifest     datatypes.JSON
	AssetCount   int
	ContentHash  string
	CreatedBy    string
	ActivatedAt  time.Time
	Now          time.Time
}

func insertAllowlistRevision(tx *gorm.DB, row allowlistRevisionRow) error {
	// No ON CONFLICT: a collision means another admission won the race.
	result := tx.Create(&models.AssetAllowlistRevision{
		BlockchainID: row.BlockchainID, Revision: row.Revision,
		Manifest: row.Manifest, AssetCount: row.AssetCount,
		ContentHash: row.ContentHash, CreatedBy: row.CreatedBy,
		ActivatedAt: row.ActivatedAt, CreatedAt: row.Now,
	})
	if result.Error != nil {
		return fmt.Errorf("publish allowlist revision %d: %w", row.Revision, result.Error)
	}
	return nil
}

// insertAdmittedAsset writes the immutable asset and its inert lifecycle state.
func insertAdmittedAsset(
	tx *gorm.DB,
	asset AdmitAsset,
	chainAssetID uuid.UUID,
	revision int64,
	now time.Time,
) error {
	assetKey := asset.Asset.Key().String()
	if err := tx.Create(&models.CanonicalAsset{
		ID: chainAssetID, CoinID: asset.CoinID, BlockchainID: asset.BlockchainID,
		AssetKey:    assetKey,
		Standard:    models.AssetStandard(asset.Asset.Standard().String()),
		AmountModel: asset.AmountModel, Decimals: admittedDecimals(asset),
		Identity: datatypes.JSON(asset.Asset.IdentityJSON()), RegisteredRevision: revision,
		CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		return fmt.Errorf("create canonical asset %s: %w", assetKey, err)
	}

	reason := "admitted_pending_validation"
	if err := tx.Create(&models.ChainAssetState{
		ChainAssetID: chainAssetID, BlockchainID: asset.BlockchainID,
		State: models.ChainAssetStatePendingValidation, ReasonCode: &reason,
		DepositEnabled: false, WithdrawEnabled: false, SweepEnabled: false,
		AllowlistRevision: revision,
		Verification:      datatypes.JSON([]byte(`{"source":"asset_admission_v1"}`)),
		CreatedAt:         now, UpdatedAt: now,
	}).Error; err != nil {
		return fmt.Errorf("create chain asset state %s: %w", assetKey, err)
	}
	return nil
}

// admittedDecimals is the scale the row and the manifest entry both carry,
// derived once so they cannot disagree; nil for xrpl_decimal, whose row must
// store NULL (ck_chain_assets_amount_model).
func admittedDecimals(asset AdmitAsset) *int {
	if asset.AmountModel == ledger.AmountModelXRPLDecimal {
		return nil
	}
	decimals := asset.Decimals
	return &decimals
}

func lockAdmissionNetwork(tx *gorm.DB, blockchainID uuid.UUID) error {
	var locked struct {
		ID uuid.UUID `gorm:"column:id"`
	}
	result := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Raw(`SELECT id FROM blockchains WHERE id = ? FOR UPDATE`, blockchainID).
		Scan(&locked)
	if result.Error != nil {
		return fmt.Errorf("lock network for admission: %w", result.Error)
	}
	if result.RowsAffected != 1 || locked.ID != blockchainID {
		return fmt.Errorf("%w: unknown network %s", ErrInvalidAdmission, blockchainID)
	}
	return nil
}

// admissionDatabaseTime returns the transaction-start time, not
// clock_timestamp(): consumers resolve the live manifest with
// `activated_at <= CURRENT_TIMESTAMP`, so a later stamp would be invisible to
// the pre-commit load check.
func admissionDatabaseTime(tx *gorm.DB) (time.Time, error) {
	var now time.Time
	if err := tx.Raw("SELECT CURRENT_TIMESTAMP").Scan(&now).Error; err != nil {
		return time.Time{}, fmt.Errorf("read database time: %w", err)
	}
	return now.UTC(), nil
}

// normalizeAdmission validates and canonicalises before anything is written;
// the revision it would produce is immutable.
func normalizeAdmission(asset AdmitAsset) (AdmitAsset, error) {
	asset.Owner = strings.TrimSpace(asset.Owner)
	if asset.Owner == "" {
		asset.Owner = defaultOwner
	}
	if asset.BlockchainID == uuid.Nil || asset.CoinID == uuid.Nil {
		return AdmitAsset{}, fmt.Errorf(
			"%w: network and coin are required", ErrInvalidAdmission)
	}
	if len(asset.Owner) > 255 {
		return AdmitAsset{}, fmt.Errorf(
			"%w: owner exceeds 255 characters", ErrInvalidAdmission)
	}
	key := asset.Asset.Key().String()
	if key == "" || len(key) > 100 {
		return AdmitAsset{}, fmt.Errorf(
			"%w: asset key must be 1-100 characters", ErrInvalidAdmission)
	}
	// The native asset is provisioned, never admitted.
	if key == nativeAssetKey || asset.Asset.Standard().String() == string(models.AssetStandardNative) {
		return AdmitAsset{}, fmt.Errorf(
			"%w: the native asset is provisioned, not admitted", ErrInvalidAdmission)
	}
	// xrpl_decimal has no fixed scale and must not carry one: every consumer
	// that scaled by it would truncate the amount.
	switch asset.AmountModel {
	case ledger.AmountModelAtomicInteger:
		if asset.Decimals < 0 || asset.Decimals > 38 {
			return AdmitAsset{}, fmt.Errorf(
				"%w: decimals must be between 0 and 38", ErrInvalidAdmission)
		}
	case ledger.AmountModelXRPLDecimal:
		if asset.Asset.Standard().String() != string(models.AssetStandardXRPLIssued) {
			return AdmitAsset{}, fmt.Errorf(
				"%w: only xrpl_issued assets use the xrpl_decimal amount model",
				ErrInvalidAdmission)
		}
		if asset.Decimals != 0 {
			return AdmitAsset{}, fmt.Errorf(
				"%w: an xrpl_decimal asset has no fixed scale, so decimals must be omitted",
				ErrInvalidAdmission)
		}
	default:
		return AdmitAsset{}, fmt.Errorf(
			"%w: unsupported amount model %q", ErrInvalidAdmission, asset.AmountModel)
	}
	identity := asset.Asset.IdentityJSON()
	if len(identity) == 0 || !json.Valid(identity) {
		return AdmitAsset{}, fmt.Errorf(
			"%w: identity must be valid JSON", ErrInvalidAdmission)
	}
	return asset, nil
}
