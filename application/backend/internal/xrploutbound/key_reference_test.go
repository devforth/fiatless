package xrploutbound

import (
	"context"
	"testing"

	"fiatless/internal/outbound"

	"github.com/google/uuid"
)

// The intent names the key that signed it: a deposit key by its wallet, the treasury's by the network's binding.
func TestASignedIntentNamesTheKeyThatSignedIt(t *testing.T) {
	t.Parallel()
	deposit := outbound.DepositKey{WalletID: uuid.New()}
	for name, test := range map[string]struct {
		signer func(*testing.T, *fixture) Signer
		want   func(*fixture) string
	}{
		"the treasury's signer": {
			signer: func(_ *testing.T, f *fixture) Signer { return f.signer },
			want:   func(f *fixture) string { return outbound.TreasuryKeyReference(f.blockchainID) },
		},
		"a deposit key's signer": {
			signer: func(t *testing.T, _ *fixture) Signer {
				key, err := NewKeySigner(treasuryWallet(t))
				if err != nil {
					t.Fatal(err)
				}
				return DepositSigner{KeySigner: key, reference: deposit.Reference()}
			},
			want: func(*fixture) string { return deposit.Reference() },
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			execution := f.claim(t)
			if _, err := f.store.PrepareSignedTransaction(
				context.Background(), execution.Lease, test.signer(t, f), f.request(7, 1000)); err != nil {
				t.Fatalf("prepare: %v", err)
			}
			if got := f.scalar(t, `SELECT signer_key_reference FROM signed_transaction_intents WHERE withdrawal_id = ?`,
				f.withdrawalID); got != test.want(f) {
				t.Fatalf("the intent names %q, want %q", got, test.want(f))
			}
		})
	}
}
