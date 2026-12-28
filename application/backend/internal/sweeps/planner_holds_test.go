package sweeps

import (
	"context"
	"errors"
	"math/big"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// While a payment waits for the shop's answer nothing at its address moves: no sweep of its coin or of another, and no
// gas for one. The setting is off here, so only the hold's row decides. A release lets the address sweep again.
func TestAHeldPaymentKeepsItsAddressUnsweptUntilItsRelease(t *testing.T) {
	t.Parallel()
	for _, seed := range []plannerSeed{evmPlannerSeed(), tronPlannerSeed(), solanaPlannerSeed(), xrplPlannerSeed()} {
		t.Run(seed.name, func(t *testing.T) {
			t.Parallel()
			f := newPlannerFixture(t, seed)
			held, address := f.wallet(t)
			free, freeAddress := f.wallet(t)
			scale := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(seed.nativeDecimals)), nil)
			scale.Mul(scale, big.NewInt(25))
			f.credit(t, free, f.native, "25")
			testutil.HoldPayment(t, f.db, f.credit(t, held, f.native, "25"), held, f.native)
			native, tokens := map[string]*big.Int{address: scale, freeAddress: scale}, map[string]*big.Int{}
			assets := 1
			if f.token != uuid.Nil {
				f.credit(t, held, f.token, "9")
				tokens[address], assets = units(9_000_000), 2
			}
			family := f.family(native, tokens)
			if err := f.planner(t, family).Tick(context.Background()); err != nil {
				t.Fatal(err)
			}
			if rows := f.rows(t); len(rows) != 1 || *rows[0].Wallet != free {
				t.Fatalf("the pass queued %+v, want the free address's sweep alone", rows)
			}
			outcome, err := f.planner(t, family).RunNow(context.Background(), f.network)
			if err != nil || len(outcome.Queued) != 0 || outcome.Reasons[ReasonPaymentWaits] != assets {
				t.Fatalf("Sweep now queued %v for %v (%v), want nothing and payment_waits %d", outcome.Queued,
					outcome.Reasons, err, assets)
			}
			testutil.MustExec(t, f.db, `UPDATE payment_holds SET status = 'released', answered_at = clock_timestamp()`)
			if err := f.planner(t, family).Tick(context.Background()); err != nil {
				t.Fatal(err)
			}
			if swept := rowsFrom(f.rows(t), held, "sweep"); len(swept) != 1 {
				t.Fatalf("after the release the address has the sweeps %+v, want one", swept)
			}
		})
	}
}

// A held token at an address with no gas: neither the sweep nor the top-up it would wait for is queued.
func TestAHeldPaymentsAddressGetsNoGas(t *testing.T) {
	t.Parallel()
	for _, seed := range []plannerSeed{evmPlannerSeed(), tronPlannerSeed()} {
		t.Run(seed.name, func(t *testing.T) {
			t.Parallel()
			f := newPlannerFixture(t, seed)
			held, address := f.wallet(t)
			payment := f.credit(t, held, f.token, "9")
			testutil.HoldPayment(t, f.db, payment, held, f.token)
			family := f.family(map[string]*big.Int{}, map[string]*big.Int{address: units(9_000_000)})
			if err := f.planner(t, family).Tick(context.Background()); err != nil {
				t.Fatal(err)
			}
			if rows := f.rows(t); len(rows) != 0 {
				t.Fatalf("the pass queued %+v for a held payment's address, want nothing", rows)
			}
		})
	}
}

// A payment a reorg took holds nothing: the rest of its address sweeps. Once it is on chain again it holds, confirmed
// or not yet.
func TestAHoldLastsWhileItsPaymentIsOnChain(t *testing.T) {
	t.Parallel()
	f := newPlannerFixture(t, tronPlannerSeed())
	f.sweepOnly(t, f.token)
	wallet, address := f.wallet(t)
	f.credit(t, wallet, f.token, "4")
	payment := f.credit(t, wallet, f.token, "5")
	testutil.HoldPayment(t, f.db, payment, wallet, f.token)
	family := f.family(map[string]*big.Int{address: units(1_000_000_000)}, map[string]*big.Int{address: units(9_000_000)})
	in := func(state string) {
		t.Helper()
		testutil.WithTriggersDisabled(t, f.db, "chain_transactions", func(tx *gorm.DB) {
			testutil.MustExec(t, tx, `UPDATE chain_transactions SET `+state+`, confirmed_at = NULL,
				current_confirmation_count = 0, remaining_confirmation_count = 1, progress_percent = 0 WHERE id = ?`, payment)
		})
	}
	in("state = 'detected'")
	if outcome, err := f.planner(t, family).RunNow(context.Background(), f.network); err != nil ||
		len(outcome.Queued) != 0 || outcome.Reasons[ReasonPaymentWaits] != 1 {
		t.Fatalf("beside a held payment that confirms again the pass queued %v for %v (%v), want payment_waits",
			outcome.Queued, outcome.Reasons, err)
	}
	in(`state = 'reverted', reverted_at = clock_timestamp(), inclusion_block_id = NULL, inclusion_position = NULL,
		inclusion_block_hash = NULL`)
	if _, err := f.planner(t, family).RunNow(context.Background(), f.network); err != nil {
		t.Fatal(err)
	}
	if rows := f.rows(t); len(rows) != 1 || rows[0].Atomic != "4000000" {
		t.Fatalf("beside a held payment a reorg took the pass queued %+v, want the other payment's 4", rows)
	}
}

// Prices as the family does, then waits: the rest of its page or a slow node between a price and its write.
type slowFamily struct {
	Family
	priced, goOn chan struct{}
}

func (s slowFamily) Price(ctx context.Context, candidate Candidate) (Plan, error) {
	plan, err := s.Family.Price(ctx, candidate)
	s.priced <- struct{}{}
	<-s.goOn
	return plan, err
}

// Two passes price the same 100 USDT. The first queues them, they are swept, and the next 100 confirm held. The second
// pass then writes its old plan, and the claim ends it unsigned.
func TestAStalePlanDoesNotTakeTheNextPaymentThatIsHeld(t *testing.T) {
	t.Parallel()
	f := newPlannerFixture(t, tronPlannerSeed())
	f.sweepOnly(t, f.token)
	deposit, address := f.wallet(t)
	f.credit(t, deposit, f.token, "100")
	node := newPlannerTronNode()
	node.trx[address], node.tokens[address] = big.NewInt(1_000_000_000), big.NewInt(100_000_000)
	slow := slowFamily{Family: f.tronFamily(node), priced: make(chan struct{}), goOn: make(chan struct{})}
	second := make(chan error, 1)
	go func() {
		_, err := f.planner(t, slow).RunNow(context.Background(), f.network)
		second <- err
	}()
	<-slow.priced
	if _, err := f.planner(t, f.tronFamily(node)).RunNow(context.Background(), f.network); err != nil {
		t.Fatal(err)
	}
	first := f.rows(t)
	if len(first) != 1 || first[0].Atomic != "100000000" {
		t.Fatalf("premise: the first pass queued %+v, want the 100", first)
	}
	debit := f.credit(t, deposit, f.token, "-100")
	testutil.WithTriggersDisabled(t, f.db, "withdrawals", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			UPDATE withdrawals SET status = 'confirmed', broadcast_at = clock_timestamp(), next_attempt_at = NULL,
			       tx_hash = debit.tx_hash, chain_transaction_id = debit.id, completed_at = clock_timestamp()
			  FROM chain_transactions AS debit WHERE debit.id = ? AND withdrawals.id = ?`, debit, first[0].ID)
	})
	testutil.HoldPayment(t, f.db, f.credit(t, deposit, f.token, "100"), deposit, f.token)
	close(slow.goOn)
	if err := <-second; err != nil {
		t.Fatal(err)
	}
	if queued := f.count(t, `SELECT count(*) FROM withdrawals WHERE status = 'queued'`); queued != 1 {
		t.Fatalf("premise: %d sweeps are queued by the old plan, want 1", queued)
	}

	lane, err := outbound.NewStore(f.db, outbound.Lane{Name: "tron", Namespace: "tron", Protocol: "tron"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lane.Claim(t.Context(), "holds-test", []uuid.UUID{f.network}, time.Minute,
		outbound.ClaimOptions{Sweeps: true}, func(tx *gorm.DB, lease outbound.Lease) error {
			var amount []string
			if err := tx.Raw(`SELECT withdrawal.amount::text`+outbound.ExecutionSource(""),
				outbound.ExecutionArgs(lease)...).Scan(&amount).Error; err != nil || len(amount) == 1 {
				return err
			}
			return outbound.ErrNotAdmitted
		}); !errors.Is(err, outbound.ErrNoWork) {
		t.Fatalf("the claim of the old plan's sweep = %v, want it ended", err)
	}
	if ended := f.count(t, `SELECT count(*) FROM withdrawals WHERE status = 'failed' AND failure_code = ?`,
		outbound.SweepNotAdmittedCode); ended != 1 {
		t.Fatalf("%d sweeps ended as %s, want the old plan's", ended, outbound.SweepNotAdmittedCode)
	}
}
