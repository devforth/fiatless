package chains

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	tronaddress "github.com/devforth/fiatless/application/backend/internal/blockchains/tron/address"
	"github.com/devforth/fiatless/application/backend/internal/chainids"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/ops/opstest"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	addresscodec "github.com/Peersyst/xrpl-go/address-codec"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/gagliardetto/solana-go"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// An install whose database can be lost and restored under a chain that goes on.
type restoreDrill struct {
	*sweepAcceptance
	runtime *gorm.DB
	// An api's start on the runtime's database.
	start func(runtime *gorm.DB) (TaskProvider, []Chain)
	// A customer's payment in the next block, enough for the treasury to pay every order here.
	fund func(address string)
	// An address outside the install.
	outside func() string
	// What an order asks, whole coins and atomic.
	amount string
	atomic string
	// Whether the accept asks for the treasury's highest nonce, by the transactions it sent.
	nonces bool

	// Every order a merchant placed, whichever database took it, and the transaction that paid it.
	orders []*drillOrder
	// Every deposit address handed out, by the database that did.
	given map[string]string
	// When the last accept passed, and how many addresses were handed out since.
	accepted    time.Time
	handedSince int
}

type drillOrder struct{ external, destination, txHash string }

func (d *restoreDrill) connect(t *testing.T, owner *gorm.DB) {
	t.Helper()
	d.db, d.runtime = owner, runtimeRoleDB(t, owner)
}

func (d *restoreDrill) boot(t *testing.T) {
	t.Helper()
	var chains []Chain
	d.chain, chains = d.start(d.runtime)
	d.store = publicAPIStore(t, d.runtime, chains)
	if _, err := ops.GuardDatabaseIdentity(t.Context(), d.runtime); err != nil {
		t.Fatal(err)
	}
}

func (d *restoreDrill) dump(t *testing.T) func(*testing.T) *gorm.DB {
	t.Helper()
	pool, err := d.runtime.DB()
	if err != nil {
		t.Fatal(err)
	}
	pool.SetMaxIdleConns(0)
	defer pool.SetMaxIdleConns(2)
	return testutil.Dump(t, d.db)
}

func (d *restoreDrill) handOut(t *testing.T, database string) string {
	t.Helper()
	address := d.address(t)
	if before, twice := d.given[address]; twice {
		t.Fatalf("%s handed out %s, which %s gave another customer", database, address, before)
	}
	d.given[address] = database
	d.handedSince++
	return address
}

// The merchant's request, also repeated: the same external id asks for the same payout.
func (d *restoreDrill) place(t *testing.T, order *drillOrder) {
	t.Helper()
	if _, err := d.store.CreateQueuedWithdrawal(t.Context(), repositories.CreateWithdrawalParams{
		ExternalID: &order.external, AssetID: nativeAssetID(d.network), Amount: testutil.MustParseExactAmount(d.amount),
		DestinationAddress: order.destination, FeePolicy: "normal", RequestedBy: "drill"}); err != nil {
		t.Fatalf("order %s: %v", order.external, err)
	}
}

func (d *restoreDrill) order(t *testing.T) *drillOrder {
	t.Helper()
	order := &drillOrder{external: fmt.Sprintf("order-%d", len(d.orders)), destination: d.outside()}
	d.orders = append(d.orders, order)
	d.place(t, order)
	return order
}

func (d *restoreDrill) payout(t *testing.T, order *drillOrder) (id uuid.UUID, status string) {
	t.Helper()
	var txHash *string
	if err := d.db.Raw(`SELECT id, status, tx_hash FROM withdrawals WHERE external_id = ?`, order.external).Row().
		Scan(&id, &status, &txHash); err != nil {
		t.Fatalf("read %s: %v", order.external, err)
	}
	if txHash != nil {
		order.txHash = *txHash
	}
	return id, status
}

// Rounds until the order's payout stands so, and the chain shows its destination what it asked for, once.
func (d *restoreDrill) stands(t *testing.T, order *drillOrder, want string) {
	t.Helper()
	status := ""
	for range 30 {
		if _, status = d.payout(t, order); status == want {
			return
		}
		d.round(t)
	}
	t.Fatalf("%s is %s after 30 blocks, want %s", order.external, status, want)
}

func (d *restoreDrill) requirePaidOnce(t *testing.T, stage string) {
	t.Helper()
	for _, order := range d.orders {
		if held := d.node.balance(order.destination, "").String(); held != d.atomic {
			t.Fatalf("%s: the customer of %s holds %s, asked for %s once", stage, order.external, held, d.atomic)
		}
	}
}

func (d *restoreDrill) command(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out strings.Builder
	err := ops.Run(context.Background(), d.runtime, ops.Dependencies{}, &out, args)
	return out.String(), err
}

// Steps 2 and 3 of a restore: what waits is shown, the accept refuses until the chain is read, then passes.
func (d *restoreDrill) statusThenAccept(t *testing.T) {
	t.Helper()
	accept := []string{"recovery-accept", "-operator", "alice", "-reason", "read recovery-status"}
	if d.nonces {
		var sent int
		for _, order := range d.orders {
			if order.txHash != "" {
				sent++
			}
		}
		accept = append(accept, "-old-evm-nonce", fmt.Sprintf("%s=%d", d.network, sent-1))
	}
	if out, err := d.command(t, accept...); err == nil || !strings.Contains(err.Error(), ops.RecoveryNotSettled) {
		t.Fatalf("the accept before the chain is read: %v\n%s", err, out)
	}
	before := d.moves(t)
	for range 6 {
		d.round(t)
	}
	if after := d.moves(t); slices.Contains(after, "payout:signing") || len(after) != len(before) {
		t.Fatalf("during the recovery the moves went from %v to %v", before, after)
	}
	// The first minutes pass, and with them the blocks a send of the old database could still land in.
	testutil.MustExec(t, d.db, `UPDATE recovery_holds SET opened_at = opened_at - interval '10 minutes',
		restored_through = restored_through - interval '10 minutes' WHERE accepted_at IS NULL`)
	var status, out string
	var err error
	for range 200 {
		d.round(t)
		if status, err = d.command(t, "recovery-status"); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(status, "nothing holds it: recovery-accept") {
			break
		}
	}
	// The index an accept sets rises a second at a time (ops.restoredIndex): with more addresses than seconds since the
	// last one, another copy hands an address out again.
	time.Sleep(time.Until(d.accepted.Add(time.Duration(d.handedSince) * time.Second)))
	if out, err = d.command(t, accept...); err != nil {
		t.Fatalf("accept: %v\n%s\nstatus:\n%s", err, out, status)
	}
	d.accepted, d.handedSince = time.Now(), 0
}

// After the accept the merchant repeats every order this database lost, a person approves every payout, whatever they
// know of it, and ends each that waits for its transfer. Every customer is paid once and the ledger is the chain.
func (d *restoreDrill) settle(t *testing.T, stage string, wantHeld int) {
	t.Helper()
	for _, order := range d.orders {
		d.place(t, order)
		id, status := d.payout(t, order)
		if status == "needs_approval" {
			opstest.Approve(t, d.db, id)
		}
	}
	for range 6 {
		d.round(t)
	}
	held := 0
	for _, order := range d.orders {
		id, status := d.payout(t, order)
		if status == "queued" && order.txHash != "" {
			held++
			if paid, err := opstest.PaidBy(t, d.db, id, order.txHash); err != nil || paid.Status != "confirmed" {
				t.Fatalf("%s: end %s on the transfer that paid it: %+v, %v", stage, order.external, paid, err)
			}
			continue
		}
		d.stands(t, order, "confirmed")
	}
	if held != wantHeld {
		t.Fatalf("%s: %d approved payouts waited for the transfers that paid them, want %d", stage, held, wantHeld)
	}
	for range 3 {
		d.round(t)
	}
	d.requirePaidOnce(t, stage)
	d.requireLedgerIsTheChain(t)
}

func newTronDrill(t *testing.T, owner *gorm.DB) *restoreDrill {
	node, address := newTronLedgerNode(t)
	tronscan := tronscanOf(t, nil)
	d := &restoreDrill{amount: "1", atomic: "1000000",
		fund: func(address string) { node.pay(t, address, "", 500_000_000) },
		outside: func() string {
			key, err := crypto.GenerateKey()
			if err != nil {
				t.Fatal(err)
			}
			address, err := tronaddress.NewTronAddressFromPrivateKey(key)
			if err != nil {
				t.Fatal(err)
			}
			return address.String()
		}}
	d.sweepAcceptance = &sweepAcceptance{node: node, network: chainids.GetTronBlockchainID(models.TronTestnetNile)}
	d.start = func(runtime *gorm.DB) (TaskProvider, []Chain) {
		chain, err := provisionTronChain(t, runtime, address, map[string]string{"TRON_OUTBOUND_ENABLED": "true",
			"TRON_RPS": "1000", "TRONSCAN_BASE_URL": tronscan, "TRON_CANONICAL_MAX_REORG_DEPTH": "4"})
		if err != nil {
			t.Fatalf("start Tron: %v", err)
		}
		return chain, []Chain{chain}
	}
	testutil.SeedConfirmationPolicy(t, owner, d.network, 2)
	return d
}

func newSolanaDrill(t *testing.T, owner *gorm.DB) *restoreDrill {
	node := newSolanaLedgerNode(t)
	d := &restoreDrill{amount: "1", atomic: "1000000000",
		fund:    func(address string) { node.pay(t, address, "", 50_000_000_000) },
		outside: func() string { return solana.NewWallet().PublicKey().String() }}
	d.sweepAcceptance = &sweepAcceptance{node: node, network: chainids.GetSolanaBlockchainID(models.SolanaDevnet)}
	d.start = func(runtime *gorm.DB) (TaskProvider, []Chain) {
		chain, err := provisionSolanaChain(t, runtime, node.url, map[string]string{"SOLANA_RPS": "1000",
			"SOLANA_OUTBOUND_ENABLED": "true"})
		if err != nil {
			t.Fatalf("start Solana: %v", err)
		}
		// The operator's SOL for the fee of the first sweep.
		if d.uncounted == 0 {
			treasury, err := chain.manager.GetMainWallet()
			if err != nil {
				t.Fatal(err)
			}
			d.uncounted = 100_000_000
			node.pay(t, treasury.GetAddress().String(), "", 100_000_000)
		}
		return chain, []Chain{chain}
	}
	testutil.SeedConfirmationPolicy(t, owner, d.network, 2)
	return d
}

func newXRPLDrill(t *testing.T, _ *gorm.DB) *restoreDrill {
	node := newXRPLLedgerNode(t)
	d := &restoreDrill{amount: "1", atomic: "1000000",
		fund: func(address string) { node.pay(address, 500_000_000) },
		outside: func() string {
			account := uuid.New()
			address, err := addresscodec.EncodeAccountIDToClassicAddress(append(account[:], 1, 2, 3, 4))
			if err != nil {
				t.Fatal(err)
			}
			return address
		}}
	d.sweepAcceptance = &sweepAcceptance{node: node, network: chainids.GetXRPLBlockchainID(models.XRPLTestnet)}
	d.start = func(runtime *gorm.DB) (TaskProvider, []Chain) {
		chain := provisionedXRPLChain(t, runtime, node.url, map[string]string{"XRPL_RPS": "1000"})
		return chain, []Chain{chain}
	}
	return d
}

func newEVMDrill(t *testing.T, owner *gorm.DB) *restoreDrill {
	node := newEVMLedgerNode(t, addedChainID)
	d := &restoreDrill{amount: "1", atomic: evmWei(1_000).String(), nonces: true,
		fund: func(address string) { node.pay(t, address, evmWei(50_000)) },
		outside: func() string {
			key, err := crypto.GenerateKey()
			if err != nil {
				t.Fatal(err)
			}
			return crypto.PubkeyToAddress(key.PublicKey).Hex()
		}}
	d.sweepAcceptance = &sweepAcceptance{node: node, network: addEVMNetwork(t, addedChainID, node.url, addedFeeLimits)}
	provisioned := false
	d.start = func(runtime *gorm.DB) (TaskProvider, []Chain) {
		chain, err := provisionEVMChain(t, runtime, "", map[string]string{"EVM_OUTBOUND_ENABLED": "true",
			"EVM_MAX_REORG_DEPTH": "4"})
		if err != nil {
			t.Fatalf("start EVM: %v, left out %v", err, chain.NetworkFailures())
		}
		t.Cleanup(func() { _ = chain.Close() })
		if !provisioned {
			provisioned = true
			testutil.NextVersionOfThePolicy(t, owner, d.network, 2)
			enterEVMNativeSweepPolicy(t, owner, d.network)
		}
		return chain, []Chain{chain}
	}
	return d
}

// The three commands of a restore on the running lanes of each family, against a chain that goes on: the copy is taken
// with a payout queued and one sent; the lost database pays them and more, and hands out addresses, before each loss. An
// older copy, a failover the api notices by itself, the same copy again and a newer one follow one another.
func TestAfterAnyRestoreEveryCustomerIsPaidOnceAndNoAddressIsGivenTwice(t *testing.T) {
	for family, build := range map[string]func(*testing.T, *gorm.DB) *restoreDrill{
		"tron": newTronDrill, "solana": newSolanaDrill, "xrpl": newXRPLDrill, "evm": newEVMDrill,
	} {
		t.Run(family, func(t *testing.T) {
			owner := testutil.NewPostgresDB(t)
			seedBuiltinBindingNetworks(t, owner)
			d := build(t, owner)
			d.given = map[string]string{}
			d.connect(t, owner)
			d.boot(t)
			d.round(t)
			deposit := d.handOut(t, "the first database")
			d.round(t)
			d.fund(deposit)
			d.until(t, "sweep:confirmed")
			d.stands(t, d.order(t), "confirmed")
			d.stands(t, d.order(t), "broadcast")
			d.order(t)
			older, copied := d.dump(t), time.Now()

			// The database goes on, then is lost.
			d.handOut(t, "the first database")
			d.order(t)
			for _, order := range d.orders {
				d.stands(t, order, "confirmed")
			}
			d.requirePaidOnce(t, "before any loss")

			restore := func(name string, copy func(*testing.T) *gorm.DB, point time.Time, wantHeld int) {
				t.Helper()
				d.connect(t, copy(t))
				if out, err := d.command(t, "recovery-begin", "-recovery-point", point.UTC().Format(time.RFC3339),
					"-operator", "bob", "-reason", name); err != nil {
					t.Fatalf("%s: recovery-begin: %v\n%s", name, err, out)
				}
				// The old database's last sends sink below the reorg depth before an api runs here.
				for range 10 {
					d.node.mine()
				}
				d.boot(t)
				d.statusThenAccept(t)
				d.handOut(t, name)
				d.settle(t, name, wantHeld)
			}
			restore("the older copy", older, copied, 2)

			// Nothing is lost, but the api cannot know it: the payout not sent waits for a person, then is sent once.
			d.order(t)
			testutil.MustExec(t, d.db, `UPDATE database_identities SET timeline = timeline + 1`)
			if hold, err := ops.GuardDatabaseIdentity(t.Context(), d.runtime); err != nil || hold == nil ||
				hold.Cause != ops.RecoveryCauseIdentityChanged {
				t.Fatalf("the api's start after a failover opened %+v, %v", hold, err)
			}
			d.statusThenAccept(t)
			d.handOut(t, "after the failover")
			d.settle(t, "after the failover", 0)
			d.order(t)
			newer, copiedLater := d.dump(t), time.Now()
			d.stands(t, d.orders[len(d.orders)-1], "confirmed")
			d.handOut(t, "after the failover")

			restore("the older copy again", older, copied, 4)
			d.stands(t, d.order(t), "confirmed")
			restore("the newer copy after the older", newer, copiedLater, 2)
		})
	}
}

// The lost database topped a returning USDT customer's address up after the copy. After the accept the same top-up is due
// again: the recorded transfer does not hold it, and the address is swept.
func TestAfterARestoreAnAddressTheLostDatabaseToppedUpIsSweptAgain(t *testing.T) {
	owner := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, owner)
	d := newTronDrill(t, owner)
	d.given = map[string]string{}
	d.connect(t, owner)
	d.boot(t)
	listWhileRunning(t, d.runtime, listedToken{name: "Tron USDT", networkID: d.network, coin: "usdt", decimals: 6,
		standard: models.AssetStandardTronTRC20, contract: tronUSDT})
	d.round(t)
	native, customer := d.handOut(t, "the first database"), d.handOut(t, "the first database")
	d.round(t)
	d.fund(native)
	moves := []string{"sweep:confirmed"}
	d.until(t, moves...)
	deposit := func() {
		d.node.(*tronLedgerNode).pay(t, customer, tronUSDT, 100_000_000)
		moves = append(moves, "gas_top_up:confirmed", "sweep:confirmed")
		d.until(t, moves...)
	}
	deposit()
	deposit()
	copied, before := d.dump(t), time.Now()
	kept := len(moves)
	deposit()

	d.connect(t, copied(t))
	if out, err := d.command(t, "recovery-begin", "-recovery-point", before.UTC().Format(time.RFC3339),
		"-operator", "bob", "-reason", "the copy"); err != nil {
		t.Fatalf("recovery-begin: %v\n%s", err, out)
	}
	d.boot(t)
	d.statusThenAccept(t)
	moves = moves[:kept]
	deposit()
	var repeats bool
	if err := d.db.Raw(`SELECT public.transaction_pays_payout((SELECT id FROM withdrawals WHERE kind = 'gas_top_up'
		ORDER BY created_at DESC LIMIT 1), (SELECT chain_transaction_id FROM treasury_incidents))`).
		Scan(&repeats).Error; err != nil || !repeats {
		t.Fatalf("the last top-up repeats the recorded transfer: %t, %v", repeats, err)
	}
	d.requireLedgerIsTheChain(t)
}
