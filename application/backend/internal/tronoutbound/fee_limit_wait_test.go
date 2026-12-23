package tronoutbound

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"math/big"
	"os"
	"strconv"
	"strings"
	"testing"

	tronaddress "github.com/devforth/fiatless/application/backend/internal/blockchains/tron/address"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	core "github.com/devforth/fiatless/application/backend/internal/proto/tron/core"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"gorm.io/gorm"
)

// USDT's two answers: the destination holds some, any other recipient is a new holder.
func usdtEnergy(destination string) func(string) Energy {
	return func(recipient string) Energy {
		if recipient == destination {
			return usdtIntoHolder
		}
		return usdtIntoNewHolder
	}
}

func (f adoptionFixture) usdtPayout(t *testing.T, prices *FeePrices) (trc20Payout, *treasuryNode) {
	t.Helper()
	token := f.seedTRC20Payout(t)
	f.park(t, f.withdrawalID)
	destination := f.text(t, `SELECT destination_address FROM withdrawals WHERE id = ?`, token.withdrawalID)
	return token, &treasuryNode{trx: plentySun, tokens: plentySun, prices: prices, energy: usdtEnergy(destination),
		factor: usdtFactor}
}

// The fee limits the payout's transactions carry, read from the signed bytes.
func (f adoptionFixture) signedFeeLimit(t *testing.T, withdrawalID string) string {
	t.Helper()
	rows, err := f.db.Raw(`SELECT signed_transaction_bytes FROM signed_transaction_intents
		WHERE withdrawal_id = ? ORDER BY signing_generation`, withdrawalID).Rows()
	if err != nil {
		t.Fatalf("read the signed transactions: %v", err)
	}
	defer rows.Close()
	var limits []string
	for rows.Next() {
		var wire []byte
		var signed core.Transaction
		if err := rows.Scan(&wire); err != nil || proto.Unmarshal(wire, &signed) != nil || signed.RawData == nil {
			t.Fatalf("decode a signed transaction: %v", err)
		}
		limits = append(limits, strconv.FormatInt(signed.RawData.FeeLimit, 10))
	}
	if len(limits) == 0 {
		return "-"
	}
	return strings.Join(limits, ",")
}

func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &logs
}

const heldFor = `SELECT COALESCE(EXTRACT(EPOCH FROM next_attempt_at - clock_timestamp())::bigint, 0)
	FROM withdrawals WHERE id = ?`

// As if each token was last priced longer ago than its price answers for.
func expireTokenPrices(worker *Worker) {
	worker.tokenPrices.Range(func(asset, last any) bool {
		worker.tokenPrices.Store(asset, tokenPrice{over: last.(tokenPrice).over})
		return true
	})
}

// At 210 sun a USDT payout to a new holder needs 27.8 TRX: signed at the 15 TRX default it burned that and failed. It
// waits unsigned and uncharged, said once, and pays at its own figure when the price falls.
func TestATronTokenPayoutPastItsFeeLimitWaitsUnsignedUntilThePriceFalls(t *testing.T) {
	f := newAdoptionFixture(t)
	prices := pricedAt(210)
	token, node := f.usdtPayout(t, &prices)
	logs := captureLogs(t)
	waiting := "queued/0/-/" + outbound.FeeAboveLimitCode + "/0"
	f.shippedWorker(t, node, func(worker *Worker) {
		for cycle := range 3 {
			if err := worker.ProcessNext(context.Background()); err != nil {
				t.Fatalf("cycle %d = %v, want the wait to fail no cycle", cycle, err)
			}
			if got := f.text(t, payoutRow, token.withdrawalID); got != waiting {
				t.Fatalf("cycle %d: the payout is %s, want %s", cycle, got, waiting)
			}
			mustExec(t, f.db, `UPDATE withdrawals SET next_attempt_at = clock_timestamp() WHERE id = ?`,
				token.withdrawalID)
		}
		if signed := f.signedFeeLimit(t, token.withdrawalID.String()); signed != "-" || node.sent != 0 {
			t.Fatalf("signed fee limits %s and sent %d, want nothing signed or sent", signed, node.sent)
		}
		if node.simulations != 1 {
			t.Fatalf("simulated %d transfers in three cycles, want the token priced once", node.simulations)
		}
		// What a claim says of the scanner, a recovery or an incident.
		if strings.Contains(logs.String(), "a payout waits") {
			t.Fatalf("the wait for the price was given another reason:\n%s", logs)
		}
		if strings.Count(logs.String(), "needs a fee limit above what this deployment may sign") != 1 ||
			!strings.Contains(logs.String(), "fee_limit_sun="+strconv.Itoa(132_499*210)) ||
			!strings.Contains(logs.String(), "raise TRON_OUTBOUND_FEE_LIMIT_SUN to at least fee_limit_sun") {
			t.Fatalf("three waits did not log once with the fee limit and the next step:\n%s", logs)
		}

		prices.EnergyPerUnit = 100
		expireTokenPrices(worker)
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("at 100 sun: %v", err)
		}
	})
	if got := f.text(t, payoutRow, token.withdrawalID); got != "broadcast/1/-/-/2" || node.sent != 1 {
		t.Fatalf("at 100 sun the payout is %s after %d sends, want broadcast on its first attempt", got, node.sent)
	}
	if signed := f.signedFeeLimit(t, token.withdrawalID.String()); signed != strconv.Itoa(132_499*100) {
		t.Fatalf("signed fee limit %s, want the new holder's 13,249,900", signed)
	}
	if held, _ := f.payoutFees(t, token.withdrawalID); held != "15.4" {
		t.Fatalf("fee held %s, want the 15.4 that covers the fee limit and its bandwidth", held)
	}
	if !strings.Contains(logs.String(), "fits its fee limit again") {
		t.Fatalf("the end of the wait was not logged:\n%s", logs)
	}
	runbook, err := os.ReadFile("../../../frontend/docs-site/operate/alerts/payouts.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, door := range []string{"## PayoutsOverTheFeeLimit {#payoutsoverthefeelimit}", "`" + outbound.FeeAboveLimitCode + "`",
		"TRON_OUTBOUND_FEE_LIMIT_SUN"} {
		if !bytes.Contains(runbook, []byte(door)) {
			t.Errorf("the Payouts alert page does not name %q", door)
		}
	}
}

// Claimed one by one, older token payouts would hold a younger payout back for as long as they wait.
func TestTokenPayoutsPastTheFeeLimitDoNotHoldBackThePayoutsBehindThem(t *testing.T) {
	t.Parallel()
	f := newAdoptionFixture(t)
	prices := pricedAt(210)
	token, node := f.usdtPayout(t, &prices)
	waiting := []uuid.UUID{token.withdrawalID}
	for range 6 {
		waiting = append(waiting, f.seedPayout(t, token.assetID, "7.5"))
	}
	cheap := f.seedPayoutOfToken(t, 0x55)
	node.cheap = cheap.contract
	younger := f.seedPayout(t, f.assetID, "0.5")
	f.runShipped(t, node, 2)
	for name, id := range map[string]uuid.UUID{"another token's": cheap.withdrawalID, "the TRX": younger} {
		if got := f.text(t, `SELECT status || '/' || attempt_count FROM withdrawals WHERE id = ?`,
			id); got != "broadcast/1" {
			t.Fatalf("%s younger payout is %s after two cycles, want broadcast/1", name, got)
		}
	}
	want := "queued/0/-/" + outbound.FeeAboveLimitCode + "/0"
	for _, id := range waiting {
		if got := f.text(t, payoutRow, id); got != want {
			t.Fatalf("the token payout %s is %s, want %s", id, got, want)
		}
	}
	if node.simulations != 4 {
		t.Fatalf("simulated %d transfers, want each token priced once and the other token's payout twice",
			node.simulations)
	}
	// Each reads to its merchant as every wait on the network does.
	api, err := repositories.NewSQLExternalAPIStore(f.db, f.networks(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	shown, err := api.GetWithdrawal(t.Context(), waiting[3])
	if err != nil || shown.WaitingReason == nil || *shown.WaitingReason != "network_unavailable" {
		t.Fatalf("a payout waiting for the price reads %v, %v, want network_unavailable", shown.WaitingReason, err)
	}
}

// The wait names only a payout that names nothing else and never a sweep, which prices its own fee; its end clears that
// name alone, a name an earlier process left included, and the token's payouts go out.
func TestAFallenPriceClearsTheWaitAndTheTokensPayoutsGoOut(t *testing.T) {
	t.Parallel()
	f := newSweepFixture(t)
	token := f.sweepableToken(t)
	wallet, deposit := f.depositWallet(t, 3)
	sweep := f.sweep(t, f.db, sweepRow{asset: token.assetID, wallet: wallet, address: deposit, amount: "5",
		maxFee: tokenSweepCapSun})
	f.park(t, f.withdrawalID)
	due, fresh, short := f.seedPayout(t, token.assetID, "7.5"), f.seedPayout(t, token.assetID, "7.5"),
		f.seedPayout(t, token.assetID, "7.5")
	mustExec(t, f.db, `UPDATE withdrawals SET last_error = ?, last_error_at = clock_timestamp() WHERE id = ?`,
		treasuryHeldBackCode, short)
	f.park(t, short)
	f.park(t, fresh)
	names := func() string {
		var of []string
		for _, id := range []uuid.UUID{due, fresh, short, sweep} {
			of = append(of, f.text(t, `SELECT COALESCE(last_error, '-') FROM withdrawals WHERE id = ?`, id))
		}
		return strings.Join(of, ",")
	}
	prices := pricedAt(210)
	node := &treasuryNode{trx: plentySun, tokens: plentySun, prices: &prices, factor: usdtFactor,
		energy: func(string) Energy { return usdtIntoNewHolder }}
	over := outbound.FeeAboveLimitCode + "," + outbound.FeeAboveLimitCode + "," + treasuryHeldBackCode + ",-"
	f.shippedWorker(t, node, func(worker *Worker) {
		f.cycle(t, worker, 2)
		if got := names(); got != over {
			t.Fatalf("over the limit the payouts and the sweep name %s, want %s", got, over)
		}
		prices.EnergyPerUnit = 100
		f.cycle(t, worker, 1)
		if got := names(); got != over || node.simulations != 1 {
			t.Fatalf("before the price is asked again they name %s after %d simulations, want %s after one", got,
				node.simulations, over)
		}
	})
	// Another process, whose first price fits.
	f.shippedWorker(t, node, func(worker *Worker) { f.cycle(t, worker, 1) })
	if got, want := names(), "-,-,"+treasuryHeldBackCode+",-"; got != want {
		t.Fatalf("once the price fits they name %s, want %s", got, want)
	}
	if got := f.scalar(t, `SELECT count(*) FROM withdrawals WHERE chain_asset_id = ? AND status = 'broadcast'`,
		token.assetID); got != 1 {
		t.Fatalf("%d of the token's payouts went out on the cycle that found the price fits, want one", got)
	}
}

// The node stops answering the price of a token that was over the limit: nothing is held on what it said before, and
// the payout its own check then claims is refunded.
func TestATokenWhosePriceGoesUnansweredIsNotHeld(t *testing.T) {
	t.Parallel()
	f := newAdoptionFixture(t)
	prices := pricedAt(210)
	token, node := f.usdtPayout(t, &prices)
	unavailable := errors.New("rpc error: code = Unavailable desc = connection refused")
	f.shippedWorker(t, node, func(worker *Worker) {
		f.cycle(t, worker, 1)
		if got, want := f.text(t, payoutRow, token.withdrawalID), "queued/0/-/"+outbound.FeeAboveLimitCode+"/0"; got != want {
			t.Fatalf("premise: the payout is %s, want %s", got, want)
		}
		expireTokenPrices(worker)
		node.pricesErr = unavailable
		if err := worker.ProcessNext(context.Background()); !errors.Is(err, unavailable) {
			t.Fatalf("the cycle = %v, want the node's silence reported", err)
		}
		if got := f.text(t, payoutRow, token.withdrawalID); got != "queued/0/-/rpc_estimate_failed/0" {
			t.Fatalf("the payout is %s, want its own check's queued/0/-/rpc_estimate_failed/0", got)
		}
	})
}

func (f adoptionFixture) seedPayoutTo(t *testing.T, assetID uuid.UUID, destination string) uuid.UUID {
	t.Helper()
	payout := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id, amount, destination_type,
			destination_address, fee_policy, status, next_attempt_at, requested_by, created_at, updated_at, external_id
		) VALUES (?, ?, ?, 7.5, 'address', ?, 'normal', 'queued', now(), 'tron-treasury-test', clock_timestamp(),
			clock_timestamp(), gen_random_uuid()::text)`, payout, f.blockchainID, assetID, destination)
	return payout
}

// A destination that alone costs past the limit waits by itself: the token's payouts elsewhere still go out.
func TestAPayoutWhoseDestinationAloneIsPastTheFeeLimitWaitsAlone(t *testing.T) {
	t.Parallel()
	f := newAdoptionFixture(t)
	token, node := f.usdtPayout(t, nil)
	dear := f.text(t, `SELECT destination_address FROM withdrawals WHERE id = ?`, token.withdrawalID)
	raw := append([]byte{0x41}, bytes.Repeat([]byte{0x44}, 20)...)
	elsewhere, err := tronaddress.NewTronAddressFromBytes(raw)
	if err != nil {
		t.Fatal(err)
	}
	next := f.seedPayoutTo(t, token.assetID, elsewhere.String())
	holder := usdtEnergy(elsewhere.String())
	node.energy = func(recipient string) Energy {
		if recipient == dear {
			return Energy{Used: 200_000}
		}
		return holder(recipient)
	}
	f.shippedWorker(t, node, func(worker *Worker) {
		f.cycle(t, worker, 2)
		expireTokenPrices(worker)
		f.seedPayoutTo(t, token.assetID, elsewhere.String())
		f.cycle(t, worker, 1)
	})
	// Its own check named it: the token's price, asked again while its payouts fit, leaves that name and its retry.
	if got, want := f.text(t, payoutRow, token.withdrawalID), "queued/0/-/"+outbound.FeeAboveLimitCode+"/0"; got != want {
		t.Fatalf("the dear destination's payout is %s, want %s", got, want)
	}
	if waits := f.scalar(t, heldFor, token.withdrawalID); waits <= 0 {
		t.Fatalf("the dear destination's payout waits %d s after another paid, want its retry", waits)
	}
	if got := f.text(t, `SELECT status || '/' || attempt_count FROM withdrawals WHERE id = ?`, next); got != "broadcast/1" {
		t.Fatalf("the token's payout elsewhere is %s, want broadcast/1", got)
	}
}

// The hold covers the fee limit and the bandwidth burned beside it, at today's bandwidth price, and the configured fee
// limit caps it under any hold.
func TestATronTokenPayoutLeavesItsHoldTodaysBandwidth(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		energyPrice, bandwidth, hold int64
		want                         string
	}{
		// 14,972,387 sun of energy: under the 15 TRX default, over 15.4 TRX less 500 bytes' worth.
		"1000 sun a byte":            {113, 1_000, 15_400_000, "broadcast/1"},
		"1250 sun a byte":            {113, 1_250, 15_400_000, "queued/0"},
		"a hold above the fee limit": {114, 1_000, 20_000_000, "queued/0"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newAdoptionFixture(t)
			prices := pricedAt(test.energyPrice)
			prices.BandwidthPerByte = test.bandwidth
			token, node := f.usdtPayout(t, &prices)
			config := witnessed(shippedTaskConfig(t).WorkerConfig(f.blockchainID))
			config.MaximumFeeSun = big.NewInt(test.hold)
			testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
				store, err := NewStore(runtime)
				if err != nil {
					t.Fatal(err)
				}
				worker, err := NewWorker(store, node, f.signer, config)
				if err != nil {
					t.Fatal(err)
				}
				f.cycle(t, worker, 1)
			})
			if got := f.text(t, `SELECT status || '/' || attempt_count FROM withdrawals WHERE id = ?`,
				token.withdrawalID); got != test.want {
				t.Fatalf("the payout is %s, want %s", got, test.want)
			}
		})
	}
}

// At 210 sun USDD, at factor 0 and in its own context, signs one period's rise and pays, as does a token read at 1.0;
// the same transfers calling another contract, or charged above the factor read, are priced at the highest and wait.
func TestATokenPayoutPricedAtItsOwnFactorPaysWhereTheHighestWouldWait(t *testing.T) {
	t.Parallel()
	// USDD's base at 1.0, its penalty equal to it.
	atOne := func(energy Energy) Energy { return Energy{Used: 2 * energy.Used, Penalty: energy.Used} }
	for name, test := range map[string]struct {
		factor       int64
		holder, held Energy
		want, signed string
	}{
		"in its own context": {0, usddIntoHolder, usddIntoNewHolder, "broadcast/1", strconv.Itoa(33_788 * 210)},
		// 27,723 at 2.4 is 66,536, and 1,040 more.
		"at the factor read": {10_000, atOne(usddIntoHolder), atOne(usddIntoNewHolder), "broadcast/1",
			strconv.Itoa(67_576 * 210)},
		"charged above the factor read": {0, atOne(usddIntoHolder), atOne(usddIntoNewHolder), "queued/0", "-"},
		"calling elsewhere": {0, usddIntoHolder, Energy{Used: usddIntoNewHolder.Used, Foreign: true}, "queued/0",
			"-"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newAdoptionFixture(t)
			prices := pricedAt(210)
			token, node := f.usdtPayout(t, &prices)
			destination := f.text(t, `SELECT destination_address FROM withdrawals WHERE id = ?`, token.withdrawalID)
			node.factor = test.factor
			node.energy = func(recipient string) Energy {
				if recipient == destination {
					return test.holder
				}
				return test.held
			}
			f.runShipped(t, node, 1)
			if got := f.text(t, `SELECT status || '/' || attempt_count FROM withdrawals WHERE id = ?`,
				token.withdrawalID); got != test.want {
				t.Fatalf("the payout is %s, want %s", got, test.want)
			}
			if signed := f.signedFeeLimit(t, token.withdrawalID.String()); signed != test.signed {
				t.Fatalf("signed fee limit %s, want %s", signed, test.signed)
			}
		})
	}
}

// A token that refuses a fresh address keeps the destination's figure and one more write from zero.
func TestATronTokenThatRefusesANewHolderSignsItsOwnFigureAndAWriteFromZero(t *testing.T) {
	t.Parallel()
	f := newAdoptionFixture(t)
	token, node := f.usdtPayout(t, nil)
	destination := f.text(t, `SELECT destination_address FROM withdrawals WHERE id = ?`, token.withdrawalID)
	node.energy = func(string) Energy { return Energy{Used: 40_000, Penalty: 30_000} }
	node.simulate = func(recipient string) error {
		if recipient != destination {
			return errTokenRevert
		}
		return nil
	}
	f.runShipped(t, node, 1)
	// The token's price is refused too, and holds nothing.
	if signed := f.signedFeeLimit(t, token.withdrawalID.String()); signed != strconv.Itoa(111_719*100) ||
		len(node.recipients) != 3 || node.recipients[2] == destination {
		t.Fatalf("signed fee limit %s after simulating to %v, want 11,171,900 after a new holder's refusal",
			signed, node.recipients)
	}
}

// The fresh-address simulation or the prices the node does not answer: back-pressure, refunded, then paid.
func TestAnUnansweredFeeLimitReadSpendsNoAttempt(t *testing.T) {
	t.Parallel()
	unavailable := errors.New("rpc error: code = Unavailable desc = connection refused")
	for name, silence := range map[string]func(*treasuryNode, string){
		"the new holder's simulation": func(node *treasuryNode, destination string) {
			node.simulate = func(recipient string) error {
				if recipient != destination {
					return unavailable
				}
				return nil
			}
		},
		"the chain parameters":      func(node *treasuryNode, _ string) { node.pricesErr = unavailable },
		"the token's energy factor": func(node *treasuryNode, _ string) { node.factorErr = unavailable },
	} {
		t.Run(name, func(t *testing.T) {
			f := newAdoptionFixture(t)
			token, node := f.usdtPayout(t, nil)
			silence(node, f.text(t, `SELECT destination_address FROM withdrawals WHERE id = ?`, token.withdrawalID))
			f.shippedWorker(t, node, func(worker *Worker) {
				if err := worker.ProcessNext(context.Background()); !errors.Is(err, unavailable) {
					t.Fatalf("the cycle = %v, want the node's silence reported", err)
				}
			})
			if got := f.text(t, payoutRow, token.withdrawalID); got != "queued/0/-/rpc_estimate_failed/0" {
				t.Fatalf("the payout is %s, want queued/0/-/rpc_estimate_failed/0", got)
			}
			node.simulate, node.pricesErr, node.factorErr = nil, nil, nil
			mustExec(t, f.db, `UPDATE withdrawals SET next_attempt_at = clock_timestamp() WHERE id = ?`,
				token.withdrawalID)
			f.runShipped(t, node, 1)
			if got := f.text(t, `SELECT status || '/' || attempt_count FROM withdrawals WHERE id = ?`,
				token.withdrawalID); got != "broadcast/1" {
				t.Fatalf("once answered the payout is %s, want broadcast/1", got)
			}
		})
	}
}
