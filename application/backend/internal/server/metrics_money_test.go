package server

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

func unsweptSeries(n *moneyNetwork) string { return unsweptSeriesWith(n, "on") }

func unsweptSeriesWith(n *moneyNetwork, autoSweep string) string {
	return fmt.Sprintf(`fiatless_deposit_unswept_seconds{asset_id="%s",auto_sweep="%s",network="%s",network_id="%s"}`,
		n.assetID, autoSweep, n.code(), n.blockchainID)
}

// The gauge ages the oldest deposit owed a sweep, nothing at 0, and the runbook of its alert lists that one first.
func requireUnswept(t *testing.T, db *gorm.DB, n *moneyNetwork, age float64) {
	t.Helper()
	if age == 0 {
		requireNoGauge(t, renderAsRuntime(t, db, nil), unsweptSeries(n))
	} else {
		requireGauge(t, renderAsRuntime(t, db, nil), unsweptSeries(n), age, ageSlack)
	}
	listed := strings.TrimSuffix(strings.TrimSpace(strings.ReplaceAll(runbookSQL(t, "alerts/sweeps.md",
		"-- The newest sweep and planner verdict behind each deposit not swept"), "'<network id>'", "?")), ";")
	var oldest float64
	if err := db.Raw(`SELECT COALESCE(extract(epoch FROM clock_timestamp() - min(GREATEST(listed.confirmed_at, `+
		sqlfrag.LastRelease("listed.deposit_wallet_id")+`))), 0) FROM (`+listed+`) AS listed`, n.blockchainID).
		Row().Scan(&oldest); err != nil || math.Abs(oldest-age) > ageSlack {
		t.Fatalf("the runbook's oldest deposit is %.0f s old (%v), the gauge says %.0f", oldest, err, age)
	}
}

// A control deposit an hour old that nothing handles, so each case's value says whether its own deposit counted.
func TestTheUnsweptGaugeAgesADepositNoSweepHasHandled(t *testing.T) {
	policed := func(t *testing.T) (*gorm.DB, *moneyNetwork) {
		db, n := evmMoneyNetwork(t)
		n.sweepPolicy(t)
		n.deposit(t, n.depositWallet(t), time.Hour)
		return db, n
	}

	t.Run("a confirmed deposit no sweep has looked at is aged from its confirmation", func(t *testing.T) {
		db, n := policed(t)
		n.deposit(t, n.depositWallet(t), 3*time.Hour)
		requireUnswept(t, db, n, (3 * time.Hour).Seconds())
	})

	// Still aged, labelled off, so DepositsNotSwept leaves out a network a person stopped sweeping.
	t.Run("a network whose Auto sweep is off is labelled off", func(t *testing.T) {
		db, n := policed(t)
		testutil.MustExec(t, db, `
			INSERT INTO chain_sweep_switches (blockchain_id, enabled, changed_by, change_reason)
			VALUES (?, false, 'ops@example.com', 'paused')`, n.blockchainID)
		rendered := renderAsRuntime(t, db, nil)
		requireGauge(t, rendered, unsweptSeriesWith(n, "off"), time.Hour.Seconds(), ageSlack)
		requireNoGauge(t, rendered, unsweptSeries(n))
	})

	// A policy row switched off owes no sweep.
	t.Run("a policy row switched off owes nothing", func(t *testing.T) {
		db, n := policed(t)
		testutil.MustExec(t, db, `UPDATE chain_sweep_policies SET enabled = false WHERE chain_asset_id = ?`, n.assetID)
		requireUnswept(t, db, n, 0)
		testutil.MustExec(t, db, `UPDATE chain_sweep_policies SET enabled = true WHERE chain_asset_id = ?`, n.assetID)
		requireUnswept(t, db, n, time.Hour.Seconds())
	})

	for name, handle := range map[string]func(*testing.T, *moneyNetwork, moneyWallet){
		"a sweep created after the deposit confirmed that confirmed": func(t *testing.T, n *moneyNetwork, w moneyWallet) {
			n.endedSweep(t, w, n.assetID, "confirmed", 2*time.Hour)
		},
		"a below_threshold verdict after the deposit confirmed": func(t *testing.T, n *moneyNetwork, w moneyWallet) {
			n.verdict(t, w, n.assetID, "below_threshold", 2*time.Hour)
		},
		"a zero_balance verdict after the deposit confirmed": func(t *testing.T, n *moneyNetwork, w moneyWallet) {
			n.verdict(t, w, n.assetID, "zero_balance", 2*time.Hour)
		},
	} {
		t.Run(name+" handles it", func(t *testing.T) {
			db, n := policed(t)
			wallet := n.depositWallet(t)
			n.deposit(t, wallet, 3*time.Hour)
			handle(t, n, wallet)
			requireUnswept(t, db, n, time.Hour.Seconds())
		})
	}

	for name, leave := range map[string]func(*testing.T, *moneyNetwork, moneyWallet){
		"a sweep the chain failed": func(t *testing.T, n *moneyNetwork, w moneyWallet) {
			n.endedSweep(t, w, n.assetID, "failed", 2*time.Hour)
		},
		"a sweep that confirmed before the deposit did": func(t *testing.T, n *moneyNetwork, w moneyWallet) {
			n.endedSweep(t, w, n.assetID, "confirmed", 4*time.Hour)
		},
		"a verdict from before the deposit confirmed": func(t *testing.T, n *moneyNetwork, w moneyWallet) {
			n.verdict(t, w, n.assetID, "below_threshold", 4*time.Hour)
		},
		"a sweep left queued": func(t *testing.T, n *moneyNetwork, w moneyWallet) {
			n.sweep(t, w, "queued", 2*time.Hour, 0, "", "")
		},
		"a sweep left broadcast": func(t *testing.T, n *moneyNetwork, w moneyWallet) {
			n.sweep(t, w, "broadcast", 2*time.Hour, 2*time.Hour, n.hash(), "")
		},
		"a token_refused verdict": func(t *testing.T, n *moneyNetwork, w moneyWallet) {
			n.verdict(t, w, n.assetID, "token_refused", 2*time.Hour)
		},
		"another wallet's or another asset's confirmed sweep": func(t *testing.T, n *moneyNetwork, w moneyWallet) {
			n.endedSweep(t, n.depositWallet(t), n.assetID, "confirmed", 2*time.Hour)
			n.endedSweep(t, w, n.admitToken(t), "confirmed", 2*time.Hour)
		},
	} {
		t.Run(name+" does not handle it", func(t *testing.T) {
			db, n := policed(t)
			wallet := n.depositWallet(t)
			n.deposit(t, wallet, 3*time.Hour)
			leave(t, n, wallet)
			requireUnswept(t, db, n, (3 * time.Hour).Seconds())
		})
	}

	// A sweep handles only what it was planned over: the wallet's later deposit stays owed once it confirms.
	t.Run("a deposit that confirmed after its wallet's sweep was planned is owed", func(t *testing.T) {
		db, n := policed(t)
		wallet := n.depositWallet(t)
		n.deposit(t, wallet, 4*time.Hour)
		n.endedSweep(t, wallet, n.assetID, "confirmed", 3*time.Hour)
		n.deposit(t, wallet, 2*time.Hour)
		requireUnswept(t, db, n, (2 * time.Hour).Seconds())
	})

	t.Run("the oldest unhandled deposit is the one reported", func(t *testing.T) {
		db, n := policed(t)
		n.deposit(t, n.depositWallet(t), 4*time.Hour)
		n.deposit(t, n.depositWallet(t), 2*time.Hour)
		requireUnswept(t, db, n, (4 * time.Hour).Seconds())
	})

	// Nothing at an address is swept while a payment there waits for the shop, so nothing there is owed. All of it, the
	// neighbour nobody held too, ages from the answer and not from its confirmation.
	t.Run("a held payment closes its address until its release", func(t *testing.T) {
		db, n := policed(t)
		wallet := n.depositWallet(t)
		n.deposit(t, wallet, 5*time.Hour)
		n.held(t, wallet, 72*time.Hour)
		requireUnswept(t, db, n, time.Hour.Seconds())
		n.release(t, wallet, 3*time.Hour)
		requireUnswept(t, db, n, (3 * time.Hour).Seconds())
	})

	// A pass that read its page before the hold stood writes its row while the payment waits: it counted none of it.
	for name, write := range map[string]func(*testing.T, *moneyNetwork, moneyWallet, time.Duration){
		"a sweep": func(t *testing.T, n *moneyNetwork, w moneyWallet, ago time.Duration) {
			n.endedSweep(t, w, n.assetID, "confirmed", ago)
		},
		"a verdict": func(t *testing.T, n *moneyNetwork, w moneyWallet, ago time.Duration) {
			n.verdict(t, w, n.assetID, "below_threshold", ago)
		},
	} {
		t.Run(name+" from before the release does not handle a held payment, one from after it does", func(t *testing.T) {
			db, n := policed(t)
			wallet := n.depositWallet(t)
			n.held(t, wallet, 72*time.Hour)
			write(t, n, wallet, 71*time.Hour)
			n.release(t, wallet, 8*time.Hour)
			requireUnswept(t, db, n, (8 * time.Hour).Seconds())
			write(t, n, wallet, 7*time.Hour)
			requireUnswept(t, db, n, time.Hour.Seconds())
		})
	}

	// The next sweep of this asset may be days away: its money is gone already.
	t.Run("a deposit swept before another asset was held at its address stays handled", func(t *testing.T) {
		db, n := policed(t)
		wallet := n.depositWallet(t)
		n.deposit(t, wallet, 72*time.Hour)
		n.endedSweep(t, wallet, n.assetID, "confirmed", 71*time.Hour)
		swept := n.assetID
		n.assetID = n.admitToken(t)
		n.held(t, wallet, 10*time.Hour)
		n.assetID = swept
		n.release(t, wallet, 8*time.Hour)
		requireUnswept(t, db, n, time.Hour.Seconds())
	})

	// Each wallet holds one kind of evidence the ledger does not count.
	t.Run("credits the ledger has not confirmed are not owed", func(t *testing.T) {
		db, n := policed(t)
		n.effect(t, n.transaction(t, n.hash(), "reverted", false, 5*time.Hour), n.depositWallet(t),
			"balance_delta", "20", "canonical", "confirmed", 5*time.Hour)
		n.effect(t, n.transaction(t, n.hash(), "confirmed", true, 5*time.Hour), n.depositWallet(t),
			"balance_delta", "20", "orphaned", "confirmed", 5*time.Hour)
		n.effect(t, n.transaction(t, n.hash(), "confirmed", true, 5*time.Hour), n.depositWallet(t),
			"balance_delta", "20", "canonical", "provisional", 5*time.Hour)
		n.effect(t, n.transaction(t, n.hash(), "confirming", true, 5*time.Hour), n.depositWallet(t),
			"balance_delta", "20", "canonical", "confirmed", 5*time.Hour)
		requireUnswept(t, db, n, time.Hour.Seconds())
	})

	// Alone, with no control: its confirmation time is NULL, which min() would skip beside any other deposit.
	t.Run("a deposit whose transaction is still confirming is not owed yet", func(t *testing.T) {
		db, n := evmMoneyNetwork(t)
		n.sweepPolicy(t)
		n.effect(t, n.transaction(t, n.hash(), "confirming", true, 3*time.Hour), n.depositWallet(t),
			"balance_delta", "20", "canonical", "confirmed", 3*time.Hour)
		requireUnswept(t, db, n, 0)
	})

	t.Run("only a credit is owed", func(t *testing.T) {
		db, n := policed(t)
		n.effect(t, n.transaction(t, n.hash(), "confirmed", true, 5*time.Hour), n.depositWallet(t),
			"balance_delta", "-20", "canonical", "confirmed", 5*time.Hour)
		n.effect(t, n.transaction(t, n.hash(), "confirmed", true, 5*time.Hour), n.depositWallet(t),
			"utxo_created", "20", "canonical", "confirmed", 5*time.Hour)
		requireUnswept(t, db, n, time.Hour.Seconds())
	})

	t.Run("a deposit older than the window is not read", func(t *testing.T) {
		db, n := policed(t)
		n.deposit(t, n.depositWallet(t), 8*24*time.Hour)
		requireUnswept(t, db, n, time.Hour.Seconds())
	})

	t.Run("an asset with no sweep policy is not reported", func(t *testing.T) {
		db, n := evmMoneyNetwork(t)
		n.deposit(t, n.depositWallet(t), 3*time.Hour)
		requireUnswept(t, db, n, 0)
	})
}

func unlandedSeries(n *moneyNetwork) string {
	return fmt.Sprintf(`fiatless_withdrawal_unlanded_seconds{kind="payout",network="%s",network_id="%s"}`, n.code(), n.blockchainID)
}

// A control payout broadcast an hour ago never lands, so each case's value says whether its own payout counted.
func TestTheUnlandedGaugeAgesABroadcastPayoutNotOnChain(t *testing.T) {
	withControl := func(t *testing.T) (*gorm.DB, *moneyNetwork) {
		db, n := evmMoneyNetwork(t)
		n.payout(t, "broadcast", 2*time.Hour, time.Hour, n.hash())
		return db, n
	}

	t.Run("a broadcast payout in no block is aged from its broadcast", func(t *testing.T) {
		db, n := evmMoneyNetwork(t)
		n.payout(t, "broadcast", 3*time.Hour, 2*time.Hour, n.hash())
		n.payout(t, "queued", 5*time.Hour, 0, "")
		requireGauge(t, renderAsRuntime(t, db, nil), unlandedSeries(n), (2 * time.Hour).Seconds(), ageSlack)
	})

	t.Run("a payout whose transaction is in a block has landed", func(t *testing.T) {
		db, n := withControl(t)
		hash := n.hash()
		n.payout(t, "broadcast", 3*time.Hour, 2*time.Hour, hash)
		n.transaction(t, hash, "detected", true, time.Hour)
		requireGauge(t, renderAsRuntime(t, db, nil), unlandedSeries(n), time.Hour.Seconds(), ageSlack)
	})

	t.Run("a transaction the scanner holds outside a block has not landed", func(t *testing.T) {
		db, n := withControl(t)
		hash := n.hash()
		n.payout(t, "broadcast", 3*time.Hour, 2*time.Hour, hash)
		n.transaction(t, hash, "detected", false, time.Hour)
		requireGauge(t, renderAsRuntime(t, db, nil), unlandedSeries(n), (2 * time.Hour).Seconds(), ageSlack)
	})

	t.Run("a transaction a reorg reverted has not landed", func(t *testing.T) {
		db, n := withControl(t)
		hash := n.hash()
		n.payout(t, "broadcast", 3*time.Hour, 2*time.Hour, hash)
		n.transaction(t, hash, "reverted", false, time.Hour)
		requireGauge(t, renderAsRuntime(t, db, nil), unlandedSeries(n), (2 * time.Hour).Seconds(), ageSlack)
	})

	t.Run("another transaction the payout signed landing is the payout landing", func(t *testing.T) {
		db, n := withControl(t)
		earlier, recorded := n.hash(), n.hash()
		payout := n.payout(t, "broadcast", 3*time.Hour, 2*time.Hour, recorded)
		n.signedIntent(t, payout, earlier)
		n.signedIntent(t, payout, recorded)
		n.transaction(t, earlier, "confirming", true, time.Hour)
		requireGauge(t, renderAsRuntime(t, db, nil), unlandedSeries(n), time.Hour.Seconds(), ageSlack)
	})

	t.Run("another transaction the payout signed in no block has not landed", func(t *testing.T) {
		db, n := withControl(t)
		earlier, recorded := n.hash(), n.hash()
		payout := n.payout(t, "broadcast", 3*time.Hour, 2*time.Hour, recorded)
		n.signedIntent(t, payout, earlier)
		n.signedIntent(t, payout, recorded)
		n.transaction(t, earlier, "detected", false, time.Hour)
		requireGauge(t, renderAsRuntime(t, db, nil), unlandedSeries(n), (2 * time.Hour).Seconds(), ageSlack)
	})

	t.Run("a confirming payout whose transaction a reorg took is owed", func(t *testing.T) {
		db, n := withControl(t)
		hash := n.hash()
		payout := n.payout(t, "broadcast", 3*time.Hour, 2*time.Hour, hash)
		reverted := n.transaction(t, hash, "reverted", false, time.Hour)
		testutil.WithTriggersDisabled(t, db, "withdrawals", func(tx *gorm.DB) {
			testutil.MustExec(t, tx, `
				UPDATE withdrawals SET status = 'confirming', chain_transaction_id = ?, updated_at = now()
				 WHERE id = ?`, reverted, payout)
		})
		requireGauge(t, renderAsRuntime(t, db, nil), unlandedSeries(n), (2 * time.Hour).Seconds(), ageSlack)
	})

	t.Run("a payout that failed after its broadcast is not owed", func(t *testing.T) {
		db, n := withControl(t)
		payout := n.payout(t, "broadcast", 3*time.Hour, 2*time.Hour, n.hash())
		mustSeed(t, db, `
			UPDATE withdrawals
			   SET status = 'failed', failure_code = 'money_test', failure_message = 'money not moving test',
			       completed_at = now(), updated_at = now()
			 WHERE id = ?`, payout)
		requireGauge(t, renderAsRuntime(t, db, nil), unlandedSeries(n), time.Hour.Seconds(), ageSlack)
	})

	t.Run("the same hash in a block on another network is not this payout landing", func(t *testing.T) {
		db, n := withControl(t)
		hash := n.hash()
		payout := n.payout(t, "broadcast", 3*time.Hour, 2*time.Hour, hash)
		n.signedIntent(t, payout, hash)
		seedMoneyNetwork(t, db, "11155112").transaction(t, hash, "confirming", true, time.Hour)
		requireGauge(t, renderAsRuntime(t, db, nil), unlandedSeries(n), (2 * time.Hour).Seconds(), ageSlack)
	})

	t.Run("another payout's transaction landing is not this payout landing", func(t *testing.T) {
		db, n := withControl(t)
		landed := n.hash()
		other := n.payout(t, "broadcast", 4*time.Hour, 3*time.Hour, landed)
		n.signedIntent(t, other, landed)
		n.transaction(t, landed, "confirming", true, time.Hour)
		n.payout(t, "broadcast", 3*time.Hour, 2*time.Hour, n.hash())
		requireGauge(t, renderAsRuntime(t, db, nil), unlandedSeries(n), (2 * time.Hour).Seconds(), ageSlack)
	})
}

func laneSeries(n *moneyNetwork, lane string) string {
	return fmt.Sprintf(`fiatless_lane_stalled_seconds{lane="%s",network="%s",network_id="%s"}`, lane, n.code(),
		n.blockchainID)
}

// Per lane: owed work alone ages from the oldest item, a finish restarts the clock, and finishing alone is silent.
func TestTheLaneGaugeAgesOwedWorkThatNothingFinishes(t *testing.T) {
	type laneWork struct {
		lane string
		// owe seeds work created ago; finish seeds work finished ago, created earlier.
		owe, finish func(t *testing.T, n *moneyNetwork, ago time.Duration)
	}
	lanes := []laneWork{
		{
			lane: "payouts",
			owe: func(t *testing.T, n *moneyNetwork, ago time.Duration) {
				n.payout(t, "queued", ago, 0, "")
			},
			finish: func(t *testing.T, n *moneyNetwork, ago time.Duration) {
				n.payout(t, "failed", ago+time.Hour, ago, "")
			},
		},
		{
			lane: "confirmations",
			owe: func(t *testing.T, n *moneyNetwork, ago time.Duration) {
				n.transaction(t, n.hash(), "detected", true, ago)
			},
			finish: func(t *testing.T, n *moneyNetwork, ago time.Duration) {
				n.transaction(t, n.hash(), "confirmed", true, ago)
			},
		},
		{
			lane: "sweeps",
			owe: func(t *testing.T, n *moneyNetwork, ago time.Duration) {
				n.sweep(t, n.depositWallet(t), "queued", ago, 0, "", "")
			},
			finish: func(t *testing.T, n *moneyNetwork, ago time.Duration) {
				n.sweep(t, n.depositWallet(t), "failed", ago+time.Hour, ago, "", "")
			},
		},
		{
			lane: "history",
			owe: func(t *testing.T, n *moneyNetwork, ago time.Duration) {
				n.historyJob(t, n.depositWallet(t), "pending", ago, 0)
			},
			finish: func(t *testing.T, n *moneyNetwork, ago time.Duration) {
				n.historyJob(t, n.depositWallet(t), "completed", ago+time.Hour, ago)
			},
		},
	}
	if len(lanes) != len(stalledLanes) {
		t.Fatalf("%d lanes are exported but %d are tested", len(stalledLanes), len(lanes))
	}

	for _, work := range lanes {
		t.Run(work.lane+": owed work nothing finished is aged from the oldest item", func(t *testing.T) {
			db, owing := evmMoneyNetwork(t)
			work.owe(t, owing, 3*time.Hour)
			work.owe(t, owing, time.Hour)
			finished := seedMoneyNetwork(t, db, "11155112")
			work.finish(t, finished, 10*time.Minute)

			rendered := renderAsRuntime(t, db, nil)
			requireGauge(t, rendered, laneSeries(owing, work.lane), (3 * time.Hour).Seconds(), ageSlack)
			requireNoGauge(t, rendered, laneSeries(finished, work.lane))
		})

		t.Run(work.lane+": a finish restarts the clock", func(t *testing.T) {
			db, n := evmMoneyNetwork(t)
			work.owe(t, n, 3*time.Hour)
			work.finish(t, n, 10*time.Minute)
			requireGauge(t, renderAsRuntime(t, db, nil), laneSeries(n, work.lane), (10 * time.Minute).Seconds(), ageSlack)
		})
	}

	t.Run("confirmations: a transaction in no block is not owed", func(t *testing.T) {
		db, n := evmMoneyNetwork(t)
		n.transaction(t, n.hash(), "detected", false, 3*time.Hour)
		requireNoGauge(t, renderAsRuntime(t, db, nil), laneSeries(n, "confirmations"))
	})

	t.Run("confirmations: a confirmed transaction rewritten later did not confirm then", func(t *testing.T) {
		db, n := evmMoneyNetwork(t)
		n.transaction(t, n.hash(), "detected", true, 3*time.Hour)
		late := n.transaction(t, n.hash(), "confirmed", true, 5*time.Hour)
		mustSeed(t, db, `UPDATE chain_transactions SET fee = 1, raw_fee = '1', updated_at = now() WHERE id = ?`, late)
		requireGauge(t, renderAsRuntime(t, db, nil), laneSeries(n, "confirmations"), (3 * time.Hour).Seconds(), ageSlack)
	})

	t.Run("confirmations: a confirmed transaction a reorg took is no finish", func(t *testing.T) {
		db, n := evmMoneyNetwork(t)
		n.transaction(t, n.hash(), "detected", true, 3*time.Hour)
		n.transaction(t, n.hash(), "reverted", false, 10*time.Minute)
		requireGauge(t, renderAsRuntime(t, db, nil), laneSeries(n, "confirmations"), (3 * time.Hour).Seconds(), ageSlack)
	})

	t.Run("sweeps: a gas top-up is sweeping work owed, and its finish is progress", func(t *testing.T) {
		db, n := evmMoneyNetwork(t)
		n.gasTopUp(t, n.depositWallet(t), "queued", 3*time.Hour, 0)
		requireGauge(t, renderAsRuntime(t, db, nil), laneSeries(n, "sweeps"), (3 * time.Hour).Seconds(), ageSlack)
		n.sweep(t, n.depositWallet(t), "queued", 4*time.Hour, 0, "", "")
		n.gasTopUp(t, n.depositWallet(t), "failed", 5*time.Hour, 10*time.Minute)
		requireGauge(t, renderAsRuntime(t, db, nil), laneSeries(n, "sweeps"), (10 * time.Minute).Seconds(), ageSlack)
	})

	t.Run("sweeps: a payout finishing is no sweep's progress", func(t *testing.T) {
		db, n := evmMoneyNetwork(t)
		n.sweep(t, n.depositWallet(t), "queued", 3*time.Hour, 0, "", "")
		n.payout(t, "failed", 4*time.Hour, 10*time.Minute, "")
		requireGauge(t, renderAsRuntime(t, db, nil), laneSeries(n, "sweeps"), (3 * time.Hour).Seconds(), ageSlack)
	})

	t.Run("history: a job that failed is no finish", func(t *testing.T) {
		db, n := evmMoneyNetwork(t)
		n.historyJob(t, n.depositWallet(t), "pending", 3*time.Hour, 0)
		n.historyJob(t, n.depositWallet(t), "failed", 4*time.Hour, 10*time.Minute)
		requireGauge(t, renderAsRuntime(t, db, nil), laneSeries(n, "history"), (3 * time.Hour).Seconds(), ageSlack)
	})
}

func lagSeries(name string, n *moneyNetwork, checkpoint moneyCheckpoint) string {
	return fmt.Sprintf(`%s{network="%s",network_id="%s",stream="%s"}`, name, n.code(), n.blockchainID, checkpoint.stream)
}

func TestTheScannerLagAndReadinessGauges(t *testing.T) {
	t.Run("a stream behind the node's head reports blocks and the age of its newest block", func(t *testing.T) {
		db, n := evmMoneyNetwork(t)
		behind := n.checkpoint(t, 5, 20*time.Minute, false)
		atHead := n.checkpoint(t, 0, 20*time.Minute, false)
		halted := n.checkpoint(t, 5, 20*time.Minute, true)
		unobserved := n.unobservedCheckpoint(t)
		rendered := renderAsRuntime(t, db, nil)

		requireGauge(t, rendered, lagSeries("fiatless_chain_sync_lag_blocks", n, behind), 5, 0)
		requireGauge(t, rendered, lagSeries("fiatless_chain_sync_lag_seconds", n, behind),
			(20 * time.Minute).Seconds(), ageSlack)
		requireGauge(t, rendered, lagSeries("fiatless_chain_sync_lag_blocks", n, atHead), 0, 0)
		requireGauge(t, rendered, lagSeries("fiatless_chain_sync_lag_seconds", n, atHead), 0, 0)
		// The one sign of a node that serves a frozen head: every step at it succeeds.
		requireGauge(t, rendered, lagSeries("fiatless_chain_sync_block_age_seconds", n, atHead),
			(20 * time.Minute).Seconds(), ageSlack)
		// A halt pages as ScannerHalted; its lag would page twice.
		for _, silent := range []moneyCheckpoint{halted, unobserved} {
			requireNoGauge(t, rendered, lagSeries("fiatless_chain_sync_lag_blocks", n, silent))
			requireNoGauge(t, rendered, lagSeries("fiatless_chain_sync_lag_seconds", n, silent))
			requireGauge(t, rendered, lagSeries("fiatless_chain_sync_checkpoint_position", n, silent),
				float64(silent.position+1), 0)
		}
	})

	t.Run("a stream past the head its node last reported is at the head", func(t *testing.T) {
		db, n := evmMoneyNetwork(t)
		ahead := n.checkpoint(t, -3, 20*time.Minute, false)
		rendered := renderAsRuntime(t, db, nil)
		requireGauge(t, rendered, lagSeries("fiatless_chain_sync_lag_blocks", n, ahead), 0, 0)
		requireGauge(t, rendered, lagSeries("fiatless_chain_sync_lag_seconds", n, ahead), 0, 0)
	})

	// ScannerBehindHead's input: replicas claiming and failing in turn touch the row every few seconds.
	t.Run("a stream ages from its last successful step, not from its last claim or failure", func(t *testing.T) {
		db, n := evmMoneyNetwork(t)
		stalled := n.checkpoint(t, 0, 20*time.Minute, false)
		mustSeed(t, db, `
			UPDATE chain_sync_checkpoints
			   SET last_successful_scan_at = now() - interval '20 minutes', updated_at = now(),
			       scanner_stale = true, last_error = 'read_heads_failed'
			 WHERE blockchain_id = ? AND stream = ?`, n.blockchainID, stalled.stream)
		unobserved := n.unobservedCheckpoint(t)
		mustSeed(t, db, `UPDATE chain_sync_checkpoints SET created_at = now() - interval '30 minutes'
			WHERE blockchain_id = ? AND stream = ?`, n.blockchainID, unobserved.stream)
		rendered := renderAsRuntime(t, db, nil)
		requireGauge(t, rendered, lagSeries("fiatless_chain_sync_checkpoint_age_seconds", n, stalled),
			(20 * time.Minute).Seconds(), ageSlack)
		// Never stepped: as old as the stream.
		requireGauge(t, rendered, lagSeries("fiatless_chain_sync_checkpoint_age_seconds", n, unobserved),
			(30 * time.Minute).Seconds(), ageSlack)

		detail := (&readinessProbe{db: openRuntimeDatabase(t, db)}).checkMoneyLanes(context.Background()).Detail
		match := regexp.MustCompile(`oldest scanner checkpoint (\d+)s since its last successful step`).
			FindStringSubmatch(detail)
		if match == nil {
			t.Fatalf("money_lanes does not report the oldest successful step: %q", detail)
		}
		if oldest, _ := strconv.ParseFloat(match[1], 64); oldest < (30*time.Minute).Seconds()-ageSlack {
			t.Fatalf("money_lanes reports the oldest step %vs ago, want about 1800s: %q", oldest, detail)
		}
	})

	t.Run("the readiness gauge reads 1 only while /readyz answers ready", func(t *testing.T) {
		db := testutil.NewPostgresDB(t)
		for status, want := range map[string]float64{
			readinessReady: 1, readinessStarting: 0, readinessDegraded: 0,
		} {
			ready := func(context.Context) readinessReport { return readinessReport{Status: status} }
			requireGauge(t, renderAsRuntime(t, db, ready), "fiatless_ready", want, 0)
		}
	})
}

// Each gauge must stay one indexed read as the money tables grow: no plan may read a network's finished history.
func TestEveryMoneyGaugeReadsTheMoneyTablesByIndex(t *testing.T) {
	// pageSlack covers an index's depth: a probe reads its root and a leaf before the rows it keeps.
	const history, readBudget, pageSlack = 2000, 100, 5
	db, n := evmMoneyNetwork(t)
	n.history(t, history)
	n.finishedSweeps(t, history)
	n.sweepPolicy(t)
	n.deposit(t, n.depositWallet(t), 3*time.Hour)
	payout := n.payout(t, "broadcast", 3*time.Hour, 2*time.Hour, n.hash())
	n.signedIntent(t, payout, n.hash())
	n.transaction(t, n.hash(), "detected", true, time.Hour)
	n.sweep(t, n.depositWallet(t), "queued", time.Hour, 0, "", "")
	n.gasTopUp(t, n.depositWallet(t), "queued", time.Hour, 0)
	n.historyJob(t, n.depositWallet(t), "pending", time.Hour, 0)
	n.overTheFeeLimit(t, n.payout(t, "queued", time.Hour, 0, ""))
	unbounded := []string{
		"chain_effects", "chain_events", "chain_transactions", "withdrawals", "signed_transaction_intents",
		"history_backfill_jobs", "deposit_wallets",
	}
	mustSeed(t, db, `ANALYZE `+strings.Join(unbounded, ", "))

	for name, query := range map[string]string{
		"unswept deposits": unsweptDepositsQuery, "unlanded payouts": unlandedPayoutsQuery,
		"stalled lanes": stalledLanesQuery, "sweeps waiting for native funds": sweepsWaitingForNativeFundsQuery,
		"payouts over the fee limit": withdrawalsOverTheFeeLimitSQL + "\n LIMIT %d",
	} {
		var plan string
		if err := db.Transaction(func(tx *gorm.DB) error {
			if err := tx.Exec(`SET LOCAL enable_seqscan = off`).Error; err != nil {
				return err
			}
			return tx.Raw(`EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) ` + fmt.Sprintf(query, metricsMaxSeries)).Row().Scan(&plan)
		}); err != nil {
			t.Fatalf("explain %s: %v", name, err)
		}
		var nodes []map[string]any
		if err := json.Unmarshal([]byte(plan), &nodes); err != nil {
			t.Fatalf("parse the %s plan: %v", name, err)
		}
		root := nodes[0]["Plan"].(map[string]any)
		if rows, _ := root["Actual Rows"].(float64); rows < 1 {
			t.Fatalf("%s returned no series, so its probes never ran:\n%s", name, plan)
		}
		read := map[string]float64{}
		walkPlan(root, "", func(node map[string]any, relation string) {
			if !slices.Contains(unbounded, relation) {
				return
			}
			// Per loop, as EXPLAIN reports them: every row a scan fetched, kept or filtered out.
			loops, _ := node["Actual Loops"].(float64)
			rows := 0.0
			for _, key := range []string{"Actual Rows", "Rows Removed by Filter", "Rows Removed by Index Recheck"} {
				count, _ := node[key].(float64)
				rows += count
			}
			if node["Relation Name"] != nil {
				read[relation] += rows * loops
			}
			// A condition on a later index column walks the whole index and reports only the rows it keeps.
			if index, ok := node["Index Name"].(string); ok && loops > 0 {
				hit, _ := node["Shared Hit Blocks"].(float64)
				fetched, _ := node["Shared Read Blocks"].(float64)
				if pages := (hit + fetched) / loops; pages > rows+pageSlack {
					t.Errorf("%s walks %s on %s: %.0f pages a loop for %.0f rows:\n%s",
						name, index, relation, pages, rows, plan)
				}
			}
		})
		if len(read) == 0 {
			t.Fatalf("the %s plan reads no money table; the check would pass vacuously:\n%s", name, plan)
		}
		for relation, rows := range read {
			if rows > readBudget {
				t.Errorf("%s read %.0f rows of %s, where %d finished rows sit; it needs an index:\n%s",
					name, rows, relation, history, plan)
			}
		}
	}
}

// Visits each node with the relation it reads; a bitmap index scan reads its parent heap scan's.
func walkPlan(node map[string]any, relation string, visit func(node map[string]any, relation string)) {
	if own, ok := node["Relation Name"].(string); ok {
		relation = own
	}
	visit(node, relation)
	children, _ := node["Plans"].([]any)
	for _, child := range children {
		walkPlan(child.(map[string]any), relation, visit)
	}
}
