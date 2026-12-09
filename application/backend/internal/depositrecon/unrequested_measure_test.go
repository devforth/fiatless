package depositrecon

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"gorm.io/gorm"
)

// Measures the unrequested-arrival pass on 10,000 swept deposit addresses: FIATLESS_UNREQUESTED_MEASURE=1.
func TestMeasureTheUnrequestedPassOnTenThousandAddresses(t *testing.T) {
	if os.Getenv("FIATLESS_UNREQUESTED_MEASURE") == "" {
		t.Skip("set FIATLESS_UNREQUESTED_MEASURE=1 to measure")
	}
	f := seed(t)
	f.scanThrough(t, 199)
	f.addQuietWallets(t, 9999)
	if err := f.db.Transaction(func(tx *gorm.DB) error {
		statements := []string{`
			CREATE TEMP TABLE measure_plan ON COMMIT DROP AS
			SELECT deposit.id AS deposit_id, deposit.wallet_id, lower(deposit.address) AS address, kinds.kind,
			       gen_random_uuid() AS tx_id, gen_random_uuid() AS event_id,
			       (row_number() OVER (ORDER BY deposit.id, kinds.kind)) % 200 AS position
			  FROM deposit_wallets AS deposit
			 CROSS JOIN (VALUES ('deposit-1'), ('deposit-2'), ('deposit-3'), ('top-up'), ('sweep')) AS kinds(kind)
			 WHERE deposit.blockchain_id = @network`, `
			INSERT INTO measure_plan
			SELECT deposit_id, wallet_id, address, 'unrequested', gen_random_uuid(), gen_random_uuid(), 150
			  FROM (SELECT DISTINCT deposit_id, wallet_id, address FROM measure_plan ORDER BY deposit_id LIMIT 100) AS paid`, `
			INSERT INTO chain_transactions (
				id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash,
				state, succeeded, effective_policy_id, effective_policy_version,
				required_confirmation_count, current_confirmation_count, remaining_confirmation_count,
				progress_percent, required_position, confirmed_at, confirmation_calculated_at, scanner_stale, scanner_lag,
				sender_address, created_at, updated_at
			) SELECT plan.tx_id, @network, '0x' || replace(plan.tx_id::text, '-', '') || replace(plan.event_id::text, '-', ''),
			         block.id, block.position, block.block_hash, 'confirmed', true, @policy, @version, 1, 1, 0,
			         100, block.position, now(), now(), false, 0,
			         CASE plan.kind WHEN 'top-up' THEN lower(@treasury) WHEN 'sweep' THEN plan.address
			              ELSE '0x5e' || substr(md5(plan.deposit_id::text), 1, 38) END,
			         now(), now()
			    FROM measure_plan AS plan
			    JOIN chain_blocks AS block
			      ON block.blockchain_id = @network AND block.position = plan.position AND block.status = 'canonical'`, `
			INSERT INTO chain_events (
				id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id,
				event_key, tx_id, event_kind, source, status, finality, allowlist_revision, event_time
			) SELECT plan.event_id, @network, payment.inclusion_block_id, payment.inclusion_position,
			         payment.inclusion_block_hash, payment.id, 'measure:' || plan.event_id, payment.tx_hash,
			         'recon_fixture_transfer', 'node', 'canonical', 'confirmed', 1, now()
			    FROM measure_plan AS plan JOIN chain_transactions AS payment ON payment.id = plan.tx_id`, `
			INSERT INTO chain_effects (
				id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, wallet_id, address, amount,
				raw_amount, kind
			) SELECT gen_random_uuid(), @network, plan.event_id, 'measure:' || leg.position, leg.position, leg.asset,
			         leg.wallet, leg.address, leg.amount, leg.amount::text, leg.effect_kind
			    FROM measure_plan AS plan
			    JOIN LATERAL (VALUES
			         ('deposit', 0, CAST(@token AS uuid), plan.wallet_id, plan.address, 2::numeric, 'balance_delta'),
			         ('deposit', 1, CAST(@token AS uuid), NULL::uuid, '0x5e' || substr(md5(plan.deposit_id::text), 1, 38), -2, 'balance_delta'),
			         ('top-up', 0, CAST(@native AS uuid), NULL, plan.address, 0.01, 'balance_delta'),
			         ('top-up', 1, CAST(@native AS uuid), NULL, lower(@treasury), -0.01, 'balance_delta'),
			         ('sweep', 0, CAST(@token AS uuid), plan.wallet_id, plan.address, -6, 'balance_delta'),
			         ('sweep', 1, CAST(@token AS uuid), NULL, lower(@treasury), 6, 'balance_delta'),
			         ('sweep', 2, CAST(@native AS uuid), NULL, plan.address, -0.001, 'fee'),
			         ('unrequested', 0, CAST(@native AS uuid), NULL, plan.address, 0.5, 'balance_delta'),
			         ('unrequested', 1, CAST(@native AS uuid), NULL, '0x5e' || substr(md5(plan.deposit_id::text), 1, 38), -0.5, 'balance_delta')
			    ) AS leg(kind, position, asset, wallet, address, amount, effect_kind)
			      ON leg.kind = rtrim(plan.kind, '-0123456789')`,
		}
		arguments := map[string]any{"network": f.network, "policy": f.policyID, "version": f.policyVersion,
			"treasury": treasuryAddress, "token": f.token, "native": f.native}
		for _, statement := range statements {
			var bound []any
			if strings.Contains(statement, "@") {
				bound = append(bound, arguments)
			}
			if err := tx.Exec(statement, bound...).Error; err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("build the history: %v", err)
	}
	testutil.MustExec(t, f.db, `ANALYZE`)
	var shape struct {
		Deposits, Effects, Arrivals int64
	}
	if err := f.db.Raw(`
		SELECT (SELECT count(*) FROM deposit_wallets WHERE blockchain_id = ?) AS deposits,
		       (SELECT count(*) FROM chain_effects WHERE blockchain_id = ?) AS effects,
		       (SELECT count(*) FROM unrequested_arrivals WHERE blockchain_id = ?) AS arrivals`,
		f.network, f.network, f.network).Scan(&shape).Error; err != nil {
		t.Fatal(err)
	}
	if shape.Deposits < 10_000 || shape.Arrivals != 100 {
		t.Fatalf("premise: %+v, want 10,000 addresses and 100 unrequested arrivals", shape)
	}

	pass := func() time.Duration {
		t.Helper()
		var took time.Duration
		testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
			started := time.Now()
			if err := RaiseArrivals(context.Background(), runtime, f.network); err != nil {
				t.Fatalf("the pass: %v", err)
			}
			took = time.Since(started)
		})
		return took
	}
	first := pass()
	var open int64
	if err := f.db.Raw(`SELECT count(*) FROM unrequested_arrival_incidents WHERE status = 'open'`).Row().Scan(&open); err != nil {
		t.Fatal(err)
	}
	if open != 100 {
		t.Fatalf("the first pass opened %d incidents, want one per unrequested arrival", open)
	}
	var steady []time.Duration
	for range 30 {
		steady = append(steady, pass())
	}
	slices.Sort(steady)
	var plan []string
	if err := f.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`SET LOCAL jit = off`).Error; err != nil {
			return err
		}
		var chunk []string
		if err := tx.Raw(`SELECT id::text FROM chain_transactions WHERE blockchain_id = ? ORDER BY tx_hash LIMIT ?`,
			f.network, raiseWalkChunk).Scan(&chunk).Error; err != nil {
			return err
		}
		return tx.Raw(`EXPLAIN (ANALYZE, BUFFERS) `+driftedSharesSQL, "{"+strings.Join(chunk, ",")+"}").
			Scan(&plan).Error
	}); err != nil {
		t.Fatal(err)
	}
	t.Logf("%d addresses, %d effects, %d unrequested arrivals: the first pass raised %d incidents in %s; a pass with "+
		"nothing to raise took %s at the median, %s at most\n%s", shape.Deposits, shape.Effects, shape.Arrivals, open,
		first, steady[len(steady)/2], steady[len(steady)-1], strings.Join(plan, "\n"))
}
