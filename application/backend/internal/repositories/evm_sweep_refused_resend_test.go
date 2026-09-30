package repositories_test

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"fiatless/internal/evmsweep"
	"fiatless/internal/testutil"

	"gorm.io/gorm"
)

// The lanes log through slog's default in tests.
func captureSweepLaneLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &logs
}

// Whatever the lane re-sends, a leg broadcast and lost or one whose case escalated, the node refusing its bytes is
// logged and the lane stays healthy; a node it cannot reach still fails the cycle.
func TestANodeRefusingASweepLegsBytesDoesNotFailTheLane(t *testing.T) {
	for _, leg := range []struct {
		name string
		seed func(*testing.T) (preparedFixture, evmsweep.PreparedSweepAttempt)
	}{
		{"broadcast and lost", func(t *testing.T) (preparedFixture, evmsweep.PreparedSweepAttempt) {
			fixture, prepared, _ := evictionFixture(t)
			return fixture, prepared
		}},
		{"escalated", func(t *testing.T) (preparedFixture, evmsweep.PreparedSweepAttempt) {
			fixture, prepared := driveSweepToReconciliation(t)
			escalateSweepByRefusedResends(t, fixture, prepared)
			return fixture, prepared
		}},
	} {
		for _, tc := range []struct {
			name    string
			sendErr error
			fails   bool
		}{
			{"the node refuses the bytes", fmt.Errorf("ethereum outbound RPC request failed: %w", sendRefusal{}), false},
			{"the node cannot be reached", errors.New("dial tcp: connection refused"), true},
		} {
			t.Run(leg.name+"/"+tc.name, func(t *testing.T) {
				fixture, prepared := leg.seed(t)
				signed := signedSweepLeg(t, prepared)
				node := &recoveryNode{canonicalNonce: signed.Nonce(), baseFee: aboveCap(signed, -1),
					sendErr: tc.sendErr}
				time.Sleep(recoveryRetryDelay + 5*time.Millisecond)
				logs := captureSweepLaneLog(t)
				var err error
				testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
					err = runReconciliation(newRecoveryWorker(t, runtime, fixture, node))
				})
				if len(node.sent) != 1 || !bytes.Equal(node.sent[0], prepared.SignedTransactionBytes()) {
					t.Fatalf("sent %d times, want the exact persisted bytes once", len(node.sent))
				}
				if (err != nil) != tc.fails {
					t.Fatalf("the reconciliation cycle = %v, want it failed=%t", err, tc.fails)
				}
				logged := strings.Contains(logs.String(), "the node refused an EVM sweep leg's bytes")
				if tc.fails == logged || !tc.fails && (!strings.Contains(logs.String(), prepared.ExecutionID.String()) ||
					!strings.Contains(logs.String(), "insufficient funds")) {
					t.Fatalf("the lane logged %q; want the refusal, with the leg and the node's reason, only when "+
						"the node answered", logs.String())
				}
				if flags := loadLegFlags(t, fixture, prepared); len(flags) != 0 {
					t.Fatalf("a refused leg was flagged: %+v", flags)
				}
			})
		}
	}
}
