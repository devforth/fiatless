// Package rates collects USD reference prices; a rate is never a binding payment quote.
package rates

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/shopspring/decimal"
)

// Provider instruments are explicit: a ticker alone does not identify an asset.
type Asset struct {
	CoinCode   string
	Symbol     string
	Instrument string
}

var (
	ErrUnknownCoin      = errors.New("unknown rate coin")
	ErrUnmappedProvider = errors.New("rate provider is not mapped for this coin")
)

// Mirrored by the CHECKs on market_rate_provider_polls.provider and market_rate_source_states.provider; change all
// three together.
var supportedProviders = []string{"kraken", "bitfinex", "bitstamp", "gemini", "btse"}

func SupportedProvider(provider string) bool {
	return slices.Contains(supportedProviders, provider)
}

type Provider interface {
	Name() string
	Fetch(context.Context, []Asset) ([]Observation, error)
}

func ValidCoinCode(code string) bool {
	return code != "" && len(code) <= 128 && utf8.ValidString(code) &&
		!strings.ContainsRune(code, ',') && strings.IndexFunc(code, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	}) == -1
}

type ProviderError struct {
	Code       string
	RetryAfter time.Duration
}

func (e *ProviderError) Error() string { return "rate provider: " + e.Code }

type Observation struct {
	CoinCode   string `json:"code"`
	Provider   string `json:"provider"`
	Instrument string `json:"instrument"`
	// Always USD (the CHECK on market_rate_observations); the price's name says so.
	QuoteCurrency   string          `json:"-"`
	Price           decimal.Decimal `json:"price_usd"`
	SourceUpdatedAt *time.Time      `json:"source_updated_at"`
	ReceivedAt      time.Time       `json:"received_at"`
	// A suspended source is still collected and shown but votes on nothing.
	Disabled bool `json:"-"`
}

type SourceState struct {
	CoinCode      string
	Provider      string
	Enabled       bool
	Reason        string
	ObservedPrice *decimal.Decimal
	PeerMedian    *decimal.Decimal
	// The fresh sources the median was taken over, this one included.
	PeerCount    *int
	DeviationBPS *int
	ChangedAt    *time.Time
	ChangedBy    string
}

const (
	ReasonOutlier = "outlier"
	// The collector returned a source it had suspended.
	ReasonRecovered = "recovered"
)

// A suspended source returns once its price has stayed within half the band of its peers this long; the narrower
// band keeps a price at the band's edge from flapping in and out.
const RecoveryCooldown = 30 * time.Minute

// Judge a source against its peers, not its own history: a market-wide move would disable them all.
// It needs a majority: with two disagreeing sources the rate stays disputed.
const minimumPeersForAttribution = 3

type ProviderStatus struct {
	Provider            string     `json:"provider"`
	LastAttemptAt       *time.Time `json:"last_attempt_at"`
	LastSuccessAt       *time.Time `json:"last_success_at"`
	NextPollAt          *time.Time `json:"next_poll_at"`
	LastErrorCode       string     `json:"last_error_code"`
	ConsecutiveFailures int        `json:"consecutive_failures"`
}

type Policy struct {
	MaxAge          time.Duration
	MaxDeviationBPS int
}

// A price outlives this many polls of its slowest provider, so one late poll cannot flip a coin stale.
const freshnessPolls = 3

const maximumMaxAge = 5 * time.Minute

func DefaultPolicy() Policy { return Policy{MaxAge: maximumMaxAge, MaxDeviationBPS: 200} }

// Derived from the polling: freshnessPolls cycles of the slowest provider.
func MinimumMaxAge() time.Duration { return freshnessPolls * SlowestPollCycle() }

func (p Policy) Validate() error {
	if minimum := MinimumMaxAge(); p.MaxAge < minimum || p.MaxAge > maximumMaxAge {
		return fmt.Errorf("rate maximum age must be between %s and %s: %d polls of the slowest provider (%s) fit inside it",
			minimum, maximumMaxAge, freshnessPolls, SlowestPollCycle())
	}
	if p.MaxDeviationBPS < 1 || p.MaxDeviationBPS > 1000 {
		return errors.New("rate maximum deviation must be between 1 and 1000 basis points")
	}
	return nil
}

// GET /rates encodes it; its sources and observations are the operator's (GET /admin/rates/sources).
type Rate struct {
	CoinCode     string           `json:"code"`
	Price        *decimal.Decimal `json:"price_usd"`
	Status       string           `json:"status"`
	Sources      []string         `json:"-"`
	AsOf         *time.Time       `json:"as_of"`
	ExpiresAt    *time.Time       `json:"expires_at"`
	Observations []Observation    `json:"-"`
}

var pricePattern = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+)?(?:[eE][+-]?[0-9]+)?$`)

// Bounds input and exponent first, so a tiny response cannot allocate gigabytes.
func ParsePrice(raw string) (decimal.Decimal, error) {
	if len(raw) == 0 || len(raw) > 128 || !pricePattern.MatchString(raw) {
		return decimal.Zero, errors.New("invalid price")
	}
	price, err := decimal.NewFromString(raw)
	if err != nil || !validPrice(price) {
		return decimal.Zero, errors.New("invalid price")
	}
	return price, nil
}

func validPrice(price decimal.Decimal) bool {
	return price.Exponent() >= -36 && price.Exponent() <= 18 &&
		price.Coefficient().BitLen() <= 256 && price.IsPositive() &&
		price.GreaterThanOrEqual(decimal.New(1, -24)) && price.LessThanOrEqual(decimal.New(1, 18))
}

func ValidateObservation(o Observation, now time.Time) error {
	if !ValidCoinCode(o.CoinCode) || o.QuoteCurrency != "USD" || !SupportedProvider(o.Provider) {
		return errors.New("unsupported rate identity")
	}
	if o.Instrument == "" || len(o.Instrument) > 64 || !validPrice(o.Price) {
		return errors.New("invalid rate observation")
	}
	if o.ReceivedAt.IsZero() || o.ReceivedAt.After(now.Add(5*time.Second)) {
		return errors.New("invalid rate receipt time")
	}
	if o.SourceUpdatedAt != nil && (o.SourceUpdatedAt.IsZero() ||
		o.SourceUpdatedAt.After(o.ReceivedAt.Add(5*time.Second)) ||
		o.SourceUpdatedAt.After(now.Add(5*time.Second))) {
		return errors.New("invalid rate source time")
	}
	return nil
}

// Recomputed at read time, so a stopped collector cannot leave a price "fresh".
func Aggregate(code string, observations []Observation, now time.Time, policy Policy) Rate {
	r := Rate{CoinCode: code, Status: "unavailable", Sources: []string{}, Observations: []Observation{}}
	if policy.Validate() != nil {
		return r
	}
	// A provider has one vote even if a caller accidentally repeats its rows.
	latest := make(map[string]Observation)
	for _, o := range observations {
		if o.CoinCode != code || ValidateObservation(o, now) != nil {
			continue
		}
		if prior, ok := latest[o.Provider]; !ok || o.ReceivedAt.After(prior.ReceivedAt) {
			latest[o.Provider] = o
		}
	}
	var fresh, untimed []Observation
	for _, o := range latest {
		r.Observations = append(r.Observations, o)
		if o.Disabled || !now.Before(o.ReceivedAt.Add(policy.MaxAge)) {
			continue
		}
		if o.SourceUpdatedAt == nil {
			untimed = append(untimed, o)
		} else if now.Before(o.SourceUpdatedAt.Add(policy.MaxAge)) {
			fresh = append(fresh, o)
		}
	}
	sort.Slice(r.Observations, func(i, j int) bool { return r.Observations[i].Provider < r.Observations[j].Provider })
	if len(r.Observations) == 0 {
		return r
	}
	r.Status = "stale"
	if len(fresh) == 0 {
		if len(untimed) > 0 {
			sort.Slice(untimed, func(i, j int) bool { return untimed[i].Provider < untimed[j].Provider })
			r.setPrice(untimed[:1], policy)
			r.Status = "degraded"
		}
		return r
	}
	if len(fresh) == 1 {
		r.setPrice(fresh, policy)
		r.Status = "degraded"
		return r
	}
	sort.Slice(fresh, func(i, j int) bool { return fresh[i].Price.LessThan(fresh[j].Price) })
	if len(fresh) >= minimumPeersForAttribution {
		median := medianPrice(fresh)
		var inliers []Observation
		for _, o := range fresh {
			if withinDeviation(o.Price, median, policy.MaxDeviationBPS) {
				inliers = append(inliers, o)
			}
		}
		fresh = inliers
	}
	if len(fresh) < 2 || fresh[len(fresh)-1].Price.Sub(fresh[0].Price).
		Mul(decimal.NewFromInt(10000)).GreaterThan(fresh[0].Price.Mul(decimal.NewFromInt(int64(policy.MaxDeviationBPS)))) {
		r.Status = "disputed"
		return r
	}
	r.setPrice(fresh, policy)
	r.Status = "fresh"
	return r
}

// An even count takes the midpoint; picking a side would favour the higher pair. Multiplying by 0.5 is exact.
func medianPrice(ordered []Observation) decimal.Decimal {
	middle := len(ordered) / 2
	if len(ordered)%2 == 1 {
		return ordered[middle].Price
	}
	return ordered[middle-1].Price.Add(ordered[middle].Price).Mul(decimal.New(5, -1))
}

// Multiplication, never division: an exact comparison loses no digits.
func withinDeviation(price, reference decimal.Decimal, maxBPS int) bool {
	return price.Sub(reference).Abs().Mul(decimal.NewFromInt(10000)).LessThanOrEqual(
		reference.Mul(decimal.NewFromInt(int64(maxBPS))))
}

// Evidence only: decisions never use it, so its rounding cannot change an outcome.
func deviationBPS(price, reference decimal.Decimal) int {
	return int(price.Sub(reference).Abs().Mul(decimal.NewFromInt(10000)).
		Div(reference).Round(0).IntPart())
}

// A timestamped price whose receipt and trade are both inside the policy's age: the only kind that judges or is judged.
func freshTimestamped(o Observation, now time.Time, policy Policy) bool {
	return ValidateObservation(o, now) == nil && now.Before(o.ReceivedAt.Add(policy.MaxAge)) &&
		o.SourceUpdatedAt != nil && now.Before(o.SourceUpdatedAt.Add(policy.MaxAge))
}

// Write path only. A suspended source is judged apart, by EvaluateRecoveries; this never re-enables one.
func EvaluateSourceStates(observations []Observation, now time.Time, policy Policy) []SourceState {
	disabled := make([]SourceState, 0)
	if policy.Validate() != nil {
		return disabled
	}
	byCoin := make(map[string][]Observation)
	for _, o := range observations {
		if o.Disabled || !freshTimestamped(o, now, policy) {
			continue
		}
		byCoin[o.CoinCode] = append(byCoin[o.CoinCode], o)
	}
	for code, fresh := range byCoin {
		if len(fresh) < minimumPeersForAttribution {
			continue
		}
		sort.Slice(fresh, func(i, j int) bool { return fresh[i].Price.LessThan(fresh[j].Price) })
		median := medianPrice(fresh)
		for _, o := range fresh {
			if withinDeviation(o.Price, median, policy.MaxDeviationBPS) {
				continue
			}
			bps, count := deviationBPS(o.Price, median), len(fresh)
			price, peer := o.Price, median
			disabled = append(disabled, SourceState{
				CoinCode: code, Provider: o.Provider, Enabled: false, Reason: ReasonOutlier,
				ObservedPrice: &price, PeerMedian: &peer, PeerCount: &count, DeviationBPS: &bps,
				ChangedBy: "collector",
			})
		}
	}
	sort.Slice(disabled, func(i, j int) bool {
		if disabled[i].CoinCode != disabled[j].CoinCode {
			return disabled[i].CoinCode < disabled[j].CoinCode
		}
		return disabled[i].Provider < disabled[j].Provider
	})
	return disabled
}

// What a poll found of one suspended source: whether its price sits within half the band of its enabled peers' rate.
type Recovery struct {
	CoinCode, Provider string
	Near               bool
	Price, PeerMedian  decimal.Decimal
}

// Write path only. Judged only when the source has a fresh timestamped price and its enabled peers alone make a fresh
// rate; otherwise nothing is said, so a poll with too few peers neither returns a source nor resets its wait.
func EvaluateRecoveries(observations []Observation, now time.Time, policy Policy) []Recovery {
	judged := make([]Recovery, 0)
	if policy.Validate() != nil {
		return judged
	}
	byCoin := make(map[string][]Observation)
	for _, o := range observations {
		byCoin[o.CoinCode] = append(byCoin[o.CoinCode], o)
	}
	for code, coin := range byCoin {
		peers := slices.DeleteFunc(slices.Clone(coin), func(o Observation) bool { return o.Disabled })
		rate := Aggregate(code, peers, now, policy)
		if rate.Status != "fresh" {
			continue
		}
		for _, o := range coin {
			if !o.Disabled || !freshTimestamped(o, now, policy) {
				continue
			}
			judged = append(judged, Recovery{CoinCode: code, Provider: o.Provider, Price: o.Price, PeerMedian: *rate.Price,
				Near: withinDeviation(o.Price, *rate.Price, policy.MaxDeviationBPS/2)})
		}
	}
	sort.Slice(judged, func(i, j int) bool {
		if judged[i].CoinCode != judged[j].CoinCode {
			return judged[i].CoinCode < judged[j].CoinCode
		}
		return judged[i].Provider < judged[j].Provider
	})
	return judged
}

func (r *Rate) setPrice(observations []Observation, policy Policy) {
	ordered := append([]Observation(nil), observations...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].Price.LessThan(ordered[j].Price) })
	price := medianPrice(ordered)
	r.Price = &price
	for _, o := range ordered {
		r.Sources = append(r.Sources, o.Provider)
		expires := o.ReceivedAt.Add(policy.MaxAge)
		if o.SourceUpdatedAt != nil {
			if r.AsOf == nil || o.SourceUpdatedAt.Before(*r.AsOf) {
				stamp := *o.SourceUpdatedAt
				r.AsOf = &stamp
			}
			if sourceExpiry := o.SourceUpdatedAt.Add(policy.MaxAge); sourceExpiry.Before(expires) {
				expires = sourceExpiry
			}
		}
		if r.ExpiresAt == nil || expires.Before(*r.ExpiresAt) {
			r.ExpiresAt = &expires
		}
	}
	sort.Strings(r.Sources)
}
