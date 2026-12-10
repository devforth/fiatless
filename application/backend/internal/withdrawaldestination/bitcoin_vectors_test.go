package withdrawaldestination

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/address/v2/bech32"

	"github.com/devforth/fiatless/application/backend/internal/models"
)

// What one network makes of an address: its type and output script, or the refusal.
type bitcoinAnswer struct {
	kind    AddressType
	script  string
	refusal error
}

func pays(kind AddressType, script string) bitcoinAnswer {
	return bitcoinAnswer{kind: kind, script: script}
}

// Every segwit address vector of BIP-173 and BIP-350, and Bitcoin Core's key_io_valid.json for the base58 types,
// mainnet P2WSH and future witness versions, on both networks. BIP-350 voids BIP-173's v1+ vectors (bech32
// checksum), and witness versions 2 to 16 pay no key anyone holds today.
func TestEveryBitcoinAddressVectorOnBothNetworks(t *testing.T) {
	t.Parallel()
	wrong := bitcoinAnswer{refusal: ErrWrongNetwork}
	invalid := bitcoinAnswer{refusal: ErrInvalidAddress}
	unpayable := bitcoinAnswer{refusal: ErrUnsupportedType}
	for _, vector := range []struct {
		address         string
		mainnet, signet bitcoinAnswer
	}{
		// BIP-173, valid.
		{"BC1QW508D6QEJXTDG4Y5R3ZARVARY0C5XW7KV8F3T4",
			pays(AddressTypeBitcoinBech32, "0014751e76e8199196d454941c45d1b3a323f1433bd6"), wrong},
		{"tb1qrp33g0q5c5txsp9arysrx4k6zdkfs4nce4xj0gdcccefvpysxf3q0sl5k7", wrong,
			pays(AddressTypeBitcoinP2WSH, "00201863143c14c5166804bd19203356da136c985678cd4d27a1b8c6329604903262")},
		{"bc1pw508d6qejxtdg4y5r3zarvary0c5xw7kw508d6qejxtdg4y5r3zarvary0c5xw7k7grplx", invalid, invalid},
		{"BC1SW50QA3JX3S", invalid, invalid},
		{"bc1zw508d6qejxtdg4y5r3zarvaryvg6kdaj", invalid, invalid},
		{"tb1qqqqqp399et2xygdj5xreqhjjvcmzhxw4aywxecjdzew6hylgvsesrxh6hy", wrong,
			pays(AddressTypeBitcoinP2WSH, "0020000000c4a5cad46221b2a187905e5266362b99d5e91c6ce24d165dab93e86433")},
		// BIP-173, invalid.
		{"tc1qw508d6qejxtdg4y5r3zarvary0c5xw7kg3g4ty", invalid, invalid},
		{"bc1qw508d6qejxtdg4y5r3zarvary0c5xw7kv8f3t5", invalid, invalid},
		{"BC13W508D6QEJXTDG4Y5R3ZARVARY0C5XW7KN40WF2", invalid, invalid},
		{"bc1rw5uspcuh", invalid, invalid},
		{"bc10w508d6qejxtdg4y5r3zarvary0c5xw7kw508d6qejxtdg4y5r3zarvary0c5xw7kw5rljs90", invalid, invalid},
		{"BC1QR508D6QEJXTDG4Y5R3ZARVARYV98GJ9P", invalid, invalid},
		{"tb1qrp33g0q5c5txsp9arysrx4k6zdkfs4nce4xj0gdcccefvpysxf3q0sL5k7", invalid, invalid},
		{"bc1zw508d6qejxtdg4y5r3zarvaryvqyzf3du", invalid, invalid},
		{"tb1qrp33g0q5c5txsp9arysrx4k6zdkfs4nce4xj0gdcccefvpysxf3pjxtptv", invalid, invalid},
		{"bc1gmk9yu", invalid, invalid},
		// BIP-350, valid; its first, second and sixth repeat BIP-173's.
		{"bc1pw508d6qejxtdg4y5r3zarvary0c5xw7kw508d6qejxtdg4y5r3zarvary0c5xw7kt5nd6y", unpayable, unpayable},
		{"BC1SW50QGDZ25J", unpayable, unpayable},
		{"bc1zw508d6qejxtdg4y5r3zarvaryvaxxpcs", unpayable, unpayable},
		{"tb1pqqqqp399et2xygdj5xreqhjjvcmzhxw4aywxecjdzew6hylgvsesf3hn0c", wrong,
			pays(AddressTypeBitcoinP2TR, "5120000000c4a5cad46221b2a187905e5266362b99d5e91c6ce24d165dab93e86433")},
		{"bc1p0xlxvlhemja6c4dqv22uapctqupfhlxm9h8z3k2e72q4k9hcz7vqzk5jj0",
			pays(AddressTypeBitcoinP2TR, "512079be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798"), wrong},
		// BIP-350, invalid.
		{"tc1p0xlxvlhemja6c4dqv22uapctqupfhlxm9h8z3k2e72q4k9hcz7vq5zuyut", invalid, invalid},
		{"bc1p0xlxvlhemja6c4dqv22uapctqupfhlxm9h8z3k2e72q4k9hcz7vqh2y7hd", invalid, invalid},
		{"tb1z0xlxvlhemja6c4dqv22uapctqupfhlxm9h8z3k2e72q4k9hcz7vqglt7rf", invalid, invalid},
		{"BC1S0XLXVLHEMJA6C4DQV22UAPCTQUPFHLXM9H8Z3K2E72Q4K9HCZ7VQ54WELL", invalid, invalid},
		{"bc1qw508d6qejxtdg4y5r3zarvary0c5xw7kemeawh", invalid, invalid},
		{"tb1q0xlxvlhemja6c4dqv22uapctqupfhlxm9h8z3k2e72q4k9hcz7vq24jc47", invalid, invalid},
		{"bc1p38j9r5y49hruaue7wxjce0updqjuyyx0kh56v8s25huc6995vvpql3jow4", invalid, invalid},
		{"BC130XLXVLHEMJA6C4DQV22UAPCTQUPFHLXM9H8Z3K2E72Q4K9HCZ7VQ7ZWS8R", invalid, invalid},
		{"bc1pw5dgrnzv", invalid, invalid},
		{"bc1p0xlxvlhemja6c4dqv22uapctqupfhlxm9h8z3k2e72q4k9hcz7v8n0nx0muaewav253zgeav", invalid, invalid},
		{"tb1p0xlxvlhemja6c4dqv22uapctqupfhlxm9h8z3k2e72q4k9hcz7vq47Zagq", invalid, invalid},
		{"bc1p0xlxvlhemja6c4dqv22uapctqupfhlxm9h8z3k2e72q4k9hcz7v07qwwzcrf", invalid, invalid},
		{"tb1p0xlxvlhemja6c4dqv22uapctqupfhlxm9h8z3k2e72q4k9hcz7vpggkg4j", invalid, invalid},
		// Bitcoin Core's key_io_valid.json, main and signet.
		{"1FsSia9rv4NeEwvJ2GvXrX7LyxYspbN2mo",
			pays(AddressTypeBitcoinP2PKH, "76a914a31c06bd463e3923bc1aadbde48b16976c08071788ac"), wrong},
		{"36j4NfKv6Akva9amjWrLG6MuSQym1GuEmm",
			pays(AddressTypeBitcoinP2SH, "a914373b819a068f32b7a6b38b6b38729647cfde01c287"), wrong},
		{"bc1qvyq0cc6rahyvsazfdje0twl7ez82ndmuac2lhv",
			pays(AddressTypeBitcoinBech32, "00146100fc6343edc8c874496cb2f5bbfec88ea9b77c"), wrong},
		{"bc1qyucykdlhp62tezs0hagqury402qwhk589q80tqs5myh3rxq34nwqhkdhv7",
			pays(AddressTypeBitcoinP2WSH, "002027304b37f70e94bc8a0fbf500e0c957a80ebda87280ef58214d92f119811acdc"), wrong},
		{"bc1p83n3au0rjylefxq2nc2xh2y4jzz4pm6zxj4mw5pagdjjr2a9f36s6jjnnu",
			pays(AddressTypeBitcoinP2TR, "51203c671ef1e3913f94980a9e146ba895908550ef4234abb7503d436521aba54c75"), wrong},
		{"bc1z2rksukkjr8", unpayable, unpayable},
		{"mww4LvqtTMKvmeQvizPz2EQv26xTneWrbg", wrong,
			pays(AddressTypeBitcoinP2PKH, "76a914b4110ba93ac54afc14da3bdd19614774a2d55d2988ac")},
		{"2N1r7aC69VHeE7yQJPDLi9T1PYq4wnwvjuT", wrong,
			pays(AddressTypeBitcoinP2SH, "a9145e5a35ab44b3efaea5129ba22b88ba3e2976614587")},
		{"tb1q3vya2h5435jkugq2few7dmktlrwq4ejmfaw7kr", wrong,
			pays(AddressTypeBitcoinBech32, "00148b09d55e958d256e200a4e5de6eecbf8dc0ae65b")},
		{"tb1qxkhrl2s6ttrclckldruea0e8anhrehffl8xv7t0pdyrzm08v2hyqy408nf", wrong,
			pays(AddressTypeBitcoinP2WSH, "002035ae3faa1a5ac78fe2df68f99ebf27ecee3cdd29f9cccf2de169062dbcec55c8")},
		{"tb1pae5um27ahn8n73pgexe3kcwlp8dhswpn684h2k2w6t9a7w3eq65qephd5y", wrong,
			pays(AddressTypeBitcoinP2TR, "5120ee69cdabddbccf3f4428c9b31b61df09db783833d1eb75594ed2cbdf3a3906a8")},
		{"tb1rx9n9g37az8mu236e5jpxdt0m67y4fuq8rhs0ss3djnm0kscfrwvq0ntlyg", unpayable, unpayable},
		// Regtest has its own HRP; its base58 prefixes are the test networks' (BTC-40).
		{"bcrt1qan8gntac7z7me2ejt4hpru42ad2f759fmy0m3ejvs98656znv7eqga4uhv", wrong, wrong},
	} {
		for network, want := range map[models.BitcoinNetwork]bitcoinAnswer{
			models.BitcoinMainnet: vector.mainnet, models.BitcoinSignet: vector.signet,
		} {
			got, err := Validate(bitcoinConfig(network, vector.address))
			if want.refusal != nil {
				if !errors.Is(err, want.refusal) {
					t.Errorf("%s on %s = %+v, %v; want %v", vector.address, network, got, err, want.refusal)
				}
				continue
			}
			// bech32 is case-insensitive and stored lower case; base58 is stored as given.
			canonical := vector.address
			if strings.HasPrefix(strings.ToLower(canonical), "bc1") || strings.HasPrefix(strings.ToLower(canonical), "tb1") {
				canonical = strings.ToLower(canonical)
			}
			if err != nil || got.AddressType != want.kind || hex.EncodeToString(got.ScriptPubKey) != want.script ||
				got.CanonicalAddress != canonical {
				t.Errorf("%s on %s = %s %s %x, %v; want %s %s %s", vector.address, network, got.CanonicalAddress,
					got.AddressType, got.ScriptPubKey, err, canonical, want.kind, want.script)
			}
		}
	}
}

// A witness version and program, spelled as BIP-350 spells them: bech32 for v0, bech32m from v1.
func segwitAddress(t *testing.T, hrp string, version byte, program []byte) string {
	t.Helper()
	grouped, err := bech32.ConvertBits(program, 8, 5, true)
	if err != nil {
		t.Fatal(err)
	}
	encode := bech32.EncodeM
	if version == 0 {
		encode = bech32.Encode
	}
	address, err := encode(hrp, append([]byte{version}, grouped...))
	if err != nil {
		t.Fatal(err)
	}
	return address
}

// Only v0's key and script hashes and v1's 32-byte taproot key pay anyone today; every other program BIP-350 spells,
// v1 of 20 bytes included (btcd reads it as v0's P2WPKH, another output), is refused by its version and size.
func TestEveryOtherWitnessProgramIsRefusedByName(t *testing.T) {
	t.Parallel()
	for network, hrp := range map[models.BitcoinNetwork]string{models.BitcoinMainnet: "bc", models.BitcoinSignet: "tb"} {
		for version := byte(0); version <= 16; version++ {
			for _, size := range []int{2, 20, 32, 40} {
				address := segwitAddress(t, hrp, version, bytes.Repeat([]byte{0x75}, size))
				got, err := Validate(bitcoinConfig(network, address))
				switch {
				case version == 0 && (size == 20 || size == 32), version == 1 && size == 32:
					if err != nil {
						t.Errorf("v%d of %d bytes on %s = %v; want it payable", version, size, network, err)
					}
				case version == 0:
					// BIP-141 allows v0 only these two sizes: not an address at all.
					if !errors.Is(err, ErrInvalidAddress) {
						t.Errorf("v0 of %d bytes on %s = %q, %v; want it invalid", size, network, got.CanonicalAddress, err)
					}
				default:
					name := fmt.Sprintf("witness version %d program of %d bytes", version, size)
					if !errors.Is(err, ErrUnsupportedType) || !strings.Contains(err.Error(), name) {
						t.Errorf("v%d of %d bytes on %s = %q, %v; want refused as %q", version, size, network,
							got.CanonicalAddress, err, name)
					}
				}
			}
		}
	}
}
