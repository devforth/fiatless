package confirmationworker

import (
	"slices"
	"strings"
	"testing"

	chainevm "github.com/devforth/fiatless/application/backend/internal/chainsync/evm"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
)

// A held payment sent to the shop's address leaves the ledger with the customer's address, its fee beside it, whoever
// paid that fee; what the shop's address got is nobody's here.
func TestAHeldPaymentsSendLeavesTheLedgerWithItsFee(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		network  treasuryNetwork
		protocol string
		token    bool
		// The treasury pays the network's fee of every transaction.
		treasuryPays bool
	}{
		"the coin on tron":   {tronTreasury, "tron", false, false},
		"a token on tron":    {tronTreasury, "tron", true, false},
		"the coin on evm":    {evmChecksummedTreasury, "evm", false, false},
		"a token on evm":     {evmChecksummedTreasury, "evm", true, false},
		"the coin on solana": {solanaTreasury, "solana", false, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := seedMoveNetwork(t, test.network, test.protocol)
			ours, treasury, shop := m.at(m.network.ours), m.at(m.network.treasury), m.at(m.network.foreign)
			asset := m.assetID
			if test.token {
				asset = m.token(t)
			}
			payment := m.land(t, 30, m.nextHash(), treasuryEffect{address: shop, amount: "-10", asset: asset},
				treasuryEffect{address: ours, amount: "10", asset: asset, wallet: &m.oursWalletID})
			m.confirm(t)

			hold := testutil.SendHeldPayment(t, m.db, payment, m.depositID, asset, m.network.foreign)
			send := testutil.QueueSend(t, m.db, hold, "9.99", "1000000")
			hash, _ := m.sign(t, send, m.network.ours)
			m.broadcast(t, send, hash)
			payer, wallet := ours, &m.oursWalletID
			if test.treasuryPays {
				payer, wallet = treasury, nil
			}
			landed := m.land(t, 40, hash,
				treasuryEffect{address: ours, amount: "-9.99", asset: asset, wallet: &m.oursWalletID},
				treasuryEffect{address: payer, amount: "-0.01", fee: true, wallet: wallet},
				treasuryEffect{address: shop, amount: "9.99", asset: asset})
			m.confirm(t)

			if got, want := m.posted(t, landed), []string{ours + " debit 9.99", payer + " debit 0.01"}; !slices.Equal(got, want) {
				t.Fatalf("the send's postings = %q, want what left and the fee, each once: %q", got, want)
			}
			if status, linked := m.status(t, send); status != "confirming" || linked == nil || *linked != landed {
				t.Fatalf("the send is %s linked to %v, want confirming on its transaction %s", status, linked, landed)
			}
			if test.token {
				requireAmount(t, "the token's balance", m.balance(t, asset), "0.01")
				requireAmount(t, "the coin's balance", m.balance(t, m.assetID), "-0.01")
			} else {
				requireAmount(t, "the coin's balance", m.balance(t, asset), "0")
			}
			before := m.postings(t)
			m.requireIdle(t)
			m.confirm(t)
			if after := m.postings(t); after != before {
				t.Fatalf("the late work posted %d more, want none", after-before)
			}
		})
	}
}

// Confirmed again after the shop named an address: the amount to send falls with the payment and never grows.
func TestAnAnsweredPaymentsAmountOnlyFalls(t *testing.T) {
	holdPayments(t)
	for _, status := range []string{"needs_approval", "sending"} {
		t.Run(status, func(t *testing.T) {
			f := seedEVMCustomers(t)
			var paid uuid.UUID
			for round, step := range []struct {
				atomic int64
				amount string
			}{{100_000_000, "100"}, {60_000_000, "60"}, {80_000_000, "60"}} {
				contract := f.contract
				transaction := f.observedAt(t, int64(100+round), "0x"+strings.Repeat("a1", 31)+"0"+string(rune('0'+round)),
					chainevm.Observation{TxHash: "0x" + strings.Repeat("db", 32), From: f.stranger, To: &contract,
						ValueAtomic: "0", FeeAtomic: "21000000000000", Input: "0x", Succeeded: true,
						Logs: []chainevm.LogObservation{erc20TransferLog(3, f.contract, f.stranger, f.customerA, step.atomic)}})
				if round > 0 {
					f.reorg(t, paid, "0x"+strings.Repeat("a1", 31)+"0"+string(rune('0'+round-1)))
				}
				paid = writeAsScanner(t, f.db, f.blockchainID, transaction, f.addressMode())
				confirmNamed(t, f.db, f.blockchainID, chainevm.Stream, paid, transaction.Block)
				if round == 0 {
					mustExec(t, f.db, `UPDATE payment_holds SET status = ?, destination_address = ?, answered_at = clock_timestamp()`,
						status, f.stranger)
				}
				holds := holdsOf(t, f.db, paid)
				if len(holds) != 1 || holds[0].Amount != step.amount || holds[0].Status != status {
					t.Fatalf("confirmation %d left the holds %+v, want %s, %s", round+1, holds, step.amount, status)
				}
			}
		})
	}
}

// Money that already left the address when its payment is first told, as after a restore: the first question says so.
func TestTheFirstQuestionSaysTheMoneyLeft(t *testing.T) {
	holdPayments(t)
	for name, gone := range map[string]bool{"it is there": false, "it left": true} {
		t.Run(name, func(t *testing.T) {
			m := seedMoveNetwork(t, tronTreasury, "tron")
			ours, foreign := m.network.ours, m.network.foreign
			payment := m.land(t, 30, m.nextHash(), treasuryEffect{address: foreign, amount: "-10"},
				treasuryEffect{address: ours, amount: "10", wallet: &m.oursWalletID})
			if gone {
				m.land(t, 31, m.nextHash(), treasuryEffect{address: ours, amount: "-10", wallet: &m.oursWalletID},
					treasuryEffect{address: foreign, amount: "10"})
			}
			m.confirm(t)
			var reason string
			if err := m.db.Raw(`SELECT COALESCE(reason, '') FROM payment_holds WHERE chain_transaction_id = ?`, payment).
				Row().Scan(&reason); err != nil {
				t.Fatal(err)
			}
			if want := map[bool]string{true: outbound.ReasonMoneyLeft}[gone]; reason != want {
				t.Fatalf("the question's reason is %q, want %q", reason, want)
			}
		})
	}
}
