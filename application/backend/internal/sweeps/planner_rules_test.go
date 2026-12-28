package sweeps

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/quarantine"
	"github.com/devforth/fiatless/application/backend/internal/solanaoutbound"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

func ether(count int64) *big.Int { return new(big.Int).Mul(big.NewInt(count), big.NewInt(1e18)) }

func (f *plannerFixture) live(t *testing.T, kind, column, address string) int64 {
	t.Helper()
	return f.count(t, `SELECT count(*) FROM withdrawals WHERE blockchain_id = ? AND kind = ? AND `+column+` = ?
		AND status IN ('queued', 'signing', 'broadcast', 'confirming')`, f.network, kind, address)
}

// Two passes over one address, the winner's rows held uncommitted while the loser writes behind them. The
// loser's top-up never commits without its sweep, so the address holds one live sweep and at most the winner's top-up.
func TestAPlanningRaceLeavesOneLiveSweepAndNoLoneTopUp(t *testing.T) {
	t.Parallel()
	for name, winnerPair := range map[string]bool{"the winner holds a sweep": false, "the winner holds a pair": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newPlannerFixture(t, evmPlannerSeed())
			f.sweepOnly(t, f.token)
			wallet, address := f.wallet(t)
			f.credit(t, wallet, f.token, "9")
			node := newPlannerEVMNode(f.seed.treasury)
			node.tokens[common.HexToAddress(address)] = units(9_000_000)
			planner := f.planner(t, f.evmFamily(node))

			winner := f.db.Begin()
			defer winner.Rollback()
			var after *uuid.UUID
			if winnerPair {
				topUp := f.move(t, winner, "gas_top_up", f.native, wallet, nil)
				after = &topUp
			}
			f.move(t, winner, "sweep", f.token, wallet, after)
			done := make(chan struct{})
			var outcome Outcome
			var err error
			go func() {
				defer close(done)
				outcome, err = planner.RunNow(context.Background(), f.network)
			}()
			waitForLockWait(t, f.runtime)
			if err := winner.Commit().Error; err != nil {
				t.Fatal(err)
			}
			<-done
			if err != nil || len(outcome.Queued) != 0 || outcome.Reasons[ReasonInFlight] != 1 {
				t.Fatalf("the losing pass queued %v with %v (%v), want nothing, in flight", outcome.Queued,
					outcome.Reasons, err)
			}
			topUps := int64(0)
			if winnerPair {
				topUps = 1
			}
			if sweeps, gas := f.live(t, "sweep", "source_address", address),
				f.live(t, "gas_top_up", "destination_address", address); sweeps != 1 || gas != topUps {
				t.Fatalf("the address holds %d live sweeps and %d live top-ups, want 1 and %d", sweeps, gas, topUps)
			}
		})
	}
}

// A token sweeps first, holding its address's native back while it is live; a token the address cannot sweep
// (here the deposit refuses it) holds nothing back, so the native still sweeps.
func TestATokenSweepsFirstButNeverHoldsNativeBackForever(t *testing.T) {
	t.Parallel()
	for name, refused := range map[string]bool{"a plannable token goes first": false,
		"a refused token leaves native to sweep": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newPlannerFixture(t, evmPlannerSeed())
			wallet, address := f.wallet(t)
			f.credit(t, wallet, f.native, "25")
			f.credit(t, wallet, f.token, "9")
			node := newPlannerEVMNode(f.seed.treasury)
			node.native[common.HexToAddress(address)] = ether(25)
			node.tokens[common.HexToAddress(address)] = units(9_000_000)
			node.refuseSource = refused
			outcome, err := f.planner(t, f.evmFamily(node)).RunNow(context.Background(), f.network)
			if err != nil {
				t.Fatal(err)
			}
			rows := f.rows(t)
			tokenSweeps, nativeSweeps := 0, 0
			for _, row := range rows {
				switch {
				case row.Kind == "sweep" && row.Asset == f.token:
					tokenSweeps++
				case row.Kind == "sweep" && row.Asset == f.native:
					nativeSweeps++
				default:
					t.Fatalf("the source holds its own gas, yet %+v was queued", row)
				}
			}
			if refused {
				if tokenSweeps != 0 || nativeSweeps != 1 || f.verdict(t, wallet, f.token) != string(VerdictTokenRefused) ||
					outcome.Reasons[ReasonTokenRefused] != 1 {
					t.Fatalf("a refused token: %d token and %d native sweeps, reasons %v; want the native swept",
						tokenSweeps, nativeSweeps, outcome.Reasons)
				}
				return
			}
			if tokenSweeps != 1 || nativeSweeps != 0 || outcome.Reasons[ReasonInFlight] != 1 {
				t.Fatalf("a plannable token: %d token and %d native sweeps, reasons %v; want the token alone",
					tokenSweeps, nativeSweeps, outcome.Reasons)
			}
		})
	}
}

// A token that refuses the treasury's own transfer sits the pass out, no wallet read: tokens swept into a frozen
// treasury never pay out. The pass's probe records the refusal and lifts the one it read once the transfer passes; a
// family with no probe (Solana) keeps the refusal the payout lane recorded.
func TestATokenRefusingTheTreasurySitsThePassOut(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name                     string
		recorded, refuses, swept bool
	}{
		{"the probe refuses and records it", false, true, false},
		{"a recorded refusal the probe confirms", true, true, false},
		{"a recorded refusal the probe lifts", true, false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newPlannerFixture(t, evmPlannerSeed())
			f.sweepOnly(t, f.token)
			wallet, address := f.wallet(t)
			f.credit(t, wallet, f.token, "9")
			node := newPlannerEVMNode(f.seed.treasury)
			node.tokens[common.HexToAddress(address)] = units(9_000_000)
			node.refuseOwner = c.refuses
			if c.recorded {
				testutil.MustExec(t, f.db, `INSERT INTO treasury_transfer_refusals (blockchain_id, chain_asset_id)
					VALUES (?, ?)`, f.network, f.token)
			}
			outcome, err := f.planner(t, f.evmFamily(node)).RunNow(context.Background(), f.network)
			refusals := f.count(t, `SELECT count(*) FROM treasury_transfer_refusals WHERE chain_asset_id = ?`, f.token)
			if err != nil || refusals != map[bool]int64{true: 0, false: 1}[c.swept] ||
				(len(outcome.Queued) > 0) != c.swept || (outcome.Reasons[ReasonTreasuryRefuses] == 1) == c.swept {
				t.Fatalf("%s: %+v (%v), %d refusal rows", c.name, outcome, err, refusals)
			}
			if !c.swept && node.reads != 0 {
				t.Fatalf("%s: a token refusing the treasury had %d wallet reads", c.name, node.reads)
			}
		})
	}
	t.Run("a family with no probe keeps the recorded refusal", func(t *testing.T) {
		t.Parallel()
		f := newPlannerFixture(t, solanaPlannerSeed())
		wallet, address := f.wallet(t)
		f.credit(t, wallet, f.token, "9")
		testutil.MustExec(t, f.db, `INSERT INTO treasury_transfer_refusals (blockchain_id, chain_asset_id)
			VALUES (?, ?)`, f.network, f.token)
		node := &plannerSolanaNode{reference: f.seed.reference,
			lamports: map[string]*big.Int{}, tokens: map[string]*big.Int{address: units(9_000_000)}}
		outcome, err := f.planner(t, f.solanaFamily(node)).RunNow(context.Background(), f.network)
		if err != nil || len(outcome.Queued) != 0 || outcome.Reasons[ReasonTreasuryRefuses] != 1 ||
			f.count(t, `SELECT count(*) FROM treasury_transfer_refusals WHERE chain_asset_id = ?`, f.token) != 1 {
			t.Fatalf("a recorded Solana refusal: %+v (%v)", outcome, err)
		}
	})
}

// A Tron token leg over TRON_OUTBOUND_FEE_LIMIT_SUN, or a source the token refuses, is answered, not swept.
func TestATronTokenOverTheFeeCapOrRefusedIsAnswered(t *testing.T) {
	t.Parallel()
	for name, verdict := range map[string]Verdict{"over the cap": VerdictFeeAboveCap, "refused": VerdictTokenRefused} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newPlannerFixture(t, tronPlannerSeed())
			wallet, address := f.wallet(t)
			f.credit(t, wallet, f.token, "9")
			node := newPlannerTronNode()
			node.tokens[address] = units(9_000_000)
			family := f.tronFamily(node)
			if verdict == VerdictFeeAboveCap {
				family.FeeLimitSun = 1
			} else {
				node.refuseSource = true
			}
			if err := f.planner(t, family).Tick(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := f.verdict(t, wallet, f.token); got != string(verdict) || len(f.rows(t)) != 0 {
				t.Fatalf("%s: verdict %q, rows %+v", name, got, f.rows(t))
			}
		})
	}
}

// An address used before Fiatless, or not checked yet, is never planned, by a pass or by Sweep now, and its
// node is never asked; Sweep now says why.
func TestTheFreshGateHoldsEveryPassAndSweepNowSaysWhy(t *testing.T) {
	t.Parallel()
	f := newPlannerFixture(t, evmPlannerSeed())
	f.sweepOnly(t, f.native)
	node := newPlannerEVMNode(f.seed.treasury)
	used, usedAddress := f.wallet(t)
	unchecked, uncheckedAddress := f.wallet(t)
	for wallet, address := range map[uuid.UUID]string{used: usedAddress, unchecked: uncheckedAddress} {
		f.credit(t, wallet, f.native, "25")
		node.native[common.HexToAddress(address)] = ether(25)
	}
	testutil.MustExec(t, f.db, `
		UPDATE deposit_wallets
		   SET history_sync_status = 'failed', history_sync_completed_at = NULL, history_sync_failure_code = ?,
		       history_sync_failure_message = 'Used before Fiatless'
		 WHERE id = ?`, usedBeforeCode, used)
	testutil.MustExec(t, f.db, `
		UPDATE deposit_wallets SET history_sync_status = 'pending', history_sync_completed_at = NULL WHERE id = ?`,
		unchecked)
	planner := f.planner(t, f.evmFamily(node))
	if err := planner.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	outcome, err := planner.RunNow(context.Background(), f.network)
	if err != nil {
		t.Fatal(err)
	}
	if rows := f.rows(t); len(rows) != 0 || node.reads != 0 || len(outcome.Queued) != 0 ||
		outcome.Reasons[ReasonUsedBefore] != 1 || outcome.Reasons[ReasonNotCheckedYet] != 1 {
		t.Fatalf("unfresh wallets: rows %+v after %d node reads, Sweep now %+v", rows, node.reads, outcome)
	}
}

// A wallet the planner found empty, or holding dust, is not read again until news, here a changed policy and then a
// deposit.
func TestAStillWalletWaitsForNews(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newPlannerFixture(t, evmPlannerSeed())
	f.sweepOnly(t, f.native)
	wallet, address := f.wallet(t)
	dust, dustAddress := f.wallet(t)
	f.credit(t, dust, f.native, "0.000001")
	node := newPlannerEVMNode(f.seed.treasury)
	node.native[common.HexToAddress(dustAddress)] = units(1e12)
	planner := f.planner(t, f.evmFamily(node))
	pass := func(reads int) {
		t.Helper()
		if err := planner.Tick(ctx); err != nil {
			t.Fatal(err)
		}
		if node.reads != reads {
			t.Fatalf("the node was read %d times, want %d", node.reads, reads)
		}
	}
	pass(2)
	empty, small := f.verdict(t, wallet, f.native), f.verdict(t, dust, f.native)
	if empty != string(VerdictZeroBalance) || small != string(VerdictBelowThreshold) {
		t.Fatalf("an empty wallet's verdict is %q and a dusted one's %q", empty, small)
	}
	pass(2)
	outcome, err := planner.RunNow(ctx, f.network)
	if err != nil || outcome.Reasons[ReasonBelowMinimum] != 2 || node.reads != 2 {
		t.Fatalf("Sweep now over still wallets: %+v (%v) after %d reads, want them held below the minimum", outcome,
			err, node.reads)
	}
	f.policy(t, f.native, "0.000002", "0")
	pass(4)
	pass(4)
	f.credit(t, wallet, f.native, "25")
	node.native[common.HexToAddress(address)] = ether(25)
	pass(5)
	if rows := rowsFrom(f.rows(t), wallet, "sweep"); len(rows) != 1 {
		t.Fatalf("a deposit to a held wallet queued %+v, want its sweep", rows)
	}
}

// A pass walks every page of an asset's wallets and reads each once; the next reads none of them.
func TestAPassReadsTheWalletsOfEveryPageOnce(t *testing.T) {
	t.Parallel()
	const wallets = plannerPage + 1
	f := newPlannerFixture(t, evmPlannerSeed())
	f.sweepOnly(t, f.native)
	testutil.MustExec(t, f.db, `
		WITH made AS (
		    INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path)
		    SELECT gen_random_uuid(), '0x' || lpad(to_hex(n + 1000000), 40, '0'), ?, n + 1000, 'm/' || n
		      FROM generate_series(1, ?) AS n
		    RETURNING id, address)
		INSERT INTO deposit_wallets (id, blockchain_id, wallet_id, external_id, actual_address_type, address, status,
		       history_sync_status, history_sync_completed_at, requested_by)
		SELECT made.id, ?, made.id, 'page-' || made.address, 'seeded', made.address, 'active', 'completed', now(), 'planner-test'
		  FROM made`, f.meta, wallets, f.network)
	node := newPlannerEVMNode(f.seed.treasury)
	planner := f.planner(t, f.evmFamily(node))
	for pass := range 2 {
		if err := planner.Tick(context.Background()); err != nil {
			t.Fatal(err)
		}
		if verdicts := f.count(t, `SELECT count(*) FROM sweep_verdicts`); node.reads != wallets || verdicts != wallets {
			t.Fatalf("after pass %d the node was read %d times and %d wallets answered, want %d of each", pass+1, node.reads,
				verdicts, wallets)
		}
	}
}

// A deposit seen before the planner found the wallet empty, and confirmed after, is news: its effect is older than the
// verdict, so only its confirmation releases the wallet.
func TestAConfirmationAfterAVerdictIsNews(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newPlannerFixture(t, evmPlannerSeed())
	wallet, address := f.wallet(t)
	f.credit(t, wallet, f.native, "25")
	var transaction struct {
		ID uuid.UUID `gorm:"column:id"`
	}
	if err := f.db.Raw(`SELECT id FROM chain_transactions WHERE blockchain_id = ?`, f.network).Scan(&transaction).Error; err != nil {
		t.Fatal(err)
	}
	// Still being confirmed when the planner looks: the ledger's balance and the node's at the confirmed block are 0.
	testutil.WithTriggersDisabled(t, f.db, "chain_transactions", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `UPDATE chain_transactions SET state = 'detected', confirmed_at = NULL,
			current_confirmation_count = 0, remaining_confirmation_count = 1, progress_percent = 0 WHERE id = ?`,
			transaction.ID)
	})
	node := newPlannerEVMNode(f.seed.treasury)
	planner := f.planner(t, f.evmFamily(node))
	if err := planner.Tick(ctx); err != nil || f.verdict(t, wallet, f.native) != string(VerdictZeroBalance) {
		t.Fatalf("an unconfirmed deposit: verdict %q (%v)", f.verdict(t, wallet, f.native), err)
	}
	testutil.WithTriggersDisabled(t, f.db, "chain_transactions", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `UPDATE chain_transactions SET state = 'confirmed', confirmed_at = clock_timestamp(),
			current_confirmation_count = 1, remaining_confirmation_count = 0, progress_percent = 100 WHERE id = ?`,
			transaction.ID)
	})
	node.native[common.HexToAddress(address)] = ether(25)
	if outcome, err := planner.RunNow(ctx, f.network); err != nil || len(outcome.Queued) != 1 {
		t.Fatalf("the deposit confirmed after the verdict: %+v (%v), want its sweep", outcome, err)
	}
}

// A confirmed move out of the wallet that a reorg reverts after the planner found the wallet empty is news: the money
// is back, and its effect is older than the verdict.
func TestAReorgAfterAVerdictIsNews(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newPlannerFixture(t, evmPlannerSeed())
	wallet, address := f.wallet(t)
	f.credit(t, wallet, f.native, "25")
	f.credit(t, wallet, f.native, "-25")
	node := newPlannerEVMNode(f.seed.treasury)
	planner := f.planner(t, f.evmFamily(node))
	if err := planner.Tick(ctx); err != nil || f.verdict(t, wallet, f.native) != string(VerdictZeroBalance) {
		t.Fatalf("a wallet whose money moved out: verdict %q (%v)", f.verdict(t, wallet, f.native), err)
	}
	testutil.WithTriggersDisabled(t, f.db, "chain_transactions", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `UPDATE chain_transactions SET state = 'reverted', reverted_at = clock_timestamp(),
			inclusion_block_id = NULL, inclusion_position = NULL, inclusion_block_hash = NULL,
			current_confirmation_count = 0, remaining_confirmation_count = 1, progress_percent = 0
			WHERE id = (SELECT event.chain_transaction_id FROM chain_effects AS effect
			              JOIN chain_events AS event ON event.id = effect.event_id
			             WHERE effect.chain_asset_id = ? AND effect.amount < 0)`, f.native)
	})
	node.native[common.HexToAddress(address)] = ether(25)
	if outcome, err := planner.RunNow(ctx, f.network); err != nil || len(outcome.Queued) != 1 {
		t.Fatalf("the move out reverted after the verdict: %+v (%v), want its sweep", outcome, err)
	}
}

// A queued token sweep whose gas top-up failed ends unsigned and announces nothing; the failed sweep then holds its
// wallet for the quiet period, and a top-up still live after its sweep ended holds the address from another top-up.
func TestASweepWhoseTopUpFailedEndsAndNoTopUpRepeats(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, topUpFails := range map[string]bool{"the top-up fails": true, "the sweep ends first": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newPlannerFixture(t, evmPlannerSeed())
			f.sweepOnly(t, f.token)
			wallet, address := f.wallet(t)
			f.credit(t, wallet, f.token, "9")
			node := newPlannerEVMNode(f.seed.treasury)
			node.tokens[common.HexToAddress(address)] = units(9_000_000)
			quiet := time.Hour
			if !topUpFails {
				// Only the live top-up may hold the address once the failed sweep's quiet period is over.
				quiet = time.Millisecond
			}
			planner := f.planner(t, f.evmFamily(node), WithQuietPeriod(quiet))
			if err := planner.Tick(ctx); err != nil {
				t.Fatal(err)
			}
			topUps := rowsFrom(f.rows(t), uuid.Nil, "gas_top_up")
			sweeps := rowsFrom(f.rows(t), wallet, "sweep")
			if len(topUps) != 1 || len(sweeps) != 1 {
				t.Fatalf("the token's pair is %+v", f.rows(t))
			}
			if topUpFails {
				f.fail(t, topUps[0].ID, "attempts_exhausted")
			} else {
				f.fail(t, sweeps[0].ID, "sweep_stale")
			}
			time.Sleep(10 * time.Millisecond)
			reads := node.reads
			if err := planner.Tick(ctx); err != nil {
				t.Fatal(err)
			}
			if node.reads != reads {
				t.Fatalf("a held address was read %d more times", node.reads-reads)
			}
			if topUpFails && f.count(t, `SELECT count(*) FROM withdrawals WHERE id = ? AND status = 'failed'
				AND failure_code = 'gas_top_up_failed'`, sweeps[0].ID) != 1 {
				t.Fatalf("the sweep behind a failed top-up is %+v", f.rows(t))
			}
			if rows := f.rows(t); len(rows) != 2 {
				t.Fatalf("a pass after the pair ended queued again: %+v", rows)
			}
			if events := f.count(t, `SELECT count(*) FROM outbox_events WHERE aggregate_id IN (?, ?)`,
				topUps[0].ID.String(), sweeps[0].ID.String()); events != 0 {
				t.Fatalf("internal moves announced %d events", events)
			}
		})
	}
}

// A top-up that ended unsent because its deposit already held the gas lets its sweep go on: the pass ends only a sweep
// whose top-up failed otherwise.
func TestASweepWhoseTopUpFoundTheGasThereStaysQueued(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newPlannerFixture(t, evmPlannerSeed())
	wallet, address := f.wallet(t)
	f.credit(t, wallet, f.token, "9")
	node := newPlannerEVMNode(f.seed.treasury)
	node.tokens[common.HexToAddress(address)] = units(9_000_000)
	planner := f.planner(t, f.evmFamily(node))
	if err := planner.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	topUps, sweeps := rowsFrom(f.rows(t), uuid.Nil, "gas_top_up"), rowsFrom(f.rows(t), wallet, "sweep")
	if len(topUps) != 1 || len(sweeps) != 1 {
		t.Fatalf("the token's pair is %+v", f.rows(t))
	}
	f.fail(t, topUps[0].ID, outbound.GasAlreadyThereCode)
	if err := planner.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if f.count(t, `SELECT count(*) FROM withdrawals WHERE id = ? AND status = 'queued'`, sweeps[0].ID) != 1 {
		t.Fatalf("the sweep behind a top-up that found its gas there is %+v, want it still queued", f.rows(t))
	}
}

// While the Solana treasury, every sweep's fee payer, cannot pay one more fee above its rent-exempt minimum, the
// asset's wallets answer fee_payer_short, unpriced and uncharged; the verdict holds no wallet, so the pass after the
// treasury holds exactly the fee plans it.
func TestAShortFeePayerAnswersEveryWalletAndThePassAfterItsFundingPlans(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newPlannerFixture(t, solanaPlannerSeed())
	f.sweepOnly(t, f.native)
	wallet, address := f.wallet(t)
	f.credit(t, wallet, f.native, "25")
	// The rent-exempt minimum and two signatures at 5,000 lamports, one lamport short.
	treasury := solanaoutbound.TreasuryBalance{Lamports: 890_880 + 10_000 - 1, RentExemptLamports: 890_880}
	node := &plannerSolanaNode{reference: f.seed.reference,
		lamports: map[string]*big.Int{address: new(big.Int).Mul(big.NewInt(25), big.NewInt(1e9))},
		tokens:   map[string]*big.Int{}, treasury: &treasury}
	planner := f.planner(t, f.solanaFamily(node))
	outcome, err := planner.RunNow(ctx, f.network)
	if err != nil || len(outcome.Queued) != 0 || outcome.Reasons[ReasonFeePayerShort] != 1 {
		t.Fatalf("a pass under a short fee payer: %+v (%v), want one fee_payer_short", outcome, err)
	}
	if got := f.count(t, `SELECT count(*) FROM sweep_verdicts WHERE deposit_wallet_id = ? AND chain_asset_id = ?
		AND verdict = 'fee_payer_short'`, wallet, f.native); got != 1 {
		t.Fatalf("%d fee_payer_short verdicts written, want the wallet's one", got)
	}
	treasury.Lamports++
	if outcome, err = planner.RunNow(ctx, f.network); err != nil || len(outcome.Queued) != 1 {
		t.Fatalf("a pass once the fee payer holds the fee: %+v (%v), want the wallet's sweep", outcome, err)
	}
}

// Every leg's fee and the top-up come out of the ledger's native account: a pass writes no row it cannot hold. The
// fund covers both legs' fees but not the top-up's value too.
func TestNoRowIsQueuedThatTheLedgerCannotHold(t *testing.T) {
	t.Parallel()
	seed := evmPlannerSeed()
	seed.fund = "0.0001"
	f := newPlannerFixture(t, seed)
	wallet, address := f.wallet(t)
	f.credit(t, wallet, f.token, "9")
	node := newPlannerEVMNode(f.seed.treasury)
	node.gasPrice = 1_000_000_000
	node.tokens[common.HexToAddress(address)] = units(9_000_000)
	planner := f.planner(t, f.evmFamily(node))
	plan, err := f.evmFamily(node).Price(context.Background(), Candidate{Source: address,
		Treasury: f.seed.treasury, Destination: f.seed.treasury, BlockHash: f.blockHash, BlockPosition: 1, Minimum: units(1_000_000),
		Retain: units(0), Token: f.seed.token, Confirmed: units(9_000_000)})
	if fund := new(big.Int).Div(ether(1), big.NewInt(10_000)); err != nil || len(plan.Legs) != 2 ||
		plan.MaxFee.Cmp(fund) > 0 || new(big.Int).Add(plan.MaxFee, plan.Legs[0].Value).Cmp(fund) <= 0 {
		t.Fatalf("premise: the fees %s and top-up of %+v (%v) must straddle the fund", plan.MaxFee, plan.Legs, err)
	}
	outcome, err := planner.RunNow(context.Background(), f.network)
	if err != nil || len(f.rows(t)) != 0 || outcome.Reasons[ReasonWaiting] != 1 {
		t.Fatalf("a pair the ledger cannot hold: %+v (%v), rows %+v", outcome, err, f.rows(t))
	}
	f.fund(t, "1")
	if outcome, err = planner.RunNow(context.Background(), f.network); err != nil || len(outcome.Queued) != 2 {
		t.Fatalf("once funded: %+v (%v)", outcome, err)
	}
}

// A node that shows less than the ledger confirmed answers for itself, not the wallet: no verdict holds the wallet back,
// and the next pass, the node caught up, sweeps it.
func TestANodeBehindTheLedgerWritesNoVerdict(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newPlannerFixture(t, evmPlannerSeed())
	wallet, address := f.wallet(t)
	f.credit(t, wallet, f.native, "25")
	node := newPlannerEVMNode(f.seed.treasury)
	planner := f.planner(t, f.evmFamily(node))
	outcome, err := planner.RunNow(ctx, f.network)
	if err != nil || outcome.Reasons[ReasonWaiting] != 1 || f.verdict(t, wallet, f.native) != "" {
		t.Fatalf("a node showing nothing of 25 confirmed: %+v (%v), verdict %q", outcome, err,
			f.verdict(t, wallet, f.native))
	}
	node.native[common.HexToAddress(address)] = ether(25)
	if outcome, err = planner.RunNow(ctx, f.network); err != nil || len(outcome.Queued) != 1 {
		t.Fatalf("the node caught up: %+v (%v)", outcome, err)
	}
}

// A row the database refuses waits for the next pass and never stops this one: with native payouts off, a token's
// gas top-up is refused, yet the other wallets' native sweeps of the same pass are queued.
func TestARefusedRowNeverStopsAPass(t *testing.T) {
	t.Parallel()
	f := newPlannerFixture(t, evmPlannerSeed())
	token, tokenAddress := f.wallet(t)
	f.credit(t, token, f.token, "9")
	native, nativeAddress := f.wallet(t)
	f.credit(t, native, f.native, "25")
	node := newPlannerEVMNode(f.seed.treasury)
	node.tokens[common.HexToAddress(tokenAddress)] = units(9_000_000)
	node.native[common.HexToAddress(nativeAddress)] = ether(25)
	testutil.MustExec(t, f.db, `UPDATE chain_assets SET withdraw_enabled = false, updated_at = clock_timestamp()
		WHERE id = ?`, f.native)
	outcome, err := f.planner(t, f.evmFamily(node)).RunNow(context.Background(), f.network)
	if err != nil || len(rowsFrom(f.rows(t), native, "sweep")) != 1 || len(f.rows(t)) != 1 ||
		outcome.Reasons[ReasonWaiting] != 1 {
		t.Fatalf("a refused top-up beside a native sweep: %+v (%v), rows %+v", outcome, err, f.rows(t))
	}
}

// An asset sweeps while its policy row is enabled; a person's off keeps the row and plans nothing, by tick or
// by Sweep now, until it is on again.
func TestAPolicyRowSwitchedOffPlansNothing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newPlannerFixture(t, evmPlannerSeed())
	f.sweepOnly(t, f.native)
	node := newPlannerEVMNode(f.seed.treasury)
	planner := f.planner(t, f.evmFamily(node))
	wallet, address := f.wallet(t)
	f.credit(t, wallet, f.native, "25")
	node.native[common.HexToAddress(address)] = ether(25)
	swept := func() bool { return len(rowsFrom(f.rows(t), wallet, "sweep")) == 1 }

	testutil.MustExec(t, f.db, `UPDATE chain_sweep_policies SET enabled = false WHERE chain_asset_id = ?`, f.native)
	if err := planner.Tick(ctx); err != nil || swept() {
		t.Fatalf("a pass over a row switched off: %v, rows %+v", err, f.rows(t))
	}
	if _, err := planner.RunNow(ctx, f.network); err != nil || swept() {
		t.Fatalf("Sweep now over a row switched off: %v, rows %+v", err, f.rows(t))
	}
	// The pass never reads an off asset, not only its write: no node call is spent pricing its wallets.
	if node.reads != 0 {
		t.Fatalf("passes over a row switched off priced its wallet %d times, want none", node.reads)
	}
	testutil.MustExec(t, f.db, `UPDATE chain_sweep_policies SET enabled = true WHERE chain_asset_id = ?`, f.native)
	if err := planner.Tick(ctx); err != nil || !swept() {
		t.Fatalf("a pass once the row is on again: %v, rows %+v", err, f.rows(t))
	}
}

// A node read that changes the asset's row first: a person's change landing while the pass prices its wallet.
type changingNode struct {
	*plannerEVMNode
	change func()
}

func (n changingNode) BalanceAtCanonicalHash(ctx context.Context, address common.Address, block common.Hash) (
	*big.Int, error,
) {
	n.change()
	return n.plannerEVMNode.BalanceAtCanonicalHash(ctx, address, block)
}

// The pass read the row, then a person changed it while the wallet was priced. The write holds the row FOR SHARE and
// finds it off or with other amounts, so nothing is queued at the old ones.
func TestARowChangedWhileItsWalletIsPricedQueuesNothing(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]string{
		"switched off": "enabled = false", "its minimum raised": "minimum_sweep_amount = 26",
		"its retain raised": "retain_amount = 1",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newPlannerFixture(t, evmPlannerSeed())
			node := newPlannerEVMNode(f.seed.treasury)
			wallet, address := f.wallet(t)
			f.credit(t, wallet, f.native, "25")
			node.native[common.HexToAddress(address)] = ether(25)
			family := f.evmFamily(node)
			family.Node = changingNode{plannerEVMNode: node, change: func() {
				testutil.MustExec(t, f.db, `UPDATE chain_sweep_policies SET `+change+` WHERE chain_asset_id = ?`, f.native)
			}}
			outcome, err := f.planner(t, family).RunNow(context.Background(), f.network)
			if err != nil || node.reads == 0 || len(rowsFrom(f.rows(t), wallet, "sweep")) != 0 ||
				outcome.Reasons[ReasonWaiting] != 1 {
				t.Fatalf("a row changed mid-pass: %+v (%v) after %d reads, rows %+v", outcome, err, node.reads, f.rows(t))
			}
		})
	}
}

// numeric keeps the scale an amount was written with: 1.0 plans what 1 does, and its write finds the row unchanged.
func TestAPolicyAmountPlansAlikeHoweverItIsWritten(t *testing.T) {
	t.Parallel()
	for _, amounts := range [][2]string{{"9", "1"}, {"9.0", "1.0"}, {"9.000", "1.00"}} {
		t.Run(amounts[0], func(t *testing.T) {
			t.Parallel()
			f := newPlannerFixture(t, evmPlannerSeed())
			f.policy(t, f.native, amounts[0], amounts[1])
			node := newPlannerEVMNode(f.seed.treasury)
			wallet, address := f.wallet(t)
			f.credit(t, wallet, f.native, "25")
			node.native[common.HexToAddress(address)] = ether(25)
			outcome, err := f.planner(t, f.evmFamily(node)).RunNow(context.Background(), f.network)
			// 25 less the retain of 1 and 21,000 gas at the quote's ceiling.
			swept := rowsFrom(f.rows(t), wallet, "sweep")
			if err != nil || len(swept) != 1 || swept[0].Atomic != "23999999999999580000" {
				t.Fatalf("a minimum of %s and a retain of %s: %+v (%v), rows %+v", amounts[0], amounts[1], outcome, err,
					f.rows(t))
			}
		})
	}
}

// A policy row the planner cannot read costs its own asset the pass, named in the log; the others are planned. Not
// parallel: it reads the default logger.
func TestAnUnreadablePolicySkipsItsOwnAsset(t *testing.T) {
	for name, minimum := range map[string]string{"not a number": "NaN", "finer than the token": "0.0000001"} {
		t.Run(name, func(t *testing.T) {
			var logs bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(previous) })
			f := newPlannerFixture(t, evmPlannerSeed())
			f.policy(t, f.token, minimum, "0")
			node := newPlannerEVMNode(f.seed.treasury)
			token, tokenAddress := f.wallet(t)
			f.credit(t, token, f.token, "9")
			node.tokens[common.HexToAddress(tokenAddress)] = units(9_000_000)
			native, nativeAddress := f.wallet(t)
			f.credit(t, native, f.native, "25")
			node.native[common.HexToAddress(nativeAddress)] = ether(25)
			if err := f.planner(t, f.evmFamily(node)).Tick(context.Background()); err != nil {
				t.Fatalf("one unreadable policy failed the tick: %v", err)
			}
			if rows := f.rows(t); len(rows) != 1 || len(rowsFrom(rows, native, "sweep")) != 1 {
				t.Fatalf("beside an unreadable token policy: rows %+v, want the native's sweep alone", rows)
			}
			if named := strings.Count(logs.String(), "asset_id="+f.token.String()); named != 1 {
				t.Fatalf("the skipped asset is named %d times in the log, want once:\n%s", named, logs.String())
			}
		})
	}
}

// Policies that cannot be read again fail the tick and Sweep now before any network is planned.
func TestAFailedPolicyRefreshFailsThePass(t *testing.T) {
	t.Parallel()
	ctx, failed := context.Background(), errors.New("the policies cannot be read")
	f := newPlannerFixture(t, evmPlannerSeed())
	node := newPlannerEVMNode(f.seed.treasury)
	wallet, address := f.wallet(t)
	f.credit(t, wallet, f.native, "25")
	node.native[common.HexToAddress(address)] = ether(25)
	planner, err := NewPlanner(f.runtime, func(context.Context) error { return failed }, "planner-test",
		map[uuid.UUID]Family{f.network: f.evmFamily(node)})
	if err != nil {
		t.Fatal(err)
	}
	if err := planner.Tick(ctx); !errors.Is(err, failed) {
		t.Fatalf("a tick whose policies cannot be read: %v", err)
	}
	if _, err := planner.RunNow(ctx, f.network); !errors.Is(err, failed) || node.reads != 0 || len(f.rows(t)) != 0 {
		t.Fatalf("Sweep now whose policies cannot be read: %v after %d reads, rows %+v", err, node.reads, f.rows(t))
	}
}

// Auto sweep plans a network once per interval, and not at all while off; Sweep now passes both.
func TestAnIntervalPacesAutoSweepButNotSweepNow(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newPlannerFixture(t, evmPlannerSeed())
	node := newPlannerEVMNode(f.seed.treasury)
	planner := f.planner(t, f.evmFamily(node))
	funded := func() uuid.UUID {
		wallet, address := f.wallet(t)
		f.credit(t, wallet, f.native, "25")
		node.native[common.HexToAddress(address)] = ether(25)
		return wallet
	}
	swept := func(wallet uuid.UUID) bool { return len(rowsFrom(f.rows(t), wallet, "sweep")) == 1 }
	testutil.MustExec(t, f.db, `INSERT INTO chain_sweep_switches (blockchain_id, enabled, interval_minutes, changed_by,
		change_reason) VALUES (?, true, 60, 'planner-test', 'pace')`, f.network)
	first := funded()
	if err := planner.Tick(ctx); err != nil || !swept(first) {
		t.Fatalf("the first pass under an interval: %v, rows %+v", err, f.rows(t))
	}
	second := funded()
	if err := planner.Tick(ctx); err != nil || swept(second) {
		t.Fatalf("a pass within the interval: %v, rows %+v", err, f.rows(t))
	}
	if _, err := planner.RunNow(ctx, f.network); err != nil || !swept(second) {
		t.Fatalf("Sweep now within the interval: %v, rows %+v", err, f.rows(t))
	}
	testutil.MustExec(t, f.db, `UPDATE chain_sweep_switches SET enabled = false, interval_minutes = NULL
		WHERE blockchain_id = ?`, f.network)
	third := funded()
	if err := planner.Tick(ctx); err != nil || swept(third) {
		t.Fatalf("a pass with auto sweep off: %v, rows %+v", err, f.rows(t))
	}
	if _, err := planner.RunNow(ctx, f.network); err != nil || !swept(third) {
		t.Fatalf("Sweep now with auto sweep off: %v, rows %+v", err, f.rows(t))
	}
}

// A node that does not answer never sets a wallet aside; a wallet that fails the same way of its own does, and
// is then skipped unread.
func TestOnlyAWalletsOwnRepeatedFailureSetsItAside(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newPlannerFixture(t, evmPlannerSeed())
	wallet, address := f.wallet(t)
	f.credit(t, wallet, f.native, "25")
	node := newPlannerEVMNode(f.seed.treasury)
	node.native[common.HexToAddress(address)] = ether(25)
	node.chainID = 1
	planner := f.planner(t, f.evmFamily(node))
	for range quarantine.Threshold + 1 {
		if err := planner.Tick(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if state := testutil.SetAsideState(t, f.db, quarantine.SweepItem, wallet); state != "none" {
		t.Fatalf("a node on another network counted against the wallet: %s", state)
	}
	node.chainID, node.code[common.HexToAddress(address)] = 11155111, true
	for range quarantine.Threshold {
		if err := planner.Tick(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if state := testutil.SetAsideState(t, f.db, quarantine.SweepItem, wallet); !strings.HasPrefix(state,
		"operator_attention/") {
		t.Fatalf("a delegated deposit failing every pass is %s, want set aside", state)
	}
	asked := node.prices
	outcome, err := planner.RunNow(ctx, f.network)
	if err != nil || outcome.Reasons[ReasonSetAside] != 1 || node.prices != asked || len(f.rows(t)) != 0 {
		t.Fatalf("a set-aside wallet: %+v (%v), asked %d more times", outcome, err, node.prices-asked)
	}
}
