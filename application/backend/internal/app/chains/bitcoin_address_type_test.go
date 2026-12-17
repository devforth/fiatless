package chains

import (
	"strings"
	"testing"

	btc_address "github.com/devforth/fiatless/application/backend/internal/blockchains/bitcoin/address"
	btc_wallet "github.com/devforth/fiatless/application/backend/internal/blockchains/bitcoin/wallet"
	"github.com/devforth/fiatless/application/backend/internal/chainids"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/wallet"

	"github.com/ethereum/go-ethereum/crypto"
)

const bitcoinAddressTypeTestMnemonic = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about"

// Schemes stated, not read from bitcoinKeyScheme: that mapping is the fact under test.
var bitcoinConfiguredTypes = map[string]string{
	"p2tr":   "bip86",
	"p2wpkh": "bip84",
}

// A legacy signature commits to no amount, so a lying node could turn a p2pkh treasury's coins into fees.
func TestBitcoinRefusesP2PKHAsItsOwnAddressTypeByName(t *testing.T) {
	t.Parallel()
	for _, spelling := range []string{"p2pkh", " P2PKH "} {
		parsed, err := parseBitcoinAddressType(spelling)
		if err == nil || !strings.Contains(err.Error(), "BITCOIN_WALLET_ADDRESS_TYPE p2pkh is refused") ||
			!strings.Contains(err.Error(), "does not commit to its coin's amount") ||
			!strings.Contains(err.Error(), ".env.example") || !strings.Contains(err.Error(), bitcoinWalletAddressTypes) {
			t.Fatalf("BITCOIN_WALLET_ADDRESS_TYPE=%q = %d, %v; want the named refusal", spelling, parsed, err)
		}
	}
	if btc_address.P2PKH.Signable() {
		t.Fatal("P2PKH is still a type this deployment may derive its own addresses as")
	}
}

// Own addresses are P2TR and P2WPKH only: a P2SH install stops at start, before it writes a custody root.
func TestBitcoinRefusesP2SHAsItsOwnAddressTypeAtStart(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	for _, spelling := range []string{"p2sh", " P2SH "} {
		chain := configureBitcoinChain(t, "http://127.0.0.1:1", map[string]string{"BITCOIN_WALLET_ADDRESS_TYPE": spelling})
		err := initBitcoinChain(chain, db, config.ModeTestnet)
		if err == nil || !strings.Contains(err.Error(),
			"invalid bitcoin address type in BITCOIN_WALLET_ADDRESS_TYPE: set one of p2tr, p2wpkh and recreate the api") {
			t.Fatalf("BITCOIN_WALLET_ADDRESS_TYPE=%q started with %v; want the refusal naming p2tr and p2wpkh", spelling, err)
		}
	}
	var written int64
	if err := db.Raw(`SELECT (SELECT count(*) FROM wallet_meta WHERE blockchain_id = ?) +
		(SELECT count(*) FROM chain_signer_bindings WHERE blockchain_id = ?)`,
		chainids.GetBitcoinBlockchainID(models.BitcoinSignet),
		chainids.GetBitcoinBlockchainID(models.BitcoinSignet)).Scan(&written).Error; err != nil || written != 0 {
		t.Fatalf("a refused start wrote %d custody rows (%v)", written, err)
	}
}

func TestBitcoinRefusesAnUnknownWalletAddressType(t *testing.T) {
	t.Parallel()
	for _, configured := range []string{"p2wsh", "bech32", "", "p2tr2"} {
		parsed, err := parseBitcoinAddressType(configured)
		if err == nil {
			t.Fatalf("BITCOIN_WALLET_ADDRESS_TYPE=%q was accepted as %d", configured, parsed)
		}
		if !strings.Contains(err.Error(), bitcoinWalletAddressTypes) {
			t.Fatalf("refusal must name the supported set, got: %v", err)
		}
	}
}

// Both types sign, so this proves the Signable guard is consulted, not that it fires.
func TestBitcoinAcceptsExactlyTheSignableTypes(t *testing.T) {
	t.Parallel()
	for configured := range bitcoinConfiguredTypes {
		for _, spelling := range []string{
			configured, strings.ToUpper(configured), " " + configured + " ",
		} {
			parsed, err := parseBitcoinAddressType(spelling)
			if err != nil {
				t.Fatalf("BITCOIN_WALLET_ADDRESS_TYPE=%q was refused: %v", spelling, err)
			}
			if !parsed.Signable() {
				t.Fatalf("%q parsed to a type the signer cannot unlock", spelling)
			}
			if _, err := externalBitcoinAddressType(parsed); err != nil {
				t.Fatalf("%q has no address type allocation can advertise: %v", spelling, err)
			}
		}
	}
}

func TestBitcoinDerivationSchemeMatchesItsGenerator(t *testing.T) {
	t.Parallel()
	for configured, wantScheme := range bitcoinConfiguredTypes {
		addressType, err := parseBitcoinAddressType(configured)
		if err != nil {
			t.Fatalf("parse %q: %v", configured, err)
		}
		scheme, generator := bitcoinKeyScheme(addressType, bitcoinAddressTypeTestMnemonic, "")
		if scheme != wantScheme {
			t.Fatalf("%q must be derived under %s, got %s", configured, wantScheme, scheme)
		}
		wantPurpose := "m/" + strings.TrimPrefix(scheme, "bip") + "'/"
		path := generator.GetDerivationPath(wallet.BitcoinCoinType, 0, 0, 0)
		if !strings.HasPrefix(path, wantPurpose) {
			t.Fatalf("%q records scheme %q but derives at %q", configured, scheme, path)
		}
	}
}

// Compares keys, not path strings: a miscopied purpose constant still prints the right path.
func TestEachBitcoinSchemeDerivesADistinctKey(t *testing.T) {
	t.Parallel()
	seen := map[string]string{}
	for configured := range bitcoinConfiguredTypes {
		addressType, err := parseBitcoinAddressType(configured)
		if err != nil {
			t.Fatalf("parse %q: %v", configured, err)
		}
		scheme, generator := bitcoinKeyScheme(addressType, bitcoinAddressTypeTestMnemonic, "")
		key, err := generator.CreatePrivateKey(wallet.BitcoinCoinType, 0, 0, 0)
		if err != nil {
			t.Fatalf("derive under %s: %v", scheme, err)
		}
		fingerprint := string(crypto.FromECDSA(key))
		if other, clash := seen[fingerprint]; clash {
			t.Fatalf("%s and %s derive the SAME key at index 0: one of the two "+
				"purpose constants is wrong", scheme, other)
		}
		seen[fingerprint] = scheme
	}
}

// Pinned to BIP-84's and BIP-86's published first receive addresses: a standard wallet restores what is derived here.
func TestEachOwnTypeDerivesItsStandardsPublishedAddress(t *testing.T) {
	t.Parallel()
	for configured, published := range map[string]string{
		"p2wpkh": "bc1qcr8te4kr609gcawutmrza0j4xv80jy8z306fyu",
		"p2tr":   "bc1p5cyxnuxmeuwuvkwfem96lqzszd02n6xdcjrs20cac6yqjjwudpxqkedrcr",
	} {
		addressType, err := parseBitcoinAddressType(configured)
		if err != nil {
			t.Fatalf("parse %q: %v", configured, err)
		}
		scheme, generator := bitcoinKeyScheme(addressType, bitcoinAddressTypeTestMnemonic, "")
		key, err := generator.CreatePrivateKey(wallet.BitcoinCoinType, 0, 0, 0)
		if err != nil {
			t.Fatalf("derive the %s vector key: %v", scheme, err)
		}
		// Through the production wallet: its address constructor is half of what this asserts.
		if derived := btc_wallet.NewBitcoinWallet(key, models.BitcoinMainnet, addressType).GetAddress(); derived == nil ||
			derived.String() != published {
			t.Fatalf("%s derived %v at index 0, the standard publishes %s", scheme, derived, published)
		}
	}
}
