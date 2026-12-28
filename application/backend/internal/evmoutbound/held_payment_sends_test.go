package evmoutbound

import (
	"maps"
	"math/big"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/treasurycustody"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
)

const shopAddress = "0x1111111111111111111111111111111111111111"

// A customer's payment of amount at source that the shop sent to shopAddress: its hold.
func (f *sweepFixture) sentAway(t *testing.T, source sweepSource, asset uuid.UUID, amount string) uuid.UUID {
	t.Helper()
	return testutil.SendHeldPayment(t, f.db, testutil.SeedCustomerPayment(t, f.db, source.walletID, asset, amount),
		source.walletID, asset, shopAddress)
}

// A held payment sent to the shop's address, from its lane to its settlement: the customer's address pays the amount and
// the fee, the treasury gets and pays nothing.
func TestAHeldPaymentsSendGoesFromItsLaneToSettlement(t *testing.T) {
	t.Parallel()
	f := seedSweepLifecycleFixture(t)
	source := f.source(t, 32)
	send := testutil.QueueSend(t, f.db, f.sentAway(t, source, f.nativeAssetID, "1"), "0.9", roomyFee)
	fee, moves := f.sweepToSettlement(t, send)
	if want := map[string]string{source.lower(): "-" + weiText(new(big.Int).Add(new(big.Int).Div(ether("9"), big.NewInt(10)),
		fee))}; !maps.Equal(moves, want) {
		t.Fatalf("the send posted %v by address, want %v", moves, want)
	}
}

// A token that takes a fee of its transfers: the shop hears what its address received, spelled as the chain spells it.
func TestAHeldPaymentsSendSaysWhatItsAddressReceived(t *testing.T) {
	t.Parallel()
	f := seedSweepFixture(t)
	source := f.source(t, 52)
	const address = "0xAb5801a7D398351b8bE11C439e05C5B3259aeC9B"
	hold := testutil.SendHeldPayment(t, f.db, testutil.SeedCustomerPayment(t, f.db, source.walletID, f.tokenAssetID, "100"),
		source.walletID, f.tokenAssetID, address)
	send := testutil.QueueSend(t, f.db, hold, "100", roomyFee)
	node := sweepNode(ether("2"), big.NewInt(1_000_000_000))
	f.asSweeper(t, node, func(worker *Worker) { cycle(t, worker, 1) })
	if len(node.sent) != 1 {
		t.Fatalf("premise: %d transactions sent, want the send", len(node.sent))
	}
	f.received = "98.5"
	f.land(t, node.sent[0], true, true, source.lower(), strings.ToLower(address), f.tokenAssetID, 6)
	f.settle(t)
	if err := outbound.EndReturn(f.db, hold); err != nil {
		t.Fatal(err)
	}
	var told string
	if err := f.db.Raw(`SELECT concat_ws(' ', held->>'status', held->>'amount_sent', sent.status)
		FROM public.held_payment(?) AS held, withdrawals AS sent WHERE sent.id = ?`, hold, send).Row().Scan(&told); err != nil {
		t.Fatal(err)
	}
	if told != "returned 98.5 confirmed" {
		t.Fatalf("the shop hears %q, want what arrived", told)
	}
}

// Neither a policy, nor Auto sweep, nor the treasury's own trouble with the token holds a held payment's send. It pays
// the shop's address, and its row holds its fee alone.
func TestAHeldPaymentsSendNeedsNoPolicyAndNoTreasury(t *testing.T) {
	t.Parallel()
	f := seedSweepFixture(t)
	coin, token := f.source(t, 51), f.source(t, 52)
	testutil.MustExec(t, f.db, `DELETE FROM chain_sweep_policies`)
	if err := treasurycustody.RecordTransferRefusal(t.Context(), f.db, f.blockchainID, f.tokenAssetID); err != nil {
		t.Fatal(err)
	}
	coinSend := testutil.QueueSend(t, f.db, f.sentAway(t, coin, f.nativeAssetID, "1"), "1", roomyFee)
	tokenSend := testutil.QueueSend(t, f.db, f.sentAway(t, token, f.tokenAssetID, "100"), "100", roomyFee)
	node := sweepNode(ether("2"), big.NewInt(1_000_000_000))
	f.asSweeper(t, node, func(worker *Worker) { cycle(t, worker, 2) })
	for _, send := range []uuid.UUID{coinSend, tokenSend} {
		if state := sweepState(t, f.db, send); state != "broadcast/1/-/1/1/-" {
			t.Fatalf("the send is %s, want it sent under its fee's hold", state)
		}
	}
	paid := map[string]string{}
	for _, wire := range node.sent {
		signed, from := decodeSent(t, wire)
		to := *signed.To()
		if len(signed.Data()) == 4+32+32 {
			to = common.BytesToAddress(signed.Data()[4 : 4+32])
		}
		paid[strings.ToLower(from.Hex())] = to.Hex() + " " + f.transferred(t, signed).String()
	}
	if want := map[string]string{coin.lower(): shopAddress + " " + ether("1").String(),
		token.lower(): shopAddress + " 100000000"}; !maps.Equal(paid, want) {
		t.Fatalf("the sends paid %v, want %v", paid, want)
	}
}

// An address that takes no coin, or that the token refuses, ends its send unsigned under a reason of its own. The
// customer's address gets no verdict: its sweeps go on. The send behind it goes in the same turn.
func TestAnAddressThatRefusesItsMoneyEndsTheSendAlone(t *testing.T) {
	t.Parallel()
	refusal := rpcAnswer{code: 3, message: "execution reverted"}
	for name, test := range map[string]struct {
		asset func(*sweepFixture) uuid.UUID
		code  string
	}{
		"the coin":  {func(f *sweepFixture) uuid.UUID { return f.nativeAssetID }, treasurycustody.NodeRefusesTransfer},
		"the token": {func(f *sweepFixture) uuid.UUID { return f.tokenAssetID }, sweepTokenRefusedCode},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := seedSweepFixture(t)
			asset := test.asset(f)
			refused, behind := f.source(t, 53), f.source(t, 54)
			first := testutil.QueueSend(t, f.db, f.sentAway(t, refused, asset, "10"), "1", roomyFee)
			second := testutil.QueueSend(t, f.db, f.sentAway(t, behind, asset, "10"), "1", roomyFee)
			node := sweepNode(ether("20"), big.NewInt(1_000_000_000))
			node.refuse = func(call ethereum.CallMsg) error {
				if strings.EqualFold(call.From.Hex(), refused.address) {
					return refusal
				}
				return nil
			}
			f.asSweeper(t, node, func(worker *Worker) { cycle(t, worker, 2) })
			if state := sweepState(t, f.db, first); state != "failed/1/"+test.code+"/0/0/"+test.code {
				t.Fatalf("the refused send is %s, want it ended unsigned as %s", state, test.code)
			}
			if state := sweepState(t, f.db, second); state != "broadcast/1/-/1/1/-" {
				t.Fatalf("the send behind it is %s, want it sent", state)
			}
			var verdicts int64
			if err := f.db.Raw(`SELECT count(*) FROM sweep_verdicts`).Row().Scan(&verdicts); err != nil || verdicts != 0 {
				t.Fatalf("the refused send left %d verdicts on its wallet (%v), want none", verdicts, err)
			}
		})
	}
}

// An ordinary sweep whose coin the node refuses to move still waits: only the shop names an address that can refuse it.
func TestASweepOfTheCoinTheNodeRefusesWaits(t *testing.T) {
	t.Parallel()
	f := seedSweepFixture(t)
	sweepID := f.sweep(t, f.db, f.source(t, 55), f.nativeAssetID, "1", roomyFee, nil)
	node := sweepNode(ether("2"), nil)
	node.estimateErr = rpcAnswer{code: 3, message: "execution reverted"}
	f.asSweeper(t, node, func(worker *Worker) { cycle(t, worker, 1) })
	if state := sweepState(t, f.db, sweepID); state != "queued/0/rpc_estimate_failed/0/0/-" {
		t.Fatalf("the sweep is %s, want it waiting for the node", state)
	}
}

// Another payment confirms and waits at the address after the send was queued, or between its claim and its signature:
// nothing is signed, and the row ends for the planner to look again.
func TestAHeldPaymentsSendIsNotSignedBesideAnotherThatWaits(t *testing.T) {
	t.Parallel()
	f := seedSweepFixture(t)
	source := f.source(t, 56)
	another := func() {
		testutil.HoldPayment(t, f.db, testutil.SeedCustomerPayment(t, f.db, source.walletID, f.tokenAssetID, "50"),
			source.walletID, f.tokenAssetID)
	}
	hold := f.sentAway(t, source, f.nativeAssetID, "1")
	send := testutil.QueueSend(t, f.db, hold, "1", roomyFee)
	node := &actingNode{fakeOutboundNode: sweepNode(ether("2"), nil), onHead: func() {
		if state := sweepState(t, f.db, send); !strings.HasPrefix(state, "signing/1/") {
			t.Errorf("premise: the send is %s when the other payment waits, want it claimed", state)
		}
		another()
	}}
	f.asSweeper(t, node, func(worker *Worker) { cycle(t, worker, 1) })
	if state := sweepState(t, f.db, send); state != "queued/1/prepare_failed/0/0/-" || len(node.sent) != 0 {
		t.Fatalf("the send is %s after %d sends, want nothing signed or sent", state, len(node.sent))
	}
	testutil.MustExec(t, f.db, `UPDATE withdrawals SET next_attempt_at = clock_timestamp() WHERE id = ?`, send)
	f.asSweeper(t, node.fakeOutboundNode, func(worker *Worker) { cycle(t, worker, 1) })
	if state := sweepState(t, f.db, send); !strings.HasPrefix(state, "failed/1/"+outbound.SweepNotAdmittedCode) ||
		len(node.sent) != 0 {
		t.Fatalf("on its next claim the send is %s after %d sends, want it ended unsigned", state, len(node.sent))
	}
}
