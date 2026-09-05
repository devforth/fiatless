// Package historybackfill owns the chain-neutral delivery loop for durable,
// bounded wallet-history imports. The live scanner owns the frozen boundary;
// provider adapters own cursor and page payload shapes. The Store owns
// PostgreSQL leasing and the atomic commit that makes imported records and
// cursor progress indivisible.
package historybackfill

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
)

var (
	ErrNoJob              = errors.New("no history backfill job is ready")
	ErrLeaseLost          = errors.New("history backfill lease lost")
	ErrAdapterUnavailable = errors.New("history backfill adapter unavailable")
	ErrInvalidBoundary    = errors.New("invalid history backfill boundary")
	ErrInvalidPage        = errors.New("invalid history backfill page")
)

const (
	DefaultLeaseDuration     = 45 * time.Second
	DefaultHeartbeatPeriod   = 15 * time.Second
	DefaultPollPeriod        = time.Second
	DefaultRetryBaseDelay    = 5 * time.Second
	DefaultRetryMaximumDelay = 5 * time.Minute
	DefaultAttemptTimeout    = 10 * time.Minute
	DefaultShutdownBudget    = 5 * time.Second
)

// Config bounds the worker. Only the switch is environment-loadable: the
// timings are the package constants above, applied to every zero field by
// withDefaults, so the composition root's {Enabled: true} is the shipped
// configuration and a test may still shorten a wait by setting a field.
type Config struct {
	// Enabled has exactly one admissible value. The field survives so that
	// setting the variable to false is refused with an explanation rather than
	// ignored as an unknown name; see Validate for why there is no off state.
	Enabled bool `env:"HISTORY_BACKFILL_WORKER_ENABLED, default=true"`
	// WorkerID is the lease owner; empty derives hostname:uuid at construction.
	WorkerID          string
	LeaseDuration     time.Duration
	HeartbeatPeriod   time.Duration
	PollPeriod        time.Duration
	RetryBaseDelay    time.Duration
	RetryMaximumDelay time.Duration
	AttemptTimeout    time.Duration
	// ShutdownBudget is the time reserved, inside whatever deadline the task
	// runner imposes, for persisting the outcome of an attempt. It is what
	// separates "the attempt failed and the row says so" from "the attempt was
	// killed and the row still looks untouched".
	ShutdownBudget time.Duration
}

// withDefaults fills every zero timing with the package default. Negative
// values are left for Validate to refuse.
func (c Config) withDefaults() Config {
	defaults := DefaultConfig()
	if c.LeaseDuration == 0 {
		c.LeaseDuration = defaults.LeaseDuration
	}
	if c.HeartbeatPeriod == 0 {
		c.HeartbeatPeriod = defaults.HeartbeatPeriod
	}
	if c.PollPeriod == 0 {
		c.PollPeriod = defaults.PollPeriod
	}
	if c.RetryBaseDelay == 0 {
		c.RetryBaseDelay = defaults.RetryBaseDelay
	}
	if c.RetryMaximumDelay == 0 {
		c.RetryMaximumDelay = defaults.RetryMaximumDelay
	}
	if c.AttemptTimeout == 0 {
		c.AttemptTimeout = defaults.AttemptTimeout
	}
	if c.ShutdownBudget == 0 {
		c.ShutdownBudget = defaults.ShutdownBudget
	}
	return c
}

func DefaultConfig() Config {
	return Config{
		Enabled:           true,
		LeaseDuration:     DefaultLeaseDuration,
		HeartbeatPeriod:   DefaultHeartbeatPeriod,
		PollPeriod:        DefaultPollPeriod,
		RetryBaseDelay:    DefaultRetryBaseDelay,
		RetryMaximumDelay: DefaultRetryMaximumDelay,
		AttemptTimeout:    DefaultAttemptTimeout,
		ShutdownBudget:    DefaultShutdownBudget,
	}
}

// Validate refuses a disabled worker on every mode, not only mainnet.
//
// Enqueueing and draining are composed together — every chain builds its
// ActivationEnqueuer beside the Worker this config configures — so a disabled
// worker is not a lane that is switched off, it is a lane whose producer runs
// alone. Refusing here is what makes that pair unrepresentable for a fifth
// chain that will compose the two the same way.
func (c Config) Validate() error {
	if !c.Enabled {
		return errors.New(
			"HISTORY_BACKFILL_WORKER_ENABLED=false is refused: wallet activation still " +
				"enqueues durable history jobs through the ActivationHook composed beside " +
				"this worker, and with the worker off nothing drains them — every deposit " +
				"wallet stays at deposit_wallets.history_sync_status='pending', which every " +
				"consolidation query requires to be 'completed', so the deployment looks " +
				"healthy and sweeps nothing. Set HISTORY_BACKFILL_WORKER_ENABLED=true, or " +
				"switch this chain's canonical runtime off so no history is enqueued either " +
				"(G1 in docs/V1-DEFINITION-OF-DONE.md)")
	}
	c = c.withDefaults()
	if c.LeaseDuration <= 0 {
		return errors.New("history backfill lease duration must be positive")
	}
	if c.HeartbeatPeriod <= 0 || c.HeartbeatPeriod >= c.LeaseDuration {
		return errors.New("history backfill heartbeat period must be positive and shorter than the lease")
	}
	if c.PollPeriod <= 0 {
		return errors.New("history backfill poll period must be positive")
	}
	if c.RetryBaseDelay <= 0 || c.RetryMaximumDelay < c.RetryBaseDelay {
		return errors.New("history backfill retry delays are invalid")
	}
	if c.AttemptTimeout <= c.HeartbeatPeriod {
		return errors.New("history backfill attempt timeout must exceed the heartbeat period")
	}
	if c.ShutdownBudget <= 0 || c.ShutdownBudget >= c.LeaseDuration {
		return errors.New("history backfill shutdown budget must be positive and shorter than the lease")
	}
	// The lease has to outlast a whole heartbeat gap PLUS the budget an attempt
	// spends recording its outcome. Checking each against the lease separately
	// misses the sum, and the sum is what the worker actually consumes: the last
	// successful heartbeat can be one HeartbeatPeriod old when the attempt ends,
	// and the failure and deadline paths then write on a detached context
	// bounded by ShutdownBudget.
	//
	// If the lease expires inside that write, Claim re-takes the row on
	// `status = 'running' AND lease_expires_at <= now` for another replica while
	// this one is still writing, and the outcome write is itself lease-fenced —
	// so it matches no row, the attempt is never recorded, and the job retries
	// without limit. That is the same shape as the heartbeat defect, reached
	// through configuration rather than through code.
	if c.HeartbeatPeriod+c.ShutdownBudget >= c.LeaseDuration {
		return fmt.Errorf(
			"history backfill lease must outlast a heartbeat period plus the "+
				"shutdown budget: %s + %s is not shorter than %s",
			c.HeartbeatPeriod, c.ShutdownBudget, c.LeaseDuration)
	}
	if len(strings.TrimSpace(c.WorkerID)) > 255 {
		return errors.New("history backfill worker id exceeds 255 characters")
	}
	return nil
}

// MaximumTaskOverhead caps what a derived task timeout adds on top of the
// attempt timeout. A family that reserves an hour of heartbeat and shutdown
// budget should not silently register an hour-longer task deadline; past this
// cap the operator states the task timeout themselves.
const MaximumTaskOverhead = 5 * time.Minute

// ResolveTaskTimeout returns the timeout a family must register on its history
// task, deriving one when the operator set none and refusing one that cannot
// outlast a whole attempt plus the budget reserved for recording its outcome.
//
// The two numbers are set in different files — the attempt timeout here, the
// task timeout in each chain's own config — and until this was shared, four
// families shipped a 120s task deadline against a 10m attempt timeout. The task
// deadline always won, so the attempt was killed before its own timeout could
// fire, and a killed attempt is the one case that persists nothing: the row
// keeps its attempt_count, the lease expires, the next replica repeats the same
// 120s, and the job is retried without limit while never reaching a terminal
// state. The worker clamps the attempt to survive that at runtime; this refuses
// the configuration that makes clamping the normal path.
func (c Config) ResolveTaskTimeout(configured time.Duration) (time.Duration, error) {
	c = c.withDefaults()
	if configured == 0 {
		overhead := c.HeartbeatPeriod + c.ShutdownBudget
		if overhead > MaximumTaskOverhead {
			overhead = MaximumTaskOverhead
		}
		if c.AttemptTimeout > math.MaxInt64-overhead {
			return 0, errors.New("history backfill task timeout overflows")
		}
		configured = c.AttemptTimeout + overhead
	}
	if c.AttemptTimeout > math.MaxInt64-c.ShutdownBudget ||
		configured <= c.AttemptTimeout+c.ShutdownBudget {
		return 0, fmt.Errorf(
			"history task timeout must exceed the adapter attempt timeout plus the "+
				"shutdown budget: %s is not greater than %s + %s",
			configured, c.AttemptTimeout, c.ShutdownBudget)
	}
	return configured, nil
}

// AdapterKey is an exact, case-sensitive capability key. Provider and Stream
// must already be canonical: the worker never trims or case-folds a claimed
// row into a different registered capability.
type AdapterKey struct {
	BlockchainID uuid.UUID
	Provider     string
	Stream       string
}

func (k AdapterKey) String() string {
	return k.BlockchainID.String() + "/" + k.Provider + "/" + k.Stream
}

func (k AdapterKey) validate() error {
	if k.BlockchainID == uuid.Nil {
		return errors.New("history backfill adapter blockchain id is required")
	}
	if k.Provider == "" || k.Provider != strings.TrimSpace(k.Provider) || len(k.Provider) > 100 {
		return errors.New("history backfill adapter provider must be canonical and at most 100 characters")
	}
	if k.Stream == "" || k.Stream != strings.TrimSpace(k.Stream) || len(k.Stream) > 100 {
		return errors.New("history backfill adapter stream must be canonical and at most 100 characters")
	}
	return nil
}

// Boundary is a chain-scanner-owned JSON object frozen atomically with wallet
// activation before a job becomes claimable. A type alias is intentional:
// generic infrastructure only validates and round-trips it; public-indexer
// adapters must never select or mutate the history/live handoff point.
type Boundary json.RawMessage

func (b Boundary) clone() Boundary {
	return append(Boundary(nil), b...)
}

func (b Boundary) validate() error {
	trimmed := bytes.TrimSpace(b)
	if len(trimmed) == 0 || trimmed[0] != '{' || !json.Valid(trimmed) {
		return ErrInvalidBoundary
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &object); err != nil || object == nil {
		return ErrInvalidBoundary
	}
	return nil
}

// Job contains immutable command identity, provider-owned progress, and the
// current lease fence. AttemptCount is the number of consecutive failed
// adapter deliveries, not the number of claims or successfully committed
// pages. LeaseOwner plus LeaseAcquiredAt form the fencing token.
type Job struct {
	ID              uuid.UUID
	ProjectID       uuid.UUID
	DepositWalletID uuid.UUID
	WalletID        uuid.UUID
	BlockchainID    uuid.UUID
	Address         string
	RoutingTag      *int64
	// HistoryFloorPosition is the oldest chain position this wallet's history must
	// cover, or nil when no trustworthy floor exists.
	//
	// It is set only when THIS deployment allocated the address, because only then
	// is the range below it empty by construction rather than merely unsearched. A
	// wallet enrolled from an address that already existed carries nil, and an
	// adapter whose provider pages newest-first must not certify such a walk from
	// the provider's own short page: "no older history" and "my index stops here"
	// are the same answer.
	HistoryFloorPosition *int64
	Provider             string
	Stream               string
	Generation           int64
	FrozenUpperBoundary  Boundary
	OpaqueCursor         json.RawMessage
	AllowlistRevision    int64
	AttemptCount         int
	DeliveryCount        int64
	MaxAttempts          int
	LeaseOwner           string
	LeaseAcquiredAt      time.Time
	LeaseExpiresAt       time.Time
	CreatedAt            time.Time
}

func (j Job) Key() AdapterKey {
	return AdapterKey{BlockchainID: j.BlockchainID, Provider: j.Provider, Stream: j.Stream}
}

func (j Job) hasBoundary() bool { return len(bytes.TrimSpace(j.FrozenUpperBoundary)) != 0 }

func (j Job) validateClaim(owner string) error {
	if j.ID == uuid.Nil || j.ProjectID == uuid.Nil || j.DepositWalletID == uuid.Nil || j.WalletID == uuid.Nil {
		return errors.New("history backfill claimed job identity is incomplete")
	}
	if err := j.Key().validate(); err != nil {
		return err
	}
	if strings.TrimSpace(j.Address) == "" {
		return errors.New("history backfill claimed job address is empty")
	}
	if j.Generation <= 0 || j.AllowlistRevision <= 0 {
		return errors.New("history backfill claimed job revisions are invalid")
	}
	if j.AttemptCount < 0 || j.MaxAttempts <= 0 || j.AttemptCount >= j.MaxAttempts {
		return errors.New("history backfill claimed job failure budget is invalid")
	}
	if j.LeaseOwner != owner || j.LeaseAcquiredAt.IsZero() || j.LeaseExpiresAt.IsZero() ||
		!j.LeaseExpiresAt.After(j.LeaseAcquiredAt) {
		return errors.New("history backfill claimed job lease fence is invalid")
	}
	if err := validateCursor(j.OpaqueCursor); err != nil {
		return err
	}
	if !j.hasBoundary() {
		return fmt.Errorf("%w: claimed job has no frozen live-checkpoint boundary", ErrInvalidBoundary)
	}
	return j.FrozenUpperBoundary.validate()
}

// Page is one bounded provider response. Payload is deliberately opaque to
// this package, but not optional to the persistence contract: Store.CommitPage
// must validate the adapter payload type and atomically persist it with
// OpaqueCursor. Done means the frozen boundary has been fully consumed.
type Page struct {
	OpaqueCursor json.RawMessage
	Payload      any
	Done         bool
}

func (p Page) validate(previous json.RawMessage) error {
	if err := validateCursor(p.OpaqueCursor); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidPage, err)
	}
	if !p.Done && jsonValuesEqual(previous, p.OpaqueCursor) {
		return fmt.Errorf("%w: nonterminal cursor did not advance", ErrInvalidPage)
	}
	return nil
}

func validateCursor(cursor json.RawMessage) error {
	if len(bytes.TrimSpace(cursor)) == 0 || !json.Valid(cursor) {
		return errors.New("history backfill cursor must be valid JSON")
	}
	return nil
}

func jsonValuesEqual(left, right json.RawMessage) bool {
	var l, r any
	if json.Unmarshal(left, &l) != nil || json.Unmarshal(right, &r) != nil {
		return false
	}
	return reflect.DeepEqual(l, r)
}

// Adapter owns public-indexer protocol details. Implementations must only
// return history at or below the frozen boundary and must keep live node
// scanning out of this path.
type Adapter interface {
	Key() AdapterKey
	FetchPage(context.Context, Job) (Page, error)
}

// Store is the durable transaction boundary expected from PostgreSQL.
//
// Claim and FinalizeExhausted must restrict selection to the exact keys passed
// by the immutable registry, leaving unsupported rows untouched. Every mutator
// must fence on job ID, LeaseOwner, LeaseAcquiredAt, and a non-expired lease.
// CommitPage must atomically persist Payload plus OpaqueCursor and reset
// attempt_count to zero. Yield releases a successful nonterminal page for fair
// redelivery; Complete is the terminal transition after a successful final
// page. Retry increments the consecutive-failure count exactly once. Exhaust
// writes the dead terminal state after a retryable failure consumes the final
// budget; Fail writes the failed terminal state for a nonretryable failure.
type Store interface {
	FinalizeExhausted(context.Context, []AdapterKey) (bool, error)
	Claim(context.Context, string, []AdapterKey, time.Duration) (*Job, error)
	Heartbeat(context.Context, Job, time.Duration) error
	CommitPage(context.Context, Job, Page) error
	Yield(context.Context, Job) error
	Complete(context.Context, Job) error
	Retry(context.Context, Job, SafeError, time.Duration) error
	Fail(context.Context, Job, SafeError) error
	Exhaust(context.Context, Job, SafeError) error
}

// SafeError separates a bounded operator/public failure from its private
// cause. The worker strips Cause before passing a failure to Store.
type SafeError struct {
	Code          string
	PublicMessage string
	Retryable     bool
	Cause         error
}

func (e *SafeError) Error() string {
	if e == nil {
		return "history backfill failed"
	}
	if e.Cause != nil {
		return fmt.Sprintf("%s: %v", e.Code, e.Cause)
	}
	return e.Code
}

func (e *SafeError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// AbandonedRead attributes a failure to the caller's own cancellation, or
// returns nil to let the family classifier judge it on its merits.
//
// A read WE abandoned is not evidence about the provider. A body truncated by
// our own shutdown reaches the JSON decoder as "unexpected end of JSON input",
// which every family classifies as a permanent malformed observation — so a
// deploy landing mid-backfill writes history_sync_status='failed' on a healthy
// wallet, and the seven sweep call sites that require 'completed' skip it
// forever. Which of the two the transport surfaces is a race, so the flake
// rate is the rate at which deploys strand wallets.
//
// The returned error WRAPS ctx.Err() rather than formatting it, because the
// worker decides on errors.Is(adapterErr, context.Canceled) (worker.go
// callFailure) and a severed chain silently consumes the attempt.
//
// Callers must consult this BEFORE their SafeError pass-through: the decode
// sites in bitcoin, solana, tron and xrpl mint their own permanent SafeError,
// so a guard placed after it would never see them. The cost of that order is
// that a genuine permanent failure coinciding with a shutdown is retried once
// more and then re-fails permanently on a live context — bounded and
// self-correcting, unlike a stranded wallet.
func AbandonedRead(ctx context.Context, err error) error {
	ctxErr := ctx.Err()
	if err == nil || ctxErr == nil || errors.Is(err, ctxErr) {
		return nil
	}
	return fmt.Errorf("history read abandoned mid-flight (%v): %w", err, ctxErr)
}

var safeCodePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_]{0,99}$`)

func normalizeFailure(err error) SafeError {
	var safe *SafeError
	if errors.As(err, &safe) && safe != nil && safeCodePattern.MatchString(safe.Code) &&
		strings.TrimSpace(safe.PublicMessage) != "" && len(safe.PublicMessage) <= 500 {
		return SafeError{
			Code:          safe.Code,
			PublicMessage: strings.TrimSpace(safe.PublicMessage),
			Retryable:     safe.Retryable,
		}
	}
	return SafeError{
		Code:          "history_backfill_unavailable",
		PublicMessage: "Wallet history synchronization is temporarily unavailable.",
		Retryable:     true,
	}
}

func internalFailureText(failure SafeError) string {
	return "history backfill failed with code " + failure.Code
}
