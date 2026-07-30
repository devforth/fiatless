package withdrawal

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"fiatless/pkg/blockchains/bitcoin/address"
	"fiatless/pkg/blockchains/bitcoin/txsize"
	"fiatless/pkg/blockchains/kernel"

	btcaddress "github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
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

// scriptFor derives the locking script a coin of this wallet type carries,
// through the same address constructor the wallet manager derives with.
func scriptFor(t *testing.T, priv *btcec.PrivateKey, addrType address.BitcoinAddressType) []byte {
	t.Helper()
	addr, err := address.NewBitcoinAddressFromPrivateKey(priv, addrType, kernel.BitcoinMainnet)
	if err != nil {
		t.Fatalf("derive address of type %d: %v", addrType, err)
	}
	script, err := addr.GetScriptPubKey()
	if err != nil {
		t.Fatalf("script for address of type %d: %v", addrType, err)
	}
	return script
}

// verifySpend runs every input through btcd's consensus script engine under
// standard relay flags.
//
// "The signer returned no error" is not the property that matters — a witness
// can be well-formed and still fail to unlock the output, and the network is
// where that would be discovered, after the coins were reserved. Executing the
// script is the only check that answers the question the miner will ask.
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
			// btcd's Error stringifies to its Description, which consensus
			// failures leave empty; the code is the only part that says what
			// went wrong.
			var scriptErr txscript.Error
			if errors.As(err, &scriptErr) {
				t.Fatalf("input %d does not unlock its output: %s %v",
					idx, scriptErr.ErrorCode, err)
			}
			t.Fatalf("input %d does not unlock its output: %v", idx, err)
		}
	}
}

// TestSignableIsExactlyWhatSigns holds allocation and signing to one statement.
//
// address.Signable gates which types a deployment may derive its own addresses
// as, and this signer is what has to unlock them. When those two disagree the
// deployment credits deposits it can never pay out, and the disagreement
// surfaces only at the first withdrawal. So the predicate is not asserted
// against a list here — it is asserted against what signing actually does, for
// every type the address package declares.
func TestSignableIsExactlyWhatSigns(t *testing.T) {
	recipientScript := p2trScript(t, fixedPriv(9))
	for _, addrType := range []address.BitcoinAddressType{
		address.P2PKH, address.P2SH, address.P2WPKH, address.P2TR,
	} {
		priv := fixedPriv(1)
		coins := []Coin{{
			OutPoint: wire.OutPoint{Hash: chainhash.Hash{1}, Index: 0},
			Value:    btcutil.Amount(100_000),
			PkScript: scriptFor(t, priv, addrType),
			PrivKey:  priv,
		}}
		proc := NewWithdrawalProcessor(nil, kernel.BitcoinMainnet, addrType)
		tx, _, err := proc.SignReservedInputs(coins, recipientScript, 90_000, nil, 0)

		if !addrType.Signable() {
			if err == nil {
				t.Fatalf("address type %d is not Signable but signing accepted it: "+
					"allocation would mint addresses no withdrawal can spend", addrType)
			}
			continue
		}
		if err != nil {
			t.Fatalf("address type %d is Signable but signing refused it: %v", addrType, err)
		}
		verifySpend(t, tx, coins)
	}
}

// TestSignsLegacyAlongsideWitnessInputs covers the one thing a per-type test
// cannot.
//
// A P2PKH input is signed under the pre-segwit sighash, which serializes the
// transaction without any witness data, while its neighbours are signed under
// BIP143 and BIP341, which commit to all of it. Sign a mixed set with the wrong
// serialization for one of them and each input still looks signed; only the
// network rejects it. A consolidation sweeps whatever coins the deposit
// addresses hold, so a mixed set is the normal case, not an edge one.
//
// The P2SH-P2WPKH input is the third shape and belongs to neither group: it
// carries a scriptSig AND a witness, and its BIP143 preimage commits to the
// script code of the WRAPPED witness program rather than to the P2SH
// scriptPubKey the output actually locks with. A signer that passed the outer
// script would still produce a witness of the right shape.
func TestSignsLegacyAlongsideWitnessInputs(t *testing.T) {
	// Two legacy inputs, not one: the pre-segwit sighash blanks every OTHER
	// input's scriptSig, so signing the second one after the first was already
	// filled in is where that blanking either happens or does not. The P2SH
	// input sits between them and the witness ones because it writes a scriptSig
	// too — if that write were not blanked out of a legacy neighbour's preimage,
	// this ordering is what shows it.
	coins := make([]Coin, 0, 5)
	for index, addrType := range []address.BitcoinAddressType{
		address.P2PKH, address.P2PKH, address.P2SH, address.P2WPKH, address.P2TR,
	} {
		// A distinct key per coin: one key for all three would let a signer that
		// reused the wrong input's key still verify.
		priv := fixedPriv(byte(index + 1))
		coins = append(coins, Coin{
			OutPoint: wire.OutPoint{Hash: chainhash.Hash{byte(index + 1)}, Index: 0},
			// Distinct values, not a round set: BIP341 commits to the amounts of
			// every input, so equal ones would let a signer that saw only its own
			// coin still produce the right preimage.
			Value:    btcutil.Amount(100_000 * (index + 1)),
			PkScript: scriptFor(t, priv, addrType),
			PrivKey:  priv,
		})
	}
	changeScript := coins[0].PkScript

	proc := NewWithdrawalProcessor(nil, kernel.BitcoinMainnet, address.P2PKH)
	tx, _, err := proc.SignReservedInputs(
		coins, p2trScript(t, fixedPriv(9)), 200_000, changeScript, 90_000)
	if err != nil {
		t.Fatalf("SignReservedInputs over a mixed coin set: %v", err)
	}
	if len(tx.TxIn[0].SignatureScript) == 0 || len(tx.TxIn[1].SignatureScript) == 0 {
		t.Fatal("a legacy input carries no scriptSig")
	}
	// The wrapped input needs BOTH halves. A scriptSig alone leaves the witness
	// program unsatisfied; a witness alone never gets the P2SH hash to match.
	if len(tx.TxIn[2].SignatureScript) == 0 {
		t.Fatal("the P2SH-P2WPKH input carries no redeem scriptSig")
	}
	if len(tx.TxIn[2].Witness) == 0 {
		t.Fatal("the P2SH-P2WPKH input carries no witness")
	}
	if len(tx.TxIn[3].Witness) == 0 || len(tx.TxIn[4].Witness) == 0 {
		t.Fatal("a witness input was left unsigned")
	}
	// A native segwit input must NOT have acquired a scriptSig: BIP141 requires
	// it to be empty, and a non-empty one makes the transaction non-standard.
	if len(tx.TxIn[3].SignatureScript) != 0 {
		t.Fatal("a native P2WPKH input was given a scriptSig")
	}
	verifySpend(t, tx, coins)
}

// TestOnlyTheWalletsOwnRedeemScriptIsSpendable is the fail-closed half of P2SH
// support.
//
// A P2SH scriptPubKey commits to a hash and says nothing about the script behind
// it. This wallet can reconstruct exactly one — the P2WPKH witness program for a
// key it derives — so admitting P2SH as a wallet type must not become admitting
// "any P2SH". Every other script hashes elsewhere, and a signer that skipped the
// check would emit a transaction with a redeem script that does not match the
// output: rejected by the network, after the coins were reserved and the intent
// written.
func TestOnlyTheWalletsOwnRedeemScriptIsSpendable(t *testing.T) {
	priv := fixedPriv(1)

	// A bare P2PK redeem script over the SAME key. Nothing about the key is
	// wrong; only the script is one this wallet cannot produce. Using a foreign
	// key instead would be refused for the wrong reason and prove nothing.
	foreignRedeem, err := txscript.NewScriptBuilder().
		AddData(priv.PubKey().SerializeCompressed()).AddOp(txscript.OP_CHECKSIG).Script()
	if err != nil {
		t.Fatalf("build the foreign redeem script: %v", err)
	}
	foreignAddr, err := btcaddress.NewAddressScriptHash(foreignRedeem, &chaincfg.MainNetParams)
	if err != nil {
		t.Fatalf("wrap the foreign redeem script: %v", err)
	}
	foreignScript, err := txscript.PayToAddrScript(foreignAddr)
	if err != nil {
		t.Fatalf("script for the foreign P2SH address: %v", err)
	}

	proc := NewWithdrawalProcessor(nil, kernel.BitcoinMainnet, address.P2SH)
	recipientScript := p2trScript(t, fixedPriv(9))
	_, _, err = proc.SignReservedInputs([]Coin{{
		OutPoint: wire.OutPoint{Hash: chainhash.Hash{1}, Index: 0},
		Value:    btcutil.Amount(100_000),
		PkScript: foreignScript, PrivKey: priv,
	}}, recipientScript, 90_000, nil, 0)
	if err == nil {
		t.Fatal("a P2SH output over an unknown redeem script was signed")
	}
	// WHICH refusal fired matters: "unsupported script type" would mean the P2SH
	// arm was never entered, and this test would keep passing after the arm was
	// deleted.
	if !strings.Contains(err.Error(), "redeem script this wallet cannot reconstruct") {
		t.Fatalf("refused for the wrong reason: %v", err)
	}

	// The same shape with the wallet's OWN redeem script must sign, or the test
	// above would pass against a signer that refuses every P2SH.
	ownScript := scriptFor(t, priv, address.P2SH)
	// And the output must commit to Hash160(redeem) ONCE. btcaddress's
	// NewAddressScriptHash hashes what it is given, so handing it an
	// already-hashed program produces Hash160(Hash160(...)) — an address whose
	// preimage nobody holds, allocatable and permanently unspendable.
	wantHash := btcaddress.Hash160(address.P2SHWitnessRedeemScript(priv.PubKey()))
	if !bytes.Equal(ownScript[2:22], wantHash) {
		t.Fatalf("the wallet's own P2SH address does not commit to its redeem script:\n"+
			" script commits to %x\n redeem hashes to  %x", ownScript[2:22], wantHash)
	}
	coins := []Coin{{
		OutPoint: wire.OutPoint{Hash: chainhash.Hash{2}, Index: 0},
		Value:    btcutil.Amount(100_000),
		PkScript: ownScript, PrivKey: priv,
	}}
	tx, _, err := proc.SignReservedInputs(coins, recipientScript, 90_000, nil, 0)
	if err != nil {
		t.Fatalf("the wallet's own P2SH-P2WPKH coin was refused: %v", err)
	}
	verifySpend(t, tx, coins)
}

// TestRefusesAKeyThatDoesNotOwnTheLegacyInput. btcd will happily produce a
// scriptSig from any key; the output it does not hash to simply rejects it at
// relay time, by which point the coins are reserved and the intent is written.
func TestRefusesAKeyThatDoesNotOwnTheLegacyInput(t *testing.T) {
	coins := []Coin{{
		OutPoint: wire.OutPoint{Hash: chainhash.Hash{1}, Index: 0},
		Value:    btcutil.Amount(100_000),
		PkScript: scriptFor(t, fixedPriv(1), address.P2PKH),
		PrivKey:  fixedPriv(2),
	}}
	proc := NewWithdrawalProcessor(nil, kernel.BitcoinMainnet, address.P2PKH)
	if _, _, err := proc.SignReservedInputs(
		coins, p2trScript(t, fixedPriv(9)), 90_000, nil, 0); err == nil {
		t.Fatal("signing a P2PKH input with a foreign key must be refused")
	}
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

// TestMissingCoinIsReportedNotPanicked guards the prevout fetcher's coverage.
//
// NewTxSigHashes reads every input's previous output to decide which sighash
// midstates to compute, and a fetcher with no answer for an outpoint returns
// nil, which it dereferences. Both callers build the transaction from the same
// coin slice they pass here, so this cannot happen today — but the named error
// is the difference between a caller learning which input it forgot and the
// signer crashing.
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

	proc := NewWithdrawalProcessor(nil, kernel.BitcoinMainnet, address.P2TR)
	err := proc.signSupportedInputs(tx, []Coin{coin})
	if err == nil || !strings.Contains(err.Error(), "missing coin for input 1") {
		t.Fatalf("want a named missing-coin error, got %v", err)
	}
}

// TestARecipientBelowItsOwnDustLimitIsRefused covers the recipient-dust row of
// R3's four-form matrix, which was the last one open.
//
// SignReservedInputs already refuses CHANGE below txsize.DustLimit(changeScript)
// — per script, correctly, because the limit is not one number. It validated the
// RECIPIENT only for being positive. So a withdrawal of 400 sat to a legacy
// P2PKH address, whose limit is 546, was signed and returned as a valid
// transaction.
//
// What that costs: the coins are already reserved and the intent is immutable by
// the time signing happens, so the lane spends an attempt, broadcasts, and the
// node rejects the whole transaction as dust. The withdrawal does not fail
// cleanly — it becomes an ambiguity to reconcile over an amount that was
// knowably unrelayable before anything was signed. Refusing here keeps the
// failure at the one point where nothing has been spent.
//
// Every form is checked because the limit differs per form and a single-form
// test cannot see that: witness outputs are cheaper to spend, so P2WPKH's limit
// is roughly half P2PKH's, and a threshold that happens to be right for one is
// wrong for the others.
func TestARecipientBelowItsOwnDustLimitIsRefused(t *testing.T) {
	for _, form := range []struct {
		name     string
		addrType address.BitcoinAddressType
	}{
		{"p2pkh", address.P2PKH},
		{"p2sh", address.P2SH},
		{"p2wpkh", address.P2WPKH},
		{"p2tr", address.P2TR},
	} {
		t.Run(form.name, func(t *testing.T) {
			recipientScript := scriptFor(t, fixedPriv(9), form.addrType)
			limit := txsize.DustLimit(recipientScript)
			if limit <= 0 {
				t.Fatalf("fixture check: %s dust limit is %d", form.name, limit)
			}
			priv := fixedPriv(1)
			coins := []Coin{{
				OutPoint: wire.OutPoint{Hash: chainhash.Hash{7}, Index: 0},
				Value:    btcutil.Amount(100_000),
				PkScript: scriptFor(t, priv, address.P2WPKH),
				PrivKey:  priv,
			}}
			proc := NewWithdrawalProcessor(nil, kernel.BitcoinMainnet, address.P2WPKH)

			// One satoshi under this form's own limit: the amount that is legal
			// arithmetic and an unrelayable transaction.
			_, _, err := proc.SignReservedInputs(
				coins, recipientScript, limit-1, nil, 0)
			if err == nil {
				t.Fatalf("signing a %d sat recipient output to a %s address was "+
					"accepted, but that form's dust limit is %d — the node rejects "+
					"the whole transaction and the reserved coins are spent on an "+
					"attempt that could never relay", limit-1, form.name, limit)
			}
			if !strings.Contains(err.Error(), "dust") {
				t.Fatalf("refusal %q does not name dust, so an operator cannot tell "+
					"this from any other signing failure", err)
			}

			// And exactly at the limit it must be accepted: a guard that refuses
			// legitimate payments is worse than none.
			if _, _, err := proc.SignReservedInputs(
				coins, recipientScript, limit, nil, 0); err != nil {
				t.Fatalf("signing exactly at the %s dust limit (%d sat) was refused: "+
					"%v", form.name, limit, err)
			}
		})
	}
}
