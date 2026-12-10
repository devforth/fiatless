// Package confirmations computes the API confirmation model; callers must supply a contiguous, verified scanner position.
package confirmations

import (
	"errors"
	"math"
	"math/big"
	"time"
)

type State string

const (
	StateDetected   State = "detected"
	StateConfirming State = "confirming"
	StateConfirmed  State = "confirmed"
	StateReverted   State = "reverted"
)

var (
	ErrRequiredConfirmations = errors.New("required confirmations must be greater than zero")
	ErrPositionOverflow      = errors.New("required position overflows uint64")
	ErrConfirmationOverflow  = errors.New("confirmation count overflows uint64")
)

// ScannerLag is in the network's native unit (block, slot, or ledger).
type Metadata struct {
	PolicyID      string
	PolicyVersion uint64
	CalculatedAt  time.Time
	ScannerStale  bool
	ScannerLag    *uint64
}

// Nil InclusionPosition: not canonically included; nil ProcessedPosition: no verified head.
type CountInput struct {
	InclusionPosition *uint64
	ProcessedPosition *uint64
	Required          uint64
	Reverted          bool
	Metadata          Metadata
}

type ReadModel struct {
	State             State     `json:"state"`
	Current           *uint64   `json:"current"`
	Required          *uint64   `json:"required"`
	Remaining         *uint64   `json:"remaining"`
	ProgressPercent   *uint8    `json:"progress_percent"`
	InclusionPosition *uint64   `json:"inclusion_position"`
	ProcessedPosition *uint64   `json:"processed_position"`
	RequiredPosition  *uint64   `json:"required_position"`
	PolicyID          string    `json:"policy_id"`
	PolicyVersion     uint64    `json:"policy_version"`
	CalculatedAt      time.Time `json:"calculated_at"`
	ScannerStale      bool      `json:"scanner_stale"`
	ScannerLag        *uint64   `json:"scanner_lag"`
}

// The inclusion block counts as confirmation one.
func CalculateCount(input CountInput) (ReadModel, error) {
	if input.Required == 0 {
		return ReadModel{}, ErrRequiredConfirmations
	}

	model := newReadModel(input.Metadata)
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

func newReadModel(metadata Metadata) ReadModel {
	return ReadModel{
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

	// big.Int: current*100 can overflow uint64.
	numerator := new(big.Int).Mul(new(big.Int).SetUint64(current), big.NewInt(100))
	numerator.Div(numerator, new(big.Int).SetUint64(required))
	return uint8(numerator.Uint64()) //nolint:gosec // G115: current < required, so below 100
}

func cloneUint64(value *uint64) *uint64 {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}
