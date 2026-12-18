package rates

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/reqctx"
	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"
)

type Store struct {
	db *gorm.DB
	// The networks this install runs: Quoted lists a coin only when it has an asset on one.
	running []uuid.UUID
}

func NewStore(db *gorm.DB, running ...uuid.UUID) (*Store, error) {
	if db == nil {
		return nil, errors.New("rates store requires a database")
	}
	return &Store{db: db, running: running}, nil
}

type observationRow struct {
	Now             time.Time
	CoinID          uuid.UUID
	CoinCode        string
	Provider        *string
	Instrument      *string
	Price           *decimal.Decimal
	SourceUpdatedAt *time.Time
	ReceivedAt      *time.Time
	Enabled         *bool
}

// The one definition of counted evidence, shared by the read path and the collector; never fork it.
const observationSQL = `
	WITH db_time AS MATERIALIZED (SELECT clock_timestamp() AS now)
	SELECT db_time.now, coin.id AS coin_id, coin.code AS coin_code,
	       observation.provider, observation.instrument, observation.price,
	       observation.source_updated_at, observation.received_at,
	       COALESCE(state.enabled, true) AS enabled
	  FROM coins coin
	 CROSS JOIN db_time
	  LEFT JOIN market_rate_observations observation ON observation.coin_id = coin.id
	   AND jsonb_typeof(coin.rate_sources->observation.provider) = 'string'
	   AND observation.instrument = coin.rate_sources->>observation.provider
	   AND NOT EXISTS (
	       SELECT 1 FROM coins duplicate
	        WHERE duplicate.id <> coin.id
	          AND jsonb_typeof(duplicate.rate_sources->observation.provider) = 'string'
	          AND duplicate.rate_sources->>observation.provider = observation.instrument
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
	if row.Provider == nil || row.Price == nil || row.ReceivedAt == nil || row.Instrument == nil {
		return Observation{}, false
	}
	return Observation{
		CoinCode: row.CoinCode, Provider: *row.Provider, Instrument: *row.Instrument, Price: *row.Price,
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
		result = append(result, Aggregate(rows[start].CoinCode, observations, rows[start].Now, policy))
		start = end
	}
	for _, code := range coinCodes {
		if !found[code] {
			return nil, ErrUnknownCoin
		}
	}
	return result, nil
}

// Each coin with a fresh aggregate now writes it as its close for today (UTC), replacing an earlier one of the day, so
// the day's last write stands. A coin with none keeps what it had. Returns the fresh rates it wrote.
func (s *Store) KeepDailyCloses(ctx context.Context, policy Policy) ([]Rate, error) {
	listed, err := s.List(ctx, nil, policy)
	if err != nil {
		return nil, err
	}
	fresh := make([]Rate, 0, len(listed))
	codes, prices := make([]string, 0, len(listed)), make([]string, 0, len(listed))
	for _, rate := range listed {
		if rate.Status == "fresh" && rate.Price != nil {
			fresh = append(fresh, rate)
			codes, prices = append(codes, rate.CoinCode), append(prices, rate.Price.String())
		}
	}
	if len(fresh) == 0 {
		return fresh, nil
	}
	if err := s.db.WithContext(ctx).Exec(`
		WITH stamp AS MATERIALIZED (SELECT clock_timestamp() AS now)
		INSERT INTO market_rate_daily (coin_id, day, price, observed_at)
		SELECT coin.id, (stamp.now AT TIME ZONE 'UTC')::date, close.price, stamp.now
		  FROM unnest(?::text[], ?::numeric[]) AS close (code, price)
		  JOIN coins AS coin ON coin.code = close.code
		 CROSS JOIN stamp
		ON CONFLICT (coin_id, day) DO UPDATE SET price = EXCLUDED.price, observed_at = EXCLUDED.observed_at
		 WHERE EXCLUDED.observed_at >= market_rate_daily.observed_at
	`, sqlfrag.TextArray(codes), sqlfrag.TextArray(prices)).Error; err != nil {
		return nil, fmt.Errorf("keep the daily closes: %w", err)
	}
	return fresh, nil
}

// The API's list: the coins with an asset on a network this install runs, all of them or those codes name in any case;
// a code naming none of them is ErrUnknownCoin. No activity flag plays a part: a coin is quoted when it is mapped.
func (s *Store) Quoted(ctx context.Context, codes []string, policy Policy) ([]Rate, error) {
	if err := policy.Validate(); err != nil {
		return nil, err
	}
	named := s.db.Where("false")
	for _, code := range codes {
		if !ValidCoinCode(code) {
			return nil, ErrUnknownCoin
		}
		// uq_coins_lower_code: a code names at most one coin in any case.
		named = named.Or("lower(coin.code) = lower(?)", code)
	}
	listed := make([]string, 0)
	if len(s.running) > 0 {
		query := s.db.WithContext(ctx).Table("coins AS coin").Where(`EXISTS (
			SELECT 1 FROM chain_assets AS asset WHERE asset.coin_id = coin.id AND asset.blockchain_id IN ?)`, s.running)
		if len(codes) > 0 {
			query = query.Where(named)
		}
		if err := query.Pluck("coin.code", &listed).Error; err != nil {
			return nil, fmt.Errorf("read quoted coins: %w", err)
		}
	}
	if len(listed) != len(codes) && len(codes) > 0 {
		return nil, ErrUnknownCoin
	}
	if len(listed) == 0 {
		return []Rate{}, nil
	}
	return s.List(ctx, listed, policy)
}

// A pair with no row was never decided, which means enabled.
func (s *Store) SourceStates(ctx context.Context) ([]SourceState, error) {
	var rows []struct {
		CoinCode      string
		Provider      string
		Enabled       bool
		Reason        string
		ObservedPrice *decimal.Decimal
		PeerMedian    *decimal.Decimal
		PeerCount     *int
		DeviationBPS  *int `gorm:"column:deviation_bps"`
		ChangedAt     *time.Time
		ChangedBy     string
	}
	err := s.db.WithContext(ctx).Raw(`
		SELECT coin.code AS coin_code, mapping.key AS provider,
		       COALESCE(state.enabled, true) AS enabled,
		       COALESCE(state.reason, '') AS reason,
		       state.observed_price, state.peer_median, state.peer_count, state.deviation_bps,
		       state.changed_at, COALESCE(state.changed_by, '') AS changed_by
		  FROM coins coin
		  JOIN LATERAL jsonb_each(
		       CASE WHEN jsonb_typeof(coin.rate_sources) = 'object'
		            THEN coin.rate_sources ELSE '{}'::jsonb END) AS mapping ON true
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
// Names the person a switch is bound to, on the change's transaction, and the metadata its audit row keeps.
type SourceStateBinding func(tx *gorm.DB, pair string) (person string, metadata map[string]any, err error)

func (s *Store) SetSourceState(
	ctx context.Context, coinCode, provider string, enabled bool, reason, changedBy string, bind SourceStateBinding,
) (SourceState, error) {
	if !ValidCoinCode(coinCode) {
		return SourceState{}, ErrUnknownCoin
	}
	if !SupportedProvider(provider) {
		return SourceState{}, ErrUnmappedProvider
	}
	state := SourceState{Provider: provider}
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var target struct {
			ID     uuid.UUID
			Code   string
			Mapped bool
		}
		// In any case, as Quoted reads codes: uq_coins_lower_code keeps it to one coin.
		found := tx.Raw(`
			SELECT coin.id, coin.code, jsonb_typeof(coin.rate_sources->?::text) = 'string' AS mapped
			  FROM coins coin WHERE lower(coin.code) = lower(?)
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
		state.CoinCode = target.Code
		actor, metadata := changedBy, map[string]any{}
		if bind != nil {
			var err error
			if actor, metadata, err = bind(tx, target.Code+":"+provider); err != nil {
				return err
			}
		}
		recorded, err := json.Marshal(metadata)
		if err != nil {
			return err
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
				coin_id, provider, enabled, reason,
				observed_price, peer_median, peer_count, deviation_bps, changed_at, changed_by
			) VALUES (?, ?, ?, NULLIF(btrim(?), ''), NULL, NULL, NULL, NULL, clock_timestamp(), ?)
			ON CONFLICT (coin_id, provider) DO UPDATE
			   SET enabled = EXCLUDED.enabled, reason = EXCLUDED.reason,
			       observed_price = NULL, peer_median = NULL, peer_count = NULL, deviation_bps = NULL,
			       recovering_since = NULL, changed_at = EXCLUDED.changed_at, changed_by = EXCLUDED.changed_by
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
		requestID, sourceIP, userAgent := reqctx.AuditSource(ctx)
		return tx.Exec(`
			INSERT INTO audit_events (
				id, actor_type, actor_id, action, target_type, target_id, before_state, after_state, metadata,
				request_id, source_ip, user_agent, occurred_at
			) VALUES (gen_random_uuid(), 'admin_user', ?, 'rate_source.configure', 'rate_source', ?,
			          jsonb_build_object('enabled', ?::boolean, 'reason', ?::text),
			          jsonb_build_object('enabled', ?::boolean, 'reason', ?::text), ?::jsonb, ?, ?::inet, ?,
			          clock_timestamp())
		`, actor, target.Code+":"+provider, stored.PreviousState, stored.PreviousReason,
			stored.Enabled, stored.Reason, string(recorded), requestID, sourceIP, userAgent).Error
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
