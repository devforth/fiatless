// Package rates collects USD reference prices independently of crypto accounting.
// An eligible reference rate is not a binding payment quote: a future payment
// must persist its own amount, asset, rounding policy and expiry.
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

// Asset is a configured provider market for a logical coin from the database.
// Provider instruments are explicit: tickers alone do not identify an asset.
type Asset struct {
	CoinCode   string
	Symbol     string
	Instrument string
}

var (
	ErrUnknownCoin = errors.New("unknown rate coin")
	// ErrUnmappedProvider separates "no such coin" from "that coin has no
	// market on that venue": both are 404s, and an operator who cannot tell
	// them apart edits the wrong thing.
	ErrUnmappedProvider = errors.New("rate provider is not mapped for this coin")
)

// supportedProviders is the implemented adapter set, mirrored by the CHECK on
// market_rate_provider_polls.provider and by migration 14's own CHECK.
var supportedProviders = []string{"kraken", "bitfinex", "bitstamp", "gemini", "coinranking"}

// SupportedProvider reports whether an adapter exists for this venue. An
// unrecognised name is refused rather than fetched from some other endpoint.
func SupportedProvider(provider string) bool {
	return slices.Contains(supportedProviders, provider)
}

type Provider interface {
	Name() string
	Fetch(context.Context, []Asset) ([]Observation, error)
}

// ValidCoinCode validates filter syntax, not membership in the live registry.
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
	// Disabled reports the suspension state of this (coin, provider) pair, read
	// from market_rate_source_states alongside the observation itself. A
	// suspended source keeps being collected and displayed — an operator
	// deciding whether to restore it needs to see what it reports now — but it
	// contributes to no status, quorum, price or peer median. It is not part of
	// the observation's public JSON: the response's `sources` array carries it
	// once per pair, with the evidence.
	Disabled bool `json:"-"`
}

// SourceState is one mapped (coin, provider) pair's enabled state and, when the
// collector switched it off, the peer evidence that convicted it.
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

// ReasonOutlier is the one reason code the collector writes. Operator reasons
// are free text; this is the code an interface can group and count by.
const ReasonOutlier = "outlier"

// minimumPeersForAttribution is why this is not Mugano's rule. Comparing a
// source against its own previous price deactivates every source at once during
// a genuine market-wide move — precisely when the rate matters most. Comparing
// it against its peers cannot fire on a move all of them made, and it names the
// one that is wrong. That only works with enough peers to hold a majority: with
// two disagreeing sources there is no way to tell which one is lying, so the
// rate stays `disputed` and nothing is disabled.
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

// ParsePrice bounds both input and exponent before decimal arithmetic or string
// expansion. A provider cannot make a tiny HTTP response allocate gigabytes.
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

// Aggregate recomputes quality at read time, so a stopped collector cannot
// leave a permanently "fresh" price. Only timestamped sources can form quorum.
// The output retains source evidence; no averaging operation renews its age.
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
		// A suspended source still shows what it reports; it votes on nothing.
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
	// Three or more, not exactly three: Bitstamp and Gemini made four fresh
	// sources ordinary, and at exactly four this step used to be skipped, so one
	// outlier dragged the whole coin to `disputed` instead of being dropped.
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

// medianPrice is the median of price-ascending observations. An even count uses
// the midpoint of the two middle prices rather than one of them: with four
// sources split into two disagreeing pairs, picking a side would hand the rate
// to whichever pair happened to be higher. Multiplying by 0.5 is exact,
// independent of the decimal library's division precision.
func medianPrice(ordered []Observation) decimal.Decimal {
	middle := len(ordered) / 2
	if len(ordered)%2 == 1 {
		return ordered[middle].Price
	}
	return ordered[middle-1].Price.Add(ordered[middle].Price).Mul(decimal.New(5, -1))
}

// withinDeviation compares by multiplication, never division: an exact decimal
// comparison cannot lose the digits a quotient would round away.
func withinDeviation(price, reference decimal.Decimal, maxBPS int) bool {
	return price.Sub(reference).Abs().Mul(decimal.NewFromInt(10000)).LessThanOrEqual(
		reference.Mul(decimal.NewFromInt(int64(maxBPS))))
}

// deviationBPS is the recorded distance, for evidence only. The decision above
// is made without it, so its rounding can never change an outcome.
func deviationBPS(price, reference decimal.Decimal) int {
	return int(price.Sub(reference).Abs().Mul(decimal.NewFromInt(10000)).
		Div(reference).Round(0).IntPart())
}

// EvaluateSourceStates names the sources a poll's evidence disqualifies.
//
// It runs after collection stores its observations, never on the read path: a
// GET must not mutate state, and `Aggregate` is called by every reader.
//
// Only currently-enabled, fresh, timestamped sources are compared, and only
// when there are at least three of them — see minimumPeersForAttribution. A
// suspended source is never re-evaluated here: it stays off until an operator
// clears it, so a source that flaps cannot re-enable itself.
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
	// Two agreeing sources use their midpoint; three use the median.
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
