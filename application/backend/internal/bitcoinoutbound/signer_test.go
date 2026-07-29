package bitcoinoutbound

import (
	"errors"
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
	"github.com/btcsuite/btcd/wire/v2"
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

// wrappedSegwitAddress derives a real BIP-49 P2SH-P2WPKH address and its script
// through the production constructor, so what is signed here is what allocation
// would hand a depositor.
func wrappedSegwitAddress(t *testing.T, key *btcec.PrivateKey) (string, []byte) {
	t.Helper()
	addr, err := btcaddress.NewBitcoinAddressFromPrivateKey(
		key, btcaddress.P2SH, kernel.BitcoinSignet)
	if err != nil {
		t.Fatalf("derive wrapped segwit address: %v", err)
	}
	script, err := addr.GetScriptPubKey()
	if err != nil {
		t.Fatalf("script for wrapped segwit address: %v", err)
	}
	return addr.String(), script
}

// verifyEveryInput runs each input through btcd's consensus script engine
// against ITS OWN previous output.
//
// "SignReserved returned no error" is not the property that matters. A witness
// can be well formed, the right length and made with a real key, and still fail
// to unlock the output it is offered against — and the network is where that
// would be discovered, after the coins were reserved and the run recorded.
func verifyEveryInput(t *testing.T, wireBytes []byte, coins []bitcoinutxo.Candidate) {
	t.Helper()
	tx, err := deserialize(wireBytes)
	if err != nil {
		t.Fatalf("deserialize: %v", err)
	}
	byOutpoint := map[wire.OutPoint]*wire.TxOut{}
	for _, coin := range coins {
		hash, err := chainhash.NewHashFromStr(strings.TrimPrefix(coin.TxID, "0x"))
		if err != nil {
			t.Fatalf("parse %s: %v", coin.TxID, err)
		}
		byOutpoint[wire.OutPoint{Hash: *hash, Index: coin.Vout}] = &wire.TxOut{
			Value: coin.AmountSat, PkScript: coin.ScriptPubKey,
		}
	}
	fetcher := txscript.NewMultiPrevOutFetcher(byOutpoint)
	hashes := txscript.NewTxSigHashes(tx, fetcher)
	for idx, in := range tx.TxIn {
		prevOut, ok := byOutpoint[in.PreviousOutPoint]
		if !ok {
			t.Fatalf("input %d spends an outpoint that was never reserved", idx)
		}
		engine, err := txscript.NewEngine(prevOut.PkScript, tx, idx,
			txscript.StandardVerifyFlags, nil, hashes, prevOut.Value, fetcher)
		if err != nil {
			t.Fatalf("script engine for input %d: %v", idx, err)
		}
		if err := engine.Execute(); err != nil {
			var scriptErr txscript.Error
			if errors.As(err, &scriptErr) {
				t.Fatalf("input %d does not unlock its output: %s %v",
					idx, scriptErr.ErrorCode, err)
			}
			t.Fatalf("input %d does not unlock its output: %v", idx, err)
		}
	}
}

// TestAConsolidationOverWrappedSegwitCoinsSignsAndVerifies walks the sweep lane's
// exact arithmetic and signing path for a BIP-49 deployment.
//
// Every coin has a DISTINCT address and a DISTINCT value. That is not decoration:
// a signer that reused one input's previous output for all of them produces the
// right BIP143 preimage exactly when the coins are identical, and the wrong one
// as soon as they are not — which is every real consolidation. A fixture where
// they matched would pass against that bug.
func TestAConsolidationOverWrappedSegwitCoinsSignsAndVerifies(t *testing.T) {
	treasuryKey := testKey(1)
	treasury, treasuryScript := wrappedSegwitAddress(t, treasuryKey)
	base, err := NewTreasurySigner(treasuryKey, treasury, kernel.BitcoinSignet,
		btcaddress.P2SH, &chaincfg.SigNetParams)
	if err != nil {
		t.Fatalf("build the treasury signer: %v", err)
	}
	keys := map[string]*btcec.PrivateKey{}
	var coins []bitcoinutxo.Candidate
	for seed := byte(2); seed <= 4; seed++ {
		key := testKey(seed)
		address, script := wrappedSegwitAddress(t, key)
		keys[address] = key
		coins = append(coins, bitcoinutxo.Candidate{
			ID: uuid.New(), TxID: "0x" + nonPalindromicTxID, Vout: uint32(seed),
			Address: address, ScriptPubKey: script,
			AmountSat: 100_000 * int64(seed),
		})
	}
	signer, err := base.WithDepositKeys(&testKeyResolver{keys: keys})
	if err != nil {
		t.Fatalf("build the consolidation signer: %v", err)
	}

	// The same call the sweep lane makes, at the same shape: everything in, one
	// output, no change.
	priced, err := bitcoinutxo.Consolidate(coins, treasuryScript, 10, 0)
	if err != nil {
		t.Fatalf("price the consolidation: %v", err)
	}
	signed, err := signer.SignReserved(SigningPlan{
		Coins:           priced.Coins,
		RecipientScript: treasuryScript,
		RecipientSat:    priced.InputSat - priced.FeeSat,
		ChangeScript:    nil, ChangeSat: 0,
	})
	if err != nil {
		t.Fatalf("sign the consolidation: %v", err)
	}
	// The sweep lane refuses a run whose signed fee disagrees with the priced
	// one, so this is the check that would stop a BIP-49 deployment dead.
	if signed.FeeSat != priced.FeeSat {
		t.Fatalf("signer measured a %d sat fee, selector priced %d",
			signed.FeeSat, priced.FeeSat)
	}
	if signed.InputSat != 900_000 {
		t.Fatalf("inputs = %d, want 900000", signed.InputSat)
	}
	verifyEveryInput(t, signed.Wire, priced.Coins)

	// The fee estimate must cover the transaction that was actually built.
	//
	// txsize prices a wrapped input at 91 vB — the witness-discounted P2WPKH cost
	// plus 23 undiscounted bytes of redeem script in the scriptSig — and every
	// figure there is allowed to be high and never low. Too low and the
	// transaction pays under the relay floor: no node propagates it, and nothing
	// in this process reports a failure. Measuring the REAL vsize is the only
	// check that answers whether 91 is right; restating the constant would not.
	tx, err := deserialize(signed.Wire)
	if err != nil {
		t.Fatalf("deserialize: %v", err)
	}
	actualVSize := (tx.SerializeSizeStripped()*3 + len(signed.Wire) + 3) / 4
	if signed.VSize < actualVSize {
		t.Fatalf("estimated %d vB for a transaction that serialized to %d vB: "+
			"the fee would fall below the relay floor", signed.VSize, actualVSize)
	}
	// And not wildly above, or a BIP-49 deployment silently overpays every sweep.
	// Three inputs of slack is the signature-length variation btcd's low-S
	// grinding leaves.
	if signed.VSize > actualVSize+3*len(coins) {
		t.Fatalf("estimated %d vB against an actual %d: the estimate is not for "+
			"this script type", signed.VSize, actualVSize)
	}
}

// ownedAddress derives an address of any of the four owned forms, through the
// same wallet code a deployment derives its deposit addresses with.
func ownedAddress(
	t *testing.T, key *btcec.PrivateKey, form btcaddress.BitcoinAddressType,
) (string, []byte) {
	t.Helper()
	addr, err := btcaddress.NewBitcoinAddressFromPrivateKey(key, form, kernel.BitcoinSignet)
	if err != nil {
		t.Fatalf("derive a %v address: %v", form, err)
	}
	script, err := addr.GetScriptPubKey()
	if err != nil {
		t.Fatalf("script for a %v address: %v", form, err)
	}
	return addr.String(), script
}

// TestTheFeeEstimateCoversWhatWasBuiltForEveryOwnedForm is R3's fee row of the
// script matrix, which had exactly one cell filled.
//
// txsize prices each input form with a constant, and every one of those
// constants is allowed to be high and never low. Too low and the transaction
// pays under the relay floor: no node propagates it, nothing in this process
// reports a failure, and the consolidation simply never confirms — on Bitcoin
// that means the treasury is never topped up and every withdrawal fails for
// insufficient funds. Measuring the REAL vsize of the transaction that was
// actually built is the only check that answers whether a constant is right;
// restating it in a test would not.
//
// Only P2SH-P2WPKH had that check. The other three constants — 58 vB for a
// taproot key-path input, the discounted P2WPKH figure, and the undiscounted
// legacy one — were unmeasured.
//
// The MIXED case is the one that cannot be inferred from the others: a signer
// or a sizer that quietly assumes one script type per transaction is correct on
// every single-form fixture and wrong on the first real consolidation, because a
// deployment that has changed its address form over time holds coins of several.
func TestTheFeeEstimateCoversWhatWasBuiltForEveryOwnedForm(t *testing.T) {
	for _, form := range []struct {
		name  string
		forms []btcaddress.BitcoinAddressType
	}{
		{"bip44 p2pkh", []btcaddress.BitcoinAddressType{btcaddress.P2PKH}},
		{"bip49 p2sh-p2wpkh", []btcaddress.BitcoinAddressType{btcaddress.P2SH}},
		{"bip84 p2wpkh", []btcaddress.BitcoinAddressType{btcaddress.P2WPKH}},
		{"bip86 p2tr", []btcaddress.BitcoinAddressType{btcaddress.P2TR}},
		{"mixed inputs", []btcaddress.BitcoinAddressType{
			btcaddress.P2PKH, btcaddress.P2SH, btcaddress.P2WPKH, btcaddress.P2TR,
		}},
	} {
		t.Run(form.name, func(t *testing.T) {
			treasuryKey := testKey(1)
			// The treasury is taproot throughout, so what varies between cases is
			// the INPUT forms and nothing else.
			treasury, treasuryScript := taprootAddress(t, treasuryKey)
			base, err := NewTreasurySigner(treasuryKey, treasury, kernel.BitcoinSignet,
				btcaddress.P2TR, &chaincfg.SigNetParams)
			if err != nil {
				t.Fatalf("build the treasury signer: %v", err)
			}

			keys := map[string]*btcec.PrivateKey{}
			var coins []bitcoinutxo.Candidate
			for index, inputForm := range form.forms {
				// A distinct key and a distinct value per coin: identical coins are
				// the one arrangement in which a signer that reuses one input's
				// previous output produces the right preimage anyway.
				key := testKey(byte(2 + index))
				address, script := ownedAddress(t, key, inputForm)
				keys[address] = key
				coins = append(coins, bitcoinutxo.Candidate{
					ID: uuid.New(), TxID: "0x" + nonPalindromicTxID, Vout: uint32(index),
					Address: address, ScriptPubKey: script,
					AmountSat: 100_000 * int64(index+2),
				})
			}
			signer, err := base.WithDepositKeys(&testKeyResolver{keys: keys})
			if err != nil {
				t.Fatalf("build the consolidation signer: %v", err)
			}

			priced, err := bitcoinutxo.Consolidate(coins, treasuryScript, 10, 0)
			if err != nil {
				t.Fatalf("price the consolidation: %v", err)
			}
			signed, err := signer.SignReserved(SigningPlan{
				Coins:           priced.Coins,
				RecipientScript: treasuryScript,
				RecipientSat:    priced.InputSat - priced.FeeSat,
				ChangeScript:    nil, ChangeSat: 0,
			})
			if err != nil {
				t.Fatalf("sign the consolidation: %v", err)
			}
			if signed.FeeSat != priced.FeeSat {
				t.Fatalf("signer measured a %d sat fee, selector priced %d",
					signed.FeeSat, priced.FeeSat)
			}
			// Every input unlocks its OWN previous output, through btcd's
			// consensus script engine.
			verifyEveryInput(t, signed.Wire, priced.Coins)

			tx, err := deserialize(signed.Wire)
			if err != nil {
				t.Fatalf("deserialize: %v", err)
			}
			actualVSize := (tx.SerializeSizeStripped()*3 + len(signed.Wire) + 3) / 4
			if signed.VSize < actualVSize {
				t.Fatalf("estimated %d vB for a transaction that serialized to %d vB: "+
					"the fee falls below the relay floor and the consolidation never "+
					"confirms", signed.VSize, actualVSize)
			}
			// And not wildly above, or the deployment overpays every consolidation.
			// Three vB of slack per input is the signature-length variation btcd's
			// low-S grinding leaves.
			if signed.VSize > actualVSize+3*len(coins) {
				t.Fatalf("estimated %d vB against an actual %d: the estimate is not "+
					"for these script types", signed.VSize, actualVSize)
			}
		})
	}
}
