package ops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/rates"
)

var (
	ErrInvalidRateSources = errors.New("invalid price sources")
	ErrCoinNotFound       = errors.New("no such coin")
	// The collector drops both coins of a provider's shared instrument, so neither would be priced by it.
	ErrRateSourceTaken = errors.New("price source already in use")
)

const (
	coinRateSourcesAction        = "coin.rate_sources"
	coinRateSourcesConsoleAction = "admin_console.coins.price_sources"
)

// A price source decides the USD a payout limit counts, so a person decides it: the console's row records the coin and
// exactly these sources and reason, and the backend refuses any other.
type SetCoinRateSourcesRequest struct {
	CoinID uuid.UUID
	// The coin's whole mapping, provider to instrument; a provider left out or empty has no source.
	RateSources map[string]string
	ConsoleDoor
}

type CoinRateSources struct {
	ID           uuid.UUID         `json:"id"`
	Code         string            `json:"code"`
	RateSources  map[string]string `json:"rate_sources"`
	AuditEventID uuid.UUID         `json:"audit_event_id"`
}

// For the transaction that writes the coin's sources, before it does: ErrRateSourceTaken when another coin has one. One
// such transaction at a time, so two coins cannot both take one instrument.
func RefuseTakenRateSources(tx *gorm.DB, coinID uuid.UUID, sources map[string]string) error {
	if err := tx.Exec(`SELECT pg_advisory_xact_lock(hashtextextended('fiatless:coin-rate-sources', 0))`).
		Error; err != nil {
		return fmt.Errorf("lock price source edits: %w", err)
	}
	for _, provider := range slices.Sorted(maps.Keys(sources)) {
		var other []string
		if err := tx.Raw(`
			SELECT code FROM coins
			 WHERE id <> ? AND jsonb_typeof(rate_sources->?::text) = 'string'
			   AND rate_sources->>?::text = ?
			 ORDER BY code LIMIT 1`, coinID, provider, provider, sources[provider]).
			Scan(&other).Error; err != nil {
			return fmt.Errorf("read the other coins' price sources: %w", err)
		}
		if len(other) > 0 {
			return fmt.Errorf("%w: rate_sources.%s: %s already prices the coin %s", ErrRateSourceTaken, provider,
				sources[provider], other[0])
		}
	}
	return nil
}

// Replaces one coin's price sources and nothing else on it; the collector asks the new instruments at its next poll.
func SetCoinRateSources(ctx context.Context, db *gorm.DB, request SetCoinRateSourcesRequest) (CoinRateSources, error) {
	if db == nil || request.CoinID == uuid.Nil {
		return CoinRateSources{}, fmt.Errorf("%w: a coin is required", ErrInvalidRateSources)
	}
	// What the console's row recorded: the body as sent.
	decision := map[string]any{"rate_sources": request.RateSources, "reason": request.Reason}
	door, err := request.checked()
	if err != nil {
		return CoinRateSources{}, fmt.Errorf("%w: %w", ErrInvalidRateSources, err)
	}
	if request.RateSources == nil {
		return CoinRateSources{}, fmt.Errorf("%w: rate_sources is required", ErrInvalidRateSources)
	}
	sources := map[string]string{}
	for _, provider := range slices.Sorted(maps.Keys(request.RateSources)) {
		instrument := request.RateSources[provider]
		switch {
		case !rates.SupportedProvider(provider):
			return CoinRateSources{}, fmt.Errorf("%w: rate_sources: unsupported rate provider %.100q",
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
		var coin []struct {
			Code   string
			Before string
		}
		if err := tx.Raw(`
			SELECT code, COALESCE(rate_sources, '{}'::jsonb)::text AS before
			  FROM coins WHERE id = ? FOR UPDATE`, request.CoinID).Scan(&coin).Error; err != nil {
			return fmt.Errorf("read the coin: %w", err)
		}
		if len(coin) != 1 {
			return ErrCoinNotFound
		}
		result.Code = coin[0].Code
		person, err := ConsoleDoorActor(tx, coinRateSourcesConsoleAction, request.CoinID.String(), door, decision,
			coinRateSourcesAction)
		if err != nil {
			return err
		}
		if err := RefuseTakenRateSources(tx, request.CoinID, sources); err != nil {
			return err
		}
		if err := tx.Exec(`
			UPDATE coins
			   SET rate_sources = ?::jsonb,
			       updated_at = CURRENT_TIMESTAMP
			 WHERE id = ?`, string(encoded), request.CoinID).Error; err != nil {
			return fmt.Errorf("write the price sources: %w", err)
		}
		answer, err := recordDoorAudit(tx, door, person, auditEntry{
			Action: coinRateSourcesAction, TargetType: "coin", TargetID: result.Code,
			Before: map[string]any{"rate_sources": json.RawMessage(coin[0].Before)},
			After:  map[string]any{"rate_sources": sources},
		})
		result.AuditEventID = answer.AuditEventID
		return err
	})
	if err != nil {
		return CoinRateSources{}, err
	}
	return result, nil
}
