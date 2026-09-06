package rates

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

// Store keeps market observations separate from custody accounting. PostgreSQL
// supplies the clock and coordinates polling across application replicas.
type Store struct{ db *gorm.DB }

func NewStore(db *gorm.DB) (*Store, error) {
	if db == nil {
		return nil, errors.New("rates store requires a database")
	}
	return &Store{db: db}, nil
}

func (s *Store) List(ctx context.Context, coinCodes []string, policy Policy) ([]Rate, error) {
	if err := policy.Validate(); err != nil {
		return nil, err
	}
	for _, code := range coinCodes {
		if !ValidCoinCode(code) {
			return nil, ErrUnknownCoin
		}
	}
	var rows []struct {
		Now             time.Time
		CoinID          uuid.UUID
		CoinCode        string
		Provider        *string
		Instrument      *string
		QuoteCurrency   *string
		Price           *decimal.Decimal
		SourceUpdatedAt *time.Time
		ReceivedAt      *time.Time
	}
	// The registry owns membership. A changed/removed mapping immediately hides
	// evidence from the old instrument in the same database snapshot.
	query := `
		WITH db_time AS MATERIALIZED (SELECT clock_timestamp() AS now)
		SELECT db_time.now, coin.id AS coin_id, coin.code AS coin_code,
		       observation.provider, observation.instrument,
		       observation.quote_currency, observation.price,
		       observation.source_updated_at, observation.received_at
		  FROM coins coin
		 CROSS JOIN db_time
		  LEFT JOIN market_rate_observations observation ON observation.coin_id = coin.id
		   AND jsonb_typeof(coin.meta->'rate_sources'->observation.provider) = 'string'
		   AND observation.instrument = coin.meta->'rate_sources'->>observation.provider
		   AND NOT EXISTS (
		       SELECT 1 FROM coins duplicate
		        WHERE duplicate.id <> coin.id
		          AND jsonb_typeof(duplicate.meta->'rate_sources'->observation.provider) = 'string'
		          AND duplicate.meta->'rate_sources'->>observation.provider = observation.instrument
		   )
	`
	var args []any
	if len(coinCodes) > 0 {
		query += " WHERE coin.code IN ?"
		args = append(args, coinCodes)
	}
	query += " ORDER BY coin.code, observation.provider"
	err := s.db.WithContext(ctx).Raw(query, args...).Scan(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("read market rates: %w", err)
	}
	found := make(map[string]bool)
	result := make([]Rate, 0)
	for start := 0; start < len(rows); {
		end := start + 1
		for end < len(rows) && rows[end].CoinCode == rows[start].CoinCode {
			end++
		}
		observations := make([]Observation, 0, end-start)
		for _, row := range rows[start:end] {
			if row.Provider == nil || row.Price == nil || row.ReceivedAt == nil ||
				row.Instrument == nil || row.QuoteCurrency == nil {
				continue
			}
			observations = append(observations, Observation{
				CoinCode: row.CoinCode, Provider: *row.Provider, Instrument: *row.Instrument,
				QuoteCurrency: *row.QuoteCurrency, Price: *row.Price,
				SourceUpdatedAt: row.SourceUpdatedAt, ReceivedAt: *row.ReceivedAt,
			})
		}
		found[rows[start].CoinCode] = true
		result = append(result, Aggregate(rows[start].CoinID, rows[start].CoinCode, observations, rows[start].Now, policy))
		start = end
	}
	for _, code := range coinCodes {
		if !found[code] {
			return nil, ErrUnknownCoin
		}
	}
	return result, nil
}

func (s *Store) ProviderStatuses(ctx context.Context) ([]ProviderStatus, error) {
	statuses := make([]ProviderStatus, 0)
	err := s.db.WithContext(ctx).Raw(`
		SELECT provider, last_attempt_at, last_success_at, next_poll_at,
		       COALESCE(last_error_code, '') AS last_error_code, consecutive_failures
		  FROM market_rate_provider_polls ORDER BY provider
	`).Scan(&statuses).Error
	if err != nil {
		return nil, fmt.Errorf("read market rate provider statuses: %w", err)
	}
	return statuses, nil
}
