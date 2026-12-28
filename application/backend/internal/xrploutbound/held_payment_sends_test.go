package xrploutbound

import (
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The address the shop names; the fixtures' payouts go there too.
const shopAddress = destinationAddress

// A customer's payment of 24 XRP that the shop sent to shopAddress with tag, and the queued row that sends amount of it.
func (s *sweepFixture) send(t *testing.T, amount string, tag *uint32) uuid.UUID {
	t.Helper()
	hold := testutil.SendHeldPayment(t, s.db, testutil.SeedCustomerPayment(t, s.db, s.deposit.WalletID, s.assetID, "24"),
		s.deposit.WalletID, s.assetID, shopAddress)
	if tag != nil {
		testutil.WithTriggersDisabled(t, s.db, "payment_holds", func(tx *gorm.DB) {
			mustExec(t, tx, `UPDATE payment_holds SET destination_tag = ? WHERE id = ?`, *tag, hold)
		})
	}
	return testutil.QueueSend(t, s.db, hold, amount, fmt.Sprint(sweepFeeDrops))
}

// A held payment's send goes from the customer's account to the shop's with the shop's tag, the first payment of an
// account that does not exist yet too. No policy and nothing the treasury refuses holds it; an ordinary sweep waits.
func TestAHeldPaymentsXRPGoesToTheShopWithItsTag(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		// The shop's account, nil without one.
		shop     *AccountState
		tag      *uint32
		treasury func(*sweepNode)
		// Why an ordinary sweep beside it waits.
		held string
	}{
		"to an account with no tag":      {shop: &AccountState{}},
		"to an account that asks for it": {shop: &AccountState{Flags: lsfRequireDestTag}, tag: new(uint32(4294967295))},
		"to a tag of zero":               {shop: &AccountState{Flags: lsfRequireDestTag}, tag: new(uint32(0))},
		"to an account it creates":       {},
		"past a treasury that asks for a tag": {shop: &AccountState{}, held: TreasuryNeedsTag,
			treasury: func(n *sweepNode) { n.setFlags(lsfRequireDestTag) }},
		"past a treasury without an account": {shop: &AccountState{}, held: TreasuryUnfunded,
			treasury: func(n *sweepNode) { delete(n.accounts, treasuryAddress) }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newSweepFixture(t)
			if test.shop != nil {
				s.node.accounts[shopAddress] = *test.shop
			}
			if test.treasury != nil {
				test.treasury(s.node)
			}
			sweep := uuid.Nil
			if test.held != "" {
				sweep = s.sweepOf(t, s.depositAt(t, 9), s.assetID, "0.5", "20")
			}
			mustExec(t, s.db, `DELETE FROM chain_sweep_policies`)
			id := s.send(t, "23.99998", test.tag)
			s.run(t)
			if state, holds := s.state(t, id), s.holds(t, id); state != "broadcast/1/-/1" ||
				holds != fmt.Sprintf("network_fee:active:%d", sweepFeeDrops) || len(s.node.sent) != 1 {
				t.Fatalf("the send is %s holding %s after %d sends, want it sent holding its fee", state, holds,
					len(s.node.sent))
			}
			raw, err := hex.DecodeString(s.node.sent[0])
			if err != nil {
				t.Fatal(err)
			}
			want := map[string]any{
				"TransactionType": "Payment", "Account": s.deposit.Address, "Destination": shopAddress,
				"Amount": "23999980", "Fee": "20", "Sequence": uint32(5), "LastLedgerSequence": uint32(1020),
			}
			if test.tag != nil {
				want["DestinationTag"] = *test.tag
			}
			if err := VerifySignedPayment(raw, want); err != nil {
				t.Fatalf("the sent bytes: %v", err)
			}
			if test.held != "" {
				if got := s.state(t, sweep); got != "queued/0/"+test.held+"/0" {
					t.Fatalf("beside the send an ordinary sweep is %s, want it held by the treasury", got)
				}
			}
		})
	}
}

// What the shop's account refuses ends the send unsigned under the payouts' code; an answer the node owes is waited for.
func TestAnAccountThatRefusesItsXRPEndsTheSendAlone(t *testing.T) {
	t.Parallel()
	unanswered := errors.New("XRPL account_info returned HTTP 503")
	for name, test := range map[string]struct {
		shop   *AccountState
		unread error
		amount string
		tag    *uint32
		want   string
	}{
		"it does not exist and gets less than the reserve": {amount: "0.999999",
			want: "failed/1/destination_account_below_reserve/0"},
		"it asks for a tag": {shop: &AccountState{Flags: lsfRequireDestTag}, amount: "2",
			want: "failed/1/destination_tag_required/0"},
		"it authorizes its senders": {shop: &AccountState{Flags: lsfDepositAuth}, amount: "2",
			want: "failed/1/destination_refuses_the_sender/0"},
		"it authorizes its senders and has tag": {shop: &AccountState{Flags: lsfDepositAuth | lsfRequireDestTag}, tag: new(uint32(7)), amount: "2",
			want: "failed/1/destination_refuses_the_sender/0"},
		"the node does not answer": {unread: unanswered, amount: "2",
			want: "queued/0/rpc_estimate_failed/0"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newSweepFixture(t)
			if test.shop != nil {
				s.node.accounts[shopAddress] = *test.shop
			}
			if test.unread != nil {
				s.node.unread[shopAddress] = test.unread
			}
			id := s.send(t, test.amount, test.tag)
			if err := s.cycle(t); !errors.Is(err, test.unread) {
				t.Fatalf("the cycle answered %v, want %v", err, test.unread)
			}
			if state, holds := s.state(t, id), s.holds(t, id); state != test.want || holds != "-" || len(s.node.sent) != 0 {
				t.Fatalf("the send is %s holding %s after %d sends, want %s and nothing held or sent", state, holds,
					len(s.node.sent), test.want)
			}
			if said := s.scalar(t, `SELECT (SELECT count(*) FROM sweep_verdicts) || '/' ||
				(SELECT count(*) FROM treasury_transfer_refusals) || '/' ||
				(SELECT count(*) FROM lane_item_quarantine)`); said != "0/0/0" {
				t.Fatalf("the send left %s verdicts, treasury refusals and wallets set aside, want none", said)
			}
		})
	}
}

// The reserve stays: a customer's account that cannot keep it beside the send is planned again, whoever gets the money.
func TestAHeldPaymentsSendNeverSpendsTheReserve(t *testing.T) {
	t.Parallel()
	s := newSweepFixture(t)
	s.node.accounts[shopAddress] = AccountState{}
	account := s.node.accounts[s.deposit.Address]
	account.BalanceDrops--
	s.node.accounts[s.deposit.Address] = account
	id := s.send(t, "23.99998", nil)
	s.run(t)
	if got := s.state(t, id); got != "failed/1/"+SweepStaleCode+"/0" || len(s.node.sent) != 0 {
		t.Fatalf("the send is %s after %d sends, want it unsigned", got, len(s.node.sent))
	}
}

// Another payment confirms and waits at the address between the send's claim and its signature: nothing is signed.
func TestAHeldPaymentsXRPIsNotSignedBesideAnotherThatWaits(t *testing.T) {
	t.Parallel()
	s := newSweepFixture(t)
	s.node.accounts[shopAddress] = AccountState{}
	id := s.send(t, "2", nil)
	s.node.onAccount = func(address string) {
		if address == shopAddress {
			testutil.HoldPayment(t, s.db, testutil.SeedCustomerPayment(t, s.db, s.deposit.WalletID, s.assetID, "5"),
				s.deposit.WalletID, s.assetID)
		}
	}
	if err := s.cycle(t); !errors.Is(err, outbound.ErrNotAdmitted) || !slices.Contains(s.node.asked, shopAddress) {
		t.Fatalf("signing beside the payment that waits = %v, want it not admitted", err)
	}
	if got := s.state(t, id); got != "queued/1/signing_failed/0" || len(s.node.sent) != 0 {
		t.Fatalf("the send is %s after %d sends, want nothing signed or sent", got, len(s.node.sent))
	}
}
