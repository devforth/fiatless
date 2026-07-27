package chains

import (
	"strings"
	"testing"

	"fiatless/pkg/utils"
)

const bitcoinAddressTypeTestMnemonic = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about"

// TestBitcoinRefusesUnsignableWalletAddressType is the startup half of the
// allocation/signing agreement.
//
// A configuration the signer cannot spend must not survive Init: allocation
// reads its address type from the wallet Init builds, so accepting p2sh here
// would hand out deposit addresses, credit what arrives on them, and take holds
// against coins no withdrawal could ever unlock. Nothing on the deposit side
// reports a problem — the first symptom is a payout that fails.
func TestBitcoinRefusesUnsignableWalletAddressType(t *testing.T) {
	for _, configured := range []string{"p2sh", "P2SH", " p2sh "} {
		parsed, err := parseBitcoinAddressType(configured)
		if err == nil {
			t.Fatalf("BITCOIN_WALLET_ADDRESS_TYPE=%q was accepted as %d, "+
				"but the withdrawal signer cannot unlock it", configured, parsed)
		}
		// An operator who set this needs to know which type was refused and what
		// to set instead; "invalid" alone reads like a typo and gets retried.
		if !strings.Contains(err.Error(), "p2sh") ||
			!strings.Contains(err.Error(), bitcoinWalletAddressTypes) {
			t.Fatalf("refusal must name the type and the supported set, got: %v", err)
		}
	}
}

// TestBitcoinAcceptsExactlyTheSignableTypes closes the other direction: every
// accepted type must be signable AND have a public spelling allocation can
// advertise, or a deployment configured with it cannot allocate at all.
func TestBitcoinAcceptsExactlyTheSignableTypes(t *testing.T) {
	for _, configured := range []string{"p2tr", "p2wpkh", "p2pkh"} {
		parsed, err := parseBitcoinAddressType(configured)
		if err != nil {
			t.Fatalf("BITCOIN_WALLET_ADDRESS_TYPE=%q was refused: %v", configured, err)
		}
		if !parsed.Signable() {
			t.Fatalf("%q parsed to a type the signer cannot unlock", configured)
		}
		if _, err := externalBitcoinAddressType(parsed); err != nil {
			t.Fatalf("%q has no address type allocation can advertise: %v", configured, err)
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
func TestBitcoinDerivationSchemeMatchesItsGenerator(t *testing.T) {
	for _, configured := range []string{"p2tr", "p2wpkh", "p2pkh"} {
		addressType, err := parseBitcoinAddressType(configured)
		if err != nil {
			t.Fatalf("parse %q: %v", configured, err)
		}
		scheme, generator := bitcoinKeyScheme(addressType, bitcoinAddressTypeTestMnemonic, "")
		wantPurpose := "m/" + strings.TrimPrefix(scheme, "bip") + "'/"
		path := generator.GetDerivationPath(utils.BitcoinCoinType, 0, 0, 0)
		if !strings.HasPrefix(path, wantPurpose) {
			t.Fatalf("%q records scheme %q but derives at %q", configured, scheme, path)
		}
	}
}
