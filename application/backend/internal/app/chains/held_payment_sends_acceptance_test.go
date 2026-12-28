package chains

import (
	"slices"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/chainids"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/gagliardetto/solana-go"
	"github.com/google/uuid"
)

// Turns HOLD_PAYMENTS on for the whole process, so the test must not be parallel.
func holdPayments(t *testing.T) {
	t.Helper()
	outbound.HoldPayments.Store(true)
	t.Cleanup(func() { outbound.HoldPayments.Store(false) })
}

// Rounds until count payments at address wait, and returns them in the order they arrived.
func (a *sweepAcceptance) waiting(t *testing.T, address string, count int) []uuid.UUID {
	t.Helper()
	var holds []uuid.UUID
	for range 30 {
		a.round(t)
		if err := a.db.Raw(`
			SELECT hold.id FROM payment_holds AS hold
			  JOIN deposit_wallets AS deposit ON deposit.id = hold.deposit_wallet_id
			 WHERE deposit.address = ? AND hold.status = 'waiting' ORDER BY hold.created_at`, address).
			Scan(&holds).Error; err != nil {
			t.Fatal(err)
		}
		if len(holds) == count {
			return holds
		}
	}
	t.Fatalf("after 30 blocks %d payments wait at %s, want %d", len(holds), address, count)
	return nil
}

// The shop's answer: to goes to an address, nil releases.
func (a *sweepAcceptance) answer(t *testing.T, hold uuid.UUID, to *repositories.HeldPaymentDestination) {
	t.Helper()
	if _, err := a.store.AnswerHeldPayment(t.Context(), hold, to, "shop", nil); err != nil {
		t.Fatalf("answer the held payment: %v", err)
	}
}

// Every held payment's end, oldest first, once nothing is reserved any more.
func (a *sweepAcceptance) requireAnswered(t *testing.T, want ...string) {
	t.Helper()
	var ends []string
	if err := a.db.Raw(`SELECT status || COALESCE(' ' || reason, '') FROM payment_holds ORDER BY created_at`).
		Scan(&ends).Error; err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ends, want) {
		t.Fatalf("the held payments ended %q, want %q", ends, want)
	}
	var reserved int
	if err := a.db.Raw(`SELECT count(*) FROM withdrawal_reservations WHERE status = 'active'`).Scan(&reserved).Error; err != nil ||
		reserved != 0 {
		t.Fatalf("%d reservations are left (%v), want none", reserved, err)
	}
}

// On Solana a held payment goes from the customer's address straight to the shop's: the treasury pays its fee and opens
// the shop's token account, the customer's address keeps the rent-exempt minimum beside another payment, and the ledger
// moves exactly what the blocks did.
func TestAHeldSolanaPaymentReachesTheShopThroughItsComposedSchedule(t *testing.T) {
	holdPayments(t)
	owner := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, owner)
	network := chainids.GetSolanaBlockchainID(models.SolanaDevnet)
	testutil.SeedConfirmationPolicy(t, owner, network, 2)
	db := runtimeRoleDB(t, owner)
	node := newSolanaLedgerNode(t)
	chain, err := provisionSolanaChain(t, db, node.url, map[string]string{"SOLANA_RPS": "1000",
		"SOLANA_OUTBOUND_ENABLED": "true"})
	if err != nil {
		t.Fatalf("provision testnet Solana: %v", err)
	}
	listWhileRunning(t, db, listedToken{name: "Solana USDC", networkID: network, coin: "usdc", decimals: 6,
		standard: models.AssetStandardSolanaSPL, contract: splListingMint, tokenProgram: solana.TokenProgramID.String()})
	a := &sweepAcceptance{db: owner, node: node, chain: chain, network: network, store: publicAPIStore(t, db, []Chain{chain})}
	mainWallet, err := chain.manager.GetMainWallet()
	if err != nil {
		t.Fatal(err)
	}
	treasury := mainWallet.GetAddress().String()
	key, err := solana.NewRandomPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	shop := &repositories.HeldPaymentDestination{Address: key.PublicKey().String()}
	a.round(t)
	a.uncounted = 100_000_000
	node.pay(t, treasury, "", 100_000_000)
	sol, tokens, waits := a.address(t), a.address(t), a.address(t)
	a.round(t)
	// One the shop never answers: it holds no other address back, and its SOL is what the ledger pays fees and rent from.
	node.pay(t, waits, "", 100_000_000)
	a.waiting(t, waits, 1)

	node.pay(t, sol, "", 1_000_000_000)
	a.waiting(t, sol, 1)
	node.pay(t, sol, "", 500_000)
	held := a.waiting(t, sol, 2)
	a.answer(t, held[0], shop)
	a.answer(t, held[1], nil)
	a.until(t, "sweep:confirmed")
	node.pay(t, tokens, splListingMint, 100_000_000)
	a.answer(t, a.waiting(t, tokens, 1)[0], shop)
	a.until(t, "sweep:confirmed", "sweep:confirmed")
	if len(node.refused) > 0 {
		t.Fatalf("the node refused: %v", node.refused)
	}
	a.requireHeld(t, shop.Address, "", 999_609_120)
	a.requireHeld(t, sol, "", solanaNodeAccountRent)
	a.requireHeld(t, shop.Address, splListingMint, 100_000_000)
	a.requireHeld(t, tokens, splListingMint, 0)
	a.requireHeld(t, waits, "", 100_000_000)
	a.requireHeld(t, treasury, "", 100_000_000-2*2*solanaNodeFee-solanaNodeTokenRent)
	a.requireHeld(t, treasury, splListingMint, 0)
	a.requireSettled(t, map[string]string{sol: "sol", tokens: "tokens", treasury: "treasury",
		"solana:" + solana.TokenProgramID.String() + ":" + splListingMint: "usdc"},
		"sweep sol native -0.99960912", "sweep tokens usdc -100", "sweep treasury native -0.00001",
		"sweep treasury native -0.00001", "sweep treasury native -0.00203928")
	a.requireAnswered(t, "waiting", "returned", "released", "returned")
}

// On XRPL the customer's own account pays the fee and keeps its reserve once: the first payment arrives less both, the
// next one less its fee. One too small to create the account the shop named is not signed, and the shop hears it once.
func TestAHeldXRPLPaymentReachesTheShopThroughItsComposedSchedule(t *testing.T) {
	holdPayments(t)
	owner := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, owner)
	db := runtimeRoleDB(t, owner)
	node := newXRPLLedgerNode(t)
	chain := provisionedXRPLChain(t, db, node.url, map[string]string{"XRPL_RPS": "1000"})
	network := chainids.GetXRPLBlockchainID(models.XRPLTestnet)
	a := &sweepAcceptance{db: owner, node: node, chain: chain, network: network, store: publicAPIStore(t, db, []Chain{chain})}
	treasury := chain.reserveTreasury(t, owner, network)
	shop := &repositories.HeldPaymentDestination{Address: "rPT1Sjq2YGrBMTttX4GZHjKu9dyfzbpAYe", Tag: new(int64(7))}

	deposit := a.address(t)
	a.round(t)
	node.pay(deposit, 20_000_000)
	a.answer(t, a.waiting(t, deposit, 1)[0], shop)
	a.until(t, "sweep:confirmed")
	a.requireHeld(t, shop.Address, "", 18_999_980)
	node.pay(deposit, 20_000_000)
	a.answer(t, a.waiting(t, deposit, 1)[0], shop)
	a.until(t, "sweep:confirmed", "sweep:confirmed")
	if len(node.refused) > 0 {
		t.Fatalf("the node refused submissions: %v", node.refused)
	}
	a.requireHeld(t, shop.Address, "", 38_999_960)
	a.requireHeld(t, deposit, "", xrplNodeBaseReserve)
	node.pay(deposit, 500_000)
	small := a.waiting(t, deposit, 1)[0]
	a.answer(t, small, &repositories.HeldPaymentDestination{Address: "rN7n7otQDd6FczFgLdSqtcsAUxDkw6fzRH"})
	a.waiting(t, deposit, 1)
	a.requireSettled(t, map[string]string{deposit: "deposit", treasury: "treasury"},
		"sweep deposit native -0.00002", "sweep deposit native -0.00002", "sweep deposit native -18.99998",
		"sweep deposit native -19.99998")
	a.requireAnswered(t, "returned", "returned", "waiting destination_account_below_reserve")
	var told []string
	if err := a.db.Raw(`SELECT concat_ws(' ', payload->>'status', payload->>'reason') FROM outbox_events
		WHERE event_type = 'held_payment.updated' AND payload->>'held_payment_id' = ?::text ORDER BY occurred_at`, small).
		Scan(&told).Error; err != nil || !slices.Equal(told, []string{"sending", "waiting destination_account_below_reserve"}) {
		t.Fatalf("the shop heard %q (%v), want the send and once that it failed", told, err)
	}
}
