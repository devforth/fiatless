package chains

import (
	"context"
	"strconv"
	"strings"
	"testing"

	bitcoinruntime "fiatless/internal/chainsync/bitcoin/runtime"
	"fiatless/internal/config"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"

	"github.com/sethvargo/go-envconfig"
)

// TestBitcoinSignerBindingRecordsTheSchemeItDerives covers three of Bitcoin's
// four address forms, which no test reached (R0).
//
// chain_signer_bindings is immutable and is what the deployment CLAIMS about
// where its money is. The derivation scheme is a label written beside the
// address, and nothing forced the two to agree: hardcoding `scheme :=
// "bip86"` in bitcoin.go signerBinding compiled and left the entire chains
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

// TestChangingTheBitcoinAddressTypeIsRefusedOnceWalletsExist is G2 item 3's
// evidence, and it establishes that the item's premise cannot arise here.
//
// # The hazard the item names
//
// BITCOIN_WALLET_ADDRESS_TYPE is a GLOBAL default. Every deposit address is
// re-derived from its stored INDEX, and the wallets row records the index and the
// path — not the address type. So a deployment that flips the default and
// restarts would re-derive every existing address differently.
//
// It would be worse than a mismatch. The type also selects the KEY GENERATOR:
// p2tr means BIP-86, p2wpkh BIP-84, p2sh BIP-49, p2pkh BIP-44, and each derives
// from a different purpose. The key at index N under the new default is a
// different key, so the coins at the old addresses could not be signed for by
// anything the running process can produce.
//
// # Why no per-wallet column or recovery resolver is needed
//
// The item offers two remedies — persist the scheme per wallet, or resolve it
// after the fact. This deployment takes a third route, and it is stronger than
// either: the scheme is bound ONCE per network in an immutable
// chain_signer_bindings row, and Provision compares what it derives against that
// row. A changed default is refused at startup, so no wallet is ever orphaned by
// one. There is nothing to recover because the state cannot be reached.
//
// A per-wallet column would be redundant under that rule, and a recovery resolver
// would be unreachable code — worse than absent, because it would read as a
// safety net for a fall that cannot happen.
//
// This is what makes that argument evidence rather than an assertion.
func TestChangingTheBitcoinAddressTypeIsRefusedOnceWalletsExist(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	node := newBitcoinNodeServer(t, bitcoinruntime.MainnetReference)

	// The deployment as it was: native segwit, bound and provisioned.
	original := newBitcoinContainmentChain(t, db, config.ModeMainnet, node.URL,
		map[string]string{"BITCOIN_WALLET_ADDRESS_TYPE": "p2wpkh"})
	seedBitcoinSignerBinding(t, db, original)
	if err := original.Provision(context.Background()); err != nil {
		t.Fatalf("the original p2wpkh deployment failed to provision: %v", err)
	}
	bound, err := original.signerBinding()
	if err != nil {
		t.Fatal(err)
	}
	if bound.DerivationScheme != "bip84" {
		t.Fatalf("p2wpkh bound scheme %q, want bip84", bound.DerivationScheme)
	}

	// The same database, one environment variable later. Init is called directly
	// rather than through the fixture helper, because the helper treats an Init
	// failure as a broken fixture — and here the failure IS the result.
	changed := &bitcoinChain{}
	if err := envconfig.ProcessWith(context.Background(), &envconfig.Config{
		Target: changed.Config(),
		Lookuper: envconfig.MapLookuper(map[string]string{
			"BITCOIN_WALLET_MNEMONIC":     bitcoinContainmentMnemonic,
			"BITCOIN_NODE_URL":            node.URL,
			"BITCOIN_CANONICAL_ENABLED":   "true",
			"BITCOIN_WALLET_ADDRESS_TYPE": "p2tr",
		}),
	}); err != nil {
		t.Fatalf("process the changed Bitcoin configuration: %v", err)
	}

	enabled, err := changed.Init(Deps{
		Context: context.Background(), Mode: config.ModeMainnet,
		DB: db, Repos: repositories.NewRepositories(db),
	})
	if err == nil {
		t.Fatalf("a deployment that changed BITCOIN_WALLET_ADDRESS_TYPE initialized "+
			"against a database bound to the previous one (enabled=%v); every address "+
			"allocated before the change derives from a different BIP purpose, so its "+
			"coins would be unspendable by anything this process can produce", enabled)
	}

	// REFUSED AT THE CUSTODY ROOT, which is earlier than the signer binding and
	// stronger: the wallet manager compares the treasury address this
	// configuration derives against the one the chain is already rooted at, so
	// nothing downstream — not provisioning, not a lane, not an allocation — runs
	// with a mnemonic-and-scheme pair that cannot sign for existing deposits.
	//
	// The message is asserted, not just the failure, because "Init returned an
	// error" would also be satisfied by an unreachable node or a bad DSN, and
	// those are not this guarantee.
	if !strings.Contains(err.Error(), "custody root") {
		t.Fatalf("initialization failed with %v, want the custody-root refusal — a "+
			"different failure would mean the scheme change is refused by accident "+
			"rather than by the identity this chain is bound to", err)
	}
	if !strings.Contains(err.Error(), bound.MainAddress) {
		t.Fatalf("the refusal does not name the bound treasury %s: %v",
			bound.MainAddress, err)
	}
}
