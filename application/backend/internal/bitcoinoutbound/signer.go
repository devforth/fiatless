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

// TreasurySigner signs withdrawals from the network's single bound treasury key;
// deposit coins reach the treasury through consolidation.
type TreasurySigner struct {
	key       *btcec.PrivateKey
	treasury  string
	params    *chaincfg.Params
	processor *withdrawal.WithdrawProcessor
	// deposits is nil for the withdrawal lane, which must never spend a deposit coin.
	deposits KeyResolver
}

// KeyResolver produces the signing key for a deposit address this deployment
// controls, keeping the wallet manager and the mnemonic out of this package.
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
		// The processor's own key is nil: every input carries its own.
		processor: withdrawal.NewWithdrawalProcessor(nil, network, addressType),
	}, nil
}

// WithDepositKeys returns a copy that can also spend deposit addresses.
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

// ScriptFor derives an address's locking script. The network check is not
// redundant: btcd decodes some mainnet address types under signet parameters.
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
		// Core's txid is the display form; stored 0x-prefixed and lowercase.
		TxID:     "0x" + strings.ToLower(tx.TxHash().String()),
		SHA256:   sha256.Sum256(wireBytes),
		VSize:    txsize.TransactionVBytes(inputScripts, outputScripts),
		InputSat: inputSat,
		FeeSat:   int64(fee),
	}, nil
}

// keyFor: without a resolver only the treasury can be spent, because a deposit
// coin still belongs to its depositor in the ledger.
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

// outpointOf strips the 0x prefix only: chainhash parses the display form
// directly, and reversing it again would name a different outpoint.
func outpointOf(txID string, vout uint32) (wire.OutPoint, error) {
	hash, err := chainhash.NewHashFromStr(strings.TrimPrefix(txID, "0x"))
	if err != nil {
		return wire.OutPoint{}, fmt.Errorf("parse outpoint %s: %w", txID, err)
	}
	return wire.OutPoint{Hash: *hash, Index: vout}, nil
}

// serialize produces the exact bytes that are persisted, broadcast and resent.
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

// deserialize is the inverse of serialize, used by tests to inspect the bytes.
func deserialize(wireBytes []byte) (*wire.MsgTx, error) {
	tx := wire.NewMsgTx(wire.TxVersion)
	if err := tx.Deserialize(bytes.NewReader(wireBytes)); err != nil {
		return nil, fmt.Errorf("deserialize the signed bitcoin transaction: %w", err)
	}
	return tx, nil
}
