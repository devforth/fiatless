package sweeps

import (
	"bytes"
	"context"
	"log/slog"
	"math/big"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
)

// count wallets requesting assets, in the order a pass enrols them: by deposit wallet id.
func (f *plannerFixture) orderedWallets(t *testing.T, count int, assets ...uuid.UUID) ([]uuid.UUID, []string) {
	t.Helper()
	type made struct {
		id      uuid.UUID
		address string
	}
	wallets := make([]made, count)
	for i := range wallets {
		wallets[i].id, wallets[i].address = f.wallet(t, assets...)
	}
	slices.SortFunc(wallets, func(a, b made) int { return bytes.Compare(a.id[:], b.id[:]) })
	ids, addresses := make([]uuid.UUID, count), make([]string, count)
	for i, wallet := range wallets {
		ids[i], addresses[i] = wallet.id, wallet.address
	}
	return ids, addresses
}

// A Solana node showing each wallet's credited deposit of 9 of the token.
func (f *plannerFixture) splDeposits(t *testing.T, wallets []uuid.UUID, addresses []string) *plannerSolanaNode {
	t.Helper()
	node := &plannerSolanaNode{fakeSolanaNode: fakeSolanaNode{reference: f.seed.reference},
		lamports: map[string]*big.Int{}, tokens: map[string]*big.Int{}, frozen: map[string]bool{}}
	for i, wallet := range wallets {
		f.credit(t, wallet, f.token, "9")
		node.tokens[addresses[i]] = units(9_000_000)
	}
	return node
}

// The issuer's freeze of one deposit's token account answers that wallet token_refused, and the pass goes on: the
// wallet enrolled before it or after it sweeps.
func TestAFrozenSolanaTokenAccountIsItsWalletsVerdictAndTheOthersSweep(t *testing.T) {
	t.Parallel()
	for name, frozen := range map[string]int{"the smaller id frozen": 0, "the larger id frozen": 1} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newPlannerFixture(t, solanaPlannerSeed())
			wallets, addresses := f.orderedWallets(t, 2, f.token)
			node := f.splDeposits(t, wallets, addresses)
			node.frozen[addresses[frozen]] = true
			outcome, err := f.planner(t, f.solanaFamily(node)).RunNow(context.Background(), f.network)
			verdict, rows := f.verdict(t, wallets[frozen], f.token), f.rows(t)
			if err != nil || len(outcome.Queued) != 1 || outcome.Reasons[ReasonTokenRefused] != 1 ||
				verdict != string(VerdictTokenRefused) || len(rows) != 1 ||
				len(rowsFrom(rows, wallets[1-frozen], "sweep")) != 1 {
				t.Fatalf("%s: %+v (%v), the frozen wallet's verdict %q, rows %+v", name, outcome, err, verdict, rows)
			}
		})
	}
}

// A freeze held over many passes stops none of them: the frozen wallet answers token_refused each time its verdict
// lapses, and a deposit that arrives later at another wallet sweeps.
func TestAFreezeHeldOverManyPassesStopsNone(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newPlannerFixture(t, solanaPlannerSeed())
	wallets, addresses := f.orderedWallets(t, 3, f.token)
	node := f.splDeposits(t, wallets[:2], addresses[:2])
	node.frozen[addresses[0]] = true
	planner := f.planner(t, f.solanaFamily(node), WithQuietPeriod(time.Millisecond))
	var last time.Time
	for pass := range 6 {
		if pass == 3 {
			f.credit(t, wallets[2], f.token, "9")
			node.tokens[addresses[2]] = units(9_000_000)
		}
		// Past the quiet period: the frozen wallet's verdict no longer holds it.
		time.Sleep(5 * time.Millisecond)
		if err := planner.Tick(ctx); err != nil {
			t.Fatal(err)
		}
		var decided time.Time
		if err := f.db.Raw(`SELECT decided_at FROM sweep_verdicts WHERE deposit_wallet_id = ? AND chain_asset_id = ?
			AND verdict = ?`, wallets[0], f.token, string(VerdictTokenRefused)).Row().Scan(&decided); err != nil ||
			!decided.After(last) {
			t.Fatalf("pass %d: the frozen wallet was not answered again: decided %v after %v (%v)", pass, decided,
				last, err)
		}
		last = decided
	}
	rows := f.rows(t)
	if len(rows) != 2 || len(rowsFrom(rows, wallets[1], "sweep")) != 1 ||
		len(rowsFrom(rows, wallets[2], "sweep")) != 1 {
		t.Fatalf("after six passes under the freeze: rows %+v, want the two others swept", rows)
	}
}

// A wallet swept empty, then frozen once its zero_balance verdict lapsed, is asked again: it answers token_refused,
// and a later deposit at the wallet enrolled after it sweeps.
func TestAnEmptiedWalletFrozenAfterItsVerdictLapsedStopsNoPass(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newPlannerFixture(t, solanaPlannerSeed())
	wallets, addresses := f.orderedWallets(t, 2, f.token)
	f.credit(t, wallets[0], f.token, "9")
	f.credit(t, wallets[0], f.token, "-9")
	node := f.splDeposits(t, nil, nil)
	planner := f.planner(t, f.solanaFamily(node))
	if err := planner.Tick(ctx); err != nil || f.verdict(t, wallets[0], f.token) != string(VerdictZeroBalance) {
		t.Fatalf("the emptied wallet: verdict %q (%v)", f.verdict(t, wallets[0], f.token), err)
	}
	node.frozen[addresses[0]] = true
	testutil.MustExec(t, f.db, `UPDATE sweep_verdicts SET decided_at = decided_at - interval '30 days'
		WHERE deposit_wallet_id = ?`, wallets[0])
	f.credit(t, wallets[1], f.token, "9")
	node.tokens[addresses[1]] = units(9_000_000)
	outcome, err := planner.RunNow(ctx, f.network)
	if err != nil || len(rowsFrom(f.rows(t), wallets[1], "sweep")) != 1 ||
		f.verdict(t, wallets[0], f.token) != string(VerdictTokenRefused) {
		t.Fatalf("a later deposit behind an emptied frozen wallet: %+v (%v), verdict %q, rows %+v", outcome, err,
			f.verdict(t, wallets[0], f.token), f.rows(t))
	}
}

// While the treasury's own token account for the mint cannot receive it, none of the token's wallets is read or held:
// the asset answers treasury_refuses, records nothing, and the pass after it thaws sweeps them.
func TestAFrozenSolanaTreasuryTokenAccountHoldsTheTokenAsTheTreasurys(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newPlannerFixture(t, solanaPlannerSeed())
	wallets, addresses := f.orderedWallets(t, 1, f.token)
	node := f.splDeposits(t, wallets, addresses)
	node.frozen[f.seed.treasury] = true
	planner := f.planner(t, f.solanaFamily(node))
	outcome, err := planner.RunNow(ctx, f.network)
	if err != nil || len(outcome.Queued) != 0 || outcome.Reasons[ReasonTreasuryRefuses] != 1 ||
		outcome.Reasons[ReasonWaiting] != 0 || node.tokenReads != 0 || f.verdict(t, wallets[0], f.token) != "" ||
		f.count(t, `SELECT count(*) FROM treasury_transfer_refusals WHERE chain_asset_id = ?`, f.token) != 0 {
		t.Fatalf("a frozen treasury token account: %+v (%v) after %d wallet reads", outcome, err, node.tokenReads)
	}
	node.frozen[f.seed.treasury] = false
	if outcome, err = planner.RunNow(ctx, f.network); err != nil || len(outcome.Queued) != 1 {
		t.Fatalf("once the treasury's account thaws: %+v (%v)", outcome, err)
	}
}

// An XRPL account the ledger credited but the node does not show is the node behind for that wallet alone: it waits
// with no verdict, and the pass goes on to the wallet after it.
func TestAnXRPLAccountTheNodeDoesNotShowWaitsAlone(t *testing.T) {
	t.Parallel()
	f := newPlannerFixture(t, xrplPlannerSeed())
	wallets, addresses := f.orderedWallets(t, 2, f.native)
	for _, wallet := range wallets {
		f.credit(t, wallet, f.native, "25")
	}
	node := &plannerXRPLNode{reference: f.seed.reference, accounts: map[string]XRPLAccount{
		addresses[1]:    {BalanceDrops: 25_000_000, ReserveBaseDrops: 1_000_000, ReserveIncrementDrops: 200_000},
		f.seed.treasury: {BalanceDrops: 50_000_000}}}
	outcome, err := f.planner(t, f.xrplFamily(node)).RunNow(context.Background(), f.network)
	if err != nil || outcome.Reasons[ReasonWaiting] != 1 || f.verdict(t, wallets[0], f.native) != "" ||
		len(rowsFrom(f.rows(t), wallets[1], "sweep")) != 1 {
		t.Fatalf("a credited account the node does not show: %+v (%v), rows %+v", outcome, err, f.rows(t))
	}
}

// The token_refused verdict names its wallet in the log, so the operator finds which address the issuer froze. Not
// parallel: it reads the default logger.
func TestATokenRefusedVerdictNamesItsWalletInTheLog(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	f := newPlannerFixture(t, solanaPlannerSeed())
	wallets, addresses := f.orderedWallets(t, 2, f.token)
	node := f.splDeposits(t, wallets, addresses)
	node.frozen[addresses[0]] = true
	if _, err := f.planner(t, f.solanaFamily(node)).RunNow(context.Background(), f.network); err != nil {
		t.Fatal(err)
	}
	var named []string
	for line := range strings.Lines(logs.String()) {
		if strings.Contains(line, "level=WARN") && strings.Contains(line, "deposit_wallet_id="+wallets[0].String()) &&
			strings.Contains(line, "address="+addresses[0]) && strings.Contains(line, "asset_id="+f.token.String()) {
			named = append(named, line)
		}
	}
	if len(named) != 1 || strings.Contains(logs.String(), "waits for the node") {
		t.Fatalf("the log names the frozen wallet in %d WARN lines, want 1:\n%s", len(named), logs.String())
	}
}
