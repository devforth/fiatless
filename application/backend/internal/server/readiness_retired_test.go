package server

import (
	"context"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"fiatless/internal/testutil"
)

// A capability whose query timed out is not reported missing; one the schema lacks still is.
func TestReadinessTellsAMissingCapabilityFromACheckThatFailed(t *testing.T) {
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		t.Fatalf("start postgres: %v", err)
	}
	defer cleanup()

	t.Run("a capability query that times out says the check failed", func(t *testing.T) {
		ownerDB := testutil.NewPostgresDB(t)
		holder := ownerDB.Begin()
		t.Cleanup(func() { holder.Rollback() })
		if err := holder.Exec(`LOCK TABLE public.task_health IN ACCESS EXCLUSIVE MODE`).Error; err != nil {
			t.Fatalf("hold the table: %v", err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
		defer cancel()
		result := (&readinessProbe{db: ownerDB}).checkSchema(ctx)
		if result.Status != checkFailed || strings.Contains(result.Detail, "missing") ||
			result.Detail != "the persistent task health check failed before it could answer (the api log names why); "+
				"the next answer checks again" {
			t.Fatalf("a timed-out capability check = %+v, want a failed check that names no missing object", result)
		}
	})

	t.Run("a capability the schema lacks is missing", func(t *testing.T) {
		ownerDB := testutil.NewPostgresDB(t)
		mustSeed(t, ownerDB, `ALTER TABLE public.task_health RENAME TO task_health_gone`)
		result := (&readinessProbe{db: ownerDB}).checkSchema(t.Context())
		if result.Status != checkFailed || result.Detail != "persistent task health is missing" {
			t.Fatalf("an absent capability = %+v, want it named missing", result)
		}
	})

	// L29-07: a restore that lost a grant is not a schema that lacks the object.
	t.Run("a capability the role may not read names the grant, not a missing object", func(t *testing.T) {
		ownerDB := testutil.NewPostgresDB(t)
		mustSeed(t, ownerDB, `REVOKE SELECT ON public.task_health FROM `+testutil.PostgresRuntimeRole)
		result := (&readinessProbe{db: openRuntimeDatabase(t, ownerDB)}).checkSchema(t.Context())
		if result.Status != checkFailed || strings.Contains(result.Detail, "missing") ||
			result.Detail != "persistent task health may not be read by the role the api connects as: connect as "+
				"fiatless_runtime (DATABASE_USER), which the migrations grant it to, or restore the database with its "+
				"grants (backup-restore-and-pitr.md, step 2)" {
			t.Fatalf("a capability the role may not read = %+v, want the grant named", result)
		}
	})
}

// A retired network scans no more: its checkpoint neither ages the oldest figure nor names a wait or a halt.
func TestReadinessMoneyLanesIgnoreARetiredNetwork(t *testing.T) {
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		t.Fatalf("start postgres: %v", err)
	}
	defer cleanup()

	ownerDB := testutil.NewPostgresDB(t)
	running, retired := seedScannedNetwork(t, ownerDB, "Running"), seedScannedNetwork(t, ownerDB, "Retired")
	mustSeed(t, ownerDB, `
		UPDATE chain_sync_checkpoints
		   SET last_error = 'evm_node_trace_refused', last_successful_scan_at = clock_timestamp(),
		       node_heads_observed_at = clock_timestamp(), observed_position = 0, observed_hash = 'head'
		 WHERE blockchain_id = ?`, running)
	// Retired an hour ago, halted and waiting as it stopped.
	mustSeed(t, ownerDB, `
		UPDATE chain_sync_checkpoints
		   SET last_error = 'evm_node_trace_refused', halted_at = clock_timestamp() - interval '1 hour',
		       halt_reason = 'stopped before it was retired', created_at = created_at - interval '2 hours',
		       last_successful_scan_at = clock_timestamp() - interval '1 hour',
		       node_heads_observed_at = clock_timestamp() - interval '1 hour', observed_position = 0,
		       observed_hash = 'head'
		 WHERE blockchain_id = ?`, retired)
	mustSeed(t, ownerDB, `UPDATE chains SET is_active = false
		WHERE id = (SELECT chain_id FROM blockchains WHERE id = ?)`, retired)

	result := (&readinessProbe{db: openRuntimeDatabase(t, ownerDB)}).checkMoneyLanes(t.Context())
	age := regexp.MustCompile(`oldest scanner checkpoint (\d+)s`).FindStringSubmatch(result.Detail)
	if age == nil {
		t.Fatalf("money_lanes reports no scanner freshness: %q", result.Detail)
	}
	if seconds, _ := strconv.Atoi(age[1]); seconds >= 600 {
		t.Fatalf("the oldest checkpoint is %ss old: the retired network's counts (%q)", age[1], result.Detail)
	}
	if strings.Contains(result.Detail, "halted") || strings.Contains(result.Detail, "Retired") ||
		!strings.Contains(result.Detail, "Running (evm_node_trace_refused)") {
		t.Fatalf("money_lanes = %q, want the running network's wait alone", result.Detail)
	}
}
