// Package walletallocation owns durable deposit-wallet job leasing and
// allocation. Public API commands enqueue rows; workers in any replica claim
// those rows through PostgreSQL leases and attach a deterministic legacy wallet
// only after the allocation succeeds.
package walletallocation

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
)

var (
	ErrNoJob             = errors.New("no deposit wallet allocation job is ready")
	ErrLeaseLost         = errors.New("deposit wallet allocation lease lost")
	ErrInvalidAllocation = errors.New("invalid deposit wallet allocation")
)

const (
	DefaultLeaseDuration     = 45 * time.Second
	DefaultHeartbeatPeriod   = 15 * time.Second
	DefaultPollPeriod        = time.Second
	DefaultRetryBaseDelay    = 5 * time.Second
	DefaultRetryMaximumDelay = 5 * time.Minute
	DefaultAttemptTimeout    = 10 * time.Minute
)

// Config is deliberately environment-loadable from the composition root. The
// defaults are safe for local/testnet operation but must be recorded and
// reviewed in the deployment ADR before mainnet.
type Config struct {
	Enabled           bool          `env:"DEPOSIT_WALLET_WORKER_ENABLED, default=true"`
	WorkerID          string        `env:"DEPOSIT_WALLET_WORKER_ID"`
	LeaseDuration     time.Duration `env:"DEPOSIT_WALLET_LEASE_DURATION, default=45s"`
	HeartbeatPeriod   time.Duration `env:"DEPOSIT_WALLET_HEARTBEAT_PERIOD, default=15s"`
	PollPeriod        time.Duration `env:"DEPOSIT_WALLET_POLL_PERIOD, default=1s"`
	RetryBaseDelay    time.Duration `env:"DEPOSIT_WALLET_RETRY_BASE_DELAY, default=5s"`
	RetryMaximumDelay time.Duration `env:"DEPOSIT_WALLET_RETRY_MAX_DELAY, default=5m"`
	AttemptTimeout    time.Duration `env:"DEPOSIT_WALLET_ATTEMPT_TIMEOUT, default=10m"`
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
	}
}

func (c Config) Validate() error {
	if !c.Enabled {
		return nil
	}
	if c.LeaseDuration <= 0 {
		return errors.New("deposit wallet lease duration must be positive")
	}
	if c.HeartbeatPeriod <= 0 || c.HeartbeatPeriod >= c.LeaseDuration {
		return errors.New("deposit wallet heartbeat period must be positive and shorter than the lease")
	}
	if c.PollPeriod <= 0 {
		return errors.New("deposit wallet poll period must be positive")
	}
	if c.RetryBaseDelay <= 0 || c.RetryMaximumDelay < c.RetryBaseDelay {
		return errors.New("deposit wallet retry delays are invalid")
	}
	if c.AttemptTimeout <= c.HeartbeatPeriod {
		return errors.New("deposit wallet attempt timeout must exceed the heartbeat period")
	}
	if len(strings.TrimSpace(c.WorkerID)) > 255 {
		return errors.New("deposit wallet worker id exceeds 255 characters")
	}
	return nil
}

// Job is the immutable command identity plus the current lease attempt.
type Job struct {
	ID                   uuid.UUID
	ProjectID            uuid.UUID
	BlockchainID         uuid.UUID
	ExternalID           string
	RequestedAddressType string
	AttemptCount         int
	MaxAttempts          int
	LeaseOwner           string
	LeaseExpiresAt       time.Time
	CreatedAt            time.Time
}

// Allocation is the deterministic legacy-wallet attachment returned by a
// chain adapter. WalletID must equal Job.ID.
type Allocation struct {
	WalletID          uuid.UUID
	Address           string
	ActualAddressType string
	RoutingTag        *int64
}

// Allocator performs the chain-specific deterministic derivation/persistence.
// Implementations must use Job.ID as the wallet row ID and recover that row on
// retry rather than allocating another address.
type Allocator interface {
	Allocate(context.Context, Job) (Allocation, error)
}

// SafeError separates a bounded public failure from its private cause. Only
// Code, PublicMessage and Retryable may be persisted to public failure fields.
type SafeError struct {
	Code          string
	PublicMessage string
	Retryable     bool
	Cause         error
}

func (e *SafeError) Error() string {
	if e == nil {
		return "wallet allocation failed"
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

var safeCodePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_]{0,99}$`)

func normalizeFailure(err error) SafeError {
	var safe *SafeError
	if errors.As(err, &safe) && safe != nil &&
		safeCodePattern.MatchString(safe.Code) &&
		strings.TrimSpace(safe.PublicMessage) != "" && len(safe.PublicMessage) <= 500 {
		return SafeError{
			Code: safe.Code, PublicMessage: strings.TrimSpace(safe.PublicMessage),
			Retryable: safe.Retryable, Cause: safe.Cause,
		}
	}
	return SafeError{
		Code:          "wallet_allocation_unavailable",
		PublicMessage: "Wallet allocation is temporarily unavailable.",
		Retryable:     true,
		Cause:         err,
	}
}

func internalFailureText(failure SafeError) string {
	// Do not put RPC payloads, keys, or arbitrary adapter messages in durable
	// storage. The original cause is returned to structured process logs.
	return "wallet allocation failed with code " + failure.Code
}
