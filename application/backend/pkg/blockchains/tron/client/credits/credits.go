// Package credits paces a Tron node's calls by the credits a metered provider charges for them (TronGrid since its
// v1.12.0), and reads the provider's refusals: the limit one names decides whether a plan serves full reads.
package credits

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"sync"
	"time"

	"google.golang.org/grpc"
)

// The methods whose cost the cheap mode turns on: TronGrid's table, read 2026-12-03.
const (
	BlockInfosMethod    = "/protocol.Wallet/GetTransactionInfoByBlockNum"
	BlockMethod         = "/protocol.Wallet/GetBlockByNum2"
	HeadMethod          = "/protocol.Wallet/GetNowBlock2"
	BlockRangeMethod    = "/protocol.Wallet/GetBlockByLimitNext2"
	InfoByIDMethod      = "/protocol.Wallet/GetTransactionInfoById"
	LogsMethod          = "eth_getLogs"
	BlockNumberMethod   = "eth_blockNumber"
	BlockByNumberMethod = "eth_getBlockByNumber"
	BlockInfosCredits   = 1000
)

var costs = map[string]int{
	BlockInfosMethod:                        BlockInfosCredits,
	BlockMethod:                             80,
	HeadMethod:                              80,
	"/protocol.WalletSolidity/GetNowBlock2": 80,
	BlockRangeMethod:                        80,
	InfoByIDMethod:                          80,
	"/protocol.Wallet/GetNodeInfo":          20,
	"/protocol.Wallet/GetAccountBalance":    500,
	"/protocol.Wallet/EstimateEnergy":       300,
	LogsMethod:                              255,
	BlockNumberMethod:                       80,
	BlockByNumberMethod:                     80,
}

// shortcut: a method TronGrid's table was not read for counts as 300, the most a known read below a block's infos
// costs; replace it with the table's figure once read.
const unknownCost = 300

func Cost(method string) int {
	if cost, ok := costs[method]; ok {
		return cost
	}
	return unknownCost
}

// The free plan's day, which cheap mode is paced to fit, and the part of it deposits leave to payouts and sweeps.
const (
	DayCredits     = 3_000_000
	ReserveCredits = 500_000
	// The second's limit cheap mode keeps to when a refusal names none, as a spent day's does: the free plan's.
	DefaultPerSecond = 500
	// What the deposit side may spend at once, about an hour of its day: a catch-up after a restart is not held back.
	dayBurst = 100_000
	// Calls are counted over a window longer than the provider's second, so a send late on the wire stays inside it.
	window = 1200 * time.Millisecond
	// The least second's limit cheap reads run under, eth_getLogs inside its nine tenths: a refusal naming less is not
	// believed.
	CheapFloor = 284
	// The longest suspension believed: a provider's own run 5 to 30 s.
	MaxSuspension = 10 * time.Minute
)

// The share of a second's limit cheap mode spends: a margin for the provider's own count.
func capacity(limit int) int { return limit * 9 / 10 }

// A call cheap mode does not send: one past the second's limit stops the whole account, payouts included.
var ErrOverPlan = errors.New("the Tron node's plan does not allow this call a second")

// What a refusal names. Keyed accounts answer "frequency limit(500)", keyless ones "allowed_credit(300 credits/s)".
type Refusal struct {
	Limit     int
	Daily     bool
	Suspended time.Duration
}

var (
	limitPattern     = regexp.MustCompile(`(?i)(?:frequency limit|allowed_credit)\s*\(\s*(\d+)`)
	suspendedPattern = regexp.MustCompile(`(?i)suspended for (\d+)\s*s`)
	// shortcut: a spent day's wording was never recorded; "daily" is matched, and the first real answer replaces it.
	dailyPattern = regexp.MustCompile(`(?i)\bdaily\b`)
)

// ParseRefusal reads a provider's refusal from an error's text; ok is false for every other failure (a burst the
// node names no limit for, a timeout, a dead node).
func ParseRefusal(err error) (Refusal, bool) {
	if err == nil {
		return Refusal{}, false
	}
	text := err.Error()
	var refusal Refusal
	if match := limitPattern.FindStringSubmatch(text); match != nil {
		refusal.Limit, _ = strconv.Atoi(match[1])
	}
	if match := suspendedPattern.FindStringSubmatch(text); match != nil {
		refusal.Suspended = MaxSuspension
		// Past an int, Atoi fails: that one is held the longest too.
		if seconds, err := strconv.Atoi(match[1]); err == nil && seconds < int(MaxSuspension/time.Second) {
			refusal.Suspended = time.Duration(seconds) * time.Second
		}
	}
	refusal.Daily = dailyPattern.MatchString(text)
	return refusal, refusal.Limit > 0 || refusal.Daily
}

// Settles the plan: true when the refusal of a call costing cost shows the plan cannot serve it. A limit at or above
// the call's cost was a burst, which never changes the mode; one below CheapFloor serves neither mode.
func (r Refusal) SettlesCheap(cost int) bool {
	return r.Daily || (r.Limit >= CheapFloor && r.Limit < cost)
}

type contextKey int

const (
	reserveKey contextKey = iota
	probeKey
)

// Reserve marks payouts' and sweeps' calls: they skip the deposit side's day, so deposits never starve them.
func Reserve(ctx context.Context) context.Context { return context.WithValue(ctx, reserveKey, true) }

// Probe marks the plan check: the one call cheap mode sends past the second's limit, alone in its window.
func Probe(ctx context.Context) context.Context { return context.WithValue(ctx, probeKey, true) }

// Reserved reports a call Reserve marked.
func Reserved(ctx context.Context) bool { return marked(ctx, reserveKey) }

func marked(ctx context.Context, key contextKey) bool {
	value, _ := ctx.Value(key).(bool)
	return value
}

type spend struct {
	at   time.Time
	cost int
}

// Pacer is a Tron account's credit gate, shared by every client of it. Full mode passes every call; cheap mode keeps
// each window under the second's limit and the deposit side under its day. A suspension the provider names holds every
// call in both modes.
type Pacer struct {
	mu       sync.Mutex
	cheap    bool
	limit    int
	sent     []spend
	resumeAt time.Time

	dayTokens float64
	dayAt     time.Time

	refused func(method string, refusal Refusal)
	now     func() time.Time
	wait    func(ctx context.Context, d time.Duration) error
}

func NewPacer() *Pacer { return NewPacerOn(time.Now, sleep, dayBurst) }

// NewPacerOn is a pacer on the caller's clock, the deposit side's day holding dayTokens: budget tests run days in seconds.
func NewPacerOn(now func() time.Time, wait func(context.Context, time.Duration) error, dayTokens float64) *Pacer {
	return &Pacer{now: now, wait: wait, dayTokens: dayTokens, dayAt: now()}
}

func sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// SetPlan switches the mode; limit is the second's credits a refusal named, DefaultPerSecond when it named none.
func (p *Pacer) SetPlan(cheap bool, limit int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if limit <= 0 {
		limit = DefaultPerSecond
	}
	p.cheap, p.limit = cheap, limit
}

func (p *Pacer) Plan() (cheap bool, limit int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cheap, p.limit
}

// OnRefusal is told each refusal that settles the plan cheap.
func (p *Pacer) OnRefusal(refused func(method string, refusal Refusal)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.refused = refused
}

// Wait holds a call until its credits fit, or refuses it in cheap mode when one second's limit cannot hold it.
func (p *Pacer) Wait(ctx context.Context, method string) error {
	cost, probe, reserve := Cost(method), marked(ctx, probeKey), marked(ctx, reserveKey)
	for {
		p.mu.Lock()
		now := p.now()
		delay := p.resumeAt.Sub(now)
		if delay <= 0 && p.cheap {
			delay = p.delayLocked(now, cost, probe, reserve)
			if delay < 0 {
				limit := p.limit
				p.mu.Unlock()
				return fmt.Errorf("%w: %s costs %d credits, the plan allows %d a second", ErrOverPlan, method, cost, limit)
			}
		}
		if delay <= 0 {
			p.mu.Unlock()
			return nil
		}
		p.mu.Unlock()
		if err := p.wait(ctx, delay); err != nil {
			return err
		}
	}
}

// Zero takes the credits now; positive is how long to wait; negative refuses the call outright.
func (p *Pacer) delayLocked(now time.Time, cost int, probe, reserve bool) time.Duration {
	held := capacity(p.limit)
	if cost > held && !probe {
		return -1
	}
	spent := 0
	kept := p.sent[:0]
	for _, entry := range p.sent {
		if now.Sub(entry.at) < window {
			kept = append(kept, entry)
			spent += entry.cost
		}
	}
	p.sent = kept
	// A probe goes alone, so its refusal stops nothing else.
	if spent > 0 && (probe || spent+cost > held) {
		return p.sent[0].at.Add(window).Sub(now)
	}
	if !reserve && !probe {
		rate := float64(DayCredits-ReserveCredits) / (24 * time.Hour).Seconds()
		p.dayTokens = min(dayBurst, p.dayTokens+now.Sub(p.dayAt).Seconds()*rate)
		p.dayAt = now
		if p.dayTokens < float64(cost) {
			return time.Duration((float64(cost) - p.dayTokens) / rate * float64(time.Second))
		}
		p.dayTokens -= float64(cost)
	}
	p.sent = append(p.sent, spend{at: now, cost: cost})
	return 0
}

// Observe reads a call's error: a suspension the provider named holds every later call, and a refusal that settles
// the plan is passed on.
func (p *Pacer) Observe(method string, err error) {
	refusal, ok := ParseRefusal(err)
	if !ok {
		return
	}
	p.mu.Lock()
	if refusal.Suspended > 0 {
		if until := p.now().Add(refusal.Suspended); until.After(p.resumeAt) {
			p.resumeAt = until
		}
	}
	refused := p.refused
	p.mu.Unlock()
	if refused != nil && refusal.SettlesCheap(Cost(method)) {
		refused(method, refusal)
	}
}

// UnaryClientInterceptor paces a gRPC channel's calls and reads its refusals.
func (p *Pacer) UnaryClientInterceptor() grpc.UnaryClientInterceptor {
	return func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker,
		opts ...grpc.CallOption) error {
		if err := p.Wait(ctx, method); err != nil {
			return err
		}
		err := invoker(ctx, method, req, reply, cc, opts...)
		p.Observe(method, err)
		return err
	}
}
