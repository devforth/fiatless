package withdrawal

import (
	"errors"
	"fmt"

	"fiatless/pkg/blockchains/bitcoin/address"
	"fiatless/pkg/blockchains/bitcoin/txsize"
	"fiatless/pkg/blockchains/kernel"

	"bytes"

	btcaddress "github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

// WithdrawProcessor builds and signs Bitcoin transactions over caller-supplied
// coins that carry their own signing material.
type WithdrawProcessor struct {
	PrivateKey  *btcec.PrivateKey
	Network     kernel.BitcoinNetwork
	AddressType address.BitcoinAddressType
}

// NewWithdrawalProcessor creates a processor.
func NewWithdrawalProcessor(priv *btcec.PrivateKey, network kernel.BitcoinNetwork, addrType address.BitcoinAddressType) *WithdrawProcessor {
	return &WithdrawProcessor{
		PrivateKey:  priv,
		Network:     network,
		AddressType: addrType,
	}
}

// SignReservedInputs signs a transaction spending exactly the coins it is
// given. Selection already happened, durably, when the coins were reserved;
// re-selecting could spend a subset and leave the reservation holding coins
// the transaction does not spend. The fee is what is left over and is
// returned, not computed: on a UTXO chain it is inputs minus outputs.
func (p *WithdrawProcessor) SignReservedInputs(
	coins []Coin,
	recipientScript []byte, recipientSat int64,
	changeScript []byte, changeSat int64,
) (*wire.MsgTx, btcutil.Amount, error) {
	if len(coins) == 0 {
		return nil, 0, errors.New("no reserved coins to spend")
	}
	if recipientSat <= 0 || len(recipientScript) == 0 {
		return nil, 0, errors.New("a positive recipient amount and script are required")
	}
	// The recipient is held to its own script's dust limit: an output under the
	// limit makes the whole transaction unrelayable, and the limit differs per
	// script form (P2WPKH's 294 is little more than half P2PKH's 546). Refused
	// here because by signing time the coins are reserved and the intent immutable.
	if dust := txsize.DustLimit(recipientScript); recipientSat < dust {
		return nil, 0, fmt.Errorf(
			"recipient amount of %d sat is below the %d sat dust limit for its "+
				"script, so the transaction would be rejected as dust",
			recipientSat, dust)
	}
	if changeSat < 0 {
		return nil, 0, fmt.Errorf("negative change amount %d", changeSat)
	}
	if changeSat > 0 {
		if len(changeScript) == 0 {
			return nil, 0, errors.New("change amount given with no change script")
		}
		// Below the dust limit an output is unrelayable; refusing here makes it a
		// caller error rather than a send that never propagates.
		if dust := txsize.DustLimit(changeScript); changeSat < dust {
			return nil, 0, fmt.Errorf(
				"change of %d sat is below the %d sat dust limit", changeSat, dust)
		}
	}

	var inputSat int64
	for _, coin := range coins {
		if coin.Value <= 0 {
			return nil, 0, fmt.Errorf("reserved coin %s has no value", coin.OutPoint)
		}
		inputSat += int64(coin.Value)
	}
	fee := inputSat - recipientSat - changeSat
	if fee <= 0 {
		return nil, 0, fmt.Errorf(
			"reserved coins total %d sat but the outputs claim %d: fee would be %d",
			inputSat, recipientSat+changeSat, fee)
	}

	tx := wire.NewMsgTx(wire.TxVersion)
	for i := range coins {
		input := wire.NewTxIn(&coins[i].OutPoint, nil, nil)
		// Opt in to replace-by-fee (BIP125). The default sequence 0xffffffff
		// signals neither RBF nor a locktime, so a fee bump over the same
		// outpoints would be refused by any node without full-RBF (the default
		// only since Core 28). 0xfffffffd signals replaceability, locktime inactive.
		input.Sequence = wire.MaxTxInSequenceNum - 2
		tx.AddTxIn(input)
	}
	tx.AddTxOut(wire.NewTxOut(recipientSat, recipientScript))
	if changeSat > 0 {
		tx.AddTxOut(wire.NewTxOut(changeSat, changeScript))
	}
	if err := p.signSupportedInputs(tx, coins); err != nil {
		return nil, 0, err
	}
	return tx, btcutil.Amount(fee), nil
}

// signSupportedInputs signs P2PKH, P2SH-P2WPKH, P2WPKH and P2TR keypath inputs,
// the set address.Signable declares. The P2SH arm is narrower than its type:
// it rebuilds the BIP-49 redeem script and hashes it, so any other P2SH script
// is refused rather than signed.
func (p *WithdrawProcessor) signSupportedInputs(tx *wire.MsgTx, coins []Coin) error {
	// One fetcher over the whole coin set: BIP341's sighash commits to the
	// amounts and scriptPubKeys of every input, so a per-input canned fetcher
	// produces the right preimage only when every coin happens to be identical,
	// and a consolidation sweeps many addresses of differing value.
	prevOuts := make(map[wire.OutPoint]*wire.TxOut, len(coins))
	for i := range coins {
		prevOuts[coins[i].OutPoint] = &wire.TxOut{
			Value: int64(coins[i].Value), PkScript: coins[i].PkScript,
		}
	}
	// Check coverage before handing the fetcher to btcd: NewTxSigHashes
	// dereferences a nil answer, so a missing coin would be a panic, not an error.
	for idx, txIn := range tx.TxIn {
		if prevOuts[txIn.PreviousOutPoint] == nil {
			return fmt.Errorf("missing coin for input %d", idx)
		}
	}
	prevFetcher := txscript.NewMultiPrevOutFetcher(prevOuts)
	sigHashes := txscript.NewTxSigHashes(tx, prevFetcher)

	for idx, txIn := range tx.TxIn {
		c, ok := findCoinByOutPoint(coins, txIn.PreviousOutPoint)
		if !ok {
			return fmt.Errorf("missing coin for input %d", idx)
		}

		if txscript.IsPayToPubKeyHash(c.PkScript) {
			// Legacy inputs carry their unlocking data in the scriptSig, with no
			// witness discount. The key check mirrors the witness arm: btcd does
			// not reject a wrong key, only the network does.
			pubBytes := c.PrivKey.PubKey().SerializeCompressed()
			// OP_DUP OP_HASH160 OP_PUSHBYTES_20 [20-byte hash] OP_EQUALVERIFY OP_CHECKSIG
			if !bytes.Equal(btcaddress.Hash160(pubBytes), c.PkScript[3:23]) {
				return fmt.Errorf("private key does not match P2PKH input %d scriptPubKey", idx)
			}
			sigScript, err := txscript.SignatureScript(
				tx, idx, c.PkScript, txscript.SigHashAll, c.PrivKey, true)
			if err != nil {
				return fmt.Errorf("failed to create scriptSig for input %d: %w", idx, err)
			}
			tx.TxIn[idx].SignatureScript = sigScript
			continue
		}

		if txscript.IsPayToScriptHash(c.PkScript) {
			// BIP-49, the only P2SH this wallet can spend. A P2SH scriptPubKey
			// commits to nothing but a hash, so the redeem script is rebuilt for
			// this key and checked against it; any other script is refused.
			redeemScript := address.P2SHWitnessRedeemScript(c.PrivKey.PubKey())
			// OP_HASH160 OP_PUSHBYTES_20 [20-byte script hash] OP_EQUAL
			if !bytes.Equal(btcaddress.Hash160(redeemScript), c.PkScript[2:22]) {
				return fmt.Errorf(
					"input %d is a P2SH output whose redeem script this wallet cannot "+
						"reconstruct: only P2SH-P2WPKH for a key it derives is spendable", idx)
			}
			// The scriptSig is the redeem script and nothing else; the rest lives
			// in the witness (txsize prices this at 91 vB).
			sigScript, err := txscript.NewScriptBuilder().AddData(redeemScript).Script()
			if err != nil {
				return fmt.Errorf("failed to build redeem scriptSig for input %d: %w", idx, err)
			}
			tx.TxIn[idx].SignatureScript = sigScript
			// BIP143 signs over the scriptCode implied by the witness program, not
			// the P2SH scriptPubKey; the wrong one yields a witness only the
			// network rejects.
			witness, err := txscript.WitnessSignature(tx, sigHashes, idx, int64(c.Value),
				redeemScript, txscript.SigHashAll, c.PrivKey, true)
			if err != nil {
				return fmt.Errorf("failed to create witness for input %d: %w", idx, err)
			}
			tx.TxIn[idx].Witness = witness
			continue
		}

		if txscript.IsPayToWitnessPubKeyHash(c.PkScript) {
			// Verify priv matches pkScript's pubkeyhash
			pubBytes := c.PrivKey.PubKey().SerializeCompressed()
			computedHash := btcaddress.Hash160(pubBytes)
			expectedHash := c.PkScript[2:22] // OP_0 OP_PUSHBYTES_20 [20-byte hash]
			if !bytes.Equal(computedHash, expectedHash) {
				return fmt.Errorf("private key does not match P2WPKH input %d scriptPubKey", idx)
			}

			witness, err := txscript.WitnessSignature(tx, sigHashes, idx, int64(c.Value), c.PkScript, txscript.SigHashAll, c.PrivKey, true)
			if err != nil {
				return fmt.Errorf("failed to create witness for input %d: %w", idx, err)
			}
			tx.TxIn[idx].Witness = witness
			continue
		}

		if txscript.IsPayToTaproot(c.PkScript) {
			expectedXOnly := c.PkScript[2:34] // OP_1 OP_PUSHBYTES_32 [32-byte x-only]
			// Cross-check using btcd's ComputeTaprootKeyNoScript (handles internal parity)
			btcdOutKey := txscript.ComputeTaprootKeyNoScript(c.PrivKey.PubKey())
			btcdXOnly := schnorr.SerializePubKey(btcdOutKey)
			if !bytes.Equal(btcdXOnly, expectedXOnly) {
				return fmt.Errorf("internal key does not derive this P2TR output (BIP86 mismatch)")
			}

			// Manually compute taproot sighash and signature using tweaked private key
			sighash, err := txscript.CalcTaprootSignatureHash(sigHashes, txscript.SigHashDefault, tx, idx, prevFetcher)
			if err != nil {
				return fmt.Errorf("failed to calc taproot sighash for input %d: %w", idx, err)
			}
			// Use btcd's tweak (handles internal key parity per BIP341)
			tweakedPriv := txscript.TweakTaprootPrivKey(*c.PrivKey, []byte{})
			sig, err := schnorr.Sign(tweakedPriv, sighash)
			if err != nil {
				return fmt.Errorf("failed to sign taproot input %d: %w", idx, err)
			}
			tx.TxIn[idx].Witness = wire.TxWitness{sig.Serialize()}
			continue
		}

		return fmt.Errorf("unsupported script type for input %d", idx)
	}
	return nil
}

// Coin is one reserved output with its signing key.
type Coin struct {
	OutPoint wire.OutPoint
	Value    btcutil.Amount
	PkScript []byte
	PrivKey  *btcec.PrivateKey
}

func findCoinByOutPoint(coins []Coin, op wire.OutPoint) (Coin, bool) {
	for _, c := range coins {
		if c.OutPoint == op {
			return c, true
		}
	}
	return Coin{}, false
}
