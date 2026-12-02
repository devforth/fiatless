package ops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/rates"
)

var (
	ErrInvalidRateSources = errors.New("invalid price sources")
	ErrCoinNotFound       = errors.New("no such coin")
	// The collector drops both coins of a provider's shared instrument, so neither would be priced by it.
	ErrRateSourceTaken = errors.New("price source already in use")
)

const coinRateSourcesAction = "coin.rate_sources"

type SetCoinRateSourcesRequest struct {
	CoinID uuid.UUID
	// The coin's whole mapping, provider to instrument; a provider left out or empty has no source.
	RateSources map[string]string
	Operator    string
	Reason      string
}

type CoinRateSources struct {
	ID           uuid.UUID         `json:"id"`
	Code         string            `json:"code"`
	RateSources  map[string]string `json:"rate_sources"`
	AuditEventID uuid.UUID         `json:"audit_event_id"`
}

// Replaces one coin's price sources and nothing else on it; the collector asks the new instruments at its next poll.
func SetCoinRateSources(ctx context.Context, db *gorm.DB, request SetCoinRateSourcesRequest) (CoinRateSources, error) {
	operator, reason := strings.TrimSpace(request.Operator), strings.TrimSpace(request.Reason)
	if db == nil || request.CoinID == uuid.Nil {
		return CoinRateSources{}, fmt.Errorf("%w: a coin is required", ErrInvalidRateSources)
	}
	if refusal := auditTextRefusal(operator, reason, 200); refusal != "" {
		return CoinRateSources{}, fmt.Errorf("%w: %s", ErrInvalidRateSources, refusal)
	}
	if request.RateSources == nil {
		return CoinRateSources{}, fmt.Errorf("%w: rate_sources is required", ErrInvalidRateSources)
	}
	sources := map[string]string{}
	for _, provider := range slices.Sorted(maps.Keys(request.RateSources)) {
		instrument := request.RateSources[provider]
		switch {
		case !rates.SupportedProvider(provider):
			return CoinRateSources{}, fmt.Errorf("%w: rate_sources.%s: unsupported rate provider",
				ErrInvalidRateSources, provider)
		case instrument == "":
			continue
		case !rates.ValidInstrument(provider, instrument):
			return CoinRateSources{}, fmt.Errorf("%w: rate_sources.%s: expected %s", ErrInvalidRateSources, provider,
				rates.InstrumentShape(provider))
		}
		sources[provider] = instrument
	}
	encoded, err := json.Marshal(sources)
	if err != nil {
		return CoinRateSources{}, fmt.Errorf("encode price sources: %w", err)
	}
	result := CoinRateSources{ID: request.CoinID, RateSources: sources}
	err = db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// One edit at a time, so two coins cannot both take one instrument.
		if err := tx.Exec(`SELECT pg_advisory_xact_lock(hashtextextended('fiatless:coin-rate-sources', 0))`).
			Error; err != nil {
			return fmt.Errorf("lock price source edits: %w", err)
		}
		var coin []struct {
			Code   string
			Before string
		}
		if err := tx.Raw(`
			SELECT code, COALESCE(meta->'rate_sources', '{}'::jsonb)::text AS before
			  FROM coins WHERE id = ? FOR UPDATE`, request.CoinID).Scan(&coin).Error; err != nil {
			return fmt.Errorf("read the coin: %w", err)
		}
		if len(coin) != 1 {
			return ErrCoinNotFound
		}
		result.Code = coin[0].Code
		for _, provider := range slices.Sorted(maps.Keys(sources)) {
			var other []string
			if err := tx.Raw(`
				SELECT code FROM coins
				 WHERE id <> ? AND jsonb_typeof(meta->'rate_sources'->?::text) = 'string'
				   AND meta->'rate_sources'->>?::text = ?
				 ORDER BY code LIMIT 1`, request.CoinID, provider, provider, sources[provider]).
				Scan(&other).Error; err != nil {
				return fmt.Errorf("read the other coins' price sources: %w", err)
			}
			if len(other) > 0 {
				return fmt.Errorf("%w: rate_sources.%s: %s already prices the coin %s", ErrRateSourceTaken, provider,
					sources[provider], other[0])
			}
		}
		if err := tx.Exec(`
			UPDATE coins
			   SET meta = jsonb_set(CASE WHEN jsonb_typeof(meta) = 'object' THEN meta ELSE '{}'::jsonb END,
			                        '{rate_sources}', ?::jsonb),
			       updated_at = CURRENT_TIMESTAMP
			 WHERE id = ?`, string(encoded), request.CoinID).Error; err != nil {
			return fmt.Errorf("write the price sources: %w", err)
		}
		auditID, err := recordAuditTx(tx, auditEntry{
			Operator: operator, Action: coinRateSourcesAction, TargetType: "coin", TargetID: result.Code,
			Before:   map[string]any{"rate_sources": json.RawMessage(coin[0].Before)},
			After:    map[string]any{"rate_sources": sources},
			Metadata: map[string]any{"reason": reason},
		})
		result.AuditEventID = auditID
		return err
	})
	if err != nil {
		return CoinRateSources{}, err
	}
	return result, nil
}
