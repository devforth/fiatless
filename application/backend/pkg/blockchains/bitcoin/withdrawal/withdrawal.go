package withdrawal

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"

	"fiatless/pkg/blockchains/bitcoin/address"
	bitcoin_models "fiatless/pkg/blockchains/bitcoin/models"
	"fiatless/pkg/blockchains/bitcoin/txsize"
	"fiatless/pkg/blockchains/kernel"

	"bytes"

	btcaddress "github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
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

// SignReservedInputs signs a transaction spending EXACTLY the coins it is given.
//
// # Why this does not select
//
// On the canonical path selection already happened, durably, when these coins were
// reserved — one outpoint, one reservation, recorded with the totals the payment
// was quoted against. Re-selecting here could spend a subset of them, and then the
// reservation would hold coins the transaction does not spend while its recorded
// totals describe a transaction that was never built. Nothing would report an
// error; the extra coins would simply stay held until something noticed.
//
// So the caller supplies the coins and the exact output amounts, and this function
// spends all of them or fails. The fee is what is left over, and it is returned
// rather than computed, because on a UTXO chain the fee is not a field — it is the
// difference between the inputs and the outputs, and that difference is the only
// number a miner will actually take.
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
	// The recipient is held to ITS OWN script's dust limit, for the same reason
	// the change below is: an output under the limit makes the WHOLE transaction
	// unrelayable, so the node rejects a send that is otherwise perfectly formed.
	//
	// The limit is not one number — a witness output is cheaper to spend, so
	// P2WPKH's 294 is little more than half P2PKH's 546 — which is why this asks
	// txsize.DustLimit about this exact script rather than comparing against a
	// constant. A threshold that happens to be right for one form is wrong for
	// the other three.
	//
	// Refusing here rather than at broadcast is the point. By the time signing
	// runs the coins are reserved and the intent is immutable, so a send that
	// cannot relay costs an attempt and leaves an ambiguity to reconcile over an
	// amount that was knowably unspendable before anything was signed.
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
		// Below the dust limit an output is unrelayable, so a transaction
		// carrying one is rejected by the network rather than by us. Refusing
		// here turns that into a caller error instead of a send that appears to
		// succeed and never propagates.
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
		// OPT IN TO REPLACE-BY-FEE (BIP125).
		//
		// wire.NewTxIn defaults Sequence to 0xffffffff, the maximum, which signals
		// neither RBF nor a relative locktime. A fee bump over the same outpoints
		// would then be refused by any node that has not enabled full-RBF —
		// txn-mempool-conflict — while the original sits in the mempool and
		// confirms at the old rate. Full-RBF only became the default in Core 28,
		// so relying on it would make the retry path silently version-dependent.
		//
		// 0xfffffffd is the standard opt-in value: below 0xfffffffe, so BIP125
		// signals replaceability, and it leaves nLockTime inactive.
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

// signSupportedInputs signs P2PKH, P2SH-P2WPKH, P2WPKH and P2TR keypath inputs
// using the per-coin private key. The set it handles is what address.Signable
// declares; nothing may be allocated that does not land in one of these arms.
//
// The P2SH arm is narrower than its type: address.Signable admits P2SH because
// the wallet's own P2SH addresses are BIP-49 wrapped P2WPKH, and the arm proves
// that per coin by rebuilding the redeem script and hashing it. Any other P2SH
// script fails that check and is refused, so the type being signable does not
// make an arbitrary script spendable.
func (p *WithdrawProcessor) signSupportedInputs(tx *wire.MsgTx, coins []Coin) error {
	// ONE fetcher over the WHOLE coin set, not one canned to each input.
	//
	// BIP341's sighash commits to the amounts and scriptPubKeys of every input,
	// so a taproot signature is only valid if the signer saw all of them. A
	// per-input CannedPrevOutputFetcher answers with the same output for every
	// outpoint, which produces the right preimage exactly when the coins happen
	// to be identical — one address, one value — and the wrong one as soon as
	// they are not. A consolidation sweeps many addresses of differing value, so
	// that is the normal case, and the resulting transaction is rejected by the
	// network rather than by anything here.
	prevOuts := make(map[wire.OutPoint]*wire.TxOut, len(coins))
	for i := range coins {
		prevOuts[coins[i].OutPoint] = &wire.TxOut{
			Value: int64(coins[i].Value), PkScript: coins[i].PkScript,
		}
	}
	// Check coverage BEFORE handing the fetcher to btcd: NewTxSigHashes reads
	// every input's previous output to decide which midstates to compute, and a
	// fetcher that has no answer returns nil, which it dereferences. The loop
	// below would have reported the missing coin by name; a panic inside the
	// signer reports it as a crash.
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
			// witness and no witness discount — txsize prices them at 148 vB.
			//
			// The key check mirrors the witness arm below: a signature made with a
			// key that does not hash to this output is not rejected here by btcd,
			// only by the network, and by then the coins are reserved and the
			// withdrawal intent is written.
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
			// BIP-49, and the ONLY P2SH this wallet can spend.
			//
			// A P2SH scriptPubKey commits to nothing but a hash, so the redeem
			// script has to come from somewhere else. This wallet can produce
			// exactly one — the P2WPKH witness program for the key this coin
			// carries — and the hash check below is what keeps that from
			// becoming "any P2SH": a multisig, a timelock or any other script
			// hashes to something else and is refused here rather than signed
			// into a transaction no node will accept.
			redeemScript := address.P2SHWitnessRedeemScript(c.PrivKey.PubKey())
			// OP_HASH160 OP_PUSHBYTES_20 [20-byte script hash] OP_EQUAL
			if !bytes.Equal(btcaddress.Hash160(redeemScript), c.PkScript[2:22]) {
				return fmt.Errorf(
					"input %d is a P2SH output whose redeem script this wallet cannot "+
						"reconstruct: only P2SH-P2WPKH for a key it derives is spendable", idx)
			}
			// The scriptSig is the redeem script and nothing else. Everything
			// that would be a scriptSig on a legacy input lives in the witness,
			// which is why txsize prices this at 91 vB — the P2WPKH cost plus
			// these 23 undiscounted bytes.
			sigScript, err := txscript.NewScriptBuilder().AddData(redeemScript).Script()
			if err != nil {
				return fmt.Errorf("failed to build redeem scriptSig for input %d: %w", idx, err)
			}
			tx.TxIn[idx].SignatureScript = sigScript
			// BIP143 signs over the scriptCode implied by the WITNESS program,
			// not by the P2SH scriptPubKey. Passing c.PkScript here would commit
			// to the wrong preimage — btcd would still return a witness, and only
			// the network would reject it.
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

			// Proceed to sign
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

func toAddrRaw(a address.BitcoinAddress, net kernel.BitcoinNetwork) (btcaddress.Address, error) {
	// Re-decode under the right network parameters because the requested
	// network may differ from the one stored by address.BitcoinAddress.
	return btcaddress.DecodeAddress(a.String(), toParams(net))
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

// estimateVSizeWithInputs sizes a transaction whose outputs are already measured.
//
// The per-input figures come from pkg/blockchains/bitcoin/txsize rather than a
// table kept here. Two callers depend on these numbers agreeing — this signer and
// the UTXO reservation lane, which decides how much value to hold — and if they
// drifted apart the reservation would either be short of the fee the signed
// transaction owes or hand the surplus to a miner.
func estimateVSizeWithInputs(inputs []Coin, outputsLen int) int {
	// version(4) + marker(1) + flag(1) + locktime(4) + varint inputs(1) + varint outputs(1)
	base := 4 + 1 + 1 + 4 + 1 + 1
	inVBytes := 0
	for _, c := range inputs {
		inVBytes += txsize.InputVBytes(c.PkScript)
	}
	// Outputs length already excludes witness
	return base + inVBytes + outputsLen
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
