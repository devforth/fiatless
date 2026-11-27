package tronoutbound

import (
	"context"
	"math/big"
	"testing"
	"time"

	"fiatless/internal/outbound"

	"github.com/google/uuid"
)

// The intent names the key that signed it: a deposit key by its wallet, the treasury's by the network's binding.
func TestASignedTronIntentNamesTheKeyThatSignedIt(t *testing.T) {
	t.Parallel()
	deposit := outbound.DepositKey{WalletID: uuid.New()}
	for name, test := range map[string]struct {
		signer func(*testing.T, adoptionFixture) Signer
		want   func(adoptionFixture) string
	}{
		"the treasury's signer": {
			signer: func(_ *testing.T, f adoptionFixture) Signer { return f.signer },
			want:   func(f adoptionFixture) string { return outbound.TreasuryKeyReference(f.blockchainID) },
		},
		"a deposit key's signer": {
			signer: func(t *testing.T, f adoptionFixture) Signer {
				key, err := NewKeySigner(f.signer.key)
				if err != nil {
					t.Fatal(err)
				}
				return DepositSigner{KeySigner: key, reference: deposit.Reference()}
			},
			want: func(adoptionFixture) string { return deposit.Reference() },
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
				}); err != nil {
				t.Fatalf("sign the Tron transaction: %v", err)
			}
			if got := f.text(t, `SELECT signer_key_reference FROM signed_transaction_intents WHERE withdrawal_id = ?`,
				f.withdrawalID); got != test.want(f) {
				t.Fatalf("the intent names %q, want %q", got, test.want(f))
			}
		})
	}
}
