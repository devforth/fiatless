package tronoutbound

import (
	"slices"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/treasurycustody"

	"github.com/google/uuid"
)

const shopAddress = "TPyNPixJNqQ5T2wtCvT7DE4D66JUrBn2Ew"

// The queued send of a customer's payment of amount to shopAddress.
func (f sweepFixture) sentAway(t *testing.T, wallet, asset uuid.UUID, amount, maxFee string) uuid.UUID {
	t.Helper()
	return testutil.QueueSend(t, f.db, testutil.SendHeldPayment(t, f.db,
		testutil.SeedCustomerPayment(t, f.db, wallet, asset, amount), wallet, asset, shopAddress), amount, maxFee)
}

// Neither a policy, nor the treasury's own trouble with the token holds a held payment's send. The customer's key signs
// it to the shop's address, the row holds its fee alone and the token is never asked about the treasury.
func TestATronHeldPaymentIsSentToTheShopsAddress(t *testing.T) {
	t.Parallel()
	f := newSweepFixture(t)
	token := f.sweepableToken(t)
	wallet, deposit := f.depositWallet(t, 31)
	other, otherDeposit := f.depositWallet(t, 32)
	mustExec(t, f.db, `DELETE FROM chain_sweep_policies`)
	if err := treasurycustody.RecordTransferRefusal(t.Context(), f.db, f.blockchainID, token.assetID); err != nil {
		t.Fatal(err)
	}
	coin := f.sentAway(t, wallet, f.assetID, "4.68", "320000")
	tokens := f.sentAway(t, other, token.assetID, "5", "2000000")
	node := &sweepNode{trx: map[string]int64{deposit: 4_680_000 + nativeSweepCapSun, otherDeposit: tokenSweepCapSun},
		tokens: map[string]int64{otherDeposit: 5_000_000}, refuses: map[string]bool{f.signer.Address(): true, shopAddress: true}}
	f.sweepCycle(t, node)
	f.sweepCycle(t, node)
	for id, want := range map[uuid.UUID]string{
		coin:   "broadcast - - attempts=1 intents=1 holds=network_fee:0.32",
		tokens: "broadcast - - attempts=1 intents=1 holds=network_fee:2",
	} {
		if got := f.text(t, sweepState, id); got != want {
			t.Fatalf("the send = %q, want %q", got, want)
		}
	}
	signed := f.signed(t, coin, deposit).Parameters()
	if signed.DestinationAddress != shopAddress || signed.ContractAddress != nil || signed.AmountSun != "4680000" {
		t.Fatalf("signed %+v, want 4.68 TRX to %s", signed, shopAddress)
	}
	signed = f.signed(t, tokens, otherDeposit).Parameters()
	if signed.DestinationAddress != shopAddress || signed.ContractAddress == nil || signed.AmountSun != "5000000" {
		t.Fatalf("signed %+v, want 5 of the token to %s", signed, shopAddress)
	}
	if senders := slices.Compact(slices.Clone(node.senders)); !slices.Equal(senders, []string{otherDeposit}) {
		t.Fatalf("simulated the transfers of %v, want the customer's address alone", senders)
	}
}

// The token refuses the transfer to the shop's address: the send ends unsigned, and the customer's address gets no
// verdict, so its sweeps go on.
func TestATronTokenThatRefusesTheShopsAddressEndsTheSendAlone(t *testing.T) {
	t.Parallel()
	f := newSweepFixture(t)
	token := f.sweepableToken(t)
	wallet, deposit := f.depositWallet(t, 33)
	send := f.sentAway(t, wallet, token.assetID, "5", "2000000")
	node := &sweepNode{trx: map[string]int64{deposit: tokenSweepCapSun}, tokens: map[string]int64{deposit: 5_000_000},
		refuses: map[string]bool{deposit: true}}
	f.sweepCycle(t, node)
	const code = treasurycustody.TokenRefusesTransfer
	if got, want := f.text(t, sweepState, send), "failed "+code+" "+code+" attempts=1 intents=0 holds=-"; got != want {
		t.Fatalf("the refused send = %q, want %q", got, want)
	}
	if verdicts := f.scalar(t, `SELECT count(*) FROM sweep_verdicts`); verdicts != 0 || node.sends != 0 {
		t.Fatalf("the refused send left %d verdicts and was sent %d times, want none", verdicts, node.sends)
	}
}

// Another payment confirms and waits at the address between the send's claim and its signature: nothing is signed.
func TestATronHeldPaymentIsNotSignedBesideAnotherThatWaits(t *testing.T) {
	t.Parallel()
	f := newSweepFixture(t)
	token := f.sweepableToken(t)
	wallet, deposit := f.depositWallet(t, 34)
	send := f.sentAway(t, wallet, token.assetID, "5", "2000000")
	node := &sweepNode{trx: map[string]int64{deposit: tokenSweepCapSun}, tokens: map[string]int64{deposit: 5_000_000}}
	node.onSimulate = func() {
		node.onSimulate = nil
		testutil.HoldPayment(t, f.db, testutil.SeedCustomerPayment(t, f.db, wallet, f.assetID, "7"), wallet, f.assetID)
	}
	f.sweepAsRuntime(t, node, func(worker *SweepWorker) { _ = worker.ProcessNext(t.Context()) })
	if got := f.scalar(t, `SELECT count(*) FROM signed_transaction_intents WHERE withdrawal_id = ?`, send); got != 0 ||
		node.sends != 0 {
		t.Fatalf("beside another payment that waits the send signed %d times and was sent %d times (%s)", got, node.sends,
			f.text(t, sweepState, send))
	}
	mustExec(t, f.db, `UPDATE withdrawals SET next_attempt_at = clock_timestamp() WHERE id = ? AND status = 'queued'`, send)
	f.sweepAsRuntime(t, node, func(worker *SweepWorker) { _ = worker.ProcessNext(t.Context()) })
	if got := f.text(t, sweepState, send); node.sends != 0 ||
		!strings.HasPrefix(got, "failed "+outbound.SweepNotAdmittedCode) {
		t.Fatalf("on its next claim the send = %q, sent %d times, want it ended unsigned", got, node.sends)
	}
}
