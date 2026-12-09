package xrploutbound

import (
	"context"
	"errors"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/outbound"

	"github.com/google/uuid"
)

// The intent names the key that signed it, the treasury's for a payout; a payout a deposit key signed is refused.
func TestASignedIntentNamesTheKeyThatSignedIt(t *testing.T) {
	t.Parallel()
	deposit := outbound.DepositKey{WalletID: uuid.New()}
	for name, test := range map[string]struct {
		signer func(*testing.T, *fixture) Signer
		want   error
	}{
		"the treasury's signer": {
			signer: func(_ *testing.T, f *fixture) Signer { return f.signer },
		},
		"a deposit key's signer": {
			signer: func(t *testing.T, _ *fixture) Signer {
				key, err := NewKeySigner(treasuryWallet(t))
				if err != nil {
					t.Fatal(err)
				}
				return DepositSigner{KeySigner: key, reference: deposit.Reference()}
			},
			want: outbound.ErrSignedForAnotherKind,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			execution := f.claim(t)
			if _, err := f.store.PrepareSignedTransaction(
				context.Background(), execution.Lease, test.signer(t, f), f.request(7, 1000)); !errors.Is(err, test.want) {
				t.Fatalf("prepare = %v, want %v", err, test.want)
			}
			want := []string{outbound.TreasuryKeyReference(f.blockchainID)}
			if test.want != nil {
				want = nil
			}
			var got []string
			if err := f.db.Raw(`SELECT signer_key_reference FROM signed_transaction_intents WHERE withdrawal_id = ?`,
				f.withdrawalID).Scan(&got).Error; err != nil {
				t.Fatal(err)
			}
			if len(got) != len(want) || (len(got) == 1 && got[0] != want[0]) {
				t.Fatalf("the intents name %q, want %q", got, want)
			}
		})
	}
}
