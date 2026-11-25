package evmsweep

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestSweepReconciliationObservationIsImmutableAndRedacted(t *testing.T) {
	t.Parallel()
	const (
		provider = "rpc-1"
		txHash   = "0x1111111111111111111111111111111111111111111111111111111111111111"
		sentinel = "signed-wire-secret-sentinel"
	)
	wire := []byte(sentinel)
	observation, err := NewFoundSweepReconciliationObservation(
		provider,
		txHash,
		wire,
	)
	if err != nil {
		t.Fatalf("NewFoundSweepReconciliationObservation() error = %v", err)
	}
	wire[0] ^= 0xff
	if got := observation.TransactionBytes(); !bytes.Equal(got, []byte(sentinel)) {
		t.Fatalf("persisted observation bytes = %q", got)
	}
	returned := observation.TransactionBytes()
	returned[0] ^= 0xff
	if bytes.Equal(returned, observation.TransactionBytes()) {
		t.Fatal("TransactionBytes() did not return a defensive copy")
	}

	encoded, err := json.Marshal(observation)
	if err != nil {
		t.Fatal(err)
	}
	for name, rendered := range map[string]string{
		"percent-v":      fmt.Sprintf("%v", observation),
		"percent-plus-v": fmt.Sprintf("%+v", observation),
		"percent-hash-v": fmt.Sprintf("%#v", observation),
		"pointer-v":      fmt.Sprintf("%+v", &observation),
		"json":           string(encoded),
	} {
		if strings.Contains(rendered, sentinel) {
			t.Fatalf("%s leaked signed bytes: %s", name, rendered)
		}
	}
}

func TestSweepReconciliationObservationRequiresExplicitResult(t *testing.T) {
	t.Parallel()
	if _, err := NewFoundSweepReconciliationObservation(
		"rpc-1",
		"0x1111111111111111111111111111111111111111111111111111111111111111",
		nil,
	); !errors.Is(err, ErrInvalidSweepReconciliation) {
		t.Fatalf("empty found observation error = %v", err)
	}
	notFound, err := NewNotFoundSweepReconciliationObservation("rpc-1", 17)
	if err != nil {
		t.Fatalf("NewNotFoundSweepReconciliationObservation() error = %v", err)
	}
	if notFound.Kind != SweepReconciliationNotFound ||
		notFound.PendingNonce != 17 ||
		len(notFound.TransactionBytes()) != 0 {
		t.Fatalf("not-found observation = %+v", notFound)
	}
	if validSweepReconciliationObservation(SweepReconciliationObservation{}) {
		t.Fatal("zero observation was accepted")
	}
}

func TestClassifySweepReconciliationObservationNeverAuthorizesWrongEvidence(t *testing.T) {
	t.Parallel()
	const (
		provider = "rpc-1"
		txHash   = "0x1111111111111111111111111111111111111111111111111111111111111111"
	)
	wire := []byte{1, 2, 3}
	found, err := NewFoundSweepReconciliationObservation(provider, txHash, wire)
	if err != nil {
		t.Fatal(err)
	}
	mismatch, err := NewFoundSweepReconciliationObservation(
		provider,
		txHash,
		[]byte{1, 2, 4},
	)
	if err != nil {
		t.Fatal(err)
	}
	nonceEqual, err := NewNotFoundSweepReconciliationObservation(provider, 7)
	if err != nil {
		t.Fatal(err)
	}
	nonceAhead, err := NewNotFoundSweepReconciliationObservation(provider, 8)
	if err != nil {
		t.Fatal(err)
	}
	nonceBehind, err := NewNotFoundSweepReconciliationObservation(provider, 6)
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name         string
		observation  SweepReconciliationObservation
		wantDecision sweepReconciliationDecision
		wantCode     string
	}{
		{
			name:         "exact found resolves without send",
			observation:  found,
			wantDecision: sweepReconciliationDecisionResolve,
			wantCode:     sweepReconciliationObservedResolution,
		},
		{
			name:         "same hash different bytes escalates",
			observation:  mismatch,
			wantDecision: sweepReconciliationDecisionAttention,
			wantCode:     sweepReconciliationBytesMismatchCode,
		},
		{
			name:         "explicit not found equal nonce permits locked rebroadcast phase",
			observation:  nonceEqual,
			wantDecision: sweepReconciliationDecisionRebroadcast,
		},
		{
			name:         "nonce ahead retries without send",
			observation:  nonceAhead,
			wantDecision: sweepReconciliationDecisionRetry,
			wantCode:     sweepReconciliationNonceAheadCode,
		},
		{
			name:         "nonce behind retries without send",
			observation:  nonceBehind,
			wantDecision: sweepReconciliationDecisionRetry,
			wantCode:     sweepReconciliationNonceBehindCode,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			decision, code := classifySweepReconciliationObservation(
				txHash,
				wire,
				7,
				test.observation,
			)
			if decision != test.wantDecision || code != test.wantCode {
				t.Fatalf(
					"classifySweepReconciliationObservation() = (%d, %q), want (%d, %q)",
					decision,
					code,
					test.wantDecision,
					test.wantCode,
				)
			}
		})
	}
}
