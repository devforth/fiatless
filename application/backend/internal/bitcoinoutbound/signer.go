package bitcoinoutbound

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"

	"fiatless/pkg/blockchains/bitcoin/address"
	"fiatless/pkg/blockchains/bitcoin/txsize"
	"fiatless/pkg/blockchains/bitcoin/withdrawal"
	"fiatless/pkg/blockchains/kernel"

	btcaddress "github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

// TreasurySigner signs withdrawals from the network's single bound treasury key.
//
// One key is enough because a withdrawal only ever spends the treasury: the
// reservation lane is asked for coins on that address alone, exactly as EVM and
// Tron sign from their bound signer address. Deposit-wallet coins reach the
// treasury through consolidation, which is what moves the ledger attribution
// with them.
type TreasurySigner struct {
	key       *btcec.PrivateKey
	treasury  string
	params    *chaincfg.Params
	processor *withdrawal.WithdrawProcessor
	// deposits resolves keys for addresses other than the treasury. It is nil
	// for the withdrawal lane, which must never spend one, and set for the
	// consolidation lane, whose whole job is to.
	deposits KeyResolver
}

// KeyResolver produces the signing key for an address this deployment controls.
//
// It exists because a consolidation spends DEPOSIT coins, and each deposit
// address has its own derived key. The interface keeps the wallet manager and
// the mnemonic out of this package: the signer asks for a key by address and
// gets one, or gets an error and refuses to sign rather than producing a
// transaction with an invalid witness.
type KeyResolver interface {
	KeyFor(address string) (*btcec.PrivateKey, error)
}

func NewTreasurySigner(
	key *btcec.PrivateKey,
	treasury string,
	network kernel.BitcoinNetwork,
	addressType address.BitcoinAddressType,
	params *chaincfg.Params,
) (*TreasurySigner, error) {
	if key == nil {
		return nil, errors.New("bitcoin treasury signer requires a private key")
	}
	if strings.TrimSpace(treasury) == "" || params == nil {
		return nil, errors.New("bitcoin treasury signer requires an address and network parameters")
	}
	return &TreasurySigner{
		key: key, treasury: strings.TrimSpace(treasury), params: params,
		// The processor's own key is nil: every input carries its own, which is
		// what lets one signer serve a coin set spanning more than one address.
		processor: withdrawal.NewWithdrawalProcessor(nil, network, addressType),
	}, nil
}

// WithDepositKeys returns a signer that can also spend deposit addresses.
//
// A copy rather than a mutation, so the withdrawal lane's signer cannot acquire
// the ability by accident. The two lanes hold different values and the
// withdrawal one keeps refusing every coin that is not the treasury.
func (s *TreasurySigner) WithDepositKeys(resolver KeyResolver) (*TreasurySigner, error) {
	if s == nil {
		return nil, errors.New("bitcoin signer is not composed")
	}
	if resolver == nil {
		return nil, errors.New("bitcoin consolidation signer requires a key resolver")
	}
	copied := *s
	copied.deposits = resolver
	return &copied, nil
}

func (s *TreasurySigner) TreasuryAddress() string { return s.treasury }

// ScriptFor derives an address's locking script.
//
// The network check is not redundant with decoding: btcd will happily decode a
// mainnet address while running on signet parameters for some types, and paying
// one would produce an output nobody can spend.
func (s *TreasurySigner) ScriptFor(addr string) ([]byte, error) {
	decoded, err := btcaddress.DecodeAddress(strings.TrimSpace(addr), s.params)
	if err != nil {
		return nil, fmt.Errorf("decode bitcoin address %q: %w", addr, err)
	}
	if !decoded.IsForNet(s.params) {
		return nil, fmt.Errorf("bitcoin address %q is not for network %s", addr, s.params.Name)
	}
	script, err := txscript.PayToAddrScript(decoded)
	if err != nil {
		return nil, fmt.Errorf("build script for bitcoin address %q: %w", addr, err)
	}
	return script, nil
}

// SignReserved signs a transaction spending exactly the coins it is given.
func (s *TreasurySigner) SignReserved(plan SigningPlan) (SignedTransaction, error) {
	if len(plan.Coins) == 0 {
		return SignedTransaction{}, errors.New("no reserved coins to sign")
	}
	coins := make([]withdrawal.Coin, 0, len(plan.Coins))
	inputScripts := make([][]byte, 0, len(plan.Coins))
	inputSat := int64(0)
	for _, coin := range plan.Coins {
		key, err := s.keyFor(coin.Address)
		if err != nil {
			// A coin this signer holds no key for would be signed with the wrong
			// key and produce an invalid transaction — but only after the holds
			// were taken and the intent written.
			return SignedTransaction{}, fmt.Errorf(
				"reserved coin %s: %w", coin.Outpoint(), err)
		}
		outpoint, err := outpointOf(coin.TxID, coin.Vout)
		if err != nil {
			return SignedTransaction{}, err
		}
		coins = append(coins, withdrawal.Coin{
			OutPoint: outpoint, Value: btcutil.Amount(coin.AmountSat),
			PkScript: coin.ScriptPubKey, PrivKey: key,
		})
		inputScripts = append(inputScripts, coin.ScriptPubKey)
		inputSat += coin.AmountSat
	}

	tx, fee, err := s.processor.SignReservedInputs(
		coins, plan.RecipientScript, plan.RecipientSat, plan.ChangeScript, plan.ChangeSat)
	if err != nil {
		return SignedTransaction{}, err
	}

	wireBytes, err := serialize(tx)
	if err != nil {
		return SignedTransaction{}, err
	}

	outputScripts := [][]byte{plan.RecipientScript}
	if plan.ChangeSat > 0 {
		outputScripts = append(outputScripts, plan.ChangeScript)
	}
	return SignedTransaction{
		Wire: wireBytes,
		// Core's txid is the reversed-hex display form; this deployment stores it
		// 0x-prefixed and lowercase, and migration 42's CHECK enforces that.
		TxID:     "0x" + strings.ToLower(tx.TxHash().String()),
		SHA256:   sha256.Sum256(wireBytes),
		VSize:    txsize.TransactionVBytes(inputScripts, outputScripts),
		InputSat: inputSat,
		FeeSat:   int64(fee),
	}, nil
}

// keyFor is the whole difference between the two lanes.
//
// Without a resolver only the treasury can be spent, which is the withdrawal
// lane's invariant: a deposit coin still belongs to its depositor in the ledger,
// and spending it directly would move money the accounting has not reattributed.
// With one, a deposit address resolves to its own derived key — the processor
// signs each input with the key that input carries, so a coin set spanning many
// addresses is signed correctly rather than uniformly.
func (s *TreasurySigner) keyFor(addr string) (*btcec.PrivateKey, error) {
	if addr == s.treasury {
		return s.key, nil
	}
	if s.deposits == nil {
		return nil, fmt.Errorf("pays %q, not the treasury %q", addr, s.treasury)
	}
	key, err := s.deposits.KeyFor(addr)
	if err != nil {
		return nil, fmt.Errorf("no key for %q: %w", addr, err)
	}
	if key == nil {
		return nil, fmt.Errorf("no key for %q", addr)
	}
	return key, nil
}

// outpointOf converts this deployment's stored txid spelling into btcd's.
//
// The stored form is "0x" + the reversed display hex Core prints; chainhash
// parses that display form directly, so only the prefix is removed. Reversing it
// again here would name a different, non-existent outpoint.
func outpointOf(txID string, vout uint32) (wire.OutPoint, error) {
	hash, err := chainhash.NewHashFromStr(strings.TrimPrefix(txID, "0x"))
	if err != nil {
		return wire.OutPoint{}, fmt.Errorf("parse outpoint %s: %w", txID, err)
	}
	return wire.OutPoint{Hash: *hash, Index: vout}, nil
}

// serialize produces the exact bytes that will be broadcast, witness included.
//
// These bytes — not the transaction object — are what gets persisted and what a
// retry resends unchanged. Re-serializing at send time would leave room for a
// different encoding of the same transaction.
func serialize(tx *wire.MsgTx) ([]byte, error) {
	var buffer bytes.Buffer
	if err := tx.Serialize(&buffer); err != nil {
		return nil, fmt.Errorf("serialize the signed bitcoin transaction: %w", err)
	}
	if buffer.Len() == 0 {
		return nil, errors.New("signed bitcoin transaction serialized to nothing")
	}
	return buffer.Bytes(), nil
}

// deserialize is the inverse of serialize, used by tests to inspect the exact
// bytes that would be broadcast rather than a transaction object the signer
// happened to keep.
func deserialize(wireBytes []byte) (*wire.MsgTx, error) {
	tx := wire.NewMsgTx(wire.TxVersion)
	if err := tx.Deserialize(bytes.NewReader(wireBytes)); err != nil {
		return nil, fmt.Errorf("deserialize the signed bitcoin transaction: %w", err)
	}
	return tx, nil
}
