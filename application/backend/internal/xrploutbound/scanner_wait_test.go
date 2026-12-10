package xrploutbound

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/ops"

	"github.com/google/uuid"
)

// The shared claim's scanner and recovery gates are back-pressure: a due payout either holds back is named at INFO with
// its network, and the claim takes it once the gate opens; an idle lane names nothing.
func TestAPayoutTheClaimsGatesHoldBackIsNamed(t *testing.T) {
	f := newFixture(t)
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	claim := func() (*Execution, error) {
		return f.store.Claim(context.Background(), "worker-1", []uuid.UUID{f.blockchainID}, 5*time.Minute)
	}
	network := `lane=XRPL network_id=` + f.blockchainID.String()
	scanner := `msg="a payout waits for the scanner; the next tick claims it once the scanner is caught up ` +
		`(/readyz names the scanner)" ` + network
	recovery := `msg="a payout waits for the open recovery; recovery-status names what it waits for and ` +
		`recovery-accept ends it (https://devforth.github.io/fiatless/operate/run/backups-and-recovery#accepting-a-recovery)" ` + network

	mustExec(t, f.db, `UPDATE chain_sync_checkpoints SET scanner_stale = true WHERE blockchain_id = ?`, f.blockchainID)
	if _, err := claim(); !errors.Is(err, ErrNoWork) || !strings.Contains(logs.String(), scanner) ||
		strings.Contains(logs.String(), "open recovery") {
		t.Fatalf("a claim behind a stale scanner = %v, logged %q; want no work and %s", err, logs.String(), scanner)
	}
	if got := f.status(t); got != "queued" {
		t.Fatalf("the held payout is %s, want queued", got)
	}

	mustExec(t, f.db, `UPDATE chain_sync_checkpoints SET scanner_stale = false WHERE blockchain_id = ?`, f.blockchainID)
	if execution, err := claim(); err != nil || execution.Lease.WithdrawalID != f.withdrawalID {
		t.Fatalf("the claim once the scanner caught up = %+v, %v", execution, err)
	}
	logs.Reset()
	if _, err := claim(); !errors.Is(err, ErrNoWork) || strings.Contains(logs.String(), "a payout waits") {
		t.Fatalf("an idle claim = %v, logged %q; want no work named as nothing", err, logs.String())
	}

	f.seedWithdrawal(t)
	if _, err := ops.BeginRecovery(context.Background(), f.db, ops.BeginRecoveryRequest{
		RecoveryPoint: time.Now().Add(-time.Minute), Operator: "bob", Reason: "restored"}); err != nil {
		t.Fatal(err)
	}
	if _, err := claim(); !errors.Is(err, ErrNoWork) || !strings.Contains(logs.String(), recovery) ||
		strings.Contains(logs.String(), "waits for the scanner") {
		t.Fatalf("a claim during a recovery = %v, logged %q; want no work and %s", err, logs.String(), recovery)
	}
}
