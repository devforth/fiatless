package bitcoinoutbound

import (
	"strings"
	"testing"

	"fiatless/internal/bitcoinutxo"
	btcaddress "fiatless/pkg/blockchains/bitcoin/address"
	"fiatless/pkg/blockchains/kernel"

	btcaddr "github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/google/uuid"
)

// nonPalindromicTxID matters more than it looks.
//
// A txid of one repeated byte — "abab…ab" — reads the same forwards and
// backwards, so a derivation that wrongly REVERSES the bytes produces an
// identical hash and no assertion can tell the two apart. The first version of
// this file used exactly that and passed against a deliberately broken
// outpointOf. These 64 characters are asymmetric, so reversal changes the value.
const nonPalindromicTxID = "0123456789abcdef" + "fedcba9876543210" +
	"00112233445566ff" + "99aabbccddeeff00"

func testKey(seed byte) *btcec.PrivateKey {
	raw := make([]byte, 32)
	raw[31] = seed
	key, _ := btcec.PrivKeyFromBytes(raw)
	return key
}

// taprootAddress derives a real P2TR address and its script for a key, so the
// signer is exercised against the same address form production uses.
func taprootAddress(t *testing.T, key *btcec.PrivateKey) (string, []byte) {
	t.Helper()
	outputKey := txscript.ComputeTaprootKeyNoScript(key.PubKey())
	addr, err := btcaddr.NewAddressTaproot(
		schnorr.SerializePubKey(outputKey), &chaincfg.SigNetParams)
	if err != nil {
		t.Fatalf("derive taproot address: %v", err)
	}
	script, err := txscript.PayToAddrScript(addr)
	if err != nil {
		t.Fatalf("build taproot script: %v", err)
	}
	return addr.EncodeAddress(), script
}

func testSigner(t *testing.T, key *btcec.PrivateKey, treasury string) *TreasurySigner {
	t.Helper()
	signer, err := NewTreasurySigner(
		key, treasury, kernel.BitcoinSignet, btcaddress.P2TR, &chaincfg.SigNetParams)
	if err != nil {
		t.Fatalf("build the treasury signer: %v", err)
	}
	return signer
}

// TestTheSignedTransactionSpendsTheExactOutpoints is where the txid spelling
// bites.
//
// This deployment stores a txid as "0x" + Core's reversed-hex DISPLAY form.
// chainhash parses that display form directly, so only the prefix comes off —
// reversing the bytes again would name a different, non-existent outpoint, and
// the transaction would be rejected as spending nothing. Nothing else in the lane
// would notice: the intent would be written, the holds taken, and only the node
// would object.
func TestTheSignedTransactionSpendsTheExactOutpoints(t *testing.T) {
	key := testKey(1)
	treasury, script := taprootAddress(t, key)
	signer := testSigner(t, key, treasury)
	recipient, recipientScript := taprootAddress(t, testKey(2))
	_ = recipient

	fundingTxID := "0x" + nonPalindromicTxID
	coin := bitcoinutxo.Candidate{
		ID: uuid.New(), TxID: fundingTxID, Vout: 3,
		Address: treasury, ScriptPubKey: script, AmountSat: 900_000,
	}

	signed, err := signer.SignReserved(SigningPlan{
		Coins:           []bitcoinutxo.Candidate{coin},
		RecipientScript: recipientScript, RecipientSat: 500_000,
		ChangeScript: script, ChangeSat: 390_000,
	})
	if err != nil {
		t.Fatalf("SignReserved: %v", err)
	}

	// Round-trip the stored spelling through btcd and back: the outpoint the
	// transaction names must be the one the reservation holds.
	wantHash, err := chainhash.NewHashFromStr(strings.TrimPrefix(fundingTxID, "0x"))
	if err != nil {
		t.Fatalf("parse the funding txid: %v", err)
	}
	tx, err := deserialize(signed.Wire)
	if err != nil {
		t.Fatalf("deserialize: %v", err)
	}
	if len(tx.TxIn) != 1 {
		t.Fatalf("expected one input, got %d", len(tx.TxIn))
	}
	if tx.TxIn[0].PreviousOutPoint.Hash != *wantHash ||
		tx.TxIn[0].PreviousOutPoint.Index != 3 {
		t.Fatalf("spent %s, want %s:3", tx.TxIn[0].PreviousOutPoint, fundingTxID)
	}
	if len(tx.TxIn[0].Witness) == 0 {
		t.Fatal("the input was not signed")
	}
}

// TestTheTxIDIsInThisDeploymentsSpelling. Core answers in bare hex; every hash
// here is 0x-prefixed and lowercase, and migration 42's CHECK refuses anything
// else. A mismatch would be caught by the database — but only after the coins
// were reserved and the transaction signed.
func TestTheTxIDIsInThisDeploymentsSpelling(t *testing.T) {
	key := testKey(1)
	treasury, script := taprootAddress(t, key)
	signer := testSigner(t, key, treasury)
	_, recipientScript := taprootAddress(t, testKey(2))

	signed, err := signer.SignReserved(SigningPlan{
		Coins: []bitcoinutxo.Candidate{{
			ID: uuid.New(), TxID: "0x" + nonPalindromicTxID, Vout: 0,
			Address: treasury, ScriptPubKey: script, AmountSat: 900_000,
		}},
		RecipientScript: recipientScript, RecipientSat: 500_000,
		ChangeScript: script, ChangeSat: 390_000,
	})
	if err != nil {
		t.Fatalf("SignReserved: %v", err)
	}
	if len(signed.TxID) != 66 || !strings.HasPrefix(signed.TxID, "0x") ||
		signed.TxID != strings.ToLower(signed.TxID) {
		t.Fatalf("txid %q is not 0x-prefixed lowercase 32 bytes", signed.TxID)
	}
}

// TestTheFeeIsReportedFromTheBuiltTransaction. The store compares this against
// the reservation's independently derived fee, so it has to come from the
// transaction rather than be echoed back from the plan — an echo would make that
// comparison a tautology.
func TestTheFeeIsReportedFromTheBuiltTransaction(t *testing.T) {
	key := testKey(1)
	treasury, script := taprootAddress(t, key)
	signer := testSigner(t, key, treasury)
	_, recipientScript := taprootAddress(t, testKey(2))

	signed, err := signer.SignReserved(SigningPlan{
		Coins: []bitcoinutxo.Candidate{{
			ID: uuid.New(), TxID: "0x" + nonPalindromicTxID, Vout: 0,
			Address: treasury, ScriptPubKey: script, AmountSat: 900_000,
		}},
		RecipientScript: recipientScript, RecipientSat: 500_000,
		ChangeScript: script, ChangeSat: 390_000,
	})
	if err != nil {
		t.Fatalf("SignReserved: %v", err)
	}
	// 900000 in, 890000 out.
	if signed.FeeSat != 10_000 {
		t.Fatalf("fee = %d, want the 10000 sat difference", signed.FeeSat)
	}
	if signed.InputSat != 900_000 {
		t.Fatalf("inputs = %d, want 900000", signed.InputSat)
	}
}

// TestACoinTheSignerCannotSpendIsRefused. Signing it with the treasury key would
// produce an invalid transaction — after the holds were taken and the intent
// written, which is the expensive moment to find out.
func TestACoinTheSignerCannotSpendIsRefused(t *testing.T) {
	key := testKey(1)
	treasury, script := taprootAddress(t, key)
	signer := testSigner(t, key, treasury)
	foreign, _ := taprootAddress(t, testKey(9))
	_, recipientScript := taprootAddress(t, testKey(2))

	_, err := signer.SignReserved(SigningPlan{
		Coins: []bitcoinutxo.Candidate{{
			ID: uuid.New(), TxID: "0x" + nonPalindromicTxID, Vout: 0,
			Address: foreign, ScriptPubKey: script, AmountSat: 900_000,
		}},
		RecipientScript: recipientScript, RecipientSat: 500_000,
		ChangeScript: script, ChangeSat: 390_000,
	})
	if err == nil || !strings.Contains(err.Error(), "not the treasury") {
		t.Fatalf("a foreign coin must be refused, got %v", err)
	}
}

// TestScriptForRefusesAnotherNetworksAddress. Paying one would create an output
// nobody can spend, and the amount would still leave the treasury.
func TestScriptForRefusesAnotherNetworksAddress(t *testing.T) {
	key := testKey(1)
	treasury, _ := taprootAddress(t, key)
	signer := testSigner(t, key, treasury)

	// A mainnet bech32 address, offered to a signet signer.
	if _, err := signer.ScriptFor("bc1qw508d6qejxtdg4y5r3zarvary0c5xw7kv8f3t4"); err == nil {
		t.Fatal("a mainnet address must be refused on signet")
	}
}

// TestSignedInputsOptIntoReplaceByFee.
//
// A fee bump spends the SAME outpoints as the attempt before it, so without a
// BIP125 signal any node that has not enabled full-RBF answers
// txn-mempool-conflict and refuses the replacement — while the original sits in
// the mempool and confirms at the old rate. Full-RBF only became Core's default
// in version 28, so relying on it would make the retry path silently depend on
// the operator's node version.
func TestSignedInputsOptIntoReplaceByFee(t *testing.T) {
	key := testKey(1)
	treasury, script := taprootAddress(t, key)
	signer := testSigner(t, key, treasury)
	_, recipientScript := taprootAddress(t, testKey(2))

	signed, err := signer.SignReserved(SigningPlan{
		Coins: []bitcoinutxo.Candidate{{
			ID: uuid.New(), TxID: "0x" + nonPalindromicTxID, Vout: 0,
			Address: treasury, ScriptPubKey: script, AmountSat: 900_000,
		}},
		RecipientScript: recipientScript, RecipientSat: 500_000,
		ChangeScript: script, ChangeSat: 390_000,
	})
	if err != nil {
		t.Fatalf("SignReserved: %v", err)
	}
	tx, err := deserialize(signed.Wire)
	if err != nil {
		t.Fatalf("deserialize: %v", err)
	}
	for index, input := range tx.TxIn {
		// BIP125 signals replaceability at any value below 0xfffffffe.
		if input.Sequence >= 0xfffffffe {
			t.Fatalf("input %d has sequence %#x, which does not opt into RBF",
				index, input.Sequence)
		}
	}
}
