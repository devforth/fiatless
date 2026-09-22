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

// The address is the independent witness: the containment fixture seeds bindings from signerBinding itself.
func TestBitcoinSignerBindingRecordsTheSchemeItDerives(t *testing.T) {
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
			// P2PKH testnet addresses start with m or n, so they are checked by exclusion.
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

func TestChangingTheBitcoinAddressTypeIsRefusedOnceWalletsExist(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	node := newBitcoinNodeServer(t, bitcoinruntime.MainnetReference)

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

	// Init directly: the fixture helper treats an Init failure as a broken fixture.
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
