package repositories_test

import (
	"testing"

	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// Each create counts what went out in the last 24 hours, twice: behind 20,000 older payouts it reads the last day's alone.
func TestTheApprovalLimitsReadTheLastDaysPayoutsAlone(t *testing.T) {
	const older, recent = 20_000, 50
	f := seedApprovalFixture(t)
	testutil.WithTriggersDisabled(t, f.DB, "withdrawals", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO withdrawals (
				id, blockchain_id, chain_asset_id, kind, external_id, amount, destination_type, destination_address,
				fee_policy, status, next_attempt_at, requested_by, usd_value, created_at, updated_at)
			SELECT gen_random_uuid(), ?, ?, 'payout', 'scale-' || g, 1, 'address', '0xscale', 'normal', 'queued', now(),
			       'approval-scale', 1, at, at
			  FROM generate_series(1, ?::int) AS g,
			       LATERAL (SELECT now() - make_interval(mins => g) - CASE WHEN g > ? THEN interval '2 days' ELSE '0' END) AS made (at)`,
			f.payoutNetwork, f.asset, older+recent, recent)
	})
	testutil.MustExec(t, f.DB, `ANALYZE withdrawals`)
	if err := f.DB.Transaction(func(tx *gorm.DB) error {
		before := testutil.RowsRead(t, tx, "withdrawals")
		var counted int64
		if err := tx.Raw(`SELECT install_day_payouts FROM public.payout_limit_window('0xscale')`).Row().
			Scan(&counted); err != nil {
			return err
		}
		// Each of the day's payouts is an index entry and a row.
		if read := testutil.RowsRead(t, tx, "withdrawals") - before; counted != recent || read < 2*recent || read > 3*recent {
			t.Errorf("the limits count %d payouts reading %d payouts and index entries of %d, want the last day's %d", counted,
				read, older+recent, recent)
		}
		var code string
		if err := tx.Raw(`SELECT coin.code FROM coins AS coin JOIN chain_assets AS asset ON asset.coin_id = coin.id
			WHERE asset.id = ?`, f.asset).Row().Scan(&code); err != nil {
			return err
		}
		before = testutil.RowsRead(t, tx, "withdrawals")
		if err := tx.Raw(repositories.PayoutPriceGuardSQL, map[string]any{"code": code}).Scan(&map[string]any{}).
			Error; err != nil {
			return err
		}
		if read := testutil.RowsRead(t, tx, "withdrawals") - before; read > 3*recent {
			t.Errorf("the price guard reads %d payouts and index entries of %d, want the last day's %d alone", read,
				older+recent, recent)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// An exchange's one address, paid under thousands of tags: whether a tag is known reads that tag's payouts alone, on the
// plan made for the question and on the kept one that follows it, and a payout without a tag is a destination of its own.
func TestWhetherATagIsKnownReadsThatTagAlone(t *testing.T) {
	const tags = 3000
	f := seedApprovalFixture(t)
	testutil.WithTriggersDisabled(t, f.DB, "withdrawals", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO withdrawals (
				id, blockchain_id, chain_asset_id, kind, external_id, amount, destination_type, destination_address,
				destination_tag, fee_policy, status, next_attempt_at, requested_by, usd_value, approval_reason, approved_by,
				approved_at, created_at, updated_at)
			SELECT gen_random_uuid(), ?, ?, 'payout', 'tag-' || tag, 1, 'address', '0xexchange', tag, 'normal', 'queued',
			       now(), 'approval-scale', 1, 'every payout needs an operator''s approval', 'owner@example.test', now(),
			       now(), now()
			  FROM generate_series(0, ?::int - 1) AS tag`, f.payoutNetwork, f.asset, tags)
	})
	testutil.MustExec(t, f.DB, `ANALYZE withdrawals`)
	for name, plans := range map[string]string{"planned for the question": "force_custom_plan", "kept": "force_generic_plan"} {
		if err := f.DB.Transaction(func(tx *gorm.DB) error {
			testutil.MustExec(t, tx, `SET LOCAL plan_cache_mode = `+plans)
			for _, ask := range []struct {
				tag  any
				want bool
			}{{nil, false}, {0, true}, {tags - 1, true}, {tags, false}} {
				before := testutil.RowsRead(t, tx, "withdrawals")
				var known bool
				if err := tx.Raw(`SELECT public.payout_destination_known(?, '0xexchange', ?::bigint)`, f.payoutNetwork, ask.tag).
					Row().Scan(&known); err != nil {
					return err
				}
				// Its one payout: an index entry and a row.
				if read := testutil.RowsRead(t, tx, "withdrawals") - before; known != ask.want || read > 2 {
					t.Errorf("%s: tag %v is known = %t, want %t, reading %d payouts and index entries of %d, want 2 at most",
						name, ask.tag, known, ask.want, read, tags)
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}
