package evmsweep

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

// TestNormalizeExecutionErrorPreservesRetryability locks the execution error
// taxonomy. The distinction it encodes is behavioural: a caller reads
// ErrExecutionConflict as "durable evidence disagrees, stop", so a transient or
// replica-local failure reported that way would escalate a healthy leg to
// operator attention instead of retrying it.
func TestNormalizeExecutionErrorPreservesRetryability(t *testing.T) {
	passthrough := []error{
		context.Canceled,
		context.DeadlineExceeded,
		ErrNoPreparation,
		ErrExecutionLeaseLost,
		ErrExecutionConflict,
		ErrExecutionLaneBusy,
		ErrExecutionNonceLimit,
		ErrExecutionNonceDrift,
		ErrExecutionUnavailable,
		ErrExecutionSigning,
		ErrExecutionRecovery,
		ErrDependentTopUpDeferred,
		ErrPolicyUnavailable,
		ErrCheckpointUnavailable,
		ErrCustodyIdentity,
	}
	for _, sentinel := range passthrough {
		t.Run("passthrough/"+sentinel.Error(), func(t *testing.T) {
			if got := normalizeExecutionError(sentinel); !errors.Is(got, sentinel) {
				t.Fatalf("normalizeExecutionError(%v) = %v", sentinel, got)
			}
			wrapped := fmt.Errorf("outer context: %w", sentinel)
			if got := normalizeExecutionError(wrapped); !errors.Is(got, sentinel) {
				t.Fatalf("normalizeExecutionError(wrapped %v) = %v", sentinel, got)
			}
		})
	}

	for _, signing := range []error{
		ErrEVMSweepSigningFailed,
		ErrSourceSignerMismatch,
		ErrInvalidSourceSignerIdentity,
	} {
		if got := normalizeExecutionError(signing); !errors.Is(got, ErrExecutionSigning) {
			t.Fatalf("normalizeExecutionError(%v) = %v, want ErrExecutionSigning",
				signing, got)
		}
	}

	if normalizeExecutionError(nil) != nil {
		t.Fatal("normalizeExecutionError(nil) must stay nil")
	}
}

func TestNormalizeExecutionErrorMapsPostgresStates(t *testing.T) {
	tests := []struct {
		name       string
		code       string
		constraint string
		want       error
	}{
		{name: "stale worker", code: "40001", want: ErrExecutionLeaseLost},
		{name: "nonce exhausted", code: "22003", want: ErrExecutionNonceLimit},
		{
			name:       "cross family nonce lane",
			code:       "23505",
			constraint: "uq_evm_outbound_nonce_lane_one_nonterminal",
			want:       ErrExecutionLaneBusy,
		},
		{
			name:       "address lane lost",
			code:       "23505",
			constraint: "uq_evm_outbound_address_lane",
			want:       ErrExecutionLaneBusy,
		},
		{
			name:       "deterministic replay collision",
			code:       "23505",
			constraint: "evm_sweep_signed_transaction_intents_pkey",
			want:       ErrExecutionConflict,
		},
		{name: "foreign key", code: "23503", want: ErrExecutionConflict},
		{name: "check violation", code: "23514", want: ErrExecutionConflict},
		{name: "immutable evidence", code: "55000", want: ErrExecutionConflict},
		{name: "deadlock", code: "40P01", want: ErrExecutionUnavailable},
		{name: "lock not available", code: "55P03", want: ErrExecutionUnavailable},
		{name: "statement timeout", code: "57014", want: ErrExecutionUnavailable},
		{name: "too many connections", code: "53300", want: ErrExecutionUnavailable},
		{name: "connection failure", code: "08006", want: ErrExecutionUnavailable},
		// An unmapped state must not claim anything about durable evidence
		// beyond the conservative default.
		{name: "privilege denied", code: "42501", want: ErrExecutionConflict},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			postgresError := &pgconn.PgError{
				Code:           test.code,
				ConstraintName: test.constraint,
				Message:        "test",
			}
			wrapped := fmt.Errorf("insert something: %w", error(postgresError))
			if got := normalizeExecutionError(wrapped); !errors.Is(got, test.want) {
				t.Fatalf("normalizeExecutionError(%s) = %v, want %v",
					test.code, got, test.want)
			}
		})
	}
}
