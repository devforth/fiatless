package chains

import (
	"strconv"
	"strings"
	"testing"

	"fiatless/internal/config"
	"fiatless/internal/testutil"
)

// TestBitcoinSignerBindingRecordsTheSchemeItDerives covers three of Bitcoin's
// four address forms, which no test reached (R0).
//
// chain_signer_bindings is immutable and is what the deployment CLAIMS about
// where its money is. The derivation scheme is a label written beside the
// address, and nothing forced the two to agree: hardcoding
// `scheme := "bip86"` at bitcoin.go:922 compiled and left the entire chains
// package green, which is a deployment holding BIP-84 segwit keys while its
// custody record says taproot. Restart drift-detection then compares the wrong
// scheme against itself and finds no drift, and a recovery that trusted the
// record would look for keys on a derivation path that was never used.
//
// The containment fixture cannot catch this: it seeds the binding row FROM
// chain.signerBinding(), so it agrees with whatever that returns. The
// independent evidence here is the ADDRESS — derived from the key material
// rather than from the label — which pins the scheme to the keys that actually
// exist.
func TestBitcoinSignerBindingRecordsTheSchemeItDerives(t *testing.T) {
	// Testnet human-readable prefixes. They come from the encoding, so an
	// address that starts with them was produced by that form's key.
	for _, form := range []struct {
		addressType string
		scheme      string
		prefix      string
	}{
		{"p2tr", "bip86", "tb1p"},
		{"p2wpkh", "bip84", "tb1q"},
		{"p2sh", "bip49", "2"},
		{"p2pkh", "bip44", ""},
	} {
		t.Run(form.addressType, func(t *testing.T) {
			db := testutil.NewPostgresDB(t)
			seedBuiltinBindingNetworks(t, db)
			chain := newBitcoinContainmentChain(
				t, db, config.ModeTestnet, "http://127.0.0.1:1",
				map[string]string{"BITCOIN_WALLET_ADDRESS_TYPE": form.addressType})

			binding, err := chain.signerBinding()
			if err != nil {
				t.Fatalf("derive the %s signer binding: %v", form.addressType, err)
			}
			if binding.DerivationScheme != form.scheme {
				t.Fatalf("%s recorded derivation scheme %q, want %q: the custody "+
					"record does not name the keys this deployment derives",
					form.addressType, binding.DerivationScheme, form.scheme)
			}
			if binding.MainAddress == "" {
				t.Fatalf("%s recorded no treasury address", form.addressType)
			}
			// P2PKH testnet addresses start with m or n depending on the key, so
			// they are checked by exclusion rather than by prefix.
			switch form.prefix {
			case "":
				if strings.HasPrefix(binding.MainAddress, "tb1") ||
					strings.HasPrefix(binding.MainAddress, "2") {
					t.Fatalf("%s derived %q, which is not a legacy address: the "+
						"scheme label and the key material disagree",
						form.addressType, binding.MainAddress)
				}
			default:
				if !strings.HasPrefix(binding.MainAddress, form.prefix) {
					t.Fatalf("%s derived %q, want a %q address: the scheme label and "+
						"the key material disagree",
						form.addressType, binding.MainAddress, form.prefix)
				}
			}
			// The recorded PATH is the third independent witness, and the one that
			// makes the scheme label non-tautological: BIP-86 keys live under
			// m/86'/…, so a binding labelled bip86 whose path says 84' is claiming
			// a derivation nobody used. The coin type is read from the same path
			// rather than asserted against a constant, so this cannot pass by
			// restating the code it checks.
			wantPrefix := "m/" + strings.TrimPrefix(form.scheme, "bip") + "'/" +
				strconv.FormatInt(int64(binding.CoinType), 10) + "'/"
			if !strings.HasPrefix(binding.MainDerivationPath, wantPrefix) {
				t.Fatalf("%s recorded scheme %q with path %q, which does not start "+
					"with %q: the label and the derivation disagree",
					form.addressType, binding.DerivationScheme,
					binding.MainDerivationPath, wantPrefix)
			}
		})
	}
}
