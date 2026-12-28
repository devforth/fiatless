package chains

import (
	"math/big"
	"slices"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/chainids"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

const tronShop = "TPyNPixJNqQ5T2wtCvT7DE4D66JUrBn2Ew"

// A Tron network with USDT where payments are held, 2 confirmations, and a treasury that can pay gas: 500 TRX a
// customer paid and the shop released.
func heldTronAcceptance(t *testing.T) (*sweepAcceptance, *tronLedgerNode) {
	t.Helper()
	holdPayments(t)
	owner := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, owner)
	network := chainids.GetTronBlockchainID(models.TronTestnetNile)
	testutil.SeedConfirmationPolicy(t, owner, network, 2)
	db := runtimeRoleDB(t, owner)
	node, address := newTronLedgerNode(t)
	chain, err := provisionTronChain(t, db, address, map[string]string{
		"TRON_OUTBOUND_ENABLED": "true", "TRON_RPS": "1000", "TRONSCAN_BASE_URL": emptyTronscan(t),
		"TRON_CANONICAL_MAX_REORG_DEPTH": "4",
	})
	if err != nil {
		t.Fatalf("provision testnet Tron: %v", err)
	}
	listWhileRunning(t, db, listedToken{name: "Tron USDT", networkID: network, coin: "usdt", decimals: 6,
		standard: models.AssetStandardTronTRC20, contract: tronUSDT})
	a := &sweepAcceptance{db: owner, node: node, chain: chain, network: network, store: publicAPIStore(t, db, []Chain{chain})}
	a.round(t)
	funds := a.address(t)
	a.round(t)
	node.pay(t, funds, "", 500_000_000)
	a.answer(t, a.waiting(t, funds, 1)[0], nil)
	a.until(t, "sweep:confirmed")
	return a, node
}

// 100 USDT waits at an address and TRX arrives there too. Whatever the shop answers for the USDT, and whether that TRX
// lands before the plan or between the plan and the gas top-up, the treasury pays the whole gas, once: the TRX is a
// payment nobody has answered for, and it reaches the shop's address less its own fee alone.
func TestATokensTransferBurnsNoCoinOfAPaymentThatJustArrived(t *testing.T) {
	for name, test := range map[string]struct {
		released, planned bool
		trx               int64
	}{
		"sent, before the plan":              {trx: 10_000_000},
		"released, before the plan":          {released: true, trx: 10_000_000},
		"released, enough for the whole gas": {released: true, trx: 25_000_000},
		"sent, after the plan":               {planned: true, trx: 25_000_000},
		"released, after the plan":           {released: true, planned: true, trx: 25_000_000},
	} {
		t.Run(name, func(t *testing.T) {
			a, node := heldTronAcceptance(t)
			shop := &repositories.HeldPaymentDestination{Address: tronShop}
			deposit := a.address(t)
			a.round(t)
			node.pay(t, deposit, tronUSDT, 100_000_000)
			usdt, answer := a.waiting(t, deposit, 1)[0], shop
			if test.released {
				answer = nil
			}
			a.answer(t, usdt, answer)
			if test.planned {
				a.until(t, "sweep:confirmed", "gas_top_up:queued", "sweep:queued")
			}
			node.pay(t, deposit, "", test.trx)
			trx := a.waiting(t, deposit, 1)[0]
			for range 6 {
				a.round(t)
			}
			// A send waits while the TRX does; a sweep of released USDT goes on.
			usdtLeft := map[bool]string{true: "confirmed", false: "failed"}[test.released]
			if moves := a.moves(t); !slices.Equal(moves, []string{"sweep:confirmed", "gas_top_up:confirmed", "sweep:" + usdtLeft}) {
				t.Fatalf("beside the TRX that waits the moves are %v", moves)
			}
			if held := node.balance(deposit, ""); held.Cmp(big.NewInt(test.trx)) < 0 {
				t.Fatalf("the address holds %s sun, less than the %d of the payment that waits there", held, test.trx)
			}
			a.answer(t, trx, shop)
			a.until(t, "sweep:confirmed", "gas_top_up:confirmed", "sweep:"+usdtLeft, "sweep:confirmed")
			if len(node.refused) > 0 {
				t.Fatalf("the node refused: %v", node.refused)
			}
			// The send's own fee ceiling: 220 bytes and the 1.1 TRX that open the shop's account.
			a.requireHeld(t, tronShop, "", test.trx-220*tronNodeBandwidth-tronNodeActivation)
			a.requireLedgerIsTheChain(t)
		})
	}
}
