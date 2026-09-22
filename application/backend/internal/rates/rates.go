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

	"github.com/google/uuid"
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

// Mirrored by the CHECK on market_rate_provider_polls.provider; change both together.
var supportedProviders = []string{"kraken", "bitfinex", "bitstamp", "gemini", "coinranking"}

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
	CoinCode        string          `json:"coin_code"`
	Provider        string          `json:"provider"`
	Instrument      string          `json:"instrument"`
	QuoteCurrency   string          `json:"quote_currency"`
	Price           decimal.Decimal `json:"price"`
	SourceUpdatedAt *time.Time      `json:"source_updated_at"`
	ReceivedAt      time.Time       `json:"received_at"`
	// A suspended source is still collected and shown but votes on nothing.
	Disabled bool `json:"-"`
}

type SourceState struct {
	CoinCode      string           `json:"coin_code"`
	Provider      string           `json:"provider"`
	Enabled       bool             `json:"enabled"`
	Reason        string           `json:"reason"`
	Detail        string           `json:"detail"`
	ObservedPrice *decimal.Decimal `json:"observed_price"`
	PeerMedian    *decimal.Decimal `json:"peer_median"`
	DeviationBPS  *int             `json:"deviation_bps"`
	ChangedAt     *time.Time       `json:"changed_at"`
	ChangedBy     string           `json:"changed_by"`
}

const ReasonOutlier = "outlier"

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

func DefaultPolicy() Policy { return Policy{MaxAge: 2 * time.Minute, MaxDeviationBPS: 200} }

func (p Policy) Validate() error {
	if p.MaxAge < 30*time.Second || p.MaxAge > 5*time.Minute {
		return errors.New("rate maximum age must be between 30s and 5m")
	}
	if p.MaxDeviationBPS < 1 || p.MaxDeviationBPS > 1000 {
		return errors.New("rate maximum deviation must be between 1 and 1000 basis points")
	}
	return nil
}

type Rate struct {
	CoinID         uuid.UUID        `json:"coin_id"`
	CoinCode       string           `json:"coin_code"`
	QuoteCurrency  string           `json:"quote_currency"`
	Price          *decimal.Decimal `json:"price"`
	Status         string           `json:"status"`
	SourceCount    int              `json:"source_count"`
	Sources        []string         `json:"sources"`
	AsOf           *time.Time       `json:"as_of"`
	ExpiresAt      *time.Time       `json:"expires_at"`
	Observations   []Observation    `json:"observations"`
	UsableForQuote bool             `json:"usable_for_quote"`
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
func Aggregate(coinID uuid.UUID, code string, observations []Observation, now time.Time, policy Policy) Rate {
	r := Rate{CoinID: coinID, CoinCode: code, QuoteCurrency: "USD", Status: "unavailable",
		Sources: []string{}, Observations: []Observation{}}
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
	r.Status, r.UsableForQuote = "fresh", true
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

// Write path only. A suspended source is never re-evaluated, so a flapping source cannot re-enable itself.
func EvaluateSourceStates(observations []Observation, now time.Time, policy Policy) []SourceState {
	disabled := make([]SourceState, 0)
	if policy.Validate() != nil {
		return disabled
	}
	byCoin := make(map[string][]Observation)
	for _, o := range observations {
		if o.Disabled || ValidateObservation(o, now) != nil ||
			!now.Before(o.ReceivedAt.Add(policy.MaxAge)) || o.SourceUpdatedAt == nil ||
			!now.Before(o.SourceUpdatedAt.Add(policy.MaxAge)) {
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
			bps := deviationBPS(o.Price, median)
			price, peer := o.Price, median
			disabled = append(disabled, SourceState{
				CoinCode: code, Provider: o.Provider, Enabled: false,
				Reason: ReasonOutlier,
				Detail: fmt.Sprintf("price deviated %d bps from the %d-source median",
					bps, len(fresh)),
				ObservedPrice: &price, PeerMedian: &peer, DeviationBPS: &bps,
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

func (r *Rate) setPrice(observations []Observation, policy Policy) {
	ordered := append([]Observation(nil), observations...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].Price.LessThan(ordered[j].Price) })
	price := medianPrice(ordered)
	r.Price, r.SourceCount = &price, len(ordered)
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
