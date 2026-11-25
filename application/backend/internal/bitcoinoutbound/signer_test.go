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

// Asymmetric, so a byte-order reversal changes the value; a repeated byte would hide it.
const nonPalindromicTxID = "0123456789abcdef" + "fedcba9876543210" +
	"00112233445566ff" + "99aabbccddeeff00"

func testKey(seed byte) *btcec.PrivateKey {
	raw := make([]byte, 32)
	raw[31] = seed
	key, _ := btcec.PrivKeyFromBytes(raw)
	return key
}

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

func TestTheSignedTransactionSpendsTheExactOutpoints(t *testing.T) {
	t.Parallel()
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

func TestTheTxIDIsInThisDeploymentsSpelling(t *testing.T) {
	t.Parallel()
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

func TestTheFeeIsReportedFromTheBuiltTransaction(t *testing.T) {
	t.Parallel()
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
	if signed.FeeSat != 10_000 {
		t.Fatalf("fee = %d, want the 10000 sat difference", signed.FeeSat)
	}
	if signed.InputSat != 900_000 {
		t.Fatalf("inputs = %d, want 900000", signed.InputSat)
	}
}

func TestACoinTheSignerCannotSpendIsRefused(t *testing.T) {
	t.Parallel()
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

func TestScriptForRefusesAnotherNetworksAddress(t *testing.T) {
	t.Parallel()
	key := testKey(1)
	treasury, _ := taprootAddress(t, key)
	signer := testSigner(t, key, treasury)

	if _, err := signer.ScriptFor("bc1qw508d6qejxtdg4y5r3zarvary0c5xw7kv8f3t4"); err == nil {
		t.Fatal("a mainnet address must be refused on signet")
	}
}

// Fee bumps reuse the outpoints; without BIP125 signalling, nodes without full-RBF refuse the replacement.
func TestSignedInputsOptIntoReplaceByFee(t *testing.T) {
	t.Parallel()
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

// Consensus-verifies each input against its own previous output; a clean SignReserved proves nothing.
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

// Distinct addresses and values: identical coins hide a signer that reuses one input's prevout.
func TestAConsolidationOverWrappedSegwitCoinsSignsAndVerifies(t *testing.T) {
	t.Parallel()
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
	if signed.InputSat != 900_000 {
		t.Fatalf("inputs = %d, want 900000", signed.InputSat)
	}
	verifyEveryInput(t, signed.Wire, priced.Coins)

	// Measure the real vsize: txsize constants may be high, never low, or the tx pays under the relay floor.
	tx, err := deserialize(signed.Wire)
	if err != nil {
		t.Fatalf("deserialize: %v", err)
	}
	actualVSize := (tx.SerializeSizeStripped()*3 + len(signed.Wire) + 3) / 4
	if signed.VSize < actualVSize {
		t.Fatalf("estimated %d vB for a transaction that serialized to %d vB: "+
			"the fee would fall below the relay floor", signed.VSize, actualVSize)
	}
	// 3 vB per input of slack covers signature-length variation from btcd's low-S grinding.
	if signed.VSize > actualVSize+3*len(coins) {
		t.Fatalf("estimated %d vB against an actual %d: the estimate is not for "+
			"this script type", signed.VSize, actualVSize)
	}
}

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

// The mixed case matters: a sizer assuming one script type per tx passes every single-form case.
func TestTheFeeEstimateCoversWhatWasBuiltForEveryOwnedForm(t *testing.T) {
	t.Parallel()
	for _, form := range []struct {
		name  string
		forms []btcaddress.BitcoinAddressType
	}{
		{"bip49 p2sh-p2wpkh", []btcaddress.BitcoinAddressType{btcaddress.P2SH}},
		{"bip84 p2wpkh", []btcaddress.BitcoinAddressType{btcaddress.P2WPKH}},
		{"bip86 p2tr", []btcaddress.BitcoinAddressType{btcaddress.P2TR}},
		{"mixed inputs", []btcaddress.BitcoinAddressType{btcaddress.P2SH, btcaddress.P2WPKH, btcaddress.P2TR}},
	} {
		t.Run(form.name, func(t *testing.T) {
			treasuryKey := testKey(1)
			treasury, treasuryScript := taprootAddress(t, treasuryKey)
			base, err := NewTreasurySigner(treasuryKey, treasury, kernel.BitcoinSignet,
				btcaddress.P2TR, &chaincfg.SigNetParams)
			if err != nil {
				t.Fatalf("build the treasury signer: %v", err)
			}

			keys := map[string]*btcec.PrivateKey{}
			var coins []bitcoinutxo.Candidate
			for index, inputForm := range form.forms {
				// Distinct keys and values: identical coins hide a signer that reuses one input's prevout.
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
			// 3 vB per input of slack covers signature-length variation from btcd's low-S grinding.
			if signed.VSize > actualVSize+3*len(coins) {
				t.Fatalf("estimated %d vB against an actual %d: the estimate is not "+
					"for these script types", signed.VSize, actualVSize)
			}
		})
	}
}
