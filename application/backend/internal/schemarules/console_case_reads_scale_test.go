package schemarules

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// The Cases page's and the network page's reads at airdrop scale, beside the 2.2 million rows of
// TestTheConsoleAndTheMerchantAPIListTwentyAirdropsInsideTheirWaits: an unrequested token airdropped by each settled
// airdrop to the same 10,000 addresses and left undecided, as many more decided, and an alarm at one address where a
// spend names no wallet. Each read answers inside the console's 60 s as its role, on each statistics state, and never
// reads the asset's whole history.
func TestTheCaseReadsAnswerAtAirdropScaleInsideTheirWaits(t *testing.T) {
	testutil.Budget(t)
	// 2.2 million rows: a server of its own on disk, never a server's memory.
	testutil.StartOwnDiskPostgres(t)
	const customers, airdrops, history = 10000, 20, 1000000
	f, _, _, deposit := seedAirdrops(t, customers, airdrops, airdrops, history)
	token := f.tokenCoin(t, "USDC")

	audit := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata, occurred_at)
		VALUES (?, 'admin_user', 'ops@example.com', 'unrequested_arrival.payment_dismissed', 'chain_transaction', 'scale',
		        '{}', clock_timestamp())`, audit)
	// The settled airdrops' shares undecided at every address, the pending ones' dismissed there.
	for _, round := range []struct {
		state, status string
	}{{"confirmed", "open"}, {"detected", "dismissed"}} {
		mustExec(t, f.db, `
			WITH raised AS (
			    INSERT INTO unrequested_arrival_incidents (
			        id, blockchain_id, deposit_wallet_id, chain_asset_id, amount, status, detected_at, closed_at,
			        decided_by, decision_reason, audit_event_id)
			    SELECT gen_random_uuid(), deposit.blockchain_id, deposit.id, ?, ?, ?, clock_timestamp() - interval '1 day',
			           CASE WHEN ? <> 'open' THEN clock_timestamp() END, CASE WHEN ? <> 'open' THEN 'ops@example.com' END,
			           CASE WHEN ? <> 'open' THEN 'An airdrop nobody asked for' END,
			           CASE WHEN ? <> 'open' THEN ?::uuid END
			      FROM deposit_wallets AS deposit WHERE deposit.external_id LIKE 'many-%'
			    RETURNING id)
			INSERT INTO unrequested_arrival_payments (incident_id, chain_transaction_id, amount)
			SELECT raised.id, airdrop.chain_transaction_id, 1
			  FROM raised
			 CROSS JOIN (SELECT role.chain_transaction_id FROM ledger_chain_transaction_roles AS role
			               JOIN chain_transactions AS payment ON payment.id = role.chain_transaction_id
			              WHERE role.role = 'deposit' AND payment.state = ?) AS airdrop`,
			token, airdrops, round.status, round.status, round.status, round.status, round.status, audit, round.state)
	}
	// One address's airdrops placed in blocks, and a spend there no wallet names, below the alarm's block.
	var address string
	if err := f.db.Raw(`SELECT address FROM deposit_wallets WHERE id = ?`, deposit).Row().Scan(&address); err != nil {
		t.Fatal(err)
	}
	spend := f.effect(t, "confirmed", "canonical", "confirmed", "balance_delta", address, "-1")
	testutil.WithTriggersDisabled(t, f.db, "chain_effects", func(tx *gorm.DB) {
		mustExec(t, tx, `UPDATE chain_effects SET wallet_id = NULL WHERE event_id = ?`, spend.eventID)
	})
	mustExec(t, f.db, `
		UPDATE chain_events AS event SET block_position = 100
		  FROM chain_effects AS effect
		 WHERE effect.event_id = event.id AND effect.chain_asset_id = ? AND effect.address = ?`, f.assetID, address)
	var alarm uuid.UUID
	if err := f.db.Raw(`
		INSERT INTO deposit_gap_incidents (blockchain_id, deposit_wallet_id, chain_asset_id, kind, position, chain_balance,
		                                   ledger_balance, delta)
		VALUES (?, ?, ?, 'ledger_above_chain', 100, 0, 40, -40) RETURNING id`, f.blockchainID, deposit, f.assetID).
		Row().Scan(&alarm); err != nil {
		t.Fatal(err)
	}

	console, err := gorm.Open(postgres.Open(testutil.PostgresRoleDSN(t, f.db, testutil.PostgresAdminRole)), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if plain, err := console.DB(); err == nil {
			_ = plain.Close()
		}
	}()
	var atAddress int64
	if err := f.db.Raw(`SELECT count(*) FROM chain_effects WHERE address = ?`, address).Row().Scan(&atAddress); err != nil {
		t.Fatal(err)
	}
	arrivals := consoleSQL(t, "api/paymentArrivals.ts", "ARRIVALS_SQL")
	// effects: the most effects and index entries a read may read (-1: any). The outflow reads the alarm's address; once,
	// on stale statistics, an ordered scan of the network's transactions read every effect of the network, 4.1 million.
	reads := []struct {
		name    string
		sql     string
		args    []any
		effects int64
		check   func(rows []map[string]any) bool
	}{
		{"open arrivals", arrivals, []any{"open", nil, true}, 0, func(rows []map[string]any) bool {
			return len(rows) == airdrops && fmt.Sprint(rows[0]["addresses"]) == strconv.Itoa(customers) && rows[0]["asked_for"] != nil
		}},
		{"closed arrivals", arrivals, []any{"closed", nil, true}, 0,
			func(rows []map[string]any) bool { return len(rows) == airdrops }},
		{"every arrival of the network", arrivals, []any{"all", f.blockchainID, false}, 0,
			func(rows []map[string]any) bool { return len(rows) == 2*airdrops }},
		{"the alarm's outflow", consoleSQL(t, "api/depositGaps.ts", "OUTFLOW_SQL"), []any{alarm}, 4 * atAddress,
			func(rows []map[string]any) bool { return len(rows) == 1 && rows[0]["tx_hash"] != nil }},
		// The airdrops' blocks are months old: a window holding all of them.
		{"money in and out", consoleSQL(t, "api/networks.ts", "FLOW_SQL"), []any{f.blockchainID, "2026-03-01", "2026-04-30"},
			-1, func(rows []map[string]any) bool {
				return len(rows) == 1 && fmt.Sprint(rows[0]["payments"]) == strconv.Itoa(customers*airdrops)
			}},
	}
	for _, state := range []struct{ label, sql, analyze string }{
		{"statistics from before the airdrops", "", ""},
		{"no statistics but the movements'", clearStatistics, "wallet_movements"},
		{"no statistics", clearStatistics, ""}, {"fresh statistics", "VACUUM ANALYZE", ""},
	} {
		if state.sql != "" {
			mustExec(t, f.db, state.sql)
		}
		if state.analyze != "" {
			mustExec(t, f.db, `ANALYZE `+state.analyze)
		}
		for _, read := range reads {
			var bound []any
			sql := regexp.MustCompile(`\$(\d+)`).ReplaceAllStringFunc(read.sql, func(placeholder string) string {
				n, _ := strconv.Atoi(placeholder[1:])
				bound = append(bound, read.args[n-1])
				return "?"
			})
			var rows []map[string]any
			var effects int64
			started := time.Now()
			err := console.Transaction(func(tx *gorm.DB) error {
				if err := tx.Exec(`SET LOCAL statement_timeout = '60s'`).Error; err != nil {
					return err
				}
				// As the console's sessions run (admin-app src/runtimeAdmission.ts withoutJit).
				if err := tx.Exec(`SET LOCAL jit = off`).Error; err != nil {
					return err
				}
				var plan string
				if err := tx.Raw("EXPLAIN (FORMAT JSON) "+sql, bound...).Row().Scan(&plan); err != nil {
					return err
				}
				if wide := wholeAssetReads(t, plan); wide != "" {
					t.Errorf("%s: %s reads the asset's effects %s, its whole history:\n%s", state.label, read.name, wide, plan)
				}
				before := testutil.RowsRead(t, tx, "chain_effects")
				if err := tx.Raw(sql, bound...).Scan(&rows).Error; err != nil {
					return err
				}
				effects = testutil.RowsRead(t, tx, "chain_effects") - before
				if read.effects >= 0 && effects > read.effects {
					var lines []string
					if err := tx.Raw("EXPLAIN (ANALYZE, BUFFERS) "+sql, bound...).Scan(&lines).Error; err == nil {
						t.Logf("%s: %s as it ran:\n%s", state.label, read.name, strings.Join(lines, "\n"))
					}
				}
				return nil
			})
			t.Logf("%s: %s took %s, %d rows, reading %d effects", state.label, read.name,
				time.Since(started).Round(time.Millisecond), len(rows), effects)
			switch {
			case err != nil:
				t.Errorf("%s: %s: %v", state.label, read.name, err)
			case !read.check(rows):
				t.Errorf("%s: %s answered %d rows, not what was seeded: %v", state.label, read.name, len(rows),
					rows[:min(len(rows), 2)])
			case read.effects >= 0 && effects > read.effects:
				t.Errorf("%s: %s read %d effects and index entries, past the %d its key names", state.label, read.name, effects,
					read.effects)
			}
		}
		if t.Failed() {
			t.FailNow()
		}
	}
}
