package repositories_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/repositories/repositoriestest"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// Every table and index as if never analyzed, as internal/schemarules' scale tests clear them.
const clearApprovalStatistics = `
	DO $$
	DECLARE
	    relation record;
	BEGIN
	    FOR relation IN
	        SELECT c.relname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
	         WHERE n.nspname = 'public' AND c.relkind IN ('r', 'i')
	    LOOP
	        PERFORM pg_clear_relation_stats('public', relation.relname);
	    END LOOP;
	    FOR relation IN
	        SELECT c.relname, a.attname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
	          JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
	         WHERE n.nspname = 'public' AND c.relkind = 'r'
	    LOOP
	        PERFORM pg_clear_attribute_stats('public', relation.relname, relation.attname, false);
	    END LOOP;
	END $$`

// A create's approval over 200,000 payouts to 10,000 addresses, 20,000 of them in the last 24 hours, half the
// addresses approved before: the api's count and the database's answer it again at the insert, so each create counts
// the window twice and probes its address twice. On each statistics state a create to a new address waits past the
// budget and one to a known address goes, each inside its budget, and on fresh statistics no count reads the table.
func TestTheApprovalCountsAtScaleInsideItsBudget(t *testing.T) {
	testutil.Budget(t)
	const payouts, recent, addresses = 200000, 20000, 10000
	f := seedApprovalFixture(t)
	// Statistics from before the payouts, kept there: autovacuum is off for the table the counts read.
	testutil.MustExec(t, f.DB, `ANALYZE withdrawals`)
	testutil.MustExec(t, f.DB, `ALTER TABLE withdrawals SET (autovacuum_enabled = false)`)
	testutil.WithTriggersDisabled(t, f.DB, "withdrawals", func(tx *gorm.DB) {
		// Every other address approved once; a third of the last day's payouts to an address new to the install.
		testutil.MustExec(t, tx, `
			INSERT INTO withdrawals (
				id, blockchain_id, chain_asset_id, kind, external_id, amount, destination_type, destination_address,
				fee_policy, status, next_attempt_at, requested_by, usd_value, approval_reason, approved_by, approved_at,
				new_destination, created_at, updated_at)
			SELECT gen_random_uuid(), ?, ?, 'payout', 'scale-' || g, 1, 'address',
			       '0x' || lpad((g % ?)::text, 40, '0'), 'normal', 'queued', now(), 'approval-scale', 1,
			       CASE WHEN g <= ? AND g % 2 = 0 THEN 'every payout needs an operator''s approval' END,
			       CASE WHEN g <= ? AND g % 2 = 0 THEN 'owner@example.test' END,
			       CASE WHEN g <= ? AND g % 2 = 0 THEN at END,
			       g % 3 = 0, at, at
			  FROM generate_series(1, ?) AS g,
			       LATERAL (SELECT CASE WHEN g > ? THEN now() - make_interval(secs => (g - ?) * 4)
			                            ELSE now() - interval '2 days' - make_interval(secs => g * 10) END AS at) AS seeded`,
			f.payoutNetwork, f.asset, addresses, addresses, addresses, addresses, payouts, payouts-recent,
			payouts-recent)
	})
	var newUSD string
	if err := f.DB.Raw(`SELECT new_destinations_24h_usd::text FROM public.payout_limit_window('none')`).
		Scan(&newUSD).Error; err != nil {
		t.Fatal(err)
	}
	setPayoutApproval(t, f.DB, "auto", "1000000000", "1000000000", "1000000000", 1000000000, 1000000000)
	// The day's new addresses have spent the budget but for half a dollar.
	testutil.MustExec(t, f.DB, `UPDATE payout_approval_settings SET new_destinations_24h_usd = ?::numeric + 0.5`, newUSD)
	known, fresh := "0x"+fmtAddress(2), "0x"+fmtAddress(addresses+7)

	for n, state := range []struct{ label, sql, analyze string }{
		{"statistics from before the payouts", "", ""},
		{"no statistics but the payouts'", clearApprovalStatistics, "withdrawals"},
		{"no statistics but the audit trail's", clearApprovalStatistics, "audit_events"},
		{"no statistics", clearApprovalStatistics, ""},
		{"fresh statistics", "VACUUM ANALYZE", ""},
	} {
		if state.sql != "" {
			testutil.MustExec(t, f.DB, state.sql)
		}
		if state.analyze != "" {
			testutil.MustExec(t, f.DB, `ANALYZE `+state.analyze)
		}
		// The two counts in one transaction, by the runtime's role: how they read the table.
		var scans struct {
			SeqScans  int64 `gorm:"column:seq_scan"`
			IdxFetch  int64 `gorm:"column:idx_tup_fetch"`
			SeqTuples int64 `gorm:"column:seq_tup_read"`
		}
		var counted time.Duration
		testutil.WithPostgresRole(t, f.DB, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
			if err := runtime.Transaction(func(tx *gorm.DB) error {
				started := time.Now()
				defer func() { counted = time.Since(started) }()
				var held struct{ Known bool }
				if err := tx.Raw(`SELECT public.payout_destination_known(?, ?, NULL) AS known
				                    FROM public.payout_limit_window(?)`, f.payoutNetwork, fresh, fresh).
					Scan(&held).Error; err != nil {
					return err
				}
				return tx.Raw(`SELECT seq_scan, idx_tup_fetch, seq_tup_read FROM pg_stat_xact_user_tables
				                WHERE relname = 'withdrawals'`).Scan(&scans).Error
			}); err != nil {
				t.Fatal(err)
			}
		})
		pay := func(destination string) (string, time.Duration) {
			started := time.Now()
			stored, err := f.store.CreateQueuedWithdrawal(context.Background(),
				repositoriestest.ExternalClaim("scale-"+uuid.NewString()), repositories.CreateWithdrawalParams{
					ExternalID: testutil.NewExternalID(), AssetID: f.asset, Amount: testutil.MustParseExactAmount("1"),
					DestinationAddress: destination, FeePolicy: "normal", RequestedBy: "approval-scale-create",
				})
			took := time.Since(started)
			if err != nil {
				t.Fatalf("%s: a create to %s: %v", state.label, destination, err)
			}
			var status string
			if err := f.DB.Raw(`SELECT status FROM withdrawals WHERE id = ?`, stored.ResourceID).Scan(&status).
				Error; err != nil {
				t.Fatal(err)
			}
			return status, took
		}
		newStatus, newTook := pay("0x" + fmtAddress(addresses+100+n))
		knownStatus, knownTook := pay(known)
		t.Logf("%s: the counts took %s (%d sequential scans of the payouts, %d rows read by them, %d by index); "+
			"a create to a new address %s (%s), to a known one %s (%s)", state.label, counted.Round(time.Millisecond),
			scans.SeqScans, scans.SeqTuples, scans.IdxFetch, newTook.Round(time.Millisecond), newStatus,
			knownTook.Round(time.Millisecond), knownStatus)
		switch {
		case newStatus != "needs_approval" || knownStatus != "queued":
			t.Errorf("%s: a new address's create is %s and a known one's %s, want needs_approval and queued",
				state.label, newStatus, knownStatus)
		case counted > 2*time.Second || newTook > 3*time.Second || knownTook > 3*time.Second:
			t.Errorf("%s: past the budget: the counts took %s, the creates %s and %s", state.label, counted,
				newTook, knownTook)
		case state.label == "fresh statistics" && scans.SeqScans > 0:
			t.Errorf("%s: the counts read the payouts by a sequential scan (%d rows)", state.label, scans.SeqTuples)
		}
	}
}

// An address of the seed: its number as 40 digits, as the seed spells them.
func fmtAddress(n int) string {
	digits := []byte("0000000000000000000000000000000000000000")
	for i := len(digits) - 1; n > 0 && i >= 0; i-- {
		digits[i] = byte('0' + n%10)
		n /= 10
	}
	return string(digits)
}
