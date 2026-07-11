package withdrawal

import (
	"bytes"
	"context"
	"testing"

	"fiatless/pkg/blockchains/bitcoin/address"
	"fiatless/pkg/blockchains/kernel"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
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
