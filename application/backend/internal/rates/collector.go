package rates

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"fiatless/internal/tasks"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const pollLease = 120 * time.Second

var (
	errPollLeaseLost    = errors.New("market rate polling lease lost")
	providerCodePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
)

type pollClaim struct {
	Provider string
	Fence    int64
}

// How many coins one poll asks a venue for: one trade request each.
func providerBatchLimit(provider string) int {
	switch provider {
	case "kraken", "bitstamp", "gemini", "btse":
		return 8
	case "bitfinex":
		return 7
	default:
		return 0
	}
}

// Inside each venue's public limit: Kraken's one a second, Bitfinex's 15 trades calls a minute, Gemini's advised one a
// second, BTSE's 15 queries a second.
func RequestsPerSecond(provider string) float64 {
	switch provider {
	case "kraken", "bitstamp", "gemini":
		return 1
	case "bitfinex":
		return 0.2
	case "btse":
		return 2
	default:
		return 0
	}
}

// Every provider is due this often, and its own task asks every PollTick, so a poll starts at most one tick late.
const (
	pollInterval = 25 * time.Second
	PollTick     = 5 * time.Second
)

func providerInterval(provider string) (time.Duration, error) {
	if !SupportedProvider(provider) {
		return 0, errors.New("unsupported rate provider")
	}
	return pollInterval, nil
}

// The longest a provider takes to come round to a coin again: its interval or its paced batch, whichever is longer,
// plus a tick. Bitfinex's seven coins at one request per five seconds make it the slowest.
func SlowestPollCycle() time.Duration {
	var slowest time.Duration
	for _, provider := range supportedProviders {
		batch := time.Duration(float64(providerBatchLimit(provider)) / RequestsPerSecond(provider) * float64(time.Second))
		slowest = max(slowest, max(pollInterval, batch)+PollTick)
	}
	return slowest
}

func (s *Store) claim(ctx context.Context, provider string) (pollClaim, bool, error) {
	interval, err := providerInterval(provider)
	if err != nil {
		return pollClaim{}, false, err
	}
	var claim pollClaim
	result := s.db.WithContext(ctx).Raw(`
		WITH db_time AS MATERIALIZED (SELECT clock_timestamp() AS now)
		INSERT INTO market_rate_provider_polls (
			provider, fence, lease_expires_at, next_poll_at, last_attempt_at
		)
		SELECT ?, 1, now + make_interval(secs => ?),
		       now + make_interval(secs => ?), now FROM db_time
		ON CONFLICT (provider) DO UPDATE
		   SET fence = market_rate_provider_polls.fence + 1,
		       lease_expires_at = EXCLUDED.lease_expires_at,
		       next_poll_at = EXCLUDED.next_poll_at,
		       last_attempt_at = EXCLUDED.last_attempt_at
		 WHERE market_rate_provider_polls.next_poll_at <= EXCLUDED.last_attempt_at
		   AND (market_rate_provider_polls.lease_expires_at IS NULL OR
		        market_rate_provider_polls.lease_expires_at <= EXCLUDED.last_attempt_at)
		RETURNING provider, fence
	`, provider, pollLease.Seconds(), interval.Seconds()).Scan(&claim)
	if result.Error != nil {
		return pollClaim{}, false, fmt.Errorf("claim market rate poll: %w", result.Error)
	}
	return claim, result.RowsAffected == 1, nil
}

// Advance the cursor before HTTP, so failing instruments cannot monopolize the first batch.
// Limit: registry-wide JSON scans assume a small coin registry.
func (s *Store) selectAssets(ctx context.Context, claim pollClaim) ([]Asset, error) {
	assets := make([]Asset, 0)
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var poll struct{ LastCoinCode *string }
		locked := tx.Raw(`
			SELECT last_coin_code FROM market_rate_provider_polls
			 WHERE provider = ? AND fence = ? AND lease_expires_at > clock_timestamp()
			 FOR UPDATE
		`, claim.Provider, claim.Fence).Scan(&poll)
		if locked.Error != nil {
			return locked.Error
		}
		if locked.RowsAffected != 1 {
			return errPollLeaseLost
		}
		if err := tx.Raw(`
			SELECT coin.code AS coin_code, coin.symbol,
			       coin.meta->'rate_sources'->>?::text AS instrument
			  FROM coins coin
			 WHERE jsonb_typeof(coin.meta->'rate_sources'->?::text) = 'string'
			   AND btrim(coin.meta->'rate_sources'->>?::text) <> ''
			   AND coin.code <> '' AND octet_length(coin.code) <= 128
			   AND coin.code !~ '[[:space:][:cntrl:],]'
			   AND NOT EXISTS (
			       SELECT 1 FROM coins duplicate
			        WHERE duplicate.id <> coin.id
			          AND jsonb_typeof(duplicate.meta->'rate_sources'->?::text) = 'string'
			          AND duplicate.meta->'rate_sources'->>?::text = coin.meta->'rate_sources'->>?::text
			   )
			 ORDER BY (?::text IS NULL OR coin.code COLLATE "C" > ?::text COLLATE "C") DESC,
			          coin.code COLLATE "C"
			 LIMIT ?
		`, claim.Provider, claim.Provider, claim.Provider, claim.Provider, claim.Provider, claim.Provider, poll.LastCoinCode,
			poll.LastCoinCode, providerBatchLimit(claim.Provider)).Scan(&assets).Error; err != nil {
			return err
		}
		if len(assets) > 0 {
			poll.LastCoinCode = &assets[len(assets)-1].CoinCode
		}
		advanced := tx.Exec(`
			UPDATE market_rate_provider_polls
			   SET last_coin_code = ?,
			       lease_expires_at = CASE WHEN ? THEN NULL ELSE lease_expires_at END
			 WHERE provider = ? AND fence = ? AND lease_expires_at > clock_timestamp()
		`, poll.LastCoinCode, len(assets) == 0, claim.Provider, claim.Fence)
		if advanced.Error != nil {
			return advanced.Error
		}
		if advanced.RowsAffected != 1 {
			return errPollLeaseLost
		}
		return nil
	})
	return assets, err
}

// Never holds a transaction over HTTP; suspension is decided here because a GET must not disable anything.
func (s *Store) Collect(ctx context.Context, providers []Provider, policy Policy) error {
	results := make([]error, len(providers))
	var polled atomic.Int32
	var group sync.WaitGroup
	for i, provider := range providers {
		group.Add(1)
		go func(i int, provider Provider) {
			defer group.Done()
			if provider == nil {
				results[i] = errors.New("missing rate provider")
				return
			}
			claim, acquired, err := s.claim(ctx, provider.Name())
			if err != nil || !acquired {
				results[i] = err
				return
			}
			polled.Add(1)
			assets, err := s.selectAssets(ctx, claim)
			if err != nil || len(assets) == 0 {
				results[i] = err
				return
			}
			fetchContext, cancel := context.WithTimeout(ctx, 45*time.Second)
			observations, fetchErr := provider.Fetch(fetchContext, assets)
			cancel()
			finishContext, cancelFinish := context.WithTimeout(ctx, 10*time.Second)
			defer cancelFinish()
			if err := s.finish(finishContext, claim, observations, fetchErr, policy); err != nil {
				results[i] = fmt.Errorf("%s: %w", claim.Provider, err)
			}
		}(i, provider)
	}
	group.Wait()
	if err := errors.Join(results...); err != nil || polled.Load() > 0 {
		return err
	}
	// Nothing due here, or another replica polling: a heartbeat, so a provider that fails every poll stays failing.
	return tasks.ErrContended
}

// Commits valid partial data even on a provider failure; only a newer source timestamp replaces timestamped data.
func (s *Store) finish(ctx context.Context, claim pollClaim, observations []Observation, fetchErr error, policy Policy) error {
	outcome := safeProviderError(fetchErr)
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var clock struct{ Now time.Time }
		locked := tx.Raw(`
			SELECT clock_timestamp() AS now FROM market_rate_provider_polls
			 WHERE provider = ? AND fence = ? AND lease_expires_at > clock_timestamp()
			 FOR UPDATE
		`, claim.Provider, claim.Fence).Scan(&clock)
		if locked.Error != nil {
			return locked.Error
		}
		if locked.RowsAffected != 1 {
			return errPollLeaseLost
		}
		hostNow := time.Now()
		var coins []struct {
			ID         uuid.UUID
			Code       string
			Instrument *string
		}
		codes := make([]string, 0, len(observations))
		for _, observation := range observations {
			codes = append(codes, observation.CoinCode)
		}
		// FOR SHARE: a mapping edit must not race the final publication.
		if err := tx.Raw(`
			SELECT coin.id, coin.code, coin.meta->'rate_sources'->>?::text AS instrument
			  FROM coins coin WHERE coin.code IN ?
			   AND jsonb_typeof(coin.meta->'rate_sources'->?::text) = 'string'
			   AND NOT EXISTS (
			       SELECT 1 FROM coins duplicate
			        WHERE duplicate.id <> coin.id
			          AND jsonb_typeof(duplicate.meta->'rate_sources'->?::text) = 'string'
			          AND duplicate.meta->'rate_sources'->>?::text = coin.meta->'rate_sources'->>?::text
			   )
			 ORDER BY coin.id FOR SHARE OF coin
		`, claim.Provider, codes, claim.Provider, claim.Provider, claim.Provider, claim.Provider).Scan(&coins).Error; err != nil {
			return err
		}
		coinIDs := make(map[string]uuid.UUID, len(coins))
		instruments := make(map[string]string, len(coins))
		for _, coin := range coins {
			coinIDs[coin.Code] = coin.ID
			if coin.Instrument != nil {
				instruments[coin.Code] = *coin.Instrument
			}
		}
		valid := make(map[string]Observation, len(observations))
		seen := make(map[string]bool, len(observations))
		for _, observation := range observations {
			// The provider stamped the receipt with this host's clock; keep its age, on the database's clock.
			if !observation.ReceivedAt.IsZero() {
				observation.ReceivedAt = clock.Now.Add(observation.ReceivedAt.Sub(hostNow))
			}
			if observation.Provider != claim.Provider || coinIDs[observation.CoinCode] == uuid.Nil ||
				observation.Instrument != instruments[observation.CoinCode] ||
				ValidateObservation(observation, clock.Now) != nil || seen[observation.CoinCode] {
				if seen[observation.CoinCode] {
					delete(valid, observation.CoinCode)
				}
				seen[observation.CoinCode] = true
				if outcome == nil {
					outcome = &ProviderError{Code: "invalid_response"}
				}
				continue
			}
			seen[observation.CoinCode] = true
			valid[observation.CoinCode] = observation
		}
		if len(valid) == 0 && outcome == nil {
			outcome = &ProviderError{Code: "empty_response"}
		}
		for code, observation := range valid {
			if err := tx.Exec(`
				INSERT INTO market_rate_observations (
					coin_id, provider, quote_currency, instrument, price,
					source_updated_at, received_at
				) VALUES (?, ?, ?, ?, ?, ?, ?)
				ON CONFLICT (coin_id, provider) DO UPDATE
				   SET quote_currency = EXCLUDED.quote_currency, instrument = EXCLUDED.instrument,
				       price = EXCLUDED.price, source_updated_at = EXCLUDED.source_updated_at,
				       received_at = EXCLUDED.received_at
				 WHERE market_rate_observations.instrument <> EXCLUDED.instrument OR CASE
				   WHEN market_rate_observations.source_updated_at IS NOT NULL THEN
				        EXCLUDED.source_updated_at > market_rate_observations.source_updated_at
				   ELSE EXCLUDED.received_at > market_rate_observations.received_at
				 END
			`, coinIDs[code], claim.Provider, observation.QuoteCurrency,
				observation.Instrument, observation.Price, observation.SourceUpdatedAt, observation.ReceivedAt).Error; err != nil {
				return err
			}
		}
		if err := evaluateSources(tx, claim.Provider, slices.Sorted(maps.Keys(valid)), policy); err != nil {
			return err
		}
		var code *string
		retryAfter := time.Duration(0)
		if outcome != nil {
			code, retryAfter = &outcome.Code, outcome.RetryAfter
		}
		finished := tx.Exec(`
			WITH db_time AS MATERIALIZED (SELECT clock_timestamp() AS now)
			UPDATE market_rate_provider_polls
			   SET lease_expires_at = NULL,
			       next_poll_at = GREATEST(next_poll_at, db_time.now + make_interval(secs => ?)),
			       last_success_at = CASE WHEN ?::text IS NULL THEN db_time.now ELSE last_success_at END,
			       last_error_code = ?,
			       consecutive_failures = CASE WHEN ?::text IS NULL THEN 0 ELSE consecutive_failures + 1 END
			  FROM db_time
			 WHERE provider = ? AND fence = ? AND lease_expires_at > db_time.now
		`, retryAfter.Seconds(), code, code, code, claim.Provider, claim.Fence)
		if finished.Error != nil {
			return finished.Error
		}
		if finished.RowsAffected != 1 {
			return errPollLeaseLost
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("finish market rate poll: %w", err)
	}
	if outcome != nil {
		return outcome
	}
	return nil
}

// Judges only this poll's provider: judging peers would re-disable a restored source before it reports,
// or convict one for standing still while the market moved.
func evaluateSources(tx *gorm.DB, provider string, coinCodes []string, policy Policy) error {
	if len(coinCodes) == 0 {
		return nil
	}
	rows, err := readObservations(tx, coinCodes)
	if err != nil {
		return err
	}
	observations := make([]Observation, 0, len(rows))
	coinIDs := make(map[string]uuid.UUID, len(rows))
	var now time.Time
	for _, row := range rows {
		now, coinIDs[row.CoinCode] = row.Now, row.CoinID
		if observation, ok := row.observation(); ok {
			observations = append(observations, observation)
		}
	}
	for _, state := range EvaluateSourceStates(observations, now, policy) {
		if state.Provider != provider {
			continue
		}
		// Only an enabled source is switched off here; a suspension keeps its evidence until it returns or is cleared.
		if err := tx.Exec(`
			INSERT INTO market_rate_source_states (
				coin_id, provider, enabled, reason,
				observed_price, peer_median, peer_count, deviation_bps, changed_at, changed_by
			) VALUES (?, ?, false, ?, ?, ?, ?, ?, clock_timestamp(), 'collector')
			ON CONFLICT (coin_id, provider) DO UPDATE
			   SET enabled = false, reason = EXCLUDED.reason,
			       observed_price = EXCLUDED.observed_price, peer_median = EXCLUDED.peer_median,
			       peer_count = EXCLUDED.peer_count, deviation_bps = EXCLUDED.deviation_bps,
			       changed_at = EXCLUDED.changed_at, changed_by = EXCLUDED.changed_by
			 WHERE market_rate_source_states.enabled
		`, coinIDs[state.CoinCode], state.Provider, state.Reason,
			state.ObservedPrice, state.PeerMedian, state.PeerCount, state.DeviationBPS).Error; err != nil {
			return err
		}
	}
	for _, recovery := range EvaluateRecoveries(observations, now, policy) {
		if recovery.Provider != provider {
			continue
		}
		if err := judgeRecovery(tx, coinIDs[recovery.CoinCode], recovery); err != nil {
			return err
		}
	}
	return nil
}

// Only the collector's own suspensions return by themselves; a person's decision stays a person's.
const collectorSuspension = `coin_id = ? AND provider = ? AND NOT enabled AND changed_by = 'collector'
	AND reason = 'outlier'`

// A price near its peers starts the wait, one away ends it; the wait over and the price still near, the source returns.
func judgeRecovery(tx *gorm.DB, coinID uuid.UUID, recovery Recovery) error {
	if !recovery.Near {
		return tx.Exec(`UPDATE market_rate_source_states SET recovering_since = NULL
			WHERE `+collectorSuspension+` AND recovering_since IS NOT NULL`, coinID, recovery.Provider).Error
	}
	if err := tx.Exec(`UPDATE market_rate_source_states SET recovering_since = clock_timestamp()
		WHERE `+collectorSuspension+` AND recovering_since IS NULL`, coinID, recovery.Provider).Error; err != nil {
		return err
	}
	// One statement: the switch and its audit row stand or fall together.
	return tx.Exec(`
		WITH recovered AS (
			UPDATE market_rate_source_states
			   SET enabled = true, reason = ?, observed_price = NULL, peer_median = NULL, peer_count = NULL,
			       deviation_bps = NULL, recovering_since = NULL, changed_at = clock_timestamp(), changed_by = 'collector'
			 WHERE `+collectorSuspension+` AND recovering_since <= clock_timestamp() - make_interval(secs => ?)
			RETURNING old.recovering_since, old.observed_price
		)
		INSERT INTO audit_events (
			id, actor_type, actor_id, action, target_type, target_id, before_state, after_state, metadata, occurred_at
		)
		SELECT gen_random_uuid(), 'worker', 'collector', 'rate_source.recover', 'rate_source', coin.code || ':' || ?::text,
		       jsonb_build_object('enabled', false, 'reason', ?::text),
		       jsonb_build_object('enabled', true, 'reason', ?::text),
		       jsonb_build_object('near_peers_since', recovered.recovering_since, 'price', ?::text,
		                          'peer_median', ?::text, 'suspended_price', recovered.observed_price::text,
		                          'cooldown_seconds', ?::integer),
		       clock_timestamp()
		  FROM recovered JOIN coins AS coin ON coin.id = ?
	`, ReasonRecovered, coinID, recovery.Provider, RecoveryCooldown.Seconds(), recovery.Provider, ReasonOutlier,
		ReasonRecovered, recovery.Price.String(), recovery.PeerMedian.String(), int(RecoveryCooldown.Seconds()),
		coinID).Error
}

func safeProviderError(err error) *ProviderError {
	if err == nil {
		return nil
	}
	var providerErr *ProviderError
	if errors.As(err, &providerErr) && providerErr != nil && providerCodePattern.MatchString(providerErr.Code) {
		return &ProviderError{Code: providerErr.Code, RetryAfter: max(providerErr.RetryAfter, 0)}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return &ProviderError{Code: "request_timeout"}
	}
	return &ProviderError{Code: "provider_error"}
}
