package walletsync

import (
	"testing"

	"fiatless/internal/models"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
)

func TestMapTransfer(t *testing.T) {
	tokenID := uuid.New()
	controlled := func(addr string) bool { return addr == "A" || addr == "B" }
	amt := decimal.RequireFromString("10")
	fee := decimal.RequireFromString("0.5")

	t.Run("incoming credits the controlled recipient", func(t *testing.T) {
		got := MapTransfer(TransferEvent{TxID: "t", From: "X", To: "A", Amount: amt, Fee: fee}, tokenID, controlled)
		if len(got) != 1 {
			t.Fatalf("got %d movements, want 1", len(got))
		}
		m := got[0]
		if m.LedgerAddress != "A" || !m.Amount.Equal(amt) || m.Type != models.TransactionTypeDeposit {
			t.Fatalf("unexpected movement %+v", m)
		}
		if !m.Fee.IsZero() {
			t.Fatalf("deposit must not carry the fee, got %s", m.Fee)
		}
	})

	t.Run("outgoing debits the controlled sender with fee", func(t *testing.T) {
		got := MapTransfer(TransferEvent{TxID: "t", From: "A", To: "X", Amount: amt, Fee: fee}, tokenID, controlled)
		if len(got) != 1 {
			t.Fatalf("got %d movements, want 1", len(got))
		}
		m := got[0]
		if m.LedgerAddress != "A" || !m.Amount.Equal(amt.Neg()) || m.Type != models.TransactionTypeWithdraw || !m.Fee.Equal(fee) {
			t.Fatalf("unexpected movement %+v", m)
		}
	})

	t.Run("controlled-to-controlled mirrors RecordInternalTransfer", func(t *testing.T) {
		got := MapTransfer(TransferEvent{TxID: "t", From: "A", To: "B", Amount: amt, Fee: fee}, tokenID, controlled)
		if len(got) != 2 {
			t.Fatalf("got %d movements, want 2", len(got))
		}
		debit, credit := got[0], got[1]
		if debit.LedgerAddress != "A" || !debit.Amount.Equal(amt.Neg()) || !debit.Fee.Equal(fee) {
			t.Fatalf("unexpected debit %+v", debit)
		}
		if credit.LedgerAddress != "B" || !credit.Amount.Equal(amt) || !credit.Fee.IsZero() {
			t.Fatalf("unexpected credit %+v", credit)
		}
	})

	t.Run("dropped rows", func(t *testing.T) {
		cases := map[string]TransferEvent{
			"reverted":             {TxID: "t", From: "X", To: "A", Amount: amt, Reverted: true},
			"zero amount":          {TxID: "t", From: "X", To: "A", Amount: decimal.Zero},
			"negative amount":      {TxID: "t", From: "X", To: "A", Amount: amt.Neg()},
			"nobody controlled":    {TxID: "t", From: "X", To: "Y", Amount: amt},
			"controlled self-send": {TxID: "t", From: "A", To: "A", Amount: amt},
		}
		for name, ev := range cases {
			if got := MapTransfer(ev, tokenID, controlled); len(got) != 0 {
				t.Fatalf("%s: got %d movements, want 0", name, len(got))
			}
		}
	})
}
