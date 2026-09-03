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

// bitcoinConfiguredTypes is every spelling BITCOIN_WALLET_ADDRESS_TYPE accepts,
// against the scheme each one must be derived under. The scheme is stated here
// rather than read back from bitcoinKeyScheme because that is the fact under
// test: BIP-49 addresses are P2SH-wrapped P2WPKH and BIP-84 addresses are
// native, and a function returning "bip84" alongside a BIP-84 generator for a
// P2SH wallet would be self-consistent and still wrong.
var bitcoinConfiguredTypes = map[string]string{
	"p2tr":   "bip86",
	"p2wpkh": "bip84",
	"p2sh":   "bip49",
	"p2pkh":  "bip44",
}

// TestBitcoinRefusesAnUnknownWalletAddressType. Allocation reads its address
// type from the wallet Init builds, so a configuration that does not resolve
// must stop startup rather than fall through to a default — a deployment
// silently allocating a type the operator did not ask for hands out deposit
// addresses under the wrong derivation, permanently.
func TestBitcoinRefusesAnUnknownWalletAddressType(t *testing.T) {
	for _, configured := range []string{"p2wsh", "bech32", "", "p2tr2"} {
		parsed, err := parseBitcoinAddressType(configured)
		if err == nil {
			t.Fatalf("BITCOIN_WALLET_ADDRESS_TYPE=%q was accepted as %d", configured, parsed)
		}
		// An operator who set this needs to know what to set instead; "invalid"
		// alone reads like a typo and gets retried.
		if !strings.Contains(err.Error(), bitcoinWalletAddressTypes) {
			t.Fatalf("refusal must name the supported set, got: %v", err)
		}
	}
}

// TestBitcoinAcceptsExactlyTheSignableTypes: every accepted type must be
// signable AND have a public spelling allocation can advertise, or a deployment
// configured with it cannot allocate at all.
//
// The Signable assertion is what keeps the parse guard wired. It has no
// configured spelling that fails it today — all four types sign — so the guard
// cannot be shown firing from here; what this proves is that it is consulted,
// which is what makes it bite when a fifth type arrives unsigned.
func TestBitcoinAcceptsExactlyTheSignableTypes(t *testing.T) {
	for configured := range bitcoinConfiguredTypes {
		// Case and surrounding whitespace are an operator's, not a meaning.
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

// TestBitcoinDerivationSchemeMatchesItsGenerator.
//
// The scheme string is recorded in the custody binding as the procedure that
// produced the treasury, and it is the only instruction a recovery has. If it
// names a BIP whose path the generator did not use, an operator restoring from
// the mnemonic looks at the correct seed under the recorded scheme and finds
// nothing — the funds are not lost, but nothing on hand says where they are.
// The generator-agreement half of this is not sufficient on its own: returning
// ("bip84", BIP84) for a P2SH wallet is internally consistent and still records
// a recovery procedure that reconstructs different addresses from the same seed.
// So the expected scheme is pinned per type in bitcoinConfiguredTypes as well.
func TestBitcoinDerivationSchemeMatchesItsGenerator(t *testing.T) {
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

// TestEachBitcoinSchemeDerivesADistinctKey.
//
// The scheme names above are only meaningful if the generators behind them
// actually differ. A purpose constant copied from its neighbour — 0x80000031 is
// one bit away from 0x80000030 — produces a generator that reports "m/49'/…" in
// the path string and derives at some other purpose, which no assertion over
// strings can see. The addresses are what an operator recovers, so the keys are
// what must differ.
func TestEachBitcoinSchemeDerivesADistinctKey(t *testing.T) {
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

// TestBIP49DerivesTheStandardsPublishedAddress is the trap this work exists to
// avoid, pinned to an external answer.
//
// The custody binding records the derivation scheme as the ONLY instruction a
// recovery has, and that row is immutable. Every other test here checks this
// deployment against itself, which cannot see the case where the scheme name,
// the generator and the address constructor are mutually consistent and jointly
// wrong — a P2SH address at a BIP-84 path is exactly that, and an operator
// restoring from the mnemonic would look at the correct seed and find nothing.
//
// So the expectation comes from BIP-49's own test vector rather than from here:
// the standard mnemonic, coin type 1, account 0, first receiving address.
// Signet shares testnet's base58 prefixes, so the published address is the one
// this deployment must produce.
func TestBIP49DerivesTheStandardsPublishedAddress(t *testing.T) {
	const bip49VectorAddress = "2Mww8dCYPUpKHofjgcXcBCEGmniw9CoaiD2"

	scheme, generator := bitcoinKeyScheme(
		btc_address.P2SH, bitcoinAddressTypeTestMnemonic, "")
	if scheme != "bip49" {
		t.Fatalf("P2SH is derived under %q, not bip49", scheme)
	}
	// Coin type 1 is what the vector specifies; production passes
	// utils.BitcoinCoinType, and the path shape is identical either way.
	key, err := generator.CreatePrivateKey(1, 0, 0, 0)
	if err != nil {
		t.Fatalf("derive the BIP-49 vector key: %v", err)
	}
	// Through the production wallet, not a hand-rolled address: the constructor
	// is half of what this asserts.
	derived := btc_wallet.NewBitcoinWallet(
		key, nil, models.BitcoinSignet, btc_address.P2SH).GetAddress()
	if derived == nil {
		t.Fatal("the BIP-49 wallet produced no address")
	}
	if derived.String() != bip49VectorAddress {
		t.Fatalf("BIP-49 m/49'/1'/0'/0/0 is %s, this deployment derived %s",
			bip49VectorAddress, derived.String())
	}

	// RECOGNITION: the address this deployment hands a depositor must decode back
	// to the same locking script the signer checks against. The UTXO ingester
	// carries no script — it re-derives one from the address string — so a
	// round trip that lost the type would mint coins under a script no key
	// unlocks, counted in the balance and spendable by nobody.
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
	// And that script must commit to the one redeem script the signer can
	// rebuild, or the coin is unspendable however it was recognised.
	//nolint:staticcheck // stdlib PrivateKey.Bytes rejects secp256k1.
	btcecKey, _ := btcec.PrivKeyFromBytes(key.D.Bytes())
	wantHash := btcaddr.Hash160(btc_address.P2SHWitnessRedeemScript(btcecKey.PubKey()))
	if !bytes.Equal(derivedScript[2:22], wantHash) {
		t.Fatalf("the allocated address commits to %x, but the signer rebuilds a "+
			"redeem script hashing to %x", derivedScript[2:22], wantHash)
	}
}
