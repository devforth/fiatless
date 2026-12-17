package bitcoinoutbound

import (
	"encoding/hex"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/bitcoinutxo"
	btcaddress "github.com/devforth/fiatless/application/backend/internal/blockchains/bitcoin/address"

	"github.com/btcsuite/btcd/btcec/v2"
)

// Pinned bytes over every form the wallet signs (BIP-341 key path, BIP-143 native): a library bump that changes one
// byte a node receives, or the txid the ledger keys on, fails here.
func TestTheSignedBytesStayTheGoldenVectors(t *testing.T) {
	treasuryKey := testKey(1)
	treasury, treasuryScript := taprootAddress(t, treasuryKey)
	keys := map[string]*btcec.PrivateKey{}
	coins := []bitcoinutxo.Candidate{{
		TxID: nonPalindromicTxID, Vout: 0,
		Address: treasury, ScriptPubKey: treasuryScript, AmountSat: 400_000,
	}}
	for index, form := range []btcaddress.BitcoinAddressType{btcaddress.P2WPKH, btcaddress.P2TR} {
		key := testKey(byte(2 + index))
		address, script := ownedAddress(t, key, form)
		keys[address] = key
		coins = append(coins, bitcoinutxo.Candidate{
			TxID: nonPalindromicTxID, Vout: uint32(1 + index),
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
	const wantWire = "0100000000010300ffeeddccbbaa99ff665544332211001032547698badcfeefcdab89674523010000000000fdffffff00ffeeddccbbaa99ff665544332211001032547698badcfeefcdab89674523010100000000fdffffff00ffeeddccbbaa99ff665544332211001032547698badcfeefcdab89674523010200000000fdffffff0260ae0a0000000000160014b46abf4d9e1746e33bcc39cea3de876c29c4adf32030050000000000225120da4710964f7852695de2da025290e24af6d8c281de5a0b902b7135fd9fd74d210140ea99c8d5a9d443ab28fcb0b1ed922410967952a9043bc56366d1dad123a9d1ff0297a1e7673eba4bc85125af8b2519cb618b78d9149bc970f6aae546ad28cb9002483045022100e461c0f41e86c29efcc4e35bccb88a3545555ec73165c2d184dde635810a05ab0220728158e271a78df63f626bf27abe438257bffb4b3a77b3a1c144175972e9f0de012102c6047f9441ed7d6d3045406e95c07cd85c778e4b8cef3ca7abac09b95c709ee501409f1ed4043b743b27771e7b788ef0592b7c6289531826161a5fd22dd85889b3f352eb3397fff50bd17d7e77c48e250d98ee0f5483f8178d6648431f2458b3d42500000000"
	const wantTxID = "e58df8dca4f7d803c1ebfd3585380125777840cb9a429bf1d693d99a3ffca043"
	if wire := hex.EncodeToString(signed.Wire); wire != wantWire || signed.TxID != wantTxID {
		t.Fatalf("the signed transaction changed:\nwire %s\ntxid %s\nwant wire %s\nwant txid %s",
			wire, signed.TxID, wantWire, wantTxID)
	}
}
