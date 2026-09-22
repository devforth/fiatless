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

type WithdrawProcessor struct {
	PrivateKey  *btcec.PrivateKey
	Network     kernel.BitcoinNetwork
	AddressType address.BitcoinAddressType
}

func NewWithdrawalProcessor(priv *btcec.PrivateKey, network kernel.BitcoinNetwork, addrType address.BitcoinAddressType) *WithdrawProcessor {
	return &WithdrawProcessor{
		PrivateKey:  priv,
		Network:     network,
		AddressType: addrType,
	}
}

// Spends exactly the reserved coins: re-selecting could leave the reservation holding coins not spent here.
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
	// Dust limits differ per script; below one the tx is unrelayable, and by now the intent is immutable.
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
		// 0xfffffffd opts in to BIP125 replace-by-fee; the default refuses fee bumps on nodes without full-RBF.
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

// P2SH only as BIP-49: the redeem script is rebuilt and hashed, so any other P2SH script is refused.
func (p *WithdrawProcessor) signSupportedInputs(tx *wire.MsgTx, coins []Coin) error {
	// One fetcher over every coin: BIP341's sighash commits to every input's amount and scriptPubKey.
	prevOuts := make(map[wire.OutPoint]*wire.TxOut, len(coins))
	for i := range coins {
		prevOuts[coins[i].OutPoint] = &wire.TxOut{
			Value: int64(coins[i].Value), PkScript: coins[i].PkScript,
		}
	}
	// Check coverage first: NewTxSigHashes dereferences a nil answer and would panic.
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
			// btcd does not reject a wrong key, only the network does, so check it here.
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
			redeemScript := address.P2SHWitnessRedeemScript(c.PrivKey.PubKey())
			// OP_HASH160 OP_PUSHBYTES_20 [20-byte script hash] OP_EQUAL
			if !bytes.Equal(btcaddress.Hash160(redeemScript), c.PkScript[2:22]) {
				return fmt.Errorf(
					"input %d is a P2SH output whose redeem script this wallet cannot "+
						"reconstruct: only P2SH-P2WPKH for a key it derives is spendable", idx)
			}
			// The scriptSig is the redeem script alone; the rest lives in the witness.
			sigScript, err := txscript.NewScriptBuilder().AddData(redeemScript).Script()
			if err != nil {
				return fmt.Errorf("failed to build redeem scriptSig for input %d: %w", idx, err)
			}
			tx.TxIn[idx].SignatureScript = sigScript
			// BIP143 signs over the witness program's scriptCode, not the P2SH scriptPubKey; the wrong one only fails on the network.
			witness, err := txscript.WitnessSignature(tx, sigHashes, idx, int64(c.Value),
				redeemScript, txscript.SigHashAll, c.PrivKey, true)
			if err != nil {
				return fmt.Errorf("failed to create witness for input %d: %w", idx, err)
			}
			tx.TxIn[idx].Witness = witness
			continue
		}

		if txscript.IsPayToWitnessPubKeyHash(c.PkScript) {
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
			btcdOutKey := txscript.ComputeTaprootKeyNoScript(c.PrivKey.PubKey())
			btcdXOnly := schnorr.SerializePubKey(btcdOutKey)
			if !bytes.Equal(btcdXOnly, expectedXOnly) {
				return fmt.Errorf("internal key does not derive this P2TR output (BIP86 mismatch)")
			}

			sighash, err := txscript.CalcTaprootSignatureHash(sigHashes, txscript.SigHashDefault, tx, idx, prevFetcher)
			if err != nil {
				return fmt.Errorf("failed to calc taproot sighash for input %d: %w", idx, err)
			}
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
