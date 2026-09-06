package rates

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"sync"
	"time"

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

func providerBatchLimit(provider string) int {
	switch provider {
	case "kraken":
		return 8
	case "bitfinex":
		return 7
	case "bitstamp", "gemini":
		return 8
	case "coinranking":
		return 50
	default:
		return 0
	}
}

func providerInterval(provider string) (time.Duration, error) {
	switch provider {
	case "kraken", "bitfinex":
		return time.Minute, nil
	case "bitstamp", "gemini":
		// Eight sequential pair requests per claim, paced at one per second, is
		// 480 requests an hour: inside Bitstamp's 10,000 per 10 minutes and
		// Gemini's 120 per minute, and inside Gemini's stricter advice to stay
		// at or under one request per second.
		return time.Minute, nil
	case "coinranking":
		// One batched request per claim, at least 600 seconds apart, is at most
		// 4,464 requests in 31 days, including failed requests and restarts.
		return 10 * time.Minute, nil
	default:
		return 0, errors.New("unsupported rate provider")
	}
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

// selectAssets advances a durable lexical cursor before HTTP begins. Failed or
// unlisted instruments therefore cannot monopolize the first batch forever.
// ponytail: registry-wide JSON scans suit a small coin registry; normalize/index
// mappings if registry size makes these bounded polling queries expensive.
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

// Collect independently claims providers, so a slow or unavailable source does
// not delay healthy sources. It never holds a database transaction over HTTP.
//
// The policy travels with the poll because suspension is decided here, on the
// write path, and not in Aggregate: a GET must not disable anything.
func (s *Store) Collect(ctx context.Context, providers []Provider, policy Policy) error {
	results := make([]error, len(providers))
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
	return errors.Join(results...)
}

// finish commits valid partial data even when the provider reports a failure.
// Its returned provider error follows that commit; database/fencing failures
// roll everything back. For an unchanged instrument, only a newer source
// timestamp may replace timestamped data.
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
		var coins []struct {
			ID         uuid.UUID
			Code       string
			Instrument *string
		}
		codes := make([]string, 0, len(observations))
		for _, observation := range observations {
			codes = append(codes, observation.CoinCode)
		}
		// SHARE prevents a mapping edit racing the final publication. The runtime
		// reads registry metadata only; operators retain control of instrument IDs.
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

// evaluateSources judges the prices THIS poll just wrote against their peers,
// and records the ones that disagree. It runs inside the poll transaction, so an
// observation and the suspension it triggers commit together or not at all.
//
// A poll accuses only its own provider. Judging a peer would mean judging a
// price that arrived earlier, which has two consequences and both are wrong: an
// operator restoring a source would see it disabled again by the next unrelated
// poll, before the source ever got to report a new price; and a source could be
// convicted for standing still while the market moved around it. Every price is
// examined the moment it arrives, which is the only moment it is news.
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
		// Only a source that is currently on can be switched off here: a
		// suspension keeps the evidence that caused it until someone clears it.
		if err := tx.Exec(`
			INSERT INTO market_rate_source_states (
				coin_id, provider, enabled, reason, detail,
				observed_price, peer_median, deviation_bps, changed_at, changed_by
			) VALUES (?, ?, false, ?, ?, ?, ?, ?, clock_timestamp(), 'collector')
			ON CONFLICT (coin_id, provider) DO UPDATE
			   SET enabled = false, reason = EXCLUDED.reason, detail = EXCLUDED.detail,
			       observed_price = EXCLUDED.observed_price, peer_median = EXCLUDED.peer_median,
			       deviation_bps = EXCLUDED.deviation_bps, changed_at = EXCLUDED.changed_at,
			       changed_by = EXCLUDED.changed_by
			 WHERE market_rate_source_states.enabled
		`, coinIDs[state.CoinCode], state.Provider, state.Reason, state.Detail,
			state.ObservedPrice, state.PeerMedian, state.DeviationBPS).Error; err != nil {
			return err
		}
	}
	return nil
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
