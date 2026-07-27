// Package confirmations calculates the immutable confirmation read model exposed
// by the API. It intentionally works only from persisted scanner checkpoints;
// callers are responsible for supplying a contiguous, verified position.
package confirmations

import (
	"errors"
	"fmt"
	"math"
	"math/big"
	"time"
)

// Mode identifies how a network decides that an included transaction is final.
type Mode string

const (
	ModeCount        Mode = "count"
	ModeSafeTag      Mode = "safe_tag"
	ModeFinalizedTag Mode = "finalized_tag"
	ModeCommitment   Mode = "commitment"
	ModeValidated    Mode = "validated"
)

// State is the protocol-neutral transaction confirmation state.
type State string

const (
	StateDetected   State = "detected"
	StateConfirming State = "confirming"
	StateConfirmed  State = "confirmed"
	StateReverted   State = "reverted"
)

// Phase is a real protocol finality phase. A phase must not be translated into
// a synthetic numeric confirmation count.
type Phase string

const (
	PhasePending           Phase = "pending"
	PhaseIncluded          Phase = "included"
	PhaseSafe              Phase = "safe"
	PhaseProcessed         Phase = "processed"
	PhaseConfirmed         Phase = "confirmed"
	PhaseFinalized         Phase = "finalized"
	PhasePendingValidation Phase = "pending_validation"
	PhaseValidated         Phase = "validated"
)

var (
	ErrRequiredConfirmations = errors.New("required confirmations must be greater than zero")
	ErrPositionOverflow      = errors.New("required position overflows uint64")
	ErrConfirmationOverflow  = errors.New("confirmation count overflows uint64")
	ErrInvalidMode           = errors.New("invalid confirmation mode")
	ErrInvalidPhase          = errors.New("invalid confirmation phase")
	ErrInvalidTargetPhase    = errors.New("invalid target phase")
)

// Metadata is the policy and scanner context captured at calculation time.
// ScannerLag uses the network's native position unit (block, slot, or ledger).
type Metadata struct {
	PolicyID      string
	PolicyVersion uint64
	CalculatedAt  time.Time
	ScannerStale  bool
	ScannerLag    *uint64
}

// CountInput contains the persisted facts needed for a count-based policy.
// Nil InclusionPosition means the transaction has not been canonically
// included. Nil ProcessedPosition means no verified scanner head is available.
type CountInput struct {
	InclusionPosition *uint64
	ProcessedPosition *uint64
	Required          uint64
	Reverted          bool
	Metadata          Metadata
}

// PhaseInput contains the persisted facts needed for a protocol phase policy.
// Positions are optional context only; they never produce numeric confirmation
// fields for a phase-based mode.
type PhaseInput struct {
	Mode              Mode
	CurrentPhase      Phase
	TargetPhase       Phase
	InclusionPosition *uint64
	ProcessedPosition *uint64
	Reverted          bool
	Metadata          Metadata
}

// ReadModel is ready to marshal as the API's confirmation object. Numeric
// confirmation fields deliberately have no omitempty tag: phase policies emit
// explicit JSON null values instead of a fabricated denominator.
type ReadModel struct {
	Mode              Mode      `json:"mode"`
	State             State     `json:"state"`
	Current           *uint64   `json:"current"`
	Required          *uint64   `json:"required"`
	Remaining         *uint64   `json:"remaining"`
	ProgressPercent   *uint8    `json:"progress_percent"`
	InclusionPosition *uint64   `json:"inclusion_position"`
	ProcessedPosition *uint64   `json:"processed_position"`
	RequiredPosition  *uint64   `json:"required_position"`
	CurrentPhase      *Phase    `json:"current_phase"`
	TargetPhase       *Phase    `json:"target_phase"`
	PolicyID          string    `json:"policy_id"`
	PolicyVersion     uint64    `json:"policy_version"`
	CalculatedAt      time.Time `json:"calculated_at"`
	ScannerStale      bool      `json:"scanner_stale"`
	ScannerLag        *uint64   `json:"scanner_lag"`
}

// CalculateCount calculates exchange-style count progress. The inclusion
// position counts as confirmation one. A head before inclusion, or absence of a
// canonical inclusion, produces zero confirmations.
func CalculateCount(input CountInput) (ReadModel, error) {
	if input.Required == 0 {
		return ReadModel{}, ErrRequiredConfirmations
	}

	model := newReadModel(ModeCount, input.Metadata)
	model.InclusionPosition = cloneUint64(input.InclusionPosition)
	model.ProcessedPosition = cloneUint64(input.ProcessedPosition)
	required := input.Required
	model.Required = &required

	if input.Reverted {
		setCountProgress(&model, 0, input.Required)
		model.InclusionPosition = nil
		model.RequiredPosition = nil
		model.State = StateReverted
		return model, nil
	}

	if input.InclusionPosition != nil {
		requiredPosition, err := addRequiredPosition(*input.InclusionPosition, input.Required)
		if err != nil {
			return ReadModel{}, err
		}
		model.RequiredPosition = &requiredPosition
	}

	current, err := currentConfirmations(input.InclusionPosition, input.ProcessedPosition)
	if err != nil {
		return ReadModel{}, err
	}
	setCountProgress(&model, current, input.Required)

	switch {
	case current == 0:
		model.State = StateDetected
	case current >= input.Required:
		model.State = StateConfirmed
	default:
		model.State = StateConfirming
	}

	return model, nil
}

// CalculatePhase calculates finality from real protocol phases. All numeric
// count fields, including RequiredPosition and ProgressPercent, remain nil.
func CalculatePhase(input PhaseInput) (ReadModel, error) {
	ranks, expectedTarget, err := phaseDefinition(input.Mode)
	if err != nil {
		return ReadModel{}, err
	}

	currentRank, ok := ranks[input.CurrentPhase]
	if !ok {
		return ReadModel{}, fmt.Errorf("%w %q for mode %q", ErrInvalidPhase, input.CurrentPhase, input.Mode)
	}
	targetRank, ok := ranks[input.TargetPhase]
	if !ok {
		return ReadModel{}, fmt.Errorf("%w %q for mode %q", ErrInvalidTargetPhase, input.TargetPhase, input.Mode)
	}
	if expectedTarget != "" && input.TargetPhase != expectedTarget {
		return ReadModel{}, fmt.Errorf("%w %q for mode %q; expected %q", ErrInvalidTargetPhase, input.TargetPhase, input.Mode, expectedTarget)
	}
	if input.Mode == ModeCommitment && input.TargetPhase == PhasePending {
		return ReadModel{}, fmt.Errorf("%w %q for mode %q", ErrInvalidTargetPhase, input.TargetPhase, input.Mode)
	}

	model := newReadModel(input.Mode, input.Metadata)
	model.InclusionPosition = cloneUint64(input.InclusionPosition)
	model.ProcessedPosition = cloneUint64(input.ProcessedPosition)
	currentPhase := input.CurrentPhase
	targetPhase := input.TargetPhase
	model.CurrentPhase = &currentPhase
	model.TargetPhase = &targetPhase

	switch {
	case input.Reverted:
		// Canonical inclusion fields describe the current chain only. Preserve
		// the former inclusion in transaction metadata/audit storage, not in the
		// live confirmation read model.
		model.InclusionPosition = nil
		model.State = StateReverted
	case isPendingPhase(input.CurrentPhase):
		model.State = StateDetected
	case currentRank >= targetRank:
		model.State = StateConfirmed
	default:
		model.State = StateConfirming
	}

	return model, nil
}

func newReadModel(mode Mode, metadata Metadata) ReadModel {
	return ReadModel{
		Mode:          mode,
		State:         StateDetected,
		PolicyID:      metadata.PolicyID,
		PolicyVersion: metadata.PolicyVersion,
		CalculatedAt:  metadata.CalculatedAt,
		ScannerStale:  metadata.ScannerStale,
		ScannerLag:    cloneUint64(metadata.ScannerLag),
	}
}

func setCountProgress(model *ReadModel, current, required uint64) {
	remaining := uint64(0)
	if current < required {
		remaining = required - current
	}
	percent := progressPercent(current, required)
	model.Current = &current
	model.Remaining = &remaining
	model.ProgressPercent = &percent
}

func addRequiredPosition(inclusion, required uint64) (uint64, error) {
	delta := required - 1
	if inclusion > math.MaxUint64-delta {
		return 0, ErrPositionOverflow
	}
	return inclusion + delta, nil
}

func currentConfirmations(inclusion, processed *uint64) (uint64, error) {
	if inclusion == nil || processed == nil || *processed < *inclusion {
		return 0, nil
	}

	delta := *processed - *inclusion
	if delta == math.MaxUint64 {
		return 0, ErrConfirmationOverflow
	}
	return delta + 1, nil
}

func progressPercent(current, required uint64) uint8 {
	if current >= required {
		return 100
	}

	// big.Int keeps floor(current*100/required) correct when current*100
	// exceeds uint64. The result is necessarily in the range 0..99 here.
	numerator := new(big.Int).Mul(new(big.Int).SetUint64(current), big.NewInt(100))
	numerator.Div(numerator, new(big.Int).SetUint64(required))
	return uint8(numerator.Uint64())
}

func phaseDefinition(mode Mode) (map[Phase]uint8, Phase, error) {
	switch mode {
	case ModeSafeTag:
		return map[Phase]uint8{
			PhasePending:   0,
			PhaseIncluded:  1,
			PhaseSafe:      2,
			PhaseFinalized: 3,
		}, PhaseSafe, nil
	case ModeFinalizedTag:
		return map[Phase]uint8{
			PhasePending:   0,
			PhaseIncluded:  1,
			PhaseSafe:      2,
			PhaseFinalized: 3,
		}, PhaseFinalized, nil
	case ModeCommitment:
		return map[Phase]uint8{
			PhasePending:   0,
			PhaseProcessed: 1,
			PhaseConfirmed: 2,
			PhaseFinalized: 3,
		}, "", nil
	case ModeValidated:
		return map[Phase]uint8{
			PhasePendingValidation: 0,
			PhaseValidated:         1,
		}, PhaseValidated, nil
	default:
		return nil, "", fmt.Errorf("%w %q", ErrInvalidMode, mode)
	}
}

func isPendingPhase(phase Phase) bool {
	return phase == PhasePending || phase == PhasePendingValidation
}

func cloneUint64(value *uint64) *uint64 {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}
