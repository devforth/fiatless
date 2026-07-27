// Package runtimeassets loads one immutable decoder configuration from
// PostgreSQL. It is intentionally separate from the pure decoders and the live
// scanner so neither depends on application composition or mutable API state.
//
// Nothing here is chain-specific. Selecting the newest activated revision,
// decoding the manifest, proving every entry matches its immutable chain_assets
// row, and requiring exactly one native asset are identical for every chain. A
// chain supplies only the token standards it recognises and how to key them.
package runtimeassets

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"sort"
	"strings"

	"fiatless/internal/ledger"
	"fiatless/internal/models"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

// Asset is one allowlisted chain asset as a decoder needs it.
type Asset struct {
	ChainAssetID uuid.UUID
	Decimals     uint8
}

// Snapshot is the exact allowlist revision consumed by one live scanner and
// its bounded-history adapters. Maps are owned by the snapshot and never
// expose database-backed mutable storage. Token keys are whatever the chain's
// binding produced — a contract address for EVM and Tron, a mint for Solana.
type Snapshot struct {
	Revision int64
	Native   Asset
	Tokens   map[string]Asset
	// Excluded names every allowlisted asset a quarantined standard kept out of
	// Tokens, ordered as the manifest is. It is a RETURN VALUE rather than a log
	// line so a caller cannot mistake a quarantined asset for one the revision
	// never contained: the two states are indistinguishable from Tokens alone,
	// and only one of them means money the decoder will not see.
	Excluded []ExcludedAsset
}

// ExcludedAsset is one allowlisted asset the snapshot deliberately does not
// decode.
type ExcludedAsset struct {
	ChainAssetID uuid.UUID
	AssetKey     string
	Standard     models.AssetStandard
	Reason       string
}

// TokenBinding teaches the loader one token standard. Key validates the stored
// identity against the chain's canonical form and returns the map key the
// chain's decoder expects; returning an error fails the whole snapshot, because
// an asset that cannot be keyed must never be silently omitted from parsing.
//
// A binding either decodes its standard or quarantines it, never both. A
// quarantine binding carries no Key and an ExcludeReason instead: its assets are
// kept out of Tokens and listed in Snapshot.Excluded, and the REST of the
// revision still loads. Without one, a single asset of an unhandled standard
// refuses the whole snapshot, which takes the chain's entire runtime down rather
// than the one asset.
type TokenBinding struct {
	Standard models.AssetStandard
	Key      func(identity json.RawMessage, assetKey string) (string, error)
	// ExcludeReason is why this standard is not decoded. Recorded on every
	// excluded asset, so the exclusion is answerable rather than inferred.
	ExcludeReason string
}

type manifestEntry struct {
	AssetID       uuid.UUID            `json:"asset_id"`
	LegacyTokenID *uuid.UUID           `json:"legacy_token_id,omitempty"`
	AssetKey      string               `json:"asset_key"`
	Standard      models.AssetStandard `json:"standard"`
	AmountModel   ledger.AmountModel   `json:"amount_model"`
	Decimals      *int                 `json:"decimals"`
	Identity      json.RawMessage      `json:"identity"`
}

type revisionRow struct {
	Revision   int64
	Manifest   datatypes.JSON
	AssetCount int
}

// Load selects the newest activated immutable revision and validates every
// manifest entry against immutable chain_assets rows. An UNKNOWN standard still
// fails closed instead of being silently omitted from live parsing; a standard
// the chain has deliberately quarantined is excluded from the snapshot and named
// in Excluded, which is the difference between losing one asset and losing the
// chain.
func Load(
	ctx context.Context,
	db *gorm.DB,
	blockchainID uuid.UUID,
	bindings ...TokenBinding,
) (Snapshot, error) {
	if db == nil || blockchainID == uuid.Nil {
		return Snapshot{}, errors.New("runtime asset loader requires a database and blockchain ID")
	}
	byStandard := make(map[models.AssetStandard]TokenBinding, len(bindings))
	for _, binding := range bindings {
		if !binding.Standard.Valid() || binding.Standard == models.AssetStandardNative {
			return Snapshot{}, errors.New("runtime asset token binding is invalid")
		}
		// Exactly one of the two. A binding with both would leave which of them
		// applied up to this loop's order, and a binding with neither would drop
		// its standard's assets with no reason recorded.
		if (binding.Key == nil) == (strings.TrimSpace(binding.ExcludeReason) == "") {
			return Snapshot{}, errors.New("runtime asset token binding is invalid")
		}
		if _, duplicate := byStandard[binding.Standard]; duplicate {
			return Snapshot{}, fmt.Errorf(
				"runtime asset token standard %s is bound twice", binding.Standard)
		}
		byStandard[binding.Standard] = binding
	}
	var revision revisionRow
	result := db.WithContext(ctx).Raw(`
		SELECT revision, manifest, asset_count
		FROM asset_allowlist_revisions
		WHERE blockchain_id = ? AND activated_at <= CURRENT_TIMESTAMP
		ORDER BY revision DESC
		LIMIT 1
	`, blockchainID).Scan(&revision)
	if result.Error != nil {
		return Snapshot{}, fmt.Errorf("load runtime allowlist revision: %w", result.Error)
	}
	if result.RowsAffected != 1 || revision.Revision <= 0 {
		return Snapshot{}, errors.New("runtime has no activated allowlist revision")
	}
	entries, err := decodeManifest(revision.Manifest, revision.AssetCount)
	if err != nil {
		return Snapshot{}, err
	}
	ids := make([]uuid.UUID, 0, len(entries))
	for _, entry := range entries {
		ids = append(ids, entry.AssetID)
	}
	var rows []models.CanonicalAsset
	if err := db.WithContext(ctx).
		Where("blockchain_id = ? AND id IN ?", blockchainID, ids).
		Order("asset_key, id").Find(&rows).Error; err != nil {
		return Snapshot{}, fmt.Errorf("load runtime assets: %w", err)
	}
	if len(rows) != len(entries) {
		return Snapshot{}, errors.New("runtime allowlist references a missing or wrong-network asset")
	}
	byID := make(map[uuid.UUID]models.CanonicalAsset, len(rows))
	for _, row := range rows {
		byID[row.ID] = row
	}

	snapshot := Snapshot{Revision: revision.Revision, Tokens: make(map[string]Asset)}
	nativeSeen := false
	assetIDs := make(map[uuid.UUID]struct{}, len(entries))
	for _, entry := range entries {
		if _, duplicate := assetIDs[entry.AssetID]; duplicate {
			return Snapshot{}, fmt.Errorf("runtime allowlist repeats asset %s", entry.AssetID)
		}
		assetIDs[entry.AssetID] = struct{}{}
		row, exists := byID[entry.AssetID]
		if !exists || !manifestMatchesAsset(entry, row) {
			return Snapshot{}, fmt.Errorf("runtime manifest differs from immutable asset %s", entry.AssetID)
		}
		// Before any check on the row's own contents. A quarantined standard is
		// excluded whatever its decimals or amount model say, because the point
		// of the quarantine is that this one asset cannot refuse the revision the
		// rest of the chain runs on.
		if quarantine, bound := byStandard[row.Standard]; bound && quarantine.Key == nil {
			snapshot.Excluded = append(snapshot.Excluded, ExcludedAsset{
				ChainAssetID: row.ID, AssetKey: row.AssetKey,
				Standard: row.Standard, Reason: quarantine.ExcludeReason,
			})
			continue
		}
		if row.AmountModel != ledger.AmountModelAtomicInteger || row.Decimals == nil ||
			*row.Decimals < 0 || *row.Decimals > 255 {
			return Snapshot{}, fmt.Errorf("runtime asset %s has an unsupported amount model or decimals", row.ID)
		}
		asset := Asset{ChainAssetID: row.ID, Decimals: uint8(*row.Decimals)}
		if row.Standard == models.AssetStandardNative {
			if nativeSeen || row.AssetKey != "native" {
				return Snapshot{}, errors.New("runtime allowlist must contain exactly one canonical native asset")
			}
			var identity struct {
				Kind string `json:"kind"`
			}
			if err := decodeObject(row.Identity, &identity); err != nil || identity.Kind != "native" {
				return Snapshot{}, errors.New("runtime native identity is invalid")
			}
			snapshot.Native = asset
			nativeSeen = true
			continue
		}
		binding, bound := byStandard[row.Standard]
		if !bound {
			return Snapshot{}, fmt.Errorf(
				"runtime allowlist contains unsupported standard %q", row.Standard)
		}
		key, err := binding.Key(json.RawMessage(row.Identity), row.AssetKey)
		if err != nil {
			return Snapshot{}, fmt.Errorf("runtime token %s identity is not canonical: %w", row.ID, err)
		}
		if _, duplicate := snapshot.Tokens[key]; duplicate {
			return Snapshot{}, fmt.Errorf("runtime token key %s is duplicated", key)
		}
		snapshot.Tokens[key] = asset
	}
	if !nativeSeen {
		return Snapshot{}, errors.New("runtime allowlist has no native asset")
	}
	return snapshot, nil
}

func decodeManifest(raw []byte, expectedCount int) ([]manifestEntry, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var entries []manifestEntry
	if err := decoder.Decode(&entries); err != nil {
		return nil, fmt.Errorf("decode runtime allowlist manifest: %w", err)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, errors.New("runtime allowlist manifest contains trailing JSON")
	}
	if entries == nil || expectedCount != len(entries) || len(entries) == 0 {
		return nil, errors.New("runtime allowlist manifest count is invalid")
	}
	for index, entry := range entries {
		if entry.AssetID == uuid.Nil || strings.TrimSpace(entry.AssetKey) == "" ||
			!entry.Standard.Valid() || !entry.AmountModel.Valid() || len(entry.Identity) == 0 {
			return nil, fmt.Errorf("runtime allowlist entry %d is incomplete", index)
		}
	}
	// Deterministic ordering makes validation and callers independent of JSON
	// array construction order while preserving duplicate detection.
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].AssetKey != entries[j].AssetKey {
			return entries[i].AssetKey < entries[j].AssetKey
		}
		return entries[i].AssetID.String() < entries[j].AssetID.String()
	})
	return entries, nil
}

func manifestMatchesAsset(entry manifestEntry, row models.CanonicalAsset) bool {
	return entry.AssetID == row.ID && entry.LegacyTokenIDEqual(row.LegacyTokenID) &&
		entry.AssetKey == row.AssetKey && entry.Standard == row.Standard &&
		entry.AmountModel == row.AmountModel && optionalIntEqual(entry.Decimals, row.Decimals) &&
		jsonEqual(entry.Identity, row.Identity)
}

func (entry manifestEntry) LegacyTokenIDEqual(value *uuid.UUID) bool {
	if entry.LegacyTokenID == nil || value == nil {
		return entry.LegacyTokenID == nil && value == nil
	}
	return *entry.LegacyTokenID == *value
}

func optionalIntEqual(left, right *int) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

func jsonEqual(left, right []byte) bool {
	var l, r any
	if json.Unmarshal(left, &l) != nil || json.Unmarshal(right, &r) != nil {
		return false
	}
	return reflect.DeepEqual(l, r)
}

// DecodeIdentity strictly decodes a stored asset identity. A trailing or
// unknown field means the row is not the canonical form a binding expects.
func DecodeIdentity(raw json.RawMessage, target any) error {
	return decodeObject(raw, target)
}

func decodeObject(raw []byte, target any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return errors.New("asset identity contains trailing JSON")
	}
	return nil
}
