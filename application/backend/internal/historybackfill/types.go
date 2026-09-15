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

// Config bounds the worker. Only the switch is environment-loadable; every
// zero timing takes the package default.
type Config struct {
	// Enabled has exactly one admissible value; the field survives so that
	// false is refused with an explanation. See Validate.
	Enabled bool `env:"HISTORY_BACKFILL_WORKER_ENABLED, default=true"`
	// WorkerID is the lease owner; empty derives hostname:uuid at construction.
	WorkerID          string
	LeaseDuration     time.Duration
	HeartbeatPeriod   time.Duration
	PollPeriod        time.Duration
	RetryBaseDelay    time.Duration
	RetryMaximumDelay time.Duration
	AttemptTimeout    time.Duration
	// ShutdownBudget is the time reserved, inside the task runner's deadline,
	// for persisting the outcome of an attempt.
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

// Validate refuses a disabled worker on every mode: wallet activation still
// enqueues jobs, so a disabled worker is a lane whose producer runs alone.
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
	// The lease must outlast a whole heartbeat gap PLUS the outcome write: the
	// last heartbeat can be one period old when the attempt ends, and if the
	// lease expires inside the lease-fenced outcome write, the attempt is never
	// recorded and the job retries without limit.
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
// attempt timeout; past it the operator states the task timeout themselves.
const MaximumTaskOverhead = 5 * time.Minute

// ResolveTaskTimeout returns the timeout a family must register on its history
// task, deriving one when the operator set none and refusing one that cannot
// outlast a whole attempt plus the shutdown budget. A task deadline shorter
// than the attempt kills the attempt before it can persist anything, so the
// job retries without limit and never reaches a terminal state.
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
// activation. Generic infrastructure only validates and round-trips it;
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
//
// A job is a deposit wallet's or the network's main wallet's (the treasury,
// wallet_meta.main_wallet). The main wallet has no deposit_wallets row and
// belongs to no project, so ProjectID and DepositWalletID are uuid.Nil
// together; migration 17 admits exactly that shape and nothing else.
type Job struct {
	ID              uuid.UUID
	ProjectID       uuid.UUID
	DepositWalletID uuid.UUID
	WalletID        uuid.UUID
	BlockchainID    uuid.UUID
	Address         string
	RoutingTag      *int64
	// HistoryFloorPosition is the oldest chain position this wallet's history
	// must cover, set only when THIS deployment allocated the address (the range
	// below is then empty by construction); nil for an enrolled pre-existing
	// address, which a newest-first provider's short page cannot certify.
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

// IsMainWallet reports whether the job walks the network's main wallet rather
// than a deposit wallet.
func (j Job) IsMainWallet() bool { return j.DepositWalletID == uuid.Nil }

func (j Job) validateClaim(owner string) error {
	if j.ID == uuid.Nil || j.WalletID == uuid.Nil ||
		(j.DepositWalletID == uuid.Nil) != (j.ProjectID == uuid.Nil) {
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

// Page is one bounded provider response. Payload is opaque to this package;
// Store.CommitPage must validate it and persist it atomically with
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

// Store is the durable transaction boundary. Claim and FinalizeExhausted
// select only the registry's exact keys; every mutator fences on job ID,
// LeaseOwner, LeaseAcquiredAt and a live lease. CommitPage persists Payload
// plus OpaqueCursor atomically and resets attempt_count. Yield releases a
// nonterminal page; Complete is the terminal success; Retry increments the
// failure count once; Exhaust writes 'dead' when a retryable failure spends
// the budget; Fail writes 'failed' for a nonretryable one.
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
	// Diagnostic is the one part of a failure that may reach the task log.
	// Set only by commitPageFailure, and never from the error's text: a
	// database error can echo its connection string, so the diagnostic is
	// built from structured facts alone (SQLSTATE, constraint, table, the
	// error's type). An adapter's cause may carry a credential and stays
	// redacted to its code.
	Diagnostic string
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
// returns nil to let the family classifier judge it. A body truncated by our
// own shutdown reads as "unexpected end of JSON input", which every family
// classifies as permanent, so a deploy mid-backfill would strand a healthy
// wallet at 'failed'. The result wraps ctx.Err() because the worker decides on
// errors.Is. Callers must consult it BEFORE their SafeError pass-through.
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
