package withdrawal

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"

	"fiatless/pkg/blockchains/bitcoin/address"
	bitcoin_models "fiatless/pkg/blockchains/bitcoin/models"
	"fiatless/pkg/blockchains/kernel"

	"bytes"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/mr-tron/base58"
	"github.com/shopspring/decimal"
)

// WithdrawProcessor builds and signs Bitcoin transactions using btcwallet's txauthor.
// It expects callers to provide pkg-local UTXOs with signing material.
type WithdrawProcessor struct {
	PrivateKey  *btcec.PrivateKey
	Network     kernel.BitcoinNetwork
	AddressType address.BitcoinAddressType
}

// NewWithdrawProcessor creates a new processor instance.
func NewWithdrawalProcessor(priv *btcec.PrivateKey, network kernel.BitcoinNetwork, addrType address.BitcoinAddressType) *WithdrawProcessor {
	return &WithdrawProcessor{
		PrivateKey:  priv,
		Network:     network,
		AddressType: addrType,
	}
}

// CreateAndSignWithPerInputKeys builds and signs a transaction using coin set that embeds
// per-input private keys (for multi-address input sets).
func (p *WithdrawProcessor) CreateAndSignWithPerInputKeys(ctx context.Context, coins []Coin, toAddr address.BitcoinAddress, amount decimal.Decimal) (*wire.MsgTx, btcutil.Amount, error) {
	if len(coins) == 0 {
		return nil, 0, errors.New("no UTXOs provided")
	}

	sats, err := decimalToSats(amount)
	if err != nil {
		return nil, 0, fmt.Errorf("invalid amount: %w", err)
	}

	rawToAddr, err := toAddrRaw(toAddr, p.Network)
	if err != nil {
		return nil, 0, fmt.Errorf("invalid recipient address: %w", err)
	}
	toScript, err := txscript.PayToAddrScript(rawToAddr)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to create recipient script: %w", err)
	}
	outputs := []*wire.TxOut{wire.NewTxOut(int64(sats), toScript)}

	// Change returns to the wallet itself by reusing the first input's
	// scriptPubKey: we are already spending that output (so we provably control
	// its key) and the script is by construction valid for this network. This
	// replaces a previously hardcoded testnet change address, which sent change
	// to an address the operator does not control and would not decode on
	// mainnet — silently burning the change (often the bulk of the inputs).
	changeScript := coins[0].PkScript

	selected, changeAmt, fee, selErr := p.selectCoinsAndFee(coins, outputs, changeScript)
	if selErr != nil {
		return nil, 0, selErr
	}

	tx := wire.NewMsgTx(wire.TxVersion)
	for _, c := range selected {
		tx.AddTxIn(wire.NewTxIn(&c.OutPoint, nil, nil))
	}
	tx.AddTxOut(outputs[0])
	if changeAmt > 0 {
		tx.AddTxOut(wire.NewTxOut(int64(changeAmt), changeScript))
	}

	if err := p.signSupportedInputs(tx, selected); err != nil {
		return nil, 0, err
	}

	return tx, fee, nil
}

// signSupportedInputs signs P2WPKH and P2TR keypath inputs using per-coin private key.
func (p *WithdrawProcessor) signSupportedInputs(tx *wire.MsgTx, coins []Coin) error {
	for idx, txIn := range tx.TxIn {
		c, ok := findCoinByOutPoint(coins, txIn.PreviousOutPoint)
		if !ok {
			return fmt.Errorf("missing coin for input %d", idx)
		}

		if txscript.IsPayToWitnessPubKeyHash(c.PkScript) {
			// Verify priv matches pkScript's pubkeyhash
			pubBytes := c.PrivKey.PubKey().SerializeCompressed()
			computedHash := btcutil.Hash160(pubBytes)
			expectedHash := c.PkScript[2:22] // OP_0 OP_PUSHBYTES_20 [20-byte hash]
			if !bytes.Equal(computedHash, expectedHash) {
				return fmt.Errorf("private key does not match P2WPKH input %d scriptPubKey", idx)
			}

			// Proceed to sign
			prevFetcher := txscript.NewCannedPrevOutputFetcher(c.PkScript, int64(c.Value))
			sigHashes := txscript.NewTxSigHashes(tx, prevFetcher)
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

			prevFetcher := txscript.NewCannedPrevOutputFetcher(c.PkScript, int64(c.Value))
			sigHashes := txscript.NewTxSigHashes(tx, prevFetcher)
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

// Utilities

func decimalToSats(d decimal.Decimal) (btcutil.Amount, error) {
	satMultiplier := decimal.NewFromInt(100000000)
	v := d.Mul(satMultiplier).Round(0)
	if v.IsNegative() {
		return 0, errors.New("negative amount")
	}
	// btcutil.Amount is an int64 of satoshis; IntPart() would silently truncate an
	// out-of-range value, so reject anything that doesn't fit.
	if !v.BigInt().IsInt64() {
		return 0, errors.New("amount out of range")
	}
	return btcutil.Amount(v.IntPart()), nil
}

func toParams(n kernel.BitcoinNetwork) *chaincfg.Params {
	switch n {
	case kernel.BitcoinMainnet:
		return &chaincfg.MainNetParams
	case kernel.BitcoinSignet:
		return &chaincfg.SigNetParams
	default:
		return &chaincfg.MainNetParams
	}
}

func toAddrRaw(a address.BitcoinAddress, net kernel.BitcoinNetwork) (btcutil.Address, error) {
	// Re-decode to get btcutil.Address under the right net params
	// because address.BitcoinAddress holds btcutil.Address but network may differ.
	return btcutil.DecodeAddress(a.String(), toParams(net))
}

// Coin is an internal representation used by the InputSource
type Coin struct {
	OutPoint wire.OutPoint
	Value    btcutil.Amount
	PkScript []byte
	PrivKey  *btcec.PrivateKey
}

func ConvertBpUtxosToCoins(utxos []bitcoin_models.UTXO) ([]Coin, error) {
	coins := make([]Coin, 0, len(utxos))
	for _, u := range utxos {
		h, err := chainhash.NewHashFromStr(u.TransactionID)
		if err != nil {
			return nil, err
		}
		amt, err := decimalToSats(u.Amount)
		if err != nil {
			return nil, err
		}
		priv, err := parseBitcoinPrivKey(u.PrivateKey)
		if err != nil {
			return nil, fmt.Errorf("invalid private key: %w", err)
		}
		coins = append(coins, Coin{
			OutPoint: wire.OutPoint{Hash: *h, Index: uint32(u.Vout)},
			Value:    amt,
			PkScript: u.ScriptPubKeyBytes,
			PrivKey:  priv,
		})
	}
	return coins, nil
}

// parseBitcoinPrivKey attempts multiple encodings: WIF, 64-hex, base58-raw32.
func parseBitcoinPrivKey(s string) (*btcec.PrivateKey, error) {
	// Try WIF
	if wif, err := btcutil.DecodeWIF(s); err == nil && wif != nil && wif.PrivKey != nil {
		return wif.PrivKey, nil
	}
	// Try hex
	if len(s) == 64 {
		if b, err := hex.DecodeString(s); err == nil && len(b) == 32 {
			if priv, _ := btcec.PrivKeyFromBytes(b); priv != nil {
				return priv, nil
			}
		}
	}
	// Try base58 raw 32-byte
	if b, err := base58.Decode(s); err == nil && len(b) == 32 {
		if priv, _ := btcec.PrivKeyFromBytes(b); priv != nil {
			return priv, nil
		}
	}
	return nil, errors.New("unsupported private key format (WIF, hex32, or base58-32 expected)")
}

// selectCoinsAndFee selects UTXOs and computes fee for 1 sat/vB. Returns selected coins,
// change amount (0 if none) and total fee.
func (p *WithdrawProcessor) selectCoinsAndFee(coins []Coin, outputs []*wire.TxOut, changeScript []byte) ([]Coin, btcutil.Amount, btcutil.Amount, error) {
	var selected []Coin
	var totalIn btcutil.Amount
	feeRate := btcutil.Amount(1) // 1 sat/vB

	// Precompute base lengths
	recipientLen := outputSerializedLen(outputs[0])
	changeLen := 8 + varIntSerializeSize(uint64(len(changeScript))) + len(changeScript)

	recipientAmt := btcutil.Amount(outputs[0].Value)

	for _, c := range coins {
		selected = append(selected, c)
		totalIn += c.Value

		vsizeTwoOut := estimateVSizeWithInputs(selected, recipientLen+changeLen)
		feeTwoOut := feeRate * btcutil.Amount(vsizeTwoOut)
		changeAmt := totalIn - recipientAmt - feeTwoOut
		if changeAmt >= 0 {
			if changeAmt < btcutil.Amount(330) { // dust threshold approx
				vsizeOneOut := estimateVSizeWithInputs(selected, recipientLen)
				feeOneOut := feeRate * btcutil.Amount(vsizeOneOut)
				if totalIn >= recipientAmt+feeOneOut {
					return selected, 0, feeOneOut, nil
				}
			} else {
				return selected, changeAmt, feeTwoOut, nil
			}
		}
	}
	return nil, 0, 0, errors.New("insufficient funds")
}

func estimateVSizeWithInputs(inputs []Coin, outputsLen int) int {
	// version(4) + marker(1) + flag(1) + locktime(4) + varint inputs(1) + varint outputs(1)
	base := 4 + 1 + 1 + 4 + 1 + 1
	// Sum per-input vbytes based on script type
	inVBytes := 0
	for _, c := range inputs {
		switch {
		case txscript.IsPayToTaproot(c.PkScript):
			// Approx. P2TR keypath input virtual size
			inVBytes += 58
		case txscript.IsPayToWitnessPubKeyHash(c.PkScript):
			// Approx. P2WPKH input virtual size
			inVBytes += 68
		default:
			// Unsupported input types for our signer path; be conservative
			inVBytes += 148
		}
	}
	// Outputs length already excludes witness
	outBytes := outputsLen
	return base + inVBytes + outBytes
}

func varIntSerializeSize(val uint64) int {
	switch {
	case val < 0xfd:
		return 1
	case val <= 0xffff:
		return 3
	case val <= 0xffffffff:
		return 5
	default:
		return 9
	}
}

func outputSerializedLen(out *wire.TxOut) int {
	pkLen := len(out.PkScript)
	return 8 + varIntSerializeSize(uint64(pkLen)) + pkLen
}

func findCoinByOutPoint(coins []Coin, op wire.OutPoint) (Coin, bool) {
	for _, c := range coins {
		if c.OutPoint == op {
			return c, true
		}
	}
	return Coin{}, false
}
