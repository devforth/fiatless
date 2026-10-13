package provisioning

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"sort"
	"strings"
	"time"

	"fiatless/internal/assets"
	"fiatless/internal/chainsync/runtimeassets"
	"fiatless/internal/dbclock"
	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/sqlfrag"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

const (
	maximumAllowlistAssets   = 512
	maximumAdmissionAttempts = 3
	// The first retry waits 100-200ms, the second 200-400ms.
	admissionBackoff = 100 * time.Millisecond
	// A scanner tick releases its checkpoint lease when it ends.
	scannerBusyBudget = 5 * time.Second
	scannerBusyStep   = 250 * time.Millisecond
)

var (
	ErrAssetAlreadyAdmitted = errors.New("asset is already in the live allowlist")
	ErrInvalidAdmission     = errors.New("invalid canonical asset admission")
	// Another admission published first; retry against the new head.
	ErrAllowlistRaced = errors.New("asset allowlist revision was superseded concurrently")
)

// Build Asset with internal/assets: the runtime refuses a key/identity mismatch, and a published
// manifest cannot be corrected.
type AdmitAsset struct {
	BlockchainID uuid.UUID
	Asset        assets.CanonicalAsset
	AmountModel  ledger.AmountModel
	Decimals     int
	CoinID       uuid.UUID
	// Audit evidence, not authority.
	Owner string
	// Zero means the database clock; a future time stages the change.
	ActivateAt time.Time
}

type AdmissionResult struct {
	ChainAssetID    uuid.UUID
	Revision        int64
	AssetCount      int
	ContentHash     string
	ActivatedAt     time.Time
	AlreadyAdmitted bool
	Adoption        AdoptionResult
}

// Revisions are immutable full snapshots and chain_assets references one, so the revision is
// written first. The asset is admitted inert: deposit, withdraw and sweep disabled.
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
	admit := func(tx *gorm.DB) error {
		// Transaction start, not wall clock: readers select activated_at <= CURRENT_TIMESTAMP.
		now, err := dbclock.Transaction(tx)
		if err != nil {
			return err
		}
		activateAt := normalized.ActivateAt
		if activateAt.IsZero() {
			activateAt = now
		}

		// Without the lock a concurrent loser fails on the primary key instead of retrying cleanly.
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

		// Revisions are permanent, so the runtime load is proved inside the transaction.
		if activateAt.After(now) {
			// Staged: the loader reads the live head, so there is nothing to prove yet.
			result = AdmissionResult{
				ChainAssetID: chainAssetID, Revision: revision,
				AssetCount: len(entries), ContentHash: contentHash,
				ActivatedAt: activateAt.UTC(),
			}
			return nil
		}
		// Adopt in the same transaction: a published, unadopted revision is an outage no restart fixes.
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
	}
	// While held, the network's scanner starts no step, so its lease frees within one.
	yield := db.WithContext(ctx).Begin()
	if yield.Error != nil {
		return AdmissionResult{}, fmt.Errorf("begin the scanner yield: %w", yield.Error)
	}
	defer yield.Rollback()
	if err := yield.Exec(`SELECT pg_advisory_xact_lock_shared(`+sqlfrag.AdmissionLockKey+`)`,
		normalized.BlockchainID).Error; err != nil {
		return AdmissionResult{}, fmt.Errorf("ask the scanner to yield: %w", err)
	}
	// Each refusal rolled everything back; a fresh transaction sees past a scanner tick, a lost lock race or a later
	// publication.
	busyUntil := time.Now().Add(scannerBusyBudget)
	for attempt := 1; ; {
		err = db.WithContext(ctx).Transaction(admit)
		var wait time.Duration
		switch {
		case err == nil:
			return result, nil
		case errors.Is(err, ErrScannerBusy) && time.Now().Before(busyUntil):
			wait = scannerBusyStep
		case lostLockRace(err) || errors.Is(err, ErrAllowlistRaced):
			if attempt == maximumAdmissionAttempts {
				return AdmissionResult{}, fmt.Errorf("admission gave up after %d attempts: %w", attempt, err)
			}
			// Jittered: a retry in step with the lockers that beat it loses again.
			backoff := admissionBackoff << (attempt - 1)
			wait = backoff + rand.N(backoff)
			attempt++
		default:
			return AdmissionResult{}, err
		}
		select {
		case <-ctx.Done():
			return AdmissionResult{}, err
		case <-time.After(wait):
		}
	}
}

// A deadlock, a serialization failure, or adoption's bounded lock wait running out.
func lostLockRace(err error) bool {
	var database *pgconn.PgError
	return errors.As(err, &database) &&
		(database.Code == "40P01" || database.Code == "40001" || database.Code == "55P03")
}

// Must mirror the runtime loader exactly: it uses DisallowUnknownFields.
type manifestEntry struct {
	AssetID       uuid.UUID  `json:"asset_id"`
	LegacyTokenID *uuid.UUID `json:"legacy_token_id,omitempty"`
	AssetKey      string     `json:"asset_key"`
	Standard      string     `json:"standard"`
	AmountModel   string     `json:"amount_model"`
	// Pointer: xrpl_decimal rows store NULL, and the loader compares manifest and row field by field.
	Decimals *int            `json:"decimals"`
	Identity json.RawMessage `json:"identity"`
}

type allowlistHead struct {
	Revision    int64          `gorm:"column:revision"`
	Manifest    datatypes.JSON `gorm:"column:manifest"`
	ContentHash string         `gorm:"column:content_hash"`
	ActivatedAt time.Time      `gorm:"column:activated_at"`
}

// A future-staged revision is not the head but still occupies its number.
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

	var newest struct {
		Revision int64 `gorm:"column:revision"`
		Live     bool  `gorm:"column:live"`
	}
	if err := tx.Raw(`
		SELECT revision, activated_at <= clock_timestamp() AS live FROM asset_allowlist_revisions
		 WHERE blockchain_id = ? ORDER BY revision DESC LIMIT 1
	`, blockchainID).Scan(&newest).Error; err != nil {
		return allowlistHead{}, fmt.Errorf("read allowlist ceiling: %w", err)
	}
	if newest.Revision != head.Revision && newest.Live {
		// Activated after this transaction's clock was read: a fresh transaction sees it.
		return allowlistHead{}, fmt.Errorf(
			"%w: revision %d was published after this admission began",
			ErrAllowlistRaced, newest.Revision)
	}
	if newest.Revision != head.Revision {
		return allowlistHead{}, fmt.Errorf(
			"%w: revision %d is staged ahead of the live head %d",
			ErrAllowlistRaced, newest.Revision, head.Revision)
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

// One source for row and manifest; nil for xrpl_decimal (ck_chain_assets_amount_model).
func admittedDecimals(asset AdmitAsset) *int {
	if asset.AmountModel == ledger.AmountModelXRPLDecimal {
		return nil
	}
	decimals := asset.Decimals
	return &decimals
}

// NO KEY UPDATE: serializes admissions without blocking a foreign key check on the network row.
func lockAdmissionNetwork(tx *gorm.DB, blockchainID uuid.UUID) error {
	var locked struct {
		ID uuid.UUID `gorm:"column:id"`
	}
	result := tx.Raw(`SELECT id FROM blockchains WHERE id = ? FOR NO KEY UPDATE`, blockchainID).
		Scan(&locked)
	if result.Error != nil {
		return fmt.Errorf("lock network for admission: %w", result.Error)
	}
	if result.RowsAffected != 1 || locked.ID != blockchainID {
		return fmt.Errorf("%w: unknown network %s", ErrInvalidAdmission, blockchainID)
	}
	return nil
}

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
	// xrpl_decimal must carry no scale: any consumer scaling by it would truncate the amount.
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
