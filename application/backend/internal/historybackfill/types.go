// Package historybackfill imports wallet history up to a boundary frozen by the live scanner.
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
	"unicode/utf8"

	"fiatless/internal/chainsync/canonical"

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

type Config struct {
	// Enabled must be true; the field exists so that false is refused with an explanation.
	Enabled           bool `env:"HISTORY_BACKFILL_WORKER_ENABLED, default=true"`
	WorkerID          string
	LeaseDuration     time.Duration
	HeartbeatPeriod   time.Duration
	PollPeriod        time.Duration
	RetryBaseDelay    time.Duration
	RetryMaximumDelay time.Duration
	AttemptTimeout    time.Duration
	// ShutdownBudget is reserved inside the task deadline for persisting an attempt's outcome.
	ShutdownBudget time.Duration
}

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
	// The lease must outlast a heartbeat gap plus the fenced outcome write, or the job retries without limit.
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

const MaximumTaskOverhead = 5 * time.Minute

// A task deadline inside attempt+budget kills the attempt before it persists: endless retries.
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

// AdapterKey is matched exactly: never trim or case-fold a claimed row into another capability.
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

// Boundary is frozen by the live scanner at activation; adapters must never choose or move it.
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

// Job: AttemptCount counts consecutive failed deliveries, not claims or pages; LeaseOwner plus
// LeaseAcquiredAt is the fencing token. A main-wallet (treasury) job has DepositWalletID uuid.Nil.
type Job struct {
	ID              uuid.UUID
	DepositWalletID uuid.UUID
	WalletID        uuid.UUID
	BlockchainID    uuid.UUID
	Address         string
	RoutingTag      *int64
	// HistoryFloorPosition is set only when this deployment allocated the address (nothing can lie
	// below it); nil for an enrolled pre-existing address, which newest-first providers cannot certify.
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

func (j Job) IsMainWallet() bool { return j.DepositWalletID == uuid.Nil }

func (j Job) validateClaim(owner string) error {
	if j.ID == uuid.Nil || j.WalletID == uuid.Nil {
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

// Page: Payload and OpaqueCursor commit atomically; Done means the frozen boundary is fully consumed.
type Page struct {
	OpaqueCursor json.RawMessage
	Payload      any
	Done         bool
	// Read names every node block the page was built from, one that yielded nothing included.
	Read []canonical.BlockReference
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

// Adapter implementations must return only history at or below the frozen boundary.
type Adapter interface {
	Key() AdapterKey
	FetchPage(context.Context, Job) (Page, error)
}

// Store: every mutator fences on job ID, LeaseOwner, LeaseAcquiredAt and a live lease. Exhaust
// writes 'dead' when a retryable failure spends the budget; Fail writes 'failed'.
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

// SafeError's Cause stays private: the worker strips it before a failure reaches the Store.
type SafeError struct {
	Code          string
	PublicMessage string
	Retryable     bool
	// BackPressure: the provider could not answer yet, so the retry spends no attempt.
	BackPressure bool
	Cause        error
	// Diagnostic reaches the task log and the job's last_error, so it is built from structured facts, never
	// error text: a database error can echo its connection string.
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

// AbandonedRead blames our own cancellation: a body cut by shutdown decodes as a permanent JSON
// error and would strand a healthy wallet at 'failed'. Call it before any SafeError pass-through.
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
		normalized := SafeError{
			Code:          safe.Code,
			PublicMessage: strings.TrimSpace(safe.PublicMessage),
			Retryable:     safe.Retryable,
			BackPressure:  safe.Retryable && safe.BackPressure,
		}
		// Stored as text: a value Postgres refuses (invalid UTF-8, NUL) would leave the outcome unrecorded.
		if utf8.ValidString(safe.Diagnostic) && !strings.ContainsRune(safe.Diagnostic, 0) && len(safe.Diagnostic) <= 1000 {
			normalized.Diagnostic = strings.TrimSpace(safe.Diagnostic)
		}
		return normalized
	}
	return SafeError{
		Code:          "history_backfill_unavailable",
		PublicMessage: "Wallet history synchronization is temporarily unavailable.",
		Retryable:     true,
	}
}

func internalFailureText(failure SafeError) string {
	if failure.Diagnostic != "" {
		return "history backfill failed with code " + failure.Code + ": " + failure.Diagnostic
	}
	return "history backfill failed with code " + failure.Code
}
