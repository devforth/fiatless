package chains

import (
	"bytes"
	"strings"
	"testing"

	"fiatless/internal/models"
	btc_address "fiatless/pkg/blockchains/bitcoin/address"
	btc_wallet "fiatless/pkg/blockchains/bitcoin/wallet"
	"fiatless/pkg/utils"

	btcaddr "github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/btcec/v2"
)

const bitcoinAddressTypeTestMnemonic = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about"

// Schemes stated, not read from bitcoinKeyScheme: that mapping is the fact under test.
var bitcoinConfiguredTypes = map[string]string{
	"p2tr":   "bip86",
	"p2wpkh": "bip84",
	"p2sh":   "bip49",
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

// All three types sign, so this proves the Signable guard is consulted, not that it fires.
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
		path := generator.GetDerivationPath(utils.BitcoinCoinType, 0, 0, 0)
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
		key, err := generator.CreatePrivateKey(utils.BitcoinCoinType, 0, 0, 0)
		if err != nil {
			t.Fatalf("derive under %s: %v", scheme, err)
		}
		fingerprint := key.D.String()
		if other, clash := seen[fingerprint]; clash {
			t.Fatalf("%s and %s derive the SAME key at index 0: one of the two "+
				"purpose constants is wrong", scheme, other)
		}
		seen[fingerprint] = scheme
	}
}

// Pinned to BIP-49's published test vector; signet shares testnet's base58 prefixes.
func TestBIP49DerivesTheStandardsPublishedAddress(t *testing.T) {
	t.Parallel()
	const bip49VectorAddress = "2Mww8dCYPUpKHofjgcXcBCEGmniw9CoaiD2"

	scheme, generator := bitcoinKeyScheme(
		btc_address.P2SH, bitcoinAddressTypeTestMnemonic, "")
	if scheme != "bip49" {
		t.Fatalf("P2SH is derived under %q, not bip49", scheme)
	}
	// Coin type 1 as the vector specifies; the path shape matches production's.
	key, err := generator.CreatePrivateKey(1, 0, 0, 0)
	if err != nil {
		t.Fatalf("derive the BIP-49 vector key: %v", err)
	}
	// Through the production wallet: its address constructor is half of what this asserts.
	derived := btc_wallet.NewBitcoinWallet(
		key, models.BitcoinSignet, btc_address.P2SH).GetAddress()
	if derived == nil {
		t.Fatal("the BIP-49 wallet produced no address")
	}
	if derived.String() != bip49VectorAddress {
		t.Fatalf("BIP-49 m/49'/1'/0'/0/0 is %s, this deployment derived %s",
			bip49VectorAddress, derived.String())
	}

	// The UTXO ingester re-derives the script from the address string, so the round trip must keep the type.
	decoded, err := btc_address.NewBitcoinAddressFromString(
		derived.String(), models.BitcoinSignet)
	if err != nil {
		t.Fatalf("the derived address does not decode: %v", err)
	}
	if decoded.GetAddressType() != btc_address.P2SH {
		t.Fatalf("the derived address decodes as type %d, not P2SH",
			decoded.GetAddressType())
	}
	derivedScript, err := derived.GetScriptPubKey()
	if err != nil {
		t.Fatalf("script of the derived address: %v", err)
	}
	decodedScript, err := decoded.GetScriptPubKey()
	if err != nil {
		t.Fatalf("script of the decoded address: %v", err)
	}
	if !bytes.Equal(derivedScript, decodedScript) {
		t.Fatalf("allocation locks %x but recognition re-derives %x",
			derivedScript, decodedScript)
	}
	//nolint:staticcheck // stdlib PrivateKey.Bytes rejects secp256k1.
	btcecKey, _ := btcec.PrivKeyFromBytes(key.D.Bytes())
	wantHash := btcaddr.Hash160(btc_address.P2SHWitnessRedeemScript(btcecKey.PubKey()))
	if !bytes.Equal(derivedScript[2:22], wantHash) {
		t.Fatalf("the allocated address commits to %x, but the signer rebuilds a "+
			"redeem script hashing to %x", derivedScript[2:22], wantHash)
	}
}
