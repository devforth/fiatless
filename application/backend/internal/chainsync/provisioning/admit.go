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

// maximumAllowlistAssets bounds one network's manifest. The manifest is read in
// full by every runtime at startup and re-read on every revision change, and an
// unbounded list would turn a misconfigured admission into a startup stall.
const maximumAllowlistAssets = 512

var (
	// ErrAssetAlreadyAdmitted means this exact asset is already in the live
	// manifest. It is not a failure: admission is idempotent.
	ErrAssetAlreadyAdmitted = errors.New("asset is already in the live allowlist")
	ErrInvalidAdmission     = errors.New("invalid canonical asset admission")
	// ErrAllowlistRaced means another admission published a revision while this
	// one was building its manifest. The caller retries against the new head.
	ErrAllowlistRaced = errors.New("asset allowlist revision was superseded concurrently")
)

// AdmitAsset is one asset to add to a network's canonical allowlist.
//
// Asset carries the key, standard and identity as ONE value, built by
// internal/assets (NewEVMERC20, NewTronTRC20, ...). They are not three
// independent fields on purpose: the runtime binding re-derives the key from
// the identity and refuses the manifest if they disagree, and a manifest that
// does not load is uncorrectable once published.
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
// superseding revision, in a single transaction.
//
// The shape of this is dictated by three schema facts that cannot be worked
// around:
//
//   - A revision's manifest is a complete SNAPSHOT, not a delta. Revision N+1
//     must repeat every asset in N, or those assets silently vanish from the
//     runtime the moment N+1 activates.
//   - Revisions are immutable and undeletable by trigger. A wrong manifest can
//     never be corrected, only superseded — so it is validated before insert.
//   - chain_assets.registered_revision is a foreign key into the revision, and
//     the column is immutable. The revision row must therefore be written
//     first, and it must already contain the asset that does not exist yet.
//     That works only because the asset's ID is derived deterministically from
//     (blockchain, asset_key).
//
// The new asset is admitted INERT: state 'pending' with deposit, withdraw and
// sweep all disabled. Publishing a revision makes the runtime able to decode
// the asset; it does not make the asset spendable. Enabling it is a separate,
// audited act.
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

		// Lock the blockchain row so two concurrent admissions on one network
		// serialize. Without it both would read the same head revision and the
		// loser would fail on the primary key — correct, but as a confusing
		// constraint violation rather than a clean retry.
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
		// Ordered by asset_key. No migration ever writes a revision — revision 1
		// is the first one this same function publishes, via head.Revision+1
		// below — so this ordering is the ONLY thing that defines it. The
		// order is part of the bytes the content hash covers, so an unstable
		// order would make the same asset set hash differently every time.
		sort.Slice(entries, func(i, j int) bool {
			return entries[i].AssetKey < entries[j].AssetKey
		})

		manifest, contentHash, err := marshalManifest(entries)
		if err != nil {
			return err
		}
		revision := head.Revision + 1

		// The revision must land before the asset: chain_assets.registered_revision
		// is an FK into it.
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

		// Prove the runtime can actually load what was just written, INSIDE the
		// transaction, so a manifest it would reject rolls back instead of
		// being published. This is the whole reason admission is not a plain
		// INSERT: a revision cannot be edited or deleted, so a bad one would
		// refuse to load at every startup, forever, with no way back.
		if activateAt.After(now) {
			// Staged for the future: the loader reads the live head, which is
			// still the old revision, so there is nothing to prove yet.
			result = AdmissionResult{
				ChainAssetID: chainAssetID, Revision: revision,
				AssetCount: len(entries), ContentHash: contentHash,
				ActivatedAt: activateAt.UTC(),
			}
			return nil
		}
		// Adopt in the SAME transaction that publishes. A published-but-unadopted
		// revision is a chain-wide outage: every gate that compares an object's
		// revision to the newest activated one stops matching, for every asset,
		// and a restart cannot repair it. The two steps must never be separable.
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

// manifestEntry mirrors the runtime loader's decode target exactly. That loader
// uses DisallowUnknownFields, so an extra key here breaks every runtime on the
// network at startup — this struct and internal/chainsync/runtimeassets must
// stay in lockstep.
type manifestEntry struct {
	AssetID       uuid.UUID  `json:"asset_id"`
	LegacyTokenID *uuid.UUID `json:"legacy_token_id,omitempty"`
	AssetKey      string     `json:"asset_key"`
	Standard      string     `json:"standard"`
	AmountModel   string     `json:"amount_model"`
	// A POINTER, because a NULL decimals is a real state and not a zero one. An
	// xrpl_decimal asset has no scale, its chain_assets row stores NULL, and the
	// runtime loader compares the manifest to that row field by field — so a
	// manifest spelling it 0 would differ from the immutable row and refuse to
	// load, permanently, on a revision nobody can edit.
	Decimals *int            `json:"decimals"`
	Identity json.RawMessage `json:"identity"`
}

type allowlistHead struct {
	Revision    int64          `gorm:"column:revision"`
	Manifest    datatypes.JSON `gorm:"column:manifest"`
	ContentHash string         `gorm:"column:content_hash"`
	ActivatedAt time.Time      `gorm:"column:activated_at"`
}

// liveAllowlistHead reads the revision the runtimes are currently using: the
// newest one already activated. A revision staged for the future is
// deliberately not the head, but it IS still a real row, so the new revision
// number is taken from the maximum, not from the head.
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

	// A revision staged for a future activation already occupies its number.
	// Building on the live head alone would collide with it.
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
	// No ON CONFLICT: a collision here means another admission won the race,
	// and silently doing nothing would leave the asset referencing a revision
	// whose manifest does not contain it.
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
// Nothing is enabled: publishing a revision teaches the runtime to decode the
// asset, and that is all it should do.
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

// admittedDecimals is the scale an asset's row and its manifest entry both
// carry, and it is derived ONCE so the two cannot disagree.
//
// nil for xrpl_decimal. The row must store NULL (ck_chain_assets_amount_model),
// and the runtime loader compares the manifest to the row field by field, so a
// manifest that spelled the missing scale as 0 would produce a revision that
// refuses to load — on a table where a revision can never be corrected.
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

// admissionDatabaseTime returns the TRANSACTION-START time, not clock_timestamp().
//
// This is the difference between an admission that works and one that publishes
// an invisible revision. Every consumer resolves the live manifest with
// `activated_at <= CURRENT_TIMESTAMP`, and CURRENT_TIMESTAMP is fixed at
// transaction start. A revision stamped with clock_timestamp() is therefore
// activated *after* the instant its own transaction is comparing against —
// invisible to the pre-commit load check, and briefly invisible to any
// concurrent reader whose transaction began first.
func admissionDatabaseTime(tx *gorm.DB) (time.Time, error) {
	var now time.Time
	if err := tx.Raw("SELECT CURRENT_TIMESTAMP").Scan(&now).Error; err != nil {
		return time.Time{}, fmt.Errorf("read database time: %w", err)
	}
	return now.UTC(), nil
}

// normalizeAdmission validates and canonicalises before anything is written.
// Every rule here exists because the revision it would produce is immutable:
// there is no correcting a bad manifest, only superseding it.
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
	// The native asset is provisioned, never admitted: exactly one must exist
	// per network and the seeder owns it.
	if key == nativeAssetKey || asset.Asset.Standard().String() == string(models.AssetStandardNative) {
		return AdmitAsset{}, fmt.Errorf(
			"%w: the native asset is provisioned, not admitted", ErrInvalidAdmission)
	}
	// Every amount model this deployment holds, and the scale each one demands.
	//
	// atomic_integer is exact only if the scale is known and fixed. xrpl_decimal
	// has NO scale at all — an XRPL issued value is a decimal with up to 16
	// significant digits and its own exponent — so it must not carry one, and
	// ck_chain_assets_amount_model refuses the row if it does. Giving it decimals
	// would not be harmless metadata: every consumer that scales by them would
	// truncate the amount to a precision the asset does not have.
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
