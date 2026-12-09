package tronoutbound

import (
	"context"
	"errors"
	"math/big"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/outbound"

	"github.com/google/uuid"
)

// The intent names the key that signed it, the treasury's for a payout; a payout a deposit key signed is refused.
func TestASignedTronIntentNamesTheKeyThatSignedIt(t *testing.T) {
	t.Parallel()
	deposit := outbound.DepositKey{WalletID: uuid.New()}
	for name, test := range map[string]struct {
		signer func(*testing.T, adoptionFixture) Signer
		want   error
	}{
		"the treasury's signer": {
			signer: func(_ *testing.T, f adoptionFixture) Signer { return f.signer },
		},
		"a deposit key's signer": {
			signer: func(t *testing.T, f adoptionFixture) Signer {
				key, err := NewKeySigner(f.signer.key)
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
			f := newAdoptionFixture(t)
			execution, err := f.store.Claim(context.Background(), "tron-worker", f.networks(), 2*time.Minute)
			if err != nil {
				t.Fatalf("claim the Tron withdrawal: %v", err)
			}
			if _, err := f.store.PrepareSignedTransaction(context.Background(), execution.Lease, test.signer(t, f),
				SigningRequest{
					Reference:       ReferenceBlock{Number: 1, ID: make([]byte, 32)},
					ExpirationAfter: time.Minute, MaximumFeeSun: big.NewInt(1_100_000), ProviderID: "tron-node",
				}); !errors.Is(err, test.want) {
				t.Fatalf("sign the Tron transaction = %v, want %v", err, test.want)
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
