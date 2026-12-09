package chains

import (
	"context"
	"strconv"
	"strings"
	"testing"

	bitcoinruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/bitcoin/runtime"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/constants"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// The address is the independent witness: the containment fixture seeds bindings from signerBinding itself.
func TestBitcoinSignerBindingRecordsTheSchemeItDerives(t *testing.T) {
	t.Parallel()
	for _, form := range []struct {
		addressType string
		scheme      string
		prefix      string
	}{
		{"p2tr", "bip86", "tb1p"},
		{"p2wpkh", "bip84", "tb1q"},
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

// Another address type derives another treasury, so Bitcoin halts: every address allocated before the change derives
// from another BIP purpose. It keeps its scanner and coin ingester for the addresses it knows, and writes no second
// custody root, offers no deposit address and composes neither lane that signs.
func TestChangingTheBitcoinAddressTypeHaltsBitcoin(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	node := newBitcoinNodeServer(t, bitcoinruntime.SignetReference)
	configured := func(addressType string) map[string]string {
		return map[string]string{"BITCOIN_WALLET_ADDRESS_TYPE": addressType,
			"BITCOIN_OUTBOUND_ENABLED": "true"}
	}

	original := newBitcoinContainmentChain(t, db, config.ModeTestnet, node.URL, configured("p2wpkh"))
	if err := original.Provision(context.Background()); err != nil {
		t.Fatalf("the original p2wpkh deployment failed to provision: %v", err)
	}
	if original.withdrawalWorker == nil || original.sweepWorker == nil {
		t.Fatal("the original deployment composed no lane that signs; the halt below would prove nothing")
	}
	bound, err := original.signerBinding()
	if err != nil {
		t.Fatal(err)
	}

	changed := newBitcoinContainmentChain(t, db, config.ModeTestnet, node.URL, configured("p2tr"))
	derived, err := changed.signerBinding()
	if err != nil {
		t.Fatal(err)
	}
	halts := changed.TreasuryHalts()
	if len(halts) != 1 || halts[0].Bound != bound.MainAddress || halts[0].Derived != derived.MainAddress ||
		halts[0].Network != "bip122:"+bitcoinruntime.SignetReference ||
		!strings.Contains(halts[0].Error(), `scheme "bip84" != configured "bip86"`) ||
		!strings.Contains(halts[0].Error(), "BITCOIN_WALLET_MNEMONIC and BITCOIN_WALLET_PASSPHRASE") {
		t.Fatalf("halts = %+v, want Bitcoin bound to %s (bip84), deriving %s (bip86)", halts, bound.MainAddress,
			derived.MainAddress)
	}
	if err := changed.Provision(context.Background()); err != nil {
		t.Fatalf("the halted deployment was left out: %v", err)
	}
	if changed.bundle == nil || changed.ingester == nil || changed.withdrawalWorker != nil || changed.sweepWorker != nil {
		t.Fatal("the halted deployment stopped reading or composed a lane that signs")
	}
	names := taskNames(changed)
	requireTask(t, names, "canonical-bitcoin-live-")
	requireTask(t, names, "bitcoin-utxo-ingest-")
	requireNoTask(t, names, "withdrawal")
	requireNoTask(t, names, "sweep")
	if err := changed.ValidateTasks(changed.Tasks()); err != nil {
		t.Fatalf("the halted schedule failed its own coverage check: %v", err)
	}
	if caps := changed.PublicAssetCapabilities(); len(caps) != 1 || caps[0].DepositEnabled ||
		caps[0].WithdrawalEnabled || caps[0].SweepEnabled {
		t.Fatalf("the halted deployment advertises %+v", caps)
	}
	var roots []string
	if err := db.Raw(`
		SELECT main.address FROM wallet_meta AS root JOIN wallets AS main ON main.meta_id = root.id AND main.derivation_index = 0
		 WHERE root.blockchain_id = ?`,
		constants.GetBitcoinBlockchainID(models.BitcoinSignet)).Scan(&roots).Error; err != nil ||
		len(roots) != 1 || roots[0] != bound.MainAddress {
		t.Fatalf("custody roots %v (%v), want only the bound treasury %s", roots, err, bound.MainAddress)
	}
}
