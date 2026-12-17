package withdrawal

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/blockchains/bitcoin/address"
	"github.com/devforth/fiatless/application/backend/internal/blockchains/bitcoin/txsize"
	"github.com/devforth/fiatless/application/backend/internal/models"

	btcaddress "github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

func fixedPriv(b byte) *btcec.PrivateKey {
	k := make([]byte, 32)
	k[31] = b
	priv, _ := btcec.PrivKeyFromBytes(k)
	return priv
}

func p2trScript(t *testing.T, priv *btcec.PrivateKey) []byte {
	t.Helper()
	outKey := txscript.ComputeTaprootKeyNoScript(priv.PubKey())
	s, err := txscript.NewScriptBuilder().AddOp(txscript.OP_1).AddData(schnorr.SerializePubKey(outKey)).Script()
	if err != nil {
		t.Fatalf("build p2tr script: %v", err)
	}
	return s
}

func scriptFor(t *testing.T, priv *btcec.PrivateKey, addrType address.BitcoinAddressType) []byte {
	t.Helper()
	addr, err := address.NewBitcoinAddressFromPrivateKey(priv, addrType, models.BitcoinMainnet)
	if err != nil {
		t.Fatalf("derive address of type %d: %v", addrType, err)
	}
	script, err := addr.GetScriptPubKey()
	if err != nil {
		t.Fatalf("script for address of type %d: %v", addrType, err)
	}
	return script
}

// The BIP-49 form, P2SH over this key's own P2WPKH program: built by hand, as no own address takes it any more.
func nestedSegwitScript(t *testing.T, priv *btcec.PrivateKey) []byte {
	t.Helper()
	program := append([]byte{txscript.OP_0, txscript.OP_DATA_20}, btcaddress.Hash160(priv.PubKey().SerializeCompressed())...)
	// NewAddressScriptHash hashes its input, so pass the script, not its hash.
	wrapped, err := btcaddress.NewAddressScriptHash(program, &chaincfg.MainNetParams)
	if err != nil {
		t.Fatalf("wrap the witness program: %v", err)
	}
	script, err := txscript.PayToAddrScript(wrapped)
	if err != nil {
		t.Fatalf("script for the nested segwit address: %v", err)
	}
	return script
}

// Executes every input under standard flags: a well-formed witness can still fail to unlock.
func verifySpend(t *testing.T, tx *wire.MsgTx, coins []Coin) {
	t.Helper()
	prevOuts := make(map[wire.OutPoint]*wire.TxOut, len(coins))
	for _, c := range coins {
		prevOuts[c.OutPoint] = &wire.TxOut{Value: int64(c.Value), PkScript: c.PkScript}
	}
	fetcher := txscript.NewMultiPrevOutFetcher(prevOuts)
	hashes := txscript.NewTxSigHashes(tx, fetcher)
	for idx := range tx.TxIn {
		c, ok := findCoinByOutPoint(coins, tx.TxIn[idx].PreviousOutPoint)
		if !ok {
			t.Fatalf("input %d spends an outpoint that was never reserved", idx)
		}
		engine, err := txscript.NewEngine(c.PkScript, tx, idx, txscript.StandardVerifyFlags,
			nil, hashes, int64(c.Value), fetcher)
		if err != nil {
			t.Fatalf("script engine for input %d: %v", idx, err)
		}
		if err := engine.Execute(); err != nil {
			// btcd's Error prints its Description, which consensus failures leave empty; only the code says what failed.
			if scriptErr, ok := errors.AsType[txscript.Error](err); ok {
				t.Fatalf("input %d does not unlock its output: %s %v",
					idx, scriptErr.ErrorCode, err)
			}
			t.Fatalf("input %d does not unlock its output: %v", idx, err)
		}
	}
}

// Checked against what signing does, not a list: a mismatch credits deposits that can never be paid out.
func TestSignableIsExactlyWhatSigns(t *testing.T) {
	recipientScript := p2trScript(t, fixedPriv(9))
	for _, addrType := range []address.BitcoinAddressType{
		address.P2PKH, address.P2SH, address.P2WPKH, address.P2TR,
	} {
		priv := fixedPriv(1)
		script := nestedSegwitScript(t, priv)
		if addrType != address.P2SH {
			script = scriptFor(t, priv, addrType)
		}
		coins := []Coin{{
			OutPoint: wire.OutPoint{Hash: chainhash.Hash{1}, Index: 0},
			Value:    btcutil.Amount(100_000),
			PkScript: script,
			PrivKey:  priv,
		}}
		proc := NewWithdrawalProcessor(nil, models.BitcoinMainnet, addrType)
		tx, _, err := proc.SignReservedInputs(coins, recipientScript, 90_000, nil, 0)

		if !addrType.Signable() {
			// A legacy coin is refused by name, the nested segwit form as a script no signing arm reads.
			refusal := map[address.BitcoinAddressType]string{
				address.P2PKH: "input 0 is a legacy (P2PKH) coin", address.P2SH: "unsupported script type for input 0",
			}[addrType]
			if err == nil || refusal == "" || !strings.Contains(err.Error(), refusal) {
				t.Fatalf("address type %d is not Signable, and signing answered %v, want %q: "+
					"allocation would mint addresses no withdrawal can spend", addrType, err, refusal)
			}
			continue
		}
		if err != nil {
			t.Fatalf("address type %d is Signable but signing refused it: %v", addrType, err)
		}
		verifySpend(t, tx, coins)
	}
}

// Mixed inputs: BIP143 and BIP341 sighashes serialize differently, and a mixed set is the normal case.
func TestSignsSegwitAlongsideTaprootInputs(t *testing.T) {
	coins := make([]Coin, 0, 2)
	for index, addrType := range []address.BitcoinAddressType{address.P2WPKH, address.P2TR} {
		// A distinct key per coin: one shared key would let a signer using the wrong input's key still verify.
		priv := fixedPriv(byte(index + 1))
		coins = append(coins, Coin{
			OutPoint: wire.OutPoint{Hash: chainhash.Hash{byte(index + 1)}, Index: 0},
			// Distinct values: BIP341 commits to every input's amount, so equal ones hide a signer that saw only its own coin.
			Value:    btcutil.Amount(100_000 * (index + 1)),
			PkScript: scriptFor(t, priv, addrType),
			PrivKey:  priv,
		})
	}
	changeScript := coins[0].PkScript

	proc := NewWithdrawalProcessor(nil, models.BitcoinMainnet, address.P2TR)
	tx, _, err := proc.SignReservedInputs(
		coins, p2trScript(t, fixedPriv(9)), 200_000, changeScript, 90_000)
	if err != nil {
		t.Fatalf("SignReservedInputs over a mixed coin set: %v", err)
	}
	if len(tx.TxIn[0].Witness) == 0 || len(tx.TxIn[1].Witness) == 0 {
		t.Fatal("a witness input was left unsigned")
	}
	if len(tx.TxIn[0].SignatureScript) != 0 || len(tx.TxIn[1].SignatureScript) != 0 {
		t.Fatal("a native witness input was given a scriptSig")
	}
	verifySpend(t, tx, coins)
}

// A legacy signature commits to no amount: a node that understated this 1 BTC coin as 0.01 would have the 0.99 BTC
// rest paid as fee, and the fee checked on the false value. The owning key, beside witness coins, is refused all the same.
func TestNeverSignsALegacyCoin(t *testing.T) {
	for _, forms := range [][]address.BitcoinAddressType{
		{address.P2PKH}, {address.P2TR, address.P2PKH}, {address.P2WPKH, address.P2TR, address.P2PKH},
	} {
		coins := make([]Coin, 0, len(forms))
		for index, addrType := range forms {
			priv := fixedPriv(byte(index + 1))
			coins = append(coins, Coin{
				OutPoint: wire.OutPoint{Hash: chainhash.Hash{byte(index + 1)}, Index: 0},
				Value:    btcutil.Amount(1_000_000),
				PkScript: scriptFor(t, priv, addrType),
				PrivKey:  priv,
			})
		}
		proc := NewWithdrawalProcessor(nil, models.BitcoinMainnet, address.P2TR)
		tx, _, err := proc.SignReservedInputs(coins, p2trScript(t, fixedPriv(9)), 900_000, nil, 0)
		legacy := len(forms) - 1
		if err == nil || !strings.Contains(err.Error(),
			fmt.Sprintf("input %d is a legacy (P2PKH) coin, which this wallet never signs", legacy)) {
			t.Fatalf("%d inputs ending in a legacy coin = %v, want its named refusal", len(forms), err)
		}
		if tx != nil {
			t.Fatal("a transaction came back beside the refusal")
		}
	}
}

// The old BIP-49 form over the wallet's own key: no signing arm unlocks it any more.
func TestNeverSignsANestedSegwitCoin(t *testing.T) {
	priv := fixedPriv(1)
	proc := NewWithdrawalProcessor(nil, models.BitcoinMainnet, address.P2TR)
	tx, _, err := proc.SignReservedInputs([]Coin{{
		OutPoint: wire.OutPoint{Hash: chainhash.Hash{1}, Index: 0},
		Value:    btcutil.Amount(100_000),
		PkScript: nestedSegwitScript(t, priv), PrivKey: priv,
	}}, p2trScript(t, fixedPriv(9)), 90_000, nil, 0)
	if err == nil || !strings.Contains(err.Error(), "unsupported script type for input 0") || tx != nil {
		t.Fatalf("a nested segwit coin of the wallet's own key = %v, %v; want the unsupported script refusal", tx, err)
	}
}

func TestSignReservedInputsSpendsEveryCoinItIsGiven(t *testing.T) {
	priv := fixedPriv(1)
	script := p2trScript(t, priv)
	coins := make([]Coin, 0, 3)
	for index := byte(1); index <= 3; index++ {
		coins = append(coins, Coin{
			OutPoint: wire.OutPoint{Hash: chainhash.Hash{index}, Index: 0},
			// Each coin alone covers the payment, so a leftover selector would take one and show one input.
			Value:    btcutil.Amount(400_000),
			PkScript: script,
			PrivKey:  priv,
		})
	}
	recipientScript := p2trScript(t, fixedPriv(2))

	proc := NewWithdrawalProcessor(nil, models.BitcoinMainnet, address.P2TR)
	tx, fee, err := proc.SignReservedInputs(coins, recipientScript, 1_000_000, script, 190_000)
	if err != nil {
		t.Fatalf("SignReservedInputs: %v", err)
	}
	if len(tx.TxIn) != 3 {
		t.Fatalf("expected all 3 reserved coins spent, got %d inputs", len(tx.TxIn))
	}
	// The fee is the difference, not a field: 1_200_000 in, 1_190_000 out.
	if fee != btcutil.Amount(10_000) {
		t.Fatalf("fee is the difference between inputs and outputs: got %d, want 10000", fee)
	}
	if len(tx.TxOut) != 2 || tx.TxOut[0].Value != 1_000_000 || tx.TxOut[1].Value != 190_000 {
		t.Fatalf("unexpected outputs: %+v", tx.TxOut)
	}
	for index, input := range tx.TxIn {
		if len(input.Witness) == 0 {
			t.Fatalf("input %d was not signed", index)
		}
	}
}

func TestSignReservedInputsRefusesOutputsItCannotFund(t *testing.T) {
	priv := fixedPriv(1)
	script := p2trScript(t, priv)
	coins := []Coin{{
		OutPoint: wire.OutPoint{Hash: chainhash.Hash{1}, Index: 0},
		Value:    btcutil.Amount(100_000),
		PkScript: script, PrivKey: priv,
	}}
	recipientScript := p2trScript(t, fixedPriv(2))
	proc := NewWithdrawalProcessor(nil, models.BitcoinMainnet, address.P2TR)

	if _, _, err := proc.SignReservedInputs(
		coins, recipientScript, 100_000, script, 0); err == nil {
		t.Fatal("outputs equal to inputs leave a zero fee and must be refused")
	}
	if _, _, err := proc.SignReservedInputs(
		coins, recipientScript, 90_000, script, 100); err == nil {
		t.Fatal("a dust change output must be refused")
	}
}

func TestMissingCoinIsReportedNotPanicked(t *testing.T) {
	priv := fixedPriv(1)
	coin := Coin{
		OutPoint: wire.OutPoint{Hash: chainhash.Hash{1}, Index: 0},
		Value:    btcutil.Amount(100_000),
		PkScript: scriptFor(t, priv, address.P2TR),
		PrivKey:  priv,
	}
	tx := wire.NewMsgTx(wire.TxVersion)
	tx.AddTxIn(wire.NewTxIn(&coin.OutPoint, nil, nil))
	orphan := wire.OutPoint{Hash: chainhash.Hash{9}, Index: 3}
	tx.AddTxIn(wire.NewTxIn(&orphan, nil, nil))
	tx.AddTxOut(wire.NewTxOut(90_000, scriptFor(t, fixedPriv(9), address.P2TR)))

	proc := NewWithdrawalProcessor(nil, models.BitcoinMainnet, address.P2TR)
	err := proc.signSupportedInputs(tx, []Coin{coin})
	if err == nil || !strings.Contains(err.Error(), "missing coin for input 1") {
		t.Fatalf("want a named missing-coin error, got %v", err)
	}
}

// Every destination form, P2SH and P2WSH included: the dust limit differs per form, so a threshold right for one is
// wrong for the others; at the limit the payout builds and sizes as estimated.
func TestARecipientBelowItsOwnDustLimitIsRefused(t *testing.T) {
	for name, recipientScript := range map[string][]byte{
		"p2pkh":  scriptFor(t, fixedPriv(9), address.P2PKH),
		"p2sh":   nestedSegwitScript(t, fixedPriv(9)),
		"p2wpkh": scriptFor(t, fixedPriv(9), address.P2WPKH),
		"p2wsh":  append([]byte{txscript.OP_0, txscript.OP_DATA_32}, bytes.Repeat([]byte{0x09}, 32)...),
		"p2tr":   scriptFor(t, fixedPriv(9), address.P2TR),
	} {
		t.Run(name, func(t *testing.T) {
			limit := txsize.DustLimit(recipientScript)
			if limit <= 0 {
				t.Fatalf("fixture check: %s dust limit is %d", name, limit)
			}
			priv := fixedPriv(1)
			coins := []Coin{{
				OutPoint: wire.OutPoint{Hash: chainhash.Hash{7}, Index: 0},
				Value:    btcutil.Amount(100_000),
				PkScript: scriptFor(t, priv, address.P2WPKH),
				PrivKey:  priv,
			}}
			proc := NewWithdrawalProcessor(nil, models.BitcoinMainnet, address.P2WPKH)

			_, _, err := proc.SignReservedInputs(
				coins, recipientScript, limit-1, nil, 0)
			if err == nil {
				t.Fatalf("signing a %d sat recipient output to a %s address was "+
					"accepted, but that form's dust limit is %d — the node rejects "+
					"the whole transaction and the reserved coins are spent on an "+
					"attempt that could never relay", limit-1, name, limit)
			}
			if !strings.Contains(err.Error(), "dust") {
				t.Fatalf("refusal %q does not name dust, so an operator cannot tell "+
					"this from any other signing failure", err)
			}

			tx, _, err := proc.SignReservedInputs(coins, recipientScript, limit, nil, 0)
			if err != nil {
				t.Fatalf("signing exactly at the %s dust limit (%d sat) was refused: "+
					"%v", name, limit, err)
			}
			verifySpend(t, tx, coins)
			// High by the marker and flag at most: a low estimate prices the fee under the relay floor.
			estimate := txsize.TransactionVBytes([][]byte{coins[0].PkScript}, [][]byte{recipientScript})
			actual := (tx.SerializeSizeStripped()*3 + tx.SerializeSize() + 3) / 4
			if estimate < actual || estimate > actual+2 {
				t.Fatalf("a payout to %s is estimated at %d vB but serializes to %d vB", name, estimate, actual)
			}
		})
	}
}
