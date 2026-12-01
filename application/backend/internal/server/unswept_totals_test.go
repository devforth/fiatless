package server

import (
	"fmt"
	"math/rand/v2"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/testutil"
)

// The runbook's SQL block that starts at marker.
func unsweptRunbookSQL(t *testing.T, marker string) string {
	t.Helper()
	runbook, err := os.ReadFile("../../../../docs/runbooks/lane-backlog-alerts.md")
	if err != nil {
		t.Fatal(err)
	}
	start := strings.Index(string(runbook), marker)
	block, _, found := strings.Cut(string(runbook)[max(start, 0):], "```")
	if start < 0 || !found {
		t.Fatalf("the runbook has no SQL block starting %q", marker)
	}
	return block
}

// The runbook's look at a deposit not swept names its wallet's newest sweep and the planner's verdict, its asset's only.
func TestTheRunbookNamesTheNewestSweepAndVerdictBehindADepositNotSwept(t *testing.T) {
	db, n := evmMoneyNetwork(t)
	n.sweepPolicy(t)
	token := n.admitToken(t)
	wallet := n.depositWallet(t)
	n.deposit(t, wallet, 4*time.Hour)
	stale := n.sweep(t, wallet, "failed", 3*time.Hour, 2*time.Hour, "", "")
	newer := n.sweep(t, wallet, "queued", time.Hour, 0, "", "token_refused")
	testutil.WithTriggersDisabled(t, db, "withdrawals", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `UPDATE withdrawals SET failure_code = 'sweep_stale' WHERE id = ?`, stale)
		testutil.MustExec(t, tx, `UPDATE withdrawals SET chain_asset_id = ? WHERE id = ?`, token, newer)
	})
	testutil.MustExec(t, db, `INSERT INTO sweep_verdicts (deposit_wallet_id, chain_asset_id, verdict) VALUES (?, ?, ?)`,
		wallet.depositID, n.assetID, "fee_above_cap")
	query := strings.ReplaceAll(unsweptRunbookSQL(t,
		"-- The newest sweep and planner verdict behind each deposit not swept"), "'<network id>'", "?")
	var rows []struct {
		Address       string  `gorm:"column:address"`
		NewestSweep   *string `gorm:"column:newest_sweep"`
		NewestVerdict *string `gorm:"column:newest_verdict"`
	}
	if err := db.Raw(query, n.blockchainID).Scan(&rows).Error; err != nil {
		t.Fatalf("the runbook's query: %v", err)
	}
	if len(rows) != 1 || rows[0].Address != wallet.address || rows[0].NewestSweep == nil ||
		*rows[0].NewestSweep != "failed sweep_stale" || rows[0].NewestVerdict == nil ||
		!strings.HasPrefix(*rows[0].NewestVerdict, "fee_above_cap at ") {
		t.Fatalf("the runbook's query answered %+v, want the deposit with its asset's failed sweep and verdict", rows)
	}
}

// The runbook's check of the kept list against the history, both ways.
func unsweptDisagreements(t *testing.T, db *gorm.DB) []map[string]any {
	t.Helper()
	var rows []map[string]any
	if err := db.Raw(unsweptRunbookSQL(t, "-- Deposit credits the kept list and the history disagree on")).
		Scan(&rows).Error; err != nil {
		t.Fatalf("the runbook's check: %v", err)
	}
	return rows
}

// Every writer the gauge follows, in random order: credits in every state, confirmations and reorgs, sweeps and verdicts
// of every kind before and after a credit confirmed, a sweep the chain failed and confirmed again, policies set and
// removed, and credits deleted. After each, the credits the gauge reads are the ones the week's history owes, and its age is theirs.
func TestTheUnsweptGaugeReadsWhatTheHistoryOwesAfterEveryWriter(t *testing.T) {
	db, n := evmMoneyNetwork(t)
	rng := rand.New(rand.NewPCG(28, 142))
	token := n.admitToken(t)
	wallets := []moneyWallet{n.depositWallet(t), n.depositWallet(t), n.depositWallet(t)}
	var pending, confirmed, settled []uuid.UUID
	ago := func() time.Duration { return time.Duration(1+rng.IntN(9*24)) * time.Hour }
	n.sweepPolicy(t)
	policies := map[uuid.UUID]bool{n.assetID: true}

	writers := []struct {
		name  string
		write func()
	}{
		{"a confirmed deposit", func() {
			n.deposit(t, wallets[rng.IntN(len(wallets))], ago())
		}},
		{"a credit still confirming", func() {
			hash := n.hash()
			id := n.transaction(t, hash, "confirming", true, ago())
			n.effect(t, id, wallets[rng.IntN(len(wallets))], "balance_delta", "7", "observed", "provisional", ago())
			pending = append(pending, id)
		}},
		{"a token credit", func() {
			id := n.transaction(t, n.hash(), "confirmed", true, ago())
			key := fmt.Sprintf("money:%d", n.next())
			event := uuid.New()
			mustSeed(t, db, `
				INSERT INTO chain_events (id, blockchain_id, chain_transaction_id, event_key, tx_id, event_kind, source,
				    status, finality, allowlist_revision, event_time)
				VALUES (?, ?, ?, ?, ?, 'transfer', 'indexer', 'canonical', 'confirmed', ?, now())`,
				event, n.blockchainID, id, key, key, n.revision)
			wallet := wallets[rng.IntN(len(wallets))]
			mustSeed(t, db, `
				INSERT INTO chain_effects (id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, wallet_id,
				    address, amount, raw_amount, kind, created_at)
				VALUES (?, ?, ?, ?, 0, ?, ?, ?, 5, '5', 'balance_delta', now() - make_interval(secs => ?))`,
				uuid.New(), n.blockchainID, event, key+":0", token, wallet.walletID, wallet.address, ago().Seconds())
			confirmed = append(confirmed, id)
		}},
		{"a confirmation", func() {
			if len(pending) == 0 {
				return
			}
			id := pending[0]
			pending = pending[1:]
			mustSeed(t, db, `UPDATE chain_events SET status = 'canonical', finality = 'confirmed' WHERE chain_transaction_id = ?`,
				id)
			mustSeed(t, db, `
				UPDATE chain_transactions
				   SET state = 'confirmed', current_confirmation_count = ?, remaining_confirmation_count = 0,
				       progress_percent = 100, confirmed_at = now() - make_interval(secs => ?), updated_at = now()
				 WHERE id = ?`, moneyConfirmations, rng.IntN(3600), id)
			confirmed = append(confirmed, id)
		}},
		{"a reorg", func() {
			if len(confirmed) == 0 {
				return
			}
			index := rng.IntN(len(confirmed))
			id := confirmed[index]
			confirmed = append(confirmed[:index], confirmed[index+1:]...)
			mustSeed(t, db, `
				UPDATE chain_transactions
				   SET state = 'reverted', inclusion_position = NULL, required_position = NULL,
				       current_confirmation_count = 0, remaining_confirmation_count = ?, progress_percent = 0,
				       reverted_at = greatest(now(), confirmed_at), updated_at = greatest(now(), confirmed_at)
				 WHERE id = ?`, moneyConfirmations, id)
			mustSeed(t, db, `UPDATE chain_events SET status = 'orphaned', finality = 'provisional' WHERE chain_transaction_id = ?`,
				id)
		}},
		{"a verdict", func() {
			wallet, when := wallets[rng.IntN(len(wallets))], time.Duration(rng.IntN(9*24))*time.Hour
			asset := n.assetID
			if rng.IntN(4) == 0 {
				asset = token
			}
			switch rng.IntN(5) {
			case 0:
				settled = append(settled, n.endedSweep(t, wallet, asset, "confirmed", when))
			case 1:
				n.verdict(t, wallet, asset, "zero_balance", when)
			case 2:
				n.verdict(t, wallet, asset, "below_threshold", when)
			case 3:
				n.verdict(t, wallet, asset, "token_refused", when)
			default:
				n.sweep(t, wallet, "queued", when, 0, "", "")
			}
		}},
		// A confirmed sweep whose outcome the chain flipped, and back: each a status change the list follows.
		{"a sweep the chain failed", func() {
			if len(settled) == 0 {
				return
			}
			testutil.WithTriggersDisabled(t, db, "withdrawals", func(tx *gorm.DB) {
				testutil.MustExec(t, tx, `
					UPDATE withdrawals
					   SET status = 'failed', failure_code = 'protocol_execution_failed', failure_message = 'money test',
					       failure_retryable = false
					 WHERE id = ? AND status = 'confirmed'`, settled[rng.IntN(len(settled))])
			})
		}},
		{"a failed sweep confirmed again", func() {
			testutil.WithTriggersDisabled(t, db, "withdrawals", func(tx *gorm.DB) {
				testutil.MustExec(t, tx, `
					UPDATE withdrawals
					   SET status = 'confirmed', failure_code = NULL, failure_message = NULL, failure_retryable = NULL
					 WHERE id = (SELECT id FROM withdrawals
					              WHERE blockchain_id = ? AND kind = 'sweep' AND failure_code = 'protocol_execution_failed'
					              ORDER BY random() LIMIT 1)`, n.blockchainID)
			})
		}},
		// The token, still pending validation, can hold no policy: its credits are never owed.
		{"a policy set or removed", func() {
			asset := n.assetID
			if policies[asset] {
				mustSeed(t, db, `DELETE FROM chain_sweep_policies WHERE chain_asset_id = ?`, asset)
			} else {
				mustSeed(t, db, `
					INSERT INTO chain_sweep_policies (
						chain_asset_id, blockchain_id, minimum_sweep_amount, retain_amount, created_by, change_reason
					) VALUES (?, ?, 10, 1, 'money-test', 'money not moving test')`, asset, n.blockchainID)
			}
			policies[asset] = !policies[asset]
		}},
		{"a credit deleted", func() {
			mustSeed(t, db, `
				DELETE FROM chain_effects
				 WHERE id = (SELECT id FROM chain_effects WHERE blockchain_id = ? AND wallet_id IS NOT NULL
				              ORDER BY random() LIMIT 1)`, n.blockchainID)
		}},
	}
	owing := 0
	for step := range 80 {
		writer := writers[rng.IntN(len(writers))]
		writer.write()
		if rows := unsweptDisagreements(t, db); len(rows) != 0 {
			t.Fatalf("step %d, %s: the kept list and the history disagree on %v", step, writer.name, rows)
		}
		var owed int64
		if err := db.Raw(`SELECT count(*) FROM unswept_deposit_credits WHERE credited_at > now() - interval '7 days'`).
			Row().Scan(&owed); err != nil {
			t.Fatal(err)
		}
		if owed > 0 {
			owing++
		}
	}
	if owing < 20 {
		t.Fatalf("the list owed credits after only %d of 80 writers; the check would pass on an empty list", owing)
	}

	// Parted from the history both ways, as a write past its triggers leaves it, the runbook's repair sets it again.
	testutil.WithTriggersDisabled(t, db, "unswept_deposit_credits", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			DELETE FROM unswept_deposit_credits
			 WHERE chain_effect_id = (SELECT chain_effect_id FROM unswept_deposit_credits
			                           WHERE credited_at > now() - interval '7 days' ORDER BY 1 LIMIT 1)`)
		testutil.MustExec(t, tx, `
			INSERT INTO unswept_deposit_credits (
				chain_effect_id, chain_asset_id, deposit_wallet_id, confirmed_at, credited_at)
			SELECT gen_random_uuid(), chain_asset_id, deposit_wallet_id, now(), now()
			  FROM unswept_deposit_credits ORDER BY chain_effect_id LIMIT 1`)
	})
	if rows := unsweptDisagreements(t, db); len(rows) != 2 {
		t.Fatalf("a missed and an extra credit: the runbook's check lists %v", rows)
	}
	testutil.MustExec(t, db, unsweptRunbookSQL(t, "BEGIN;\nLOCK TABLE public.chain_transactions, public.chain_events"))
	if rows := unsweptDisagreements(t, db); len(rows) != 0 {
		t.Fatalf("after the runbook's repair its check lists %v", rows)
	}
}
