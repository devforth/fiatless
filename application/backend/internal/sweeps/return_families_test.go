package sweeps

import (
	"context"
	"fmt"
	"math/big"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/solanaoutbound"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
)

const (
	solanaShopAddress = "3n1mGMhVXfgCLZrLTGDFrPeqZKgNBiRLpvSEVh4ANHrY"
	xrplShopAddress   = "rN7n7otQDd6FczFgLdSqtcsAUxDkw6fzRH"
)

// A Solana token account beside the associated one holds the rest of the owner's tokens.
type scatteredSolanaNode struct {
	*plannerSolanaNode
	held *big.Int
}

func (n scatteredSolanaNode) SPLBalanceHeld(context.Context, string, string) (*big.Int, error) {
	return n.held, nil
}

// The one send the pass queued: what it moves and its fee's ceiling, both atomic.
func (f *plannerFixture) requireSend(t *testing.T, asset uuid.UUID, to, amount, maxFee string) {
	t.Helper()
	rows := f.rows(t)
	if len(rows) != 1 || rows[0].Asset != asset || rows[0].Destination != to || rows[0].Atomic != amount ||
		rows[0].MaxFee == nil || *rows[0].MaxFee != maxFee {
		t.Fatalf("the pass queued %+v, want one send of %s to %s with a ceiling of %s", rows, amount, to, maxFee)
	}
}

// SOL leaves whole, the treasury paying the fee, unless the customer's address would keep something under the node's
// rent-exempt minimum: then it keeps the minimum, lamports the ledger has not confirmed yet counted.
func TestASolanaSendLeavesItsAddressNothingOrTheMinimum(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		// Lamports of other payments at the address, and those at the head beyond what the ledger confirmed.
		other, arrived int64
		minimum        uint64
		want           string
	}{
		"nothing else is there":             {minimum: 890_880, want: "1000000000"},
		"the rest is under the minimum":     {other: 500_000, minimum: 890_880, want: "999609120"},
		"the rest is the minimum":           {other: 890_880, minimum: 890_880, want: "1000000000"},
		"the rest is over a lower minimum":  {other: 500_000, minimum: 329_600, want: "1000000000"},
		"the rest is under a lower minimum": {other: 300_000, minimum: 329_600, want: "999970400"},
		"a lamport arrived since":           {arrived: 1, minimum: 890_880, want: "999109121"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newPlannerFixture(t, solanaPlannerSeed())
			testutil.MustExec(t, f.db, `UPDATE chain_sweep_policies SET enabled = false`)
			wallet, address := f.wallet(t)
			if test.other > 0 {
				f.credit(t, wallet, f.native, fmt.Sprintf("0.%09d", test.other))
			}
			head := big.NewInt(1_000_000_000 + test.other + test.arrived)
			payment := f.heldPayment(t, wallet, f.native, "1")
			f.sendTo(t, payment, solanaShopAddress)
			f.tick(t, f.solanaFamily(&plannerSolanaNode{reference: f.seed.reference, lamports: map[string]*big.Int{address: head},
				treasury: &solanaoutbound.TreasuryBalance{Lamports: 1_000_000_000_000, RentExemptLamports: test.minimum}}))
			f.requireSend(t, f.native, solanaShopAddress, test.want, "10000")
		})
	}
}

// A token's send may always pay for the opening of the shop's token account; the treasury's own account of the token
// is not asked about. It takes the payment out of the associated account, whatever lies in the owner's others.
func TestASolanaTokenSendMayOpenTheShopsAccount(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		associated int64
		frozen     bool
		want       string
	}{
		"all in the associated account":       {associated: 100, want: "50000000"},
		"some of the rest in another account": {associated: 60, want: "50000000"},
		"some of the payment in another one":  {associated: 30, want: "30000000"},
		"the customer's account is frozen":    {associated: 100, frozen: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newPlannerFixture(t, solanaPlannerSeed())
			testutil.MustExec(t, f.db, `UPDATE chain_sweep_policies SET enabled = false`)
			wallet, address := f.wallet(t)
			f.credit(t, wallet, f.token, "50")
			payment := f.heldPayment(t, wallet, f.token, "50")
			f.sendTo(t, payment, solanaShopAddress)
			family := f.solanaFamily(nil)
			family.Node = scatteredSolanaNode{&plannerSolanaNode{reference: f.seed.reference,
				tokens: map[string]*big.Int{address: f.atomic(f.token, test.associated)},
				frozen: map[string]bool{f.seed.treasury: true, address: test.frozen},
				treasury: &solanaoutbound.TreasuryBalance{Lamports: 1_000_000_000_000, RentExemptLamports: 890_880,
					TokenAccountRentLamports: 2_039_280}}, f.atomic(f.token, 100)}
			f.tick(t, family)
			if test.frozen {
				if got := f.held(t, payment); got != "waiting/"+string(VerdictTokenRefused) || len(f.rows(t)) != 0 {
					t.Fatalf("the payment is %s beside the rows %+v, want the shop asked again", got, f.rows(t))
				}
				return
			}
			f.requireSend(t, f.token, solanaShopAddress, test.want, "2049280")
		})
	}
}

// The first payment of an XRPL address leaves it its reserve; beside more than the reserve the next one leaves whole.
// Its own account pays the fee, and a treasury that takes no payment without a tag does not matter.
func TestAnXRPLSendKeepsTheReserveOnce(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct{ other, payment, want string }{
		"the first payment":                  {payment: "20", want: "18999988"},
		"beside all but a part of it":        {other: "0.4", payment: "20", want: "19399988"},
		"beside more than the reserve":       {other: "19.99", payment: "20", want: "19999988"},
		"the first brought the reserve only": {payment: "1.000012"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newPlannerFixture(t, xrplPlannerSeed())
			testutil.MustExec(t, f.db, `UPDATE chain_sweep_policies SET enabled = false`)
			wallet, address := f.wallet(t)
			if test.other != "" {
				f.credit(t, wallet, f.native, test.other)
			}
			payment := f.heldPayment(t, wallet, f.native, test.payment)
			testutil.MustExec(t, f.db, `UPDATE payment_holds SET status = 'sending', destination_address = ?, destination_tag = 7,
				answered_at = clock_timestamp() WHERE chain_transaction_id = ?`, xrplShopAddress, payment)
			f.tick(t, f.xrplFamily(&plannerXRPLNode{reference: f.seed.reference, accounts: map[string]XRPLAccount{
				address:         {BalanceDrops: 40_000_000, ReserveBaseDrops: 1_000_000, ReserveIncrementDrops: 200_000},
				f.seed.treasury: {BalanceDrops: 50_000_000, Flags: 0x00020000},
			}}))
			if test.want == "" {
				if got := f.held(t, payment); got != "waiting/"+outbound.ReasonAmountBelowFee || len(f.rows(t)) != 0 {
					t.Fatalf("the payment is %s beside the rows %+v, want the shop asked again", got, f.rows(t))
				}
				return
			}
			f.requireSend(t, f.native, xrplShopAddress, test.want, "12")
			if tagged := f.count(t, `SELECT count(*) FROM withdrawals WHERE destination_tag = 7`); tagged != 1 {
				t.Fatal("the send lost the shop's destination tag")
			}
		})
	}
}
