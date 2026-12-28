package sweeps

import (
	"bytes"
	"context"
	"database/sql/driver"
	"errors"
	"log/slog"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/treasurycustody"
	"github.com/devforth/fiatless/application/backend/internal/tronoutbound"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

const (
	evmShopAddress       = "0x9999999999999999999999999999999999999999"
	evmOtherShopAddress  = "0x8888888888888888888888888888888888888888"
	tronShopAddress      = "TPyNPixJNqQ5T2wtCvT7DE4D66JUrBn2Ew"
	tronOtherShopAddress = "TNR8TefgTphcrwQQodMxFDa6BPggc2CZeE"
)

// Atomic units of whole coins or tokens of the seed.
func (f *plannerFixture) atomic(asset uuid.UUID, whole int64) *big.Int {
	decimals := f.seed.nativeDecimals
	if asset != f.native {
		decimals = f.seed.tokenDecimals
	}
	return new(big.Int).Mul(big.NewInt(whole), new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(decimals)), nil))
}

func (f *plannerFixture) shops() (first, second string) {
	if f.seed.name == "ethereum" {
		return evmShopAddress, evmOtherShopAddress
	}
	return tronShopAddress, tronOtherShopAddress
}

// A confirmed payment of the asset that waits for the shop.
func (f *plannerFixture) heldPayment(t *testing.T, wallet, asset uuid.UUID, amount string) uuid.UUID {
	t.Helper()
	payment := f.credit(t, wallet, asset, amount)
	testutil.HoldPayment(t, f.db, payment, wallet, asset)
	return payment
}

// The shop's answer: the held payment goes to address.
func (f *plannerFixture) sendTo(t *testing.T, payment uuid.UUID, address string) {
	t.Helper()
	testutil.MustExec(t, f.db, `UPDATE payment_holds SET status = 'sending', destination_address = ?, reason = NULL,
		answered_at = clock_timestamp() WHERE chain_transaction_id = ?`, address, payment)
}

func (f *plannerFixture) held(t *testing.T, payment uuid.UUID) string {
	t.Helper()
	var held string
	if err := f.db.Raw(`SELECT concat_ws('/', status, destination_address, reason) FROM payment_holds
		WHERE chain_transaction_id = ?`, payment).Scan(&held).Error; err != nil {
		t.Fatal(err)
	}
	return held
}

// The rows that send the payment's hold, oldest first, as status/destination/atomic amount.
func (f *plannerFixture) sends(t *testing.T, payment uuid.UUID) string {
	t.Helper()
	var sends []string
	if err := f.db.Raw(`
		SELECT concat_ws('/', sent.status, sent.destination_address,
		       trim_scale(sent.amount * power(10::numeric, asset.decimals)))
		  FROM withdrawals AS sent JOIN payment_holds AS hold ON hold.id = sent.payment_hold_id
		  JOIN chain_assets AS asset ON asset.id = sent.chain_asset_id
		 WHERE hold.chain_transaction_id = ? ORDER BY sent.created_at`, payment).Scan(&sends).Error; err != nil {
		t.Fatal(err)
	}
	return strings.Join(sends, " ")
}

// The row landed and settled: its asset left the wallet.
func (f *plannerFixture) settle(t *testing.T, row plannedRow, amount string) {
	t.Helper()
	debit := f.credit(t, *row.Wallet, row.Asset, "-"+amount)
	testutil.WithTriggersDisabled(t, f.db, "withdrawals", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			UPDATE withdrawals SET status = 'confirmed', broadcast_at = clock_timestamp(), next_attempt_at = NULL,
			       tx_hash = debit.tx_hash, chain_transaction_id = debit.id, completed_at = clock_timestamp()
			  FROM chain_transactions AS debit WHERE debit.id = ? AND withdrawals.id = ?`, debit, row.ID)
	})
}

func (f *plannerFixture) tick(t *testing.T, family Family, options ...PlannerOption) {
	t.Helper()
	if err := f.planner(t, family, options...).Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// Two payments of one token at an address, of 100 and 50. The shop sends the first away: nothing moves while the second
// waits. Once the second is released the address it named gets the 100, and the treasury the 50 after it.
func TestASentPaymentLeavesOnceNoOtherPaymentWaits(t *testing.T) {
	t.Parallel()
	for _, seed := range []plannerSeed{evmPlannerSeed(), tronPlannerSeed()} {
		t.Run(seed.name, func(t *testing.T) {
			t.Parallel()
			f := newPlannerFixture(t, seed)
			f.sweepOnly(t, f.token)
			shop, _ := f.shops()
			wallet, address := f.wallet(t)
			first, second := f.heldPayment(t, wallet, f.token, "100"), f.heldPayment(t, wallet, f.token, "50")
			f.sendTo(t, first, shop)
			native := map[string]*big.Int{address: f.atomic(f.native, 100)}
			family := f.family(native, map[string]*big.Int{address: f.atomic(f.token, 150)})
			f.tick(t, family)
			if rows := f.rows(t); len(rows) != 0 {
				t.Fatalf("beside a payment that waits the pass queued %+v, want nothing", rows)
			}
			testutil.MustExec(t, f.db, `UPDATE payment_holds SET status = 'released', answered_at = clock_timestamp()
				WHERE chain_transaction_id = ?`, second)
			f.tick(t, family)
			rows := f.rows(t)
			if sends := f.sends(t, first); len(rows) != 1 || sends != "queued/"+shop+"/100000000" {
				t.Fatalf("after the release the pass queued %+v (%s), want the 100 to %s alone", rows, sends, shop)
			}
			f.settle(t, rows[0], "100")
			f.tick(t, f.family(native, map[string]*big.Int{address: f.atomic(f.token, 50)}))
			if got := f.held(t, first); got != "returned/"+shop {
				t.Fatalf("the paid held payment is %s, want returned", got)
			}
			rows = f.rows(t)
			if len(rows) != 2 || rows[1].Destination != seed.treasury || rows[1].Atomic != "50000000" {
				t.Fatalf("after the send the pass queued %+v, want the other 50 to the treasury", rows)
			}
		})
	}
}

// The shop's answer goes on where no sweep would: Auto sweep off, no policy for the asset, a token the treasury cannot
// send, code at the treasury. It takes the payment's money and leaves the rest of the balance; a coin pays its fee out
// of the payment, on Tron the activation of the shop's address too.
func TestASendAsksNoPolicyNoSwitchAndNoTreasury(t *testing.T) {
	t.Parallel()
	for _, seed := range []plannerSeed{evmPlannerSeed(), tronPlannerSeed()} {
		for _, coin := range []string{"native", "token"} {
			t.Run(seed.name+" "+coin, func(t *testing.T) {
				t.Parallel()
				f := newPlannerFixture(t, seed)
				shop, _ := f.shops()
				asset := f.native
				if coin == "token" {
					asset = f.token
				}
				testutil.MustExec(t, f.db, `UPDATE chain_sweep_policies SET enabled = false`)
				testutil.MustExec(t, f.db, `INSERT INTO chain_sweep_switches (blockchain_id, enabled, changed_by, change_reason)
					VALUES (?, false, 'planner-test', 'off')`, f.network)
				testutil.MustExec(t, f.db, `INSERT INTO treasury_transfer_refusals (blockchain_id, chain_asset_id) VALUES (?, ?)`,
					f.network, f.token)
				wallet, address := f.wallet(t)
				f.credit(t, wallet, asset, "4")
				payment := f.heldPayment(t, wallet, asset, "9")
				f.sendTo(t, payment, shop)
				family := f.family(map[string]*big.Int{address: f.atomic(f.native, 13), seed.treasury: f.atomic(f.native, 1)},
					map[string]*big.Int{address: f.atomic(f.token, 13)})
				var activation int64
				switch on := family.(type) {
				case EVMFamily:
					on.Node.(*plannerEVMNode).code[common.HexToAddress(seed.treasury)] = true
				case TronFamily:
					var err error
					if activation, err = TronMaximumFeeSun(TronAccountActivatingTransferRequirement(),
						on.Node.(*plannerTronNode).prices); err != nil {
						t.Fatal(err)
					}
				}
				f.tick(t, family)
				rows := f.rows(t)
				if len(rows) != 1 || rows[0].Destination != shop || rows[0].Asset != asset || rows[0].MaxFee == nil {
					t.Fatalf("the pass queued %+v, want one send to %s", rows, shop)
				}
				want := f.atomic(asset, 9)
				if asset == f.native {
					fee, _ := new(big.Int).SetString(*rows[0].MaxFee, 10)
					if activation > 0 && fee.Int64() != activation {
						t.Fatalf("the send to an address with no account holds a fee of %s, want %d", fee, activation)
					}
					want.Sub(want, fee)
				}
				if rows[0].Atomic != want.String() {
					t.Fatalf("the send moves %s, want %s", rows[0].Atomic, want)
				}
			})
		}
	}
}

// A token's send pays its gas from the address, so the coin leaves first; one the node cannot price now holds no token
// back, and the treasury pays that token's whole gas: the coin at the address is the other payment's.
func TestTheCoinOfAnAddressIsSentBeforeItsTokens(t *testing.T) {
	t.Parallel()
	for _, seed := range []plannerSeed{evmPlannerSeed(), tronPlannerSeed()} {
		t.Run(seed.name, func(t *testing.T) {
			t.Parallel()
			f := newPlannerFixture(t, seed)
			shop, _ := f.shops()
			wallet, address := f.wallet(t)
			token, coin := f.heldPayment(t, wallet, f.token, "9"), f.heldPayment(t, wallet, f.native, "5")
			f.sendTo(t, token, shop)
			f.sendTo(t, coin, shop)
			tokens := map[string]*big.Int{address: f.atomic(f.token, 9)}
			f.tick(t, f.family(map[string]*big.Int{address: f.atomic(f.native, 5)}, tokens))
			if rows := f.rows(t); len(rows) != 1 || rows[0].Asset != f.native {
				t.Fatalf("the pass queued %+v, want the coin alone", rows)
			}

			// At another address the node shows less of the coin than the ledger: that send waits for the node.
			behind, behindAddress := f.wallet(t)
			token, coin = f.heldPayment(t, behind, f.token, "9"), f.heldPayment(t, behind, f.native, "5")
			f.sendTo(t, coin, shop)
			f.sendTo(t, token, shop)
			tokens[behindAddress] = f.atomic(f.token, 9)
			f.tick(t, f.family(map[string]*big.Int{behindAddress: f.atomic(f.native, 4), seed.treasury: f.atomic(f.native, 100)},
				tokens))
			if got := f.held(t, coin); f.sends(t, coin) != "" || got != "sending/"+shop {
				t.Fatalf("the coin a node behind shows short is %s with the sends %q, want it to wait", got, f.sends(t, coin))
			}
			if sends := f.sends(t, token); sends != "queued/"+shop+"/9000000" {
				t.Fatalf("behind a coin that waits for the node the token has the sends %q, want one", sends)
			}
			var gas, fee string
			for _, row := range f.rows(t) {
				switch {
				case row.Kind == "gas_top_up" && row.Destination == behindAddress:
					gas = row.Atomic
				case row.Asset == f.token:
					fee = *row.MaxFee
				}
			}
			if gas == "" || gas != fee {
				t.Fatalf("the treasury sends the token %q for gas, want its whole fee of %s", gas, fee)
			}
		})
	}
}

// Reverts on the coin sent to one address, as a contract that takes none, and on a token's transfer to it.
type refusingNode struct {
	*plannerEVMNode
	refused common.Address
}

func (n refusingNode) EstimateGasAtCanonicalHash(ctx context.Context, call ethereum.CallMsg, block common.Hash) (
	uint64, error,
) {
	if *call.To == n.refused && len(call.Data) == 0 || bytes.Contains(call.Data, n.refused[:]) {
		return 0, revert{}
	}
	return n.plannerEVMNode.EstimateGasAtCanonicalHash(ctx, call, block)
}

type refusingTronNode struct {
	*plannerTronNode
	refused []byte
}

func (n refusingTronNode) EstimateEnergyAtHead(ctx context.Context, owner, contract string, data []byte) (
	tronoutbound.Energy, error,
) {
	if bytes.Contains(data, n.refused) {
		return tronoutbound.Energy{}, tronoutbound.ErrTransferRefused
	}
	return n.plannerTronNode.EstimateEnergyAtHead(ctx, owner, contract, data)
}

func (f *plannerFixture) refusingFamily(native map[string]*big.Int, refused string) EVMFamily {
	node := newPlannerEVMNode(f.seed.treasury)
	for address, balance := range native {
		node.native[common.HexToAddress(address)] = balance
	}
	family := f.evmFamily(node)
	family.Node = refusingNode{node, common.HexToAddress(refused)}
	return family
}

// An address that takes no coin is the shop's to answer again: the send of another payment goes on in the same pass,
// and the customer's address gets no verdict, so its sweeps are not held back.
func TestAnAddressThatRefusesTheCoinIsTheShopsAnswer(t *testing.T) {
	t.Parallel()
	f := newPlannerFixture(t, evmPlannerSeed())
	refusedWallet, refusedAddress := f.wallet(t)
	otherWallet, otherAddress := f.wallet(t)
	refused, other := f.heldPayment(t, refusedWallet, f.native, "5"), f.heldPayment(t, otherWallet, f.native, "5")
	f.sendTo(t, refused, evmShopAddress)
	f.sendTo(t, other, evmOtherShopAddress)
	f.tick(t, f.refusingFamily(map[string]*big.Int{refusedAddress: ether(5), otherAddress: ether(5)}, evmShopAddress))
	if got := f.held(t, refused); got != "waiting/"+treasurycustody.NodeRefusesTransfer || f.sends(t, refused) != "" {
		t.Fatalf("the refused payment is %s with the sends %q, want it to wait for the shop", got, f.sends(t, refused))
	}
	if verdict := f.verdict(t, refusedWallet, f.native); verdict != "" {
		t.Fatalf("the customer's address has the verdict %s, want none", verdict)
	}
	if sends := f.sends(t, other); !strings.HasPrefix(sends, "queued/"+evmOtherShopAddress+"/") {
		t.Fatalf("behind the refused one the other payment has the sends %q, want one", sends)
	}
}

// So is an address the token refuses, as under its issuer's blacklist.
func TestAnAddressThatRefusesTheTokenIsTheShopsAnswer(t *testing.T) {
	t.Parallel()
	for _, seed := range []plannerSeed{evmPlannerSeed(), tronPlannerSeed()} {
		t.Run(seed.name, func(t *testing.T) {
			t.Parallel()
			f := newPlannerFixture(t, seed)
			shop, otherShop := f.shops()
			refusedWallet, refusedAddress := f.wallet(t)
			otherWallet, otherAddress := f.wallet(t)
			refused, other := f.heldPayment(t, refusedWallet, f.token, "9"), f.heldPayment(t, otherWallet, f.token, "9")
			f.sendTo(t, refused, shop)
			f.sendTo(t, other, otherShop)
			family := f.family(map[string]*big.Int{refusedAddress: f.atomic(f.native, 100), otherAddress: f.atomic(f.native, 100)},
				map[string]*big.Int{refusedAddress: f.atomic(f.token, 9), otherAddress: f.atomic(f.token, 9)})
			switch on := family.(type) {
			case EVMFamily:
				on.Node = refusingNode{on.Node.(*plannerEVMNode), common.HexToAddress(shop)}
				family = on
			case TronFamily:
				data, err := tronoutbound.TRC20TransferData(shop, big.NewInt(1))
				if err != nil {
					t.Fatal(err)
				}
				on.Node = refusingTronNode{on.Node.(*plannerTronNode), data[16:36]}
				family = on
			}
			f.tick(t, family)
			if got := f.held(t, refused); got != "waiting/"+string(VerdictTokenRefused) || f.sends(t, refused) != "" {
				t.Fatalf("the refused payment is %s with the sends %q, want it to wait for the shop", got, f.sends(t, refused))
			}
			if verdict := f.verdict(t, refusedWallet, f.token); verdict != "" {
				t.Fatalf("the customer's address has the verdict %s, want none", verdict)
			}
			if sends := f.sends(t, other); sends != "queued/"+otherShop+"/9000000" {
				t.Fatalf("behind the refused one the other payment has the sends %q, want one", sends)
			}
		})
	}
}

// What the planner finds at the address decides whether the shop is asked again, and with which reason.
func TestASendThePlannerCannotMakeAsksAgainWithItsReason(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		native  bool
		amount  string
		happens func(*testing.T, *plannerFixture, uuid.UUID, uuid.UUID)
		// What the node shows, whole units.
		shows int64
		want  string
	}{
		"somebody else took the money": {amount: "9", shows: 0, want: "waiting/" + outbound.ReasonMoneyLeft,
			happens: func(t *testing.T, f *plannerFixture, wallet, _ uuid.UUID) { f.credit(t, wallet, f.token, "-9") }},
		"somebody else took it, another payment brought as much": {amount: "9", shows: 9,
			want: "waiting/" + outbound.ReasonMoneyLeft,
			happens: func(t *testing.T, f *plannerFixture, wallet, _ uuid.UUID) {
				f.credit(t, wallet, f.token, "-9")
				f.credit(t, wallet, f.token, "9")
			}},
		"it confirmed again without this address, another payment brought as much": {amount: "9", shows: 9,
			want: "waiting/" + outbound.ReasonBroughtLess,
			happens: func(t *testing.T, f *plannerFixture, wallet, payment uuid.UUID) {
				testutil.MustExec(t, f.db, `UPDATE chain_events SET status = 'orphaned' WHERE chain_transaction_id = ?`, payment)
				f.credit(t, wallet, f.token, "9")
			}},
		"it is less than its fee": {native: true, amount: "0.00001", shows: 1,
			want: "waiting/" + outbound.ReasonAmountBelowFee},
		"it confirmed again with a part": {amount: "10", shows: 6, want: "queued/6000000",
			happens: func(t *testing.T, f *plannerFixture, wallet, payment uuid.UUID) {
				f.bringLess(t, payment, 6)
				testutil.MustExec(t, f.db, `UPDATE payment_holds SET amount = 6`)
			}},
		"it is not confirmed any more": {amount: "9", shows: 9, want: "sending",
			happens: func(t *testing.T, f *plannerFixture, _, payment uuid.UUID) {
				testutil.WithTriggersDisabled(t, f.db, "chain_transactions", func(tx *gorm.DB) {
					testutil.MustExec(t, tx, `UPDATE chain_transactions SET state = 'detected', confirmed_at = NULL,
						current_confirmation_count = 0, remaining_confirmation_count = 1, progress_percent = 0 WHERE id = ?`, payment)
				})
			}},
		"a credit is still to be posted": {amount: "9", shows: 9, want: "sending",
			happens: func(t *testing.T, f *plannerFixture, _, payment uuid.UUID) {
				testutil.MustExec(t, f.db, `INSERT INTO late_work_transactions (chain_transaction_id, blockchain_id)
					VALUES (?, ?)`, payment, f.network)
			}},
		"a recovery is open": {amount: "9", shows: 0, want: "sending",
			happens: func(t *testing.T, f *plannerFixture, wallet, _ uuid.UUID) {
				f.credit(t, wallet, f.token, "-9")
				testutil.OpenRecoveryHold(t, f.db)
			}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newPlannerFixture(t, tronPlannerSeed())
			testutil.MustExec(t, f.db, `UPDATE chain_sweep_policies SET enabled = false`)
			asset := f.token
			if test.native {
				asset = f.native
			}
			wallet, address := f.wallet(t)
			payment := f.heldPayment(t, wallet, asset, test.amount)
			f.sendTo(t, payment, tronShopAddress)
			if test.happens != nil {
				test.happens(t, f, wallet, payment)
			}
			f.tick(t, f.family(map[string]*big.Int{address: f.atomic(f.native, 1)},
				map[string]*big.Int{address: f.atomic(f.token, test.shows)}))
			got, sends := f.held(t, payment), f.sends(t, payment)
			switch {
			case strings.HasPrefix(test.want, "queued/"):
				if sends != "queued/"+tronShopAddress+strings.TrimPrefix(test.want, "queued") {
					t.Fatalf("the held payment is %s with the sends %q, want one of %s", got, sends, test.want)
				}
			case test.want == "sending":
				if got != "sending/"+tronShopAddress || sends != "" {
					t.Fatalf("the held payment is %s with the sends %q, want it to stay and wait", got, sends)
				}
			case got != test.want || sends != "":
				t.Fatalf("the held payment is %s with the sends %q, want %s and none", got, sends, test.want)
			}
		})
	}
}

// The payment is mined again and brings amount instead.
func (f *plannerFixture) bringLess(t *testing.T, payment uuid.UUID, amount int) {
	t.Helper()
	testutil.MustExec(t, f.db, `UPDATE chain_events SET status = 'orphaned' WHERE chain_transaction_id = ?`, payment)
	testutil.MustExec(t, f.db, `
		WITH again AS (
		    INSERT INTO chain_events (id, blockchain_id, block_id, block_position, block_hash, event_key, tx_id, event_kind,
		           source, status, finality, allowlist_revision, event_time, chain_transaction_id)
		    SELECT gen_random_uuid(), blockchain_id, block_id, block_position, block_hash, event_key || '-again', tx_id,
		           event_kind, source, 'canonical', 'finalized', 1, now(), chain_transaction_id
		      FROM chain_events WHERE chain_transaction_id = ?
		    RETURNING id, chain_transaction_id)
		INSERT INTO chain_effects (id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, wallet_id, address,
		       amount, raw_amount, kind)
		SELECT gen_random_uuid(), effect.blockchain_id, again.id, effect.effect_key, 0, effect.chain_asset_id,
		       effect.wallet_id, effect.address, ?, effect.raw_amount, effect.kind
		  FROM again
		  JOIN chain_events AS event ON event.chain_transaction_id = again.chain_transaction_id
		  JOIN chain_effects AS effect ON effect.event_id = event.id`, payment, amount)
	testutil.MustExec(t, f.db, `DELETE FROM late_work_transactions WHERE chain_transaction_id = ?`, payment)
}

// A send that failed before anything left is planned again; any other failure is the shop's to answer, and its next
// answer is not taken for the failed one's. A recovery stops both.
func TestAFailedSendIsPlannedAgainOnlyIfNothingLeft(t *testing.T) {
	t.Parallel()
	for code, again := range map[string]bool{
		"sweep_stale": true, "gas_top_up_failed": true, outbound.SweepNotAdmittedCode: true, "insufficient_balance": true,
		"transaction_failed": false, "token_refused": false, "failed_by_operator": false, "backup_restored": false,
	} {
		t.Run(code, func(t *testing.T) {
			t.Parallel()
			f := newPlannerFixture(t, tronPlannerSeed())
			testutil.MustExec(t, f.db, `UPDATE chain_sweep_policies SET enabled = false`)
			wallet, address := f.wallet(t)
			payment := f.heldPayment(t, wallet, f.token, "9")
			f.sendTo(t, payment, tronShopAddress)
			family := f.family(map[string]*big.Int{address: f.atomic(f.native, 100)},
				map[string]*big.Int{address: f.atomic(f.token, 9)})
			f.tick(t, family)
			rows := f.rows(t)
			if len(rows) != 1 {
				t.Fatalf("premise: the pass queued %+v, want the send", rows)
			}
			f.fail(t, rows[0].ID, code)
			const failed, queued = "failed/" + tronShopAddress + "/9000000", "queued/" + tronShopAddress + "/9000000"
			accept := testutil.OpenRecoveryHold(t, f.db)
			f.tick(t, family, WithQuietPeriod(time.Nanosecond))
			if got := f.held(t, payment); got != "sending/"+tronShopAddress || f.sends(t, payment) != failed {
				t.Fatalf("in a recovery: %s with %q, want nothing to move", got, f.sends(t, payment))
			}
			accept()
			f.tick(t, family)
			if again {
				if got := f.held(t, payment); got != "sending/"+tronShopAddress || f.sends(t, payment) != failed {
					t.Fatalf("within the quiet period: %s with %q, want it to stay and wait", got, f.sends(t, payment))
				}
				f.tick(t, family, WithQuietPeriod(time.Nanosecond))
				if sends := f.sends(t, payment); sends != failed+" "+queued {
					t.Fatalf("after the quiet period the sends are %q, want a second one", sends)
				}
				return
			}
			f.tick(t, family, WithQuietPeriod(time.Nanosecond))
			if got := f.held(t, payment); got != "waiting/"+code || f.sends(t, payment) != failed {
				t.Fatalf("the held payment is %s with %q, want it to wait for the shop", got, f.sends(t, payment))
			}
			f.sendTo(t, payment, tronOtherShopAddress)
			f.tick(t, family, WithQuietPeriod(time.Nanosecond))
			if got, sends := f.held(t, payment), f.sends(t, payment); got != "sending/"+tronOtherShopAddress ||
				sends != failed+" queued/"+tronOtherShopAddress+"/9000000" {
				t.Fatalf("after the next answer: %s with %q, want one send to the new address", got, sends)
			}
		})
	}
}

// The row settles after the pass read it and before the pass plans: its own transaction is no money somebody took, and
// the log does not say so either. Not parallel: it takes the process's log.
func TestASendThatSettlesDuringThePassIsNotAskedAgain(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	ctx := context.Background()
	f := newPlannerFixture(t, tronPlannerSeed())
	wallet, address := f.wallet(t)
	payment := f.heldPayment(t, wallet, f.token, "100")
	f.sendTo(t, payment, tronShopAddress)
	f.tick(t, f.family(map[string]*big.Int{address: f.atomic(f.native, 100)},
		map[string]*big.Int{address: f.atomic(f.token, 100)}))
	rows := f.rows(t)
	if len(rows) != 1 {
		t.Fatalf("premise: the pass queued %+v", rows)
	}
	planner := f.planner(t, f.family(map[string]*big.Int{address: f.atomic(f.native, 100)}, map[string]*big.Int{}))
	network, _, err := planner.network(ctx, f.network)
	if err != nil {
		t.Fatal(err)
	}
	block, _, err := planner.reference(ctx, network)
	if err != nil {
		t.Fatal(err)
	}
	if err := planner.followReturns(ctx, f.network); err != nil {
		t.Fatal(err)
	}
	f.settle(t, rows[0], "100")
	if _, err := planner.planReturns(identifyOncePerPass(ctx), network, block); err != nil {
		t.Fatal(err)
	}
	if got := f.held(t, payment); got != "sending/"+tronShopAddress {
		t.Fatalf("a send that settled during the pass left the payment %s, want sending", got)
	}
	if strings.Contains(logs.String(), "waits for a new answer") {
		t.Fatalf("the log says that the payment that arrived waits:\n%s", logs.String())
	}
	if err := planner.followReturns(ctx, f.network); err != nil {
		t.Fatal(err)
	}
	if got := f.held(t, payment); got != "returned/"+tronShopAddress {
		t.Fatalf("the next pass left the payment %s, want returned", got)
	}
}

// Two passes at once, the first held between its price and its write.
func TestASlowPassWritesNothingOverTheOtherOnesWork(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		// What the slow pass was told by its node.
		refused bool
		// What happened since: true where the shop was asked and named another address.
		newAnswer bool
	}{
		"both would send it": {}, "the slow one would ask the shop": {refused: true}, "the shop answered anew": {newAnswer: true},
		"the slow one would ask the shop, which answered anew": {refused: true, newAnswer: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newPlannerFixture(t, evmPlannerSeed())
			testutil.MustExec(t, f.db, `UPDATE chain_sweep_policies SET enabled = false`)
			wallet, address := f.wallet(t)
			payment := f.heldPayment(t, wallet, f.native, "5")
			f.sendTo(t, payment, evmShopAddress)
			native := map[string]*big.Int{address: ether(5)}
			quick, refused := f.refusingFamily(native, evmOtherShopAddress), evmOtherShopAddress
			if test.newAnswer {
				quick = f.refusingFamily(native, address)
				refused = address
			}
			if test.refused {
				refused = evmShopAddress
			}
			slow := slowFamily{Family: f.refusingFamily(native, refused), priced: make(chan struct{}), goOn: make(chan struct{})}
			done := make(chan error, 1)
			go func() { done <- f.planner(t, slow).Tick(context.Background()) }()
			<-slow.priced
			want := evmShopAddress
			if test.newAnswer {
				want = evmOtherShopAddress
				testutil.MustExec(t, f.db, `UPDATE payment_holds SET status = 'waiting', destination_address = NULL`)
				f.sendTo(t, payment, want)
			} else {
				f.tick(t, quick)
			}
			close(slow.goOn)
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if test.newAnswer {
				if sends := f.sends(t, payment); sends != "" {
					t.Fatalf("the slow pass sent the old answer: %q", sends)
				}
				f.tick(t, quick)
			}
			if got, sends := f.held(t, payment), f.sends(t, payment); got != "sending/"+want ||
				!strings.HasPrefix(sends, "queued/"+want+"/") || strings.Contains(sends, " ") {
				t.Fatalf("the held payment is %s with the sends %q, want one to %s", got, sends, want)
			}
		})
	}
}

// The shop heard of the failed send and named another address while a second pass read the same row: its late verdict
// leaves the new answer.
func TestALateReadingOfAFailedSendLeavesANewerAnswer(t *testing.T) {
	t.Parallel()
	f := newPlannerFixture(t, tronPlannerSeed())
	wallet, address := f.wallet(t)
	payment := f.heldPayment(t, wallet, f.token, "9")
	f.sendTo(t, payment, tronShopAddress)
	family := f.family(map[string]*big.Int{address: f.atomic(f.native, 100)}, map[string]*big.Int{address: f.atomic(f.token, 9)})
	f.tick(t, family)
	f.fail(t, f.rows(t)[0].ID, "transaction_failed")
	var hold uuid.UUID
	if err := f.db.Raw(`SELECT id FROM payment_holds WHERE chain_transaction_id = ?`, payment).Row().Scan(&hold); err != nil {
		t.Fatal(err)
	}
	planner := f.planner(t, family)
	testutil.AnswerAnewDuring(t, f.db, hold, tronOtherShopAddress,
		func() error { return planner.followReturns(context.Background(), f.network) })
	if got := f.held(t, payment); got != "sending/"+tronOtherShopAddress {
		t.Fatalf("after the late verdict the payment is %s, want the newer answer", got)
	}
}

// One held payment's failure stops neither the others nor the sweeps of its pass, and the pass still says it.
func TestAFailingSendStopsNoSweep(t *testing.T) {
	t.Parallel()
	f := newPlannerFixture(t, evmPlannerSeed())
	broken, _ := f.wallet(t)
	free, freeAddress := f.wallet(t)
	next, nextAddress := f.wallet(t)
	payment, sent := f.heldPayment(t, broken, f.native, "5"), f.heldPayment(t, next, f.native, "5")
	f.sendTo(t, payment, evmShopAddress)
	f.sendTo(t, sent, evmOtherShopAddress)
	f.credit(t, free, f.native, "5")
	family := f.family(map[string]*big.Int{freeAddress: ether(5), nextAddress: ether(5)}, nil)
	err := f.planner(t, failingSend{family, evmShopAddress}).Tick(context.Background())
	if swept := rowsFrom(f.rows(t), free, "sweep"); !errors.Is(err, driver.ErrBadConn) || len(swept) != 1 {
		t.Fatalf("the pass answered %v and queued %+v, want the cause named and the free address swept", err, swept)
	}
	if got := f.held(t, payment); got != "sending/"+evmShopAddress {
		t.Fatalf("the held payment is %s, want it to wait for the next pass", got)
	}
	if sends := f.sends(t, sent); !strings.HasPrefix(sends, "queued/"+evmOtherShopAddress+"/") {
		t.Fatalf("behind the failed one the other payment has the sends %q, want one", sends)
	}
}

type failingSend struct {
	Family
	to string
}

func (s failingSend) Price(ctx context.Context, candidate Candidate) (Plan, error) {
	if candidate.Destination == s.to {
		return Plan{}, driver.ErrBadConn
	}
	return s.Family.Price(ctx, candidate)
}
