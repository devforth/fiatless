package withdrawal

import (
	"bytes"
	"context"
	"testing"

	"fiatless/pkg/blockchains/bitcoin/address"
	"fiatless/pkg/blockchains/kernel"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/shopspring/decimal"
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

// TestChangeReturnsToFirstInput verifies the C-3 fix: a withdrawal that produces
// change sends it back to the wallet itself (the first input's scriptPubKey),
// never to a hardcoded/foreign address.
func TestChangeReturnsToFirstInput(t *testing.T) {
	inputPriv := fixedPriv(1)
	inputScript := p2trScript(t, inputPriv)

	coins := []Coin{{
		OutPoint: wire.OutPoint{Hash: chainhash.Hash{1}, Index: 0},
		Value:    btcutil.Amount(100_000), // 0.001 BTC
		PkScript: inputScript,
		PrivKey:  inputPriv,
	}}

	recipient, err := address.NewBitcoinAddressFromPrivateKey(fixedPriv(2), address.P2TR, kernel.BitcoinMainnet)
	if err != nil {
		t.Fatalf("recipient address: %v", err)
	}

	proc := NewWithdrawalProcessor(nil, kernel.BitcoinMainnet, address.P2TR)
	tx, _, err := proc.CreateAndSignWithPerInputKeys(context.Background(), coins, *recipient, decimal.RequireFromString("0.0005"))
	if err != nil {
		t.Fatalf("CreateAndSignWithPerInputKeys: %v", err)
	}

	if len(tx.TxOut) != 2 {
		t.Fatalf("expected recipient + change outputs, got %d", len(tx.TxOut))
	}
	if tx.TxOut[0].Value != 50_000 {
		t.Errorf("recipient value: got %d, want 50000", tx.TxOut[0].Value)
	}
	if !bytes.Equal(tx.TxOut[1].PkScript, inputScript) {
		t.Errorf("change must return to the first input's script (change-to-self):\n got  %x\n want %x", tx.TxOut[1].PkScript, inputScript)
	}
}

// TestSignReservedInputsSpendsEveryCoinItIsGiven is the property the canonical
// path depends on.
//
// The coins were reserved durably before this call, and the reservation's totals
// were recorded against exactly that set. Spending a subset would leave the extra
// coins held by a reservation whose recorded totals describe a transaction nobody
// built — held, with nothing reporting an error, until an operator noticed.
func TestSignReservedInputsSpendsEveryCoinItIsGiven(t *testing.T) {
	priv := fixedPriv(1)
	script := p2trScript(t, priv)
	coins := make([]Coin, 0, 3)
	for index := byte(1); index <= 3; index++ {
		coins = append(coins, Coin{
			OutPoint: wire.OutPoint{Hash: chainhash.Hash{index}, Index: 0},
			// Each coin alone would cover the payment, so a selector left in this
			// path would take one and this test would see one input.
			Value:    btcutil.Amount(400_000),
			PkScript: script,
			PrivKey:  priv,
		})
	}
	recipientScript := p2trScript(t, fixedPriv(2))

	proc := NewWithdrawalProcessor(nil, kernel.BitcoinMainnet, address.P2TR)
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

// TestSignReservedInputsRefusesOutputsItCannotFund. Without this the caller's
// arithmetic error becomes a negative fee, and a transaction whose outputs exceed
// its inputs is simply invalid — rejected by the network, not by us.
func TestSignReservedInputsRefusesOutputsItCannotFund(t *testing.T) {
	priv := fixedPriv(1)
	script := p2trScript(t, priv)
	coins := []Coin{{
		OutPoint: wire.OutPoint{Hash: chainhash.Hash{1}, Index: 0},
		Value:    btcutil.Amount(100_000),
		PkScript: script, PrivKey: priv,
	}}
	recipientScript := p2trScript(t, fixedPriv(2))
	proc := NewWithdrawalProcessor(nil, kernel.BitcoinMainnet, address.P2TR)

	// Outputs equal to the inputs leave nothing for the fee.
	if _, _, err := proc.SignReservedInputs(
		coins, recipientScript, 100_000, script, 0); err == nil {
		t.Fatal("outputs equal to inputs leave a zero fee and must be refused")
	}
	// Dust change is unrelayable, so it must be refused rather than built.
	if _, _, err := proc.SignReservedInputs(
		coins, recipientScript, 90_000, script, 100); err == nil {
		t.Fatal("a dust change output must be refused")
	}
}
