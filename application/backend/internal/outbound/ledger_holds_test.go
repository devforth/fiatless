package outbound

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The withdrawal_reservations rows the transaction has read, by any scan.
func holdReads(t *testing.T, tx *gorm.DB) int64 {
	t.Helper()
	var reads int64
	if err := tx.Raw(`
		SELECT COALESCE(sum(seq_tup_read + COALESCE(idx_tup_fetch, 0)), 0) FROM pg_stat_xact_user_tables
		 WHERE relname = 'withdrawal_reservations'`).Row().Scan(&reads); err != nil {
		t.Fatalf("count the transaction's hold reads: %v", err)
	}
	return reads
}

// count copies of template due now; or, with a hold amount, sent and not yet settled, each holding that amount of its
// asset and a fee of it in TRX. Written with the guards off.
func (f *kindsFixture) copies(t *testing.T, template uuid.UUID, count int, amount string) {
	t.Helper()
	if amount == "" {
		testutil.MustExec(t, f.db, `
			INSERT INTO withdrawals (
				id, blockchain_id, chain_asset_id, amount, destination_type, destination_address,
				fee_policy, status, next_attempt_at, requested_by, created_at, updated_at, external_id
			) SELECT gen_random_uuid(), blockchain_id, chain_asset_id, amount, 'address', destination_address,
			         'normal', 'queued', clock_timestamp(), 'kinds-queue', clock_timestamp(), clock_timestamp(),
			         gen_random_uuid()::text
			    FROM withdrawals, generate_series(1, ?) WHERE id = ?`, count, template)
		return
	}
	testutil.WithTriggersDisabled(t, f.db, "withdrawals", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO withdrawals (
				id, blockchain_id, chain_asset_id, amount, destination_type, destination_address, fee_policy, status,
				next_attempt_at, tx_hash, broadcast_at, attempt_count, requested_by, created_at, updated_at, external_id
			) SELECT gen_random_uuid(), blockchain_id, chain_asset_id, amount, 'address', destination_address, 'normal',
			         'broadcast', NULL, md5(random()::text) || md5(random()::text), now(), 1, 'kinds-in-flight', now(),
			         now(), gen_random_uuid()::text
			    FROM withdrawals, generate_series(1, ?) WHERE id = ?`, count, template)
	})
	testutil.WithTriggersDisabled(t, f.db, "withdrawal_reservations", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO withdrawal_reservations (id, withdrawal_id, ledger_account_id, blockchain_id, chain_asset_id,
			       purpose, amount, status, withdrawal_fencing_token, reservation_token, reserved_by)
			SELECT gen_random_uuid(), holder.id, account.id, holder.blockchain_id, account.chain_asset_id,
			       hold.purpose, ?::numeric, 'active', 1, gen_random_uuid(), 'kinds-in-flight'
			  FROM withdrawals AS holder
			 CROSS JOIN (VALUES ('principal'), ('network_fee')) AS hold (purpose)
			  JOIN ledger_accounts AS account
			    ON account.chain_asset_id = CASE hold.purpose WHEN 'principal' THEN holder.chain_asset_id ELSE ? END
			 WHERE holder.requested_by = 'kinds-in-flight'
			   AND NOT EXISTS (SELECT 1 FROM withdrawal_reservations AS held WHERE held.withdrawal_id = holder.id)`,
			amount, f.native)
	})
}

// Every hold's total is read once per statement, not once per payout the gate walks: a claim that passes over 220
// token payouts the ledger covers reads no more holds than one that passes over 20.
func TestTheLedgerGateReadsTheHoldsOncePerStatementWhateverTheQueue(t *testing.T) {
	t.Parallel()
	f := newKindsFixture(t)
	const holders, small, large = 50, 20, 220
	template := f.payout(t, f.token, "0.5")
	f.copies(t, template, holders, "0.01")
	f.copies(t, template, small-1, "")
	gate := ClaimOptions{CandidateFilter: ` AND NOT ` + LedgerCovers(sun(t, "0.25"))}
	reads := func(queued int64) int64 {
		var read int64
		if err := f.db.Transaction(func(tx *gorm.DB) error {
			store, err := NewStore(tx, Lane{Name: "kinds", Namespace: "tron", Protocol: "tron"})
			if err != nil {
				return err
			}
			if got := f.countIn(t, tx, `SELECT count(*) FROM withdrawals WHERE status = 'queued'
				AND (next_attempt_at IS NULL OR next_attempt_at <= clock_timestamp())`); got != queued {
				t.Fatalf("%d payouts due, want %d", got, queued)
			}
			before := holdReads(t, tx)
			if _, err := store.Claim(context.Background(), "reads-probe", []uuid.UUID{f.network}, time.Minute,
				gate, admitted); !errors.Is(err, ErrNoWork) {
				t.Fatalf("a claim past %d payouts the ledger covers = %v, want no work", queued, err)
			}
			read = holdReads(t, tx) - before
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		t.Logf("a gate over %d payouts read %d holds", queued, read)
		return read
	}
	behindSmall := reads(small)
	f.copies(t, template, large-small, "")
	if grown := reads(large) - behindSmall; grown >= (large-small)*holders {
		t.Fatalf("200 more payouts read %d more holds: the gate reads every hold for each payout it walks", grown)
	}
}

func (f *kindsFixture) countIn(t *testing.T, tx *gorm.DB, query string, args ...any) int64 {
	t.Helper()
	var count int64
	if err := tx.Raw(query, args...).Scan(&count).Error; err != nil {
		t.Fatalf("count: %v", err)
	}
	return count
}

// A payout's own holds never count against it, every other payout's do, and the bound is inclusive: 100 TRX posted, a
// signed 60 TRX payout holds 60 and its 1 TRX fee, a 70 token payout back in the queue holds 70 and a 2 TRX fee.
func TestAPayoutsOwnHoldsNeverCountAgainstItsLedger(t *testing.T) {
	t.Parallel()
	f := newKindsFixture(t)
	native := f.payout(t, f.native, "60")
	lease := f.claim(t, false)
	if _, err := f.prepareOn(t, f.store, lease, f.signedFor(t, lease, "1")); err != nil {
		t.Fatalf("hold the TRX payout's principal and fee: %v", err)
	}
	token := f.payout(t, f.token, "70")
	f.holding(t, token, "70", "2")
	for _, test := range []struct {
		name, amount, fee string
		asset             uuid.UUID
		withdrawal        uuid.UUID
		want              error
	}{
		{name: "the signed TRX payout, its own 61 aside", withdrawal: native, fee: "1"},
		{name: "the signed token payout, its own 70 and 2 aside", withdrawal: token, fee: "2"},
		{name: "TRX the others leave exactly", asset: f.native, amount: "36", fee: "1"},
		{name: "TRX one sun past it", asset: f.native, amount: "36.000001", fee: "1", want: ErrInsufficientBalance},
		{name: "tokens the others leave exactly", asset: f.token, amount: "30", fee: "37"},
		{name: "one token unit past them", asset: f.token, amount: "30.000001", fee: "37", want: ErrInsufficientBalance},
		{name: "a fee one sun past the TRX they leave", asset: f.token, amount: "30", fee: "37.000001",
			want: ErrInsufficientBalance},
	} {
		withdrawal := test.withdrawal
		if withdrawal == uuid.Nil {
			withdrawal = f.payout(t, test.asset, test.amount)
		}
		if err := CheckLedger(f.db, withdrawal, sun(t, test.fee)); !errors.Is(err, test.want) {
			t.Errorf("%s: %v, want %v", test.name, err, test.want)
		}
	}

	// Its own never excuse another's: two 50 TRX payouts back in the queue, each holding 50 and a 1 TRX fee, leave
	// each other 49 of the 100 posted.
	g := newKindsFixture(t)
	first, second := g.payout(t, g.native, "50"), g.payout(t, g.native, "50")
	g.holding(t, first, "50", "1")
	g.holding(t, second, "50", "1")
	if err := CheckLedger(g.db, first, sun(t, "1")); !errors.Is(err, ErrInsufficientBalance) {
		t.Errorf("a payout the other's holds leave 49 of its 51: %v, want %v", err, ErrInsufficientBalance)
	}
}

// The payout holds principal of its asset and fee in TRX, as a send not yet proven absent leaves it back in the queue.
// Written with the hold guard off.
func (f *kindsFixture) holding(t *testing.T, withdrawal uuid.UUID, principal, fee string) {
	t.Helper()
	testutil.WithTriggersDisabled(t, f.db, "withdrawal_reservations", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO withdrawal_reservations (id, withdrawal_id, ledger_account_id, blockchain_id, chain_asset_id,
			       purpose, amount, status, withdrawal_fencing_token, reservation_token, reserved_by)
			SELECT gen_random_uuid(), payout.id, account.id, payout.blockchain_id, account.chain_asset_id,
			       hold.purpose, hold.amount, 'active', 1, gen_random_uuid(), 'kinds-holding'
			  FROM withdrawals AS payout
			 CROSS JOIN (VALUES ('principal', ?::numeric), ('network_fee', ?::numeric)) AS hold (purpose, amount)
			  JOIN ledger_accounts AS account
			    ON account.chain_asset_id = CASE hold.purpose WHEN 'principal' THEN payout.chain_asset_id ELSE ? END
			 WHERE payout.id = ?`, principal, fee, f.native, withdrawal)
	})
}

// It answers how many holds went back: every active one of this withdrawal, or under a fence those its claim took.
func TestReleasingHoldsCountsThemAndKeepsToTheFence(t *testing.T) {
	t.Parallel()
	f := newKindsFixture(t)
	first, second := f.payout(t, f.token, "0.5"), f.payout(t, f.token, "0.5")
	f.copies(t, first, 1, "0.01")
	held := f.text(t, `SELECT id::text FROM withdrawals WHERE requested_by = 'kinds-in-flight'`)
	testutil.WithTriggersDisabled(t, f.db, "withdrawal_reservations", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO withdrawal_reservations (id, withdrawal_id, ledger_account_id, blockchain_id, chain_asset_id,
			       purpose, amount, status, withdrawal_fencing_token, reservation_token, reserved_by)
			SELECT gen_random_uuid(), other.id, hold.ledger_account_id, hold.blockchain_id, hold.chain_asset_id,
			       hold.purpose, hold.amount, 'active', CASE hold.purpose WHEN 'principal' THEN 1 ELSE 2 END,
			       gen_random_uuid(), 'kinds-in-flight'
			  FROM withdrawal_reservations AS hold
			 CROSS JOIN (VALUES (?::uuid), (?::uuid)) AS other (id) WHERE hold.withdrawal_id = ?::uuid`,
			first, second, held)
	})
	state := func(id string) string {
		return f.text(t, `SELECT string_agg(purpose || ':' || status || ':' || COALESCE(release_reason_code || ':' ||
			released_by, '-'), ' ' ORDER BY purpose) FROM withdrawal_reservations WHERE withdrawal_id = ?::uuid`, id)
	}
	for _, step := range []struct {
		name  string
		fence []int64
		count int64
		want  string
	}{
		{"another claim's fence", []int64{3}, 0, "network_fee:active:- principal:active:-"},
		{"the claim that took the principal", []int64{1}, 1,
			"network_fee:active:- principal:released:nothing_sent:kinds-owner"},
		{"no fence", nil, 1, "network_fee:released:nothing_sent:kinds-owner principal:released:nothing_sent:kinds-owner"},
		{"nothing left", nil, 0,
			"network_fee:released:nothing_sent:kinds-owner principal:released:nothing_sent:kinds-owner"},
	} {
		if released, err := ReleaseHolds(f.db, first, "kinds-owner", "nothing_sent", step.fence...); err != nil ||
			released != step.count {
			t.Fatalf("%s: released %d, %v; want %d", step.name, released, err, step.count)
		}
		if got := state(first.String()); got != step.want {
			t.Fatalf("%s: the holds read %s, want %s", step.name, got, step.want)
		}
	}
	if got, want := state(second.String()), "network_fee:active:- principal:active:-"; got != want {
		t.Fatalf("another withdrawal's holds read %s, want %s", got, want)
	}
}
