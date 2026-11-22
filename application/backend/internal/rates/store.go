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

type Store struct{ db *gorm.DB }

func NewStore(db *gorm.DB) (*Store, error) {
	if db == nil {
		return nil, errors.New("rates store requires a database")
	}
	return &Store{db: db}, nil
}

type observationRow struct {
	Now             time.Time
	CoinID          uuid.UUID
	CoinCode        string
	Provider        *string
	Instrument      *string
	QuoteCurrency   *string
	Price           *decimal.Decimal
	SourceUpdatedAt *time.Time
	ReceivedAt      *time.Time
	Enabled         *bool
}

// The one definition of counted evidence, shared by the read path and the collector; never fork it.
const observationSQL = `
	WITH db_time AS MATERIALIZED (SELECT clock_timestamp() AS now)
	SELECT db_time.now, coin.id AS coin_id, coin.code AS coin_code,
	       observation.provider, observation.instrument,
	       observation.quote_currency, observation.price,
	       observation.source_updated_at, observation.received_at,
	       COALESCE(state.enabled, true) AS enabled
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
	  LEFT JOIN market_rate_source_states state ON state.coin_id = observation.coin_id
	   AND state.provider = observation.provider
`

func readObservations(db *gorm.DB, coinCodes []string) ([]observationRow, error) {
	query, args := observationSQL, []any(nil)
	if len(coinCodes) > 0 {
		query += " WHERE coin.code IN ?"
		args = append(args, coinCodes)
	}
	query += " ORDER BY coin.code, observation.provider"
	var rows []observationRow
	if err := db.Raw(query, args...).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("read market rates: %w", err)
	}
	return rows, nil
}

func (row observationRow) observation() (Observation, bool) {
	if row.Provider == nil || row.Price == nil || row.ReceivedAt == nil ||
		row.Instrument == nil || row.QuoteCurrency == nil {
		return Observation{}, false
	}
	return Observation{
		CoinCode: row.CoinCode, Provider: *row.Provider, Instrument: *row.Instrument,
		QuoteCurrency: *row.QuoteCurrency, Price: *row.Price,
		SourceUpdatedAt: row.SourceUpdatedAt, ReceivedAt: *row.ReceivedAt,
		Disabled: row.Enabled != nil && !*row.Enabled,
	}, true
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
	rows, err := readObservations(s.db.WithContext(ctx), coinCodes)
	if err != nil {
		return nil, err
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
			if observation, ok := row.observation(); ok {
				observations = append(observations, observation)
			}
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

// A pair with no row was never decided, which means enabled.
func (s *Store) SourceStates(ctx context.Context) ([]SourceState, error) {
	var rows []struct {
		CoinCode      string
		Provider      string
		Enabled       bool
		Reason        string
		Detail        string
		ObservedPrice *decimal.Decimal
		PeerMedian    *decimal.Decimal
		DeviationBPS  *int `gorm:"column:deviation_bps"`
		ChangedAt     *time.Time
		ChangedBy     string
	}
	err := s.db.WithContext(ctx).Raw(`
		SELECT coin.code AS coin_code, mapping.key AS provider,
		       COALESCE(state.enabled, true) AS enabled,
		       COALESCE(state.reason, '') AS reason,
		       COALESCE(state.detail, '') AS detail,
		       state.observed_price, state.peer_median, state.deviation_bps,
		       state.changed_at, COALESCE(state.changed_by, '') AS changed_by
		  FROM coins coin
		  JOIN LATERAL jsonb_each(
		       CASE WHEN jsonb_typeof(coin.meta->'rate_sources') = 'object'
		            THEN coin.meta->'rate_sources' ELSE '{}'::jsonb END) AS mapping ON true
		  LEFT JOIN market_rate_source_states state
		    ON state.coin_id = coin.id AND state.provider = mapping.key
		 WHERE jsonb_typeof(mapping.value) = 'string' AND btrim(mapping.value #>> '{}') <> ''
		   AND mapping.key IN ?
		 ORDER BY coin.code, mapping.key
	`, supportedProviders).Scan(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("read market rate source states: %w", err)
	}
	states := make([]SourceState, 0, len(rows))
	for _, row := range rows {
		states = append(states, SourceState(row))
	}
	return states, nil
}

// Clears the collector's evidence in the same statement that flips the flag.
func (s *Store) SetSourceState(ctx context.Context, coinCode, provider string, enabled bool, reason, changedBy string) (SourceState, error) {
	if !ValidCoinCode(coinCode) {
		return SourceState{}, ErrUnknownCoin
	}
	if !SupportedProvider(provider) {
		return SourceState{}, ErrUnmappedProvider
	}
	state := SourceState{CoinCode: coinCode, Provider: provider}
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var target struct {
			ID     uuid.UUID
			Mapped bool
		}
		found := tx.Raw(`
			SELECT coin.id, jsonb_typeof(coin.meta->'rate_sources'->?::text) = 'string' AS mapped
			  FROM coins coin WHERE coin.code = ?
		`, provider, coinCode).Scan(&target)
		if found.Error != nil {
			return found.Error
		}
		if found.RowsAffected != 1 {
			return ErrUnknownCoin
		}
		if !target.Mapped {
			return ErrUnmappedProvider
		}
		var stored struct {
			Enabled        bool
			Reason         string
			ChangedAt      time.Time
			ChangedBy      string
			PreviousState  bool
			PreviousReason *string
		}
		// clock_timestamp(), not Go time: replica clock skew must not reorder operator changes.
		written := tx.Raw(`
			INSERT INTO market_rate_source_states (
				coin_id, provider, enabled, reason, detail,
				observed_price, peer_median, deviation_bps, changed_at, changed_by
			) VALUES (?, ?, ?, NULLIF(btrim(?), ''), NULL, NULL, NULL, NULL, clock_timestamp(), ?)
			ON CONFLICT (coin_id, provider) DO UPDATE
			   SET enabled = EXCLUDED.enabled, reason = EXCLUDED.reason, detail = NULL,
			       observed_price = NULL, peer_median = NULL, deviation_bps = NULL,
			       changed_at = EXCLUDED.changed_at, changed_by = EXCLUDED.changed_by
			RETURNING new.enabled, COALESCE(new.reason, '') AS reason, new.changed_at, new.changed_by,
			          COALESCE(old.enabled, true) AS previous_state, old.reason AS previous_reason
		`, target.ID, provider, enabled, reason, changedBy).Scan(&stored)
		if written.Error != nil {
			return written.Error
		}
		if written.RowsAffected != 1 {
			return errors.New("market rate source state was not written")
		}
		changedAt := stored.ChangedAt
		state.Enabled, state.Reason = stored.Enabled, stored.Reason
		state.ChangedAt, state.ChangedBy = &changedAt, stored.ChangedBy
		// old is the row this statement replaced, so a concurrent change cannot make the before-state stale.
		return tx.Exec(`
			INSERT INTO audit_events (
				id, actor_type, actor_id, action, target_type, target_id, before_state, after_state, occurred_at
			) VALUES (gen_random_uuid(), 'admin_user', ?, 'rate_source.configure', 'rate_source', ?,
			          jsonb_build_object('enabled', ?::boolean, 'reason', ?::text),
			          jsonb_build_object('enabled', ?::boolean, 'reason', ?::text), clock_timestamp())
		`, changedBy, coinCode+":"+provider, stored.PreviousState, stored.PreviousReason,
			stored.Enabled, stored.Reason).Error
	})
	if err != nil {
		if errors.Is(err, ErrUnknownCoin) || errors.Is(err, ErrUnmappedProvider) {
			return SourceState{}, err
		}
		return SourceState{}, fmt.Errorf("write market rate source state: %w", err)
	}
	return state, nil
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
