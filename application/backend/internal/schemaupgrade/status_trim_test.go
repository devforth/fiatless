package schemaupgrade

import (
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
)

// By slug: the version is renumbered at merge.
const statusTrimSlug = "_statuses_and_columns_nothing_writes_leave"

// The trim over what pin left below it, rolled back; check reads what the trim left. A column only the schema below
// the trim has joins pin's INSERTs from a Go constant, as rawAmount's does: the audit of test INSERTs reads the head's.
func statusTrimOver(t *testing.T, f *balanceFixture, pin, check func(*testing.T, *gorm.DB)) error {
	t.Helper()
	rolledBack := errors.New("rolled back")
	var upgrade error
	err := f.db.Transaction(func(tx *gorm.DB) error {
		down := migrationBody(t, migrationBySlug(t, statusTrimSlug, "down"))
		mustExec(t, tx, evidenceGuard.ReplaceAllString(down, ""))
		pin(t, tx)
		// ALTER TABLE refuses a table with pending trigger events, which an upgrade in its own transaction never has.
		mustExec(t, tx, `SET CONSTRAINTS ALL IMMEDIATE`)
		if upgrade = tx.Exec(migrationBody(t, migrationBySlug(t, statusTrimSlug, "up"))).Error; upgrade == nil && check != nil {
			check(t, tx)
		}
		return rolledBack
	})
	if !errors.Is(err, rolledBack) && err != nil {
		t.Fatalf("the trim's transaction: %v", err)
	}
	return upgrade
}

// A history job waiting to retry becomes a pending one with its last error, and one that spent its budget a failed one.
func TestTheStatusTrimFoldsRetryIntoPendingAndDeadIntoFailed(t *testing.T) {
	t.Parallel()
	f := seedBalanceFixture(t, "tron", "2b6653dc", "TStatusTrimTreasuryForTheFold0001")
	retrying, dead := uuid.New(), uuid.New()
	job := func(tx *gorm.DB, id uuid.UUID, stream, status, completed string) {
		const captured = ", boundary_captured_at"
		mustExec(t, tx, `
			INSERT INTO history_backfill_jobs (
				id, wallet_id, blockchain_id, deposit_wallet_id, provider, stream, generation, frozen_upper_boundary,
				opaque_cursor, allowlist_revision, status, max_attempts, next_attempt_at, last_error, last_error_at,
				completed_at`+captured+`)
			VALUES (?, ?, ?, NULL, 'tronscan', ?, 1, '{"position": 1}'::jsonb, '{}'::jsonb, ?, ?, 10,
				CASE WHEN ? = 'retry' THEN now() END, 'history backfill failed with code history_test', now(), `+completed+`,
				now())`,
			id, f.walletID, f.blockchainID, stream, f.revision, status, status)
		mustExec(t, tx, `
			INSERT INTO history_backfill_job_assets (history_backfill_job_id, deposit_wallet_id, blockchain_id, chain_asset_id)
			VALUES (?, NULL, ?, ?)`, id, f.blockchainID, f.assetID)
	}
	err := statusTrimOver(t, f, func(t *testing.T, tx *gorm.DB) {
		job(tx, retrying, "tron_retrying", "retry", "NULL")
		job(tx, dead, "tron_dead", "dead", "now()")
	}, func(t *testing.T, tx *gorm.DB) {
		var statuses []string
		if err := tx.Raw(`SELECT status || '/' || (last_error IS NOT NULL)::text FROM history_backfill_jobs
			WHERE id IN (?, ?) ORDER BY id = ? DESC`, retrying, dead, retrying).Scan(&statuses).Error; err != nil {
			t.Fatal(err)
		}
		if strings.Join(statuses, ",") != "pending/true,failed/true" {
			t.Fatalf("after the trim the retrying and dead jobs are %v, want pending/true,failed/true", statuses)
		}
	})
	if err != nil {
		t.Fatalf("the trim over a retrying and a dead job: %v", err)
	}
}

// The trim stops by name, before it drops anything, on a row the trimmed schema could not hold.
func TestTheStatusTrimRefusesWhatItCannotFold(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		constraint string
		pin        func(*testing.T, *balanceFixture, *gorm.DB)
	}{
		"a resolved ingest conflict": {"trim_refused_settled_ingest_conflict", func(t *testing.T, f *balanceFixture, tx *gorm.DB) {
			mustExec(t, tx, `
				INSERT INTO chain_ingest_conflicts (id, blockchain_id, event_key, incumbent_source, observed_source,
					incumbent_content_hash, observed_content_hash)
				VALUES (gen_random_uuid(), ?, 'trim:event', 'node', 'indexer', sha256('a'), sha256('b'))`, f.blockchainID)
			mustExec(t, tx, `
				UPDATE chain_ingest_conflicts
				   SET status = 'resolved', resolved_at = clock_timestamp(), resolved_by = 'operator',
				       resolution = 'node evidence accepted'
				 WHERE blockchain_id = ? AND event_key = 'trim:event'`, f.blockchainID)
		}},
		"a queued customer address": {"trim_refused_unallocated_deposit_wallet", func(t *testing.T, f *balanceFixture, tx *gorm.DB) {
			const requested = ", requested_address_type"
			mustExec(t, tx, `
				INSERT INTO deposit_wallets (id, blockchain_id, external_id, requested_by`+requested+`)
				VALUES (gen_random_uuid(), ?, 'trim-queued', 'status-trim-test', 'default')`, f.blockchainID)
		}},
		"a tag confirmation policy": {"trim_refused_confirmation_mode", func(t *testing.T, f *balanceFixture, tx *gorm.DB) {
			const mode = ", mode, target_phase"
			mustExec(t, tx, `
				INSERT INTO confirmation_policies (id, blockchain_id, version, required_confirmation_count, created_by,
					change_reason, activated_at`+mode+`)
				VALUES (gen_random_uuid(), ?, 99, NULL, 'status-trim-test', 'a tag policy', clock_timestamp(),
					'finalized_tag', 'finalized')`, f.blockchainID)
		}},
		"a skipped block": {"trim_refused_partial_chain_block", func(t *testing.T, f *balanceFixture, tx *gorm.DB) {
			const finality = ", finality"
			mustExec(t, tx, `
				INSERT INTO chain_blocks (id, blockchain_id, position, status`+finality+`)
				VALUES (gen_random_uuid(), ?, 77777, 'skipped', 'finalized')`, f.blockchainID)
		}},
		"an observed block": {"trim_refused_partial_chain_block", func(t *testing.T, f *balanceFixture, tx *gorm.DB) {
			const finality = ", finality"
			mustExec(t, tx, `
				INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status`+
				finality+`)
				VALUES (gen_random_uuid(), ?, 77778, repeat('7', 64), repeat('6', 64), now(), 'observed', 'provisional')`,
				f.blockchainID)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := seedBalanceFixture(t, "tron", "2b6653dc", "TStatusTrimTreasuryForRefusals01")
			err := statusTrimOver(t, f, func(t *testing.T, tx *gorm.DB) { tc.pin(t, f, tx) }, nil)
			var refused *pgconn.PgError
			if !errors.As(err, &refused) || refused.ConstraintName != tc.constraint {
				t.Fatalf("the trim over %s: %v, want it refused as %s", name, err, tc.constraint)
			}
		})
	}
}
