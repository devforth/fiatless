package bitcoinoutbound

import (
	"encoding/hex"
	"testing"

	"fiatless/internal/bitcoinutxo"
	btcaddress "fiatless/pkg/blockchains/bitcoin/address"

	"github.com/btcsuite/btcd/btcec/v2"
)

// Pinned bytes over every form the wallet signs (BIP-341 key path, BIP-143 native and wrapped): a library bump that
// changes one byte a node receives, or the txid the ledger keys on, fails here.
func TestTheSignedBytesStayTheGoldenVectors(t *testing.T) {
	treasuryKey := testKey(1)
	treasury, treasuryScript := taprootAddress(t, treasuryKey)
	keys := map[string]*btcec.PrivateKey{}
	coins := []bitcoinutxo.Candidate{{
		TxID: "0x" + nonPalindromicTxID, Vout: 0,
		Address: treasury, ScriptPubKey: treasuryScript, AmountSat: 400_000,
	}}
	for index, form := range []btcaddress.BitcoinAddressType{btcaddress.P2WPKH, btcaddress.P2SH} {
		key := testKey(byte(2 + index))
		address, script := ownedAddress(t, key, form)
		keys[address] = key
		coins = append(coins, bitcoinutxo.Candidate{
			TxID: "0x" + nonPalindromicTxID, Vout: uint32(1 + index),
			Address: address, ScriptPubKey: script, AmountSat: 300_000 + int64(index)*50_000,
		})
	}
	signer, err := testSigner(t, treasuryKey, treasury).WithDepositKeys(&testKeyResolver{keys: keys})
	if err != nil {
		t.Fatal(err)
	}
	_, recipientScript := ownedAddress(t, testKey(9), btcaddress.P2WPKH)

	signed, err := signer.SignReserved(SigningPlan{
		Coins: coins, RecipientScript: recipientScript, RecipientSat: 700_000,
		ChangeScript: treasuryScript, ChangeSat: 340_000,
	})
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	verifyEveryInput(t, signed.Wire, coins)
	const wantWire = "0100000000010300ffeeddccbbaa99ff665544332211001032547698badcfeefcdab89674523010000000000fdffffff00ffeeddccbbaa99ff665544332211001032547698badcfeefcdab89674523010100000000fdffffff00ffeeddccbbaa99ff665544332211001032547698badcfeefcdab896745230102000000171600147dd65592d0ab2fe0d0257d571abf032cd9db93dcfdffffff0260ae0a0000000000160014b46abf4d9e1746e33bcc39cea3de876c29c4adf32030050000000000225120da4710964f7852695de2da025290e24af6d8c281de5a0b902b7135fd9fd74d21014059ebd613db851143e28063e9b94a776748de2a33cc67684ed69d5577f01e3551cf4d23ab52420bf59d48cab615d8affe6078978eafd22116ef3019fcde5915c102483045022100e461c0f41e86c29efcc4e35bccb88a3545555ec73165c2d184dde635810a05ab0220728158e271a78df63f626bf27abe438257bffb4b3a77b3a1c144175972e9f0de012102c6047f9441ed7d6d3045406e95c07cd85c778e4b8cef3ca7abac09b95c709ee502483045022100d1c7dc9dfb878c4651ba6825e70e0bba23c651ba3b6610aac50c3a0403e3ce3c0220314b00b40d67f7e922699bbf54e21aa06a1e1eff3ede2de0e60c744536236bb3012102f9308a019258c31049344f85f89d5229b531c845836f99b08601f113bce036f900000000"
	const wantTxID = "0x4413555a13d47a5081487192e40e4f2c7f0c077adc78da11199402f104301dd4"
	if wire := hex.EncodeToString(signed.Wire); wire != wantWire || signed.TxID != wantTxID {
		t.Fatalf("the signed transaction changed:\nwire %s\ntxid %s\nwant wire %s\nwant txid %s",
			wire, signed.TxID, wantWire, wantTxID)
	}
}
