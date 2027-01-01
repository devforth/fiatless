package evm

import (
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"math/big"
	"sort"
	"strconv"
	"strings"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
)

const (
	// ERC20TransferTopic is keccak256("Transfer(address,address,uint256)").
	ERC20TransferTopic = "0xddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef"

	EventKindNativeTransfer = "evm_native_transfer"
	EventKindERC20Transfer  = "evm_erc20_transfer"
	EventKindTransactionFee = "evm_transaction_fee"
)

var erc20TransferTopic = common.HexToHash(ERC20TransferTopic)

var (
	ErrInvalidConfiguration = errors.New("invalid EVM decoder configuration")
	ErrInvalidObservation   = errors.New("invalid EVM observation")
)

type Asset struct {
	ChainAssetID uuid.UUID
	Decimals     uint8
}

// FeeAtomic is everything charged to the sender, blob and L1 data fees included. A nil To is
// contract creation: a successful one with value is refused unless the adapter names the recipient.
type Observation struct {
	TxHash           string
	BlockHash        string
	BlockNumber      uint64
	TransactionIndex uint64
	From             string
	To               *string
	Nonce            *uint64
	ValueAtomic      string
	FeeAtomic        string
	Input            string
	Succeeded        bool
	Logs             []LogObservation
	// Native transfers below the root call; present only when the node could trace the block.
	InternalTransfers []InternalTransfer
}

// LogIndex is the block-wide log index, not the slice position.
type LogObservation struct {
	ContractAddress string
	Topics          []string
	Data            string
	LogIndex        uint64
	Removed         bool
}

type Decoder struct {
	native Asset
	tokens map[string]Asset
}

// Contract keys may be checksummed; they are stored lowercase.
func NewDecoder(native Asset, tokenAllowlist map[string]Asset) (*Decoder, error) {
	if native.ChainAssetID == uuid.Nil {
		return nil, fmt.Errorf("%w: native chain asset ID is required", ErrInvalidConfiguration)
	}

	tokens := make(map[string]Asset, len(tokenAllowlist))
	assetContracts := map[uuid.UUID]string{native.ChainAssetID: "native"}
	for configuredContract, asset := range tokenAllowlist {
		contract, raw, err := normalizeFixedHex("token contract", configuredContract, 20)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalidConfiguration, err)
		}
		if allZero(raw) {
			return nil, fmt.Errorf("%w: token contract cannot be the zero address", ErrInvalidConfiguration)
		}
		if asset.ChainAssetID == uuid.Nil {
			return nil, fmt.Errorf("%w: token %s chain asset ID is required", ErrInvalidConfiguration, contract)
		}
		if _, exists := tokens[contract]; exists {
			return nil, fmt.Errorf("%w: duplicate canonical token contract %s", ErrInvalidConfiguration, contract)
		}
		if other, exists := assetContracts[asset.ChainAssetID]; exists {
			return nil, fmt.Errorf("%w: chain asset %s is assigned to both %s and %s", ErrInvalidConfiguration, asset.ChainAssetID, other, contract)
		}
		tokens[contract] = asset
		assetContracts[asset.ChainAssetID] = contract
	}

	return &Decoder{native: native, tokens: tokens}, nil
}

// Order: root transfer, internal transfers, ERC-20 by log index, fee. A revert emits only the fee.
func (d *Decoder) Decode(observation Observation) (scan.DecodedTransaction, error) {
	if d == nil || d.native.ChainAssetID == uuid.Nil {
		return scan.DecodedTransaction{}, fmt.Errorf("%w: decoder is not initialized", ErrInvalidConfiguration)
	}

	txHash, txHashBytes, err := normalizeFixedHex("transaction hash", observation.TxHash, 32)
	if err != nil || allZero(txHashBytes) {
		if err == nil {
			err = errors.New("transaction hash cannot be zero")
		}
		return scan.DecodedTransaction{}, observationError(err)
	}
	blockHash, blockHashBytes, err := normalizeFixedHex("block hash", observation.BlockHash, 32)
	if err != nil || allZero(blockHashBytes) {
		if err == nil {
			err = errors.New("block hash cannot be zero")
		}
		return scan.DecodedTransaction{}, observationError(err)
	}
	if observation.BlockNumber > math.MaxInt64 {
		return scan.DecodedTransaction{}, observationError(errors.New("block number exceeds persistence range"))
	}
	if observation.TransactionIndex > math.MaxInt64 {
		return scan.DecodedTransaction{}, observationError(errors.New("transaction index exceeds persistence range"))
	}

	// The zero address is a legitimate sender: bor's state-sync transactions
	// deliver every PoS-bridge deposit from it.
	from, _, err := normalizeFixedHex("sender address", observation.From, 20)
	if err != nil {
		return scan.DecodedTransaction{}, observationError(err)
	}
	var to *string
	if observation.To != nil {
		canonicalTo, _, normalizeErr := normalizeFixedHex("recipient address", *observation.To, 20)
		if normalizeErr != nil {
			return scan.DecodedTransaction{}, observationError(normalizeErr)
		}
		to = &canonicalTo
	}
	if err := validateHexBytes("transaction input", observation.Input); err != nil {
		return scan.DecodedTransaction{}, observationError(err)
	}

	value, err := parseAtomic("transaction value", observation.ValueAtomic)
	if err != nil {
		return scan.DecodedTransaction{}, observationError(err)
	}
	fee, err := parseAtomic("transaction fee", observation.FeeAtomic)
	if err != nil {
		return scan.DecodedTransaction{}, observationError(err)
	}
	if observation.Succeeded && value.Sign() > 0 && to == nil {
		return scan.DecodedTransaction{}, observationError(errors.New("successful positive-value transaction has no effective recipient"))
	}

	logs, err := d.validateAndOrderLogs(observation.Logs)
	if err != nil {
		return scan.DecodedTransaction{}, err
	}
	if !observation.Succeeded && len(logs) != 0 {
		return scan.DecodedTransaction{}, observationError(errors.New("reverted transaction contains receipt logs"))
	}

	decoded := scan.DecodedTransaction{
		TxHash:           txHash,
		BlockHash:        blockHash,
		BlockNumber:      observation.BlockNumber,
		TransactionIndex: observation.TransactionIndex,
		SenderAddress:    from,
		RecipientAddress: to,
		Succeeded:        observation.Succeeded,
		Events:           make([]scan.Event, 0, len(logs)+2),
	}

	// A payment by hand keeps its nonce from a fill once a reorg took it (evm_payment_lost_at_nonce).
	if observation.Nonce != nil {
		decoded.Metadata = fmt.Appendf(nil, `{"nonce":%d}`, *observation.Nonce)
	}

	if observation.Succeeded && value.Sign() > 0 {
		effects, effectErr := transferEffects(d.native, from, *to, value)
		if effectErr != nil {
			return scan.DecodedTransaction{}, observationError(fmt.Errorf("native value: %w", effectErr))
		}
		decoded.Events = append(decoded.Events, scan.Event{
			EventKey:  "evm:" + txHash + ":native:root",
			TxID:      txHash,
			EventKind: EventKindNativeTransfer,
			Effects:   effects,
		})
	}

	internal, err := d.internalTransferEvents(txHash, observation)
	if err != nil {
		return scan.DecodedTransaction{}, err
	}
	decoded.Events = append(decoded.Events, internal...)

	if observation.Succeeded {
		for _, log := range logs {
			event, ok, decodeErr := d.decodeTransferLog(txHash, log)
			if decodeErr != nil {
				return scan.DecodedTransaction{}, decodeErr
			}
			if ok {
				decoded.Events = append(decoded.Events, event)
			}
		}
	}

	// A gasless transaction's fee is a known zero, not unknown; only a positive fee is an effect.
	feeAmount, amountErr := ledger.ExactAmountFromAtomic(fee, uint32(d.native.Decimals))
	if amountErr != nil {
		return scan.DecodedTransaction{}, observationError(fmt.Errorf("transaction fee: %w", amountErr))
	}
	rawFee := fee.String()
	decoded.Fee = &feeAmount
	decoded.RawFee = &rawFee
	if fee.Sign() > 0 {
		decoded.Events = append(decoded.Events, scan.Event{
			EventKey:  "evm:" + txHash + ":fee",
			TxID:      txHash,
			EventKind: EventKindTransactionFee,
			Effects: []scan.Effect{{
				EffectKey:    "payer:" + from,
				EffectIndex:  0,
				ChainAssetID: d.native.ChainAssetID,
				Address:      from,
				Amount:       feeAmount.Neg(),
				RawAmount:    "-" + rawFee,
				Kind:         models.ChainEffectKindFee,
			}},
		})
	}

	return decoded, nil
}

type validatedLog struct {
	contract string
	topics   []string
	data     string
	index    uint64
}

func (d *Decoder) validateAndOrderLogs(logs []LogObservation) ([]validatedLog, error) {
	validated := make([]validatedLog, 0, len(logs))
	indexes := make(map[uint64]struct{}, len(logs))
	for i, log := range logs {
		if log.Removed {
			return nil, observationError(fmt.Errorf("log %d is marked removed", i))
		}
		if log.LogIndex > math.MaxInt64 {
			return nil, observationError(fmt.Errorf("log %d index exceeds persistence range", i))
		}
		if _, duplicate := indexes[log.LogIndex]; duplicate {
			return nil, observationError(fmt.Errorf("duplicate log index %d", log.LogIndex))
		}
		indexes[log.LogIndex] = struct{}{}

		contract, _, err := normalizeFixedHex(fmt.Sprintf("log %d contract address", i), log.ContractAddress, 20)
		if err != nil {
			return nil, observationError(err)
		}
		topics := make([]string, len(log.Topics))
		for topicIndex, topic := range log.Topics {
			canonicalTopic, _, topicErr := normalizeFixedHex(fmt.Sprintf("log %d topic %d", i, topicIndex), topic, 32)
			if topicErr != nil {
				return nil, observationError(topicErr)
			}
			topics[topicIndex] = canonicalTopic
		}
		if err := validateHexBytes(fmt.Sprintf("log %d data", i), log.Data); err != nil {
			return nil, observationError(err)
		}

		validated = append(validated, validatedLog{
			contract: contract,
			topics:   topics,
			data:     strings.ToLower(log.Data),
			index:    log.LogIndex,
		})
	}
	sort.Slice(validated, func(i, j int) bool { return validated[i].index < validated[j].index })
	return validated, nil
}

// The one kind of log decodeTransferLog reads, so the source hands over no other.
func erc20Transfer(log *types.Log) bool {
	return len(log.Topics) == 3 && log.Topics[0] == erc20TransferTopic
}

func (d *Decoder) decodeTransferLog(txHash string, log validatedLog) (scan.Event, bool, error) {
	asset, allowlisted := d.tokens[log.contract]
	// ERC-721 shares this signature with tokenId as a fourth topic; ERC-20 has exactly three.
	if !allowlisted || len(log.topics) != 3 || log.topics[0] != ERC20TransferTopic {
		return scan.Event{}, false, nil
	}

	from, err := addressFromTopic(log.topics[1])
	if err != nil {
		return scan.Event{}, false, observationError(fmt.Errorf("ERC-20 Transfer log %d sender: %w", log.index, err))
	}
	to, err := addressFromTopic(log.topics[2])
	if err != nil {
		return scan.Event{}, false, observationError(fmt.Errorf("ERC-20 Transfer log %d recipient: %w", log.index, err))
	}
	data, err := decodeFixedHex(log.data, 32)
	if err != nil {
		return scan.Event{}, false, observationError(fmt.Errorf("ERC-20 Transfer log %d data: %w", log.index, err))
	}
	atomic := new(big.Int).SetBytes(data)
	effects := []scan.Effect{}
	if atomic.Sign() > 0 {
		effects, err = transferEffects(asset, from, to, atomic)
		if err != nil {
			return scan.Event{}, false, observationError(fmt.Errorf("ERC-20 Transfer log %d value: %w", log.index, err))
		}
	}

	contract := log.contract
	logIndex := log.index
	return scan.Event{
		EventKey:        "evm:" + txHash + ":erc20:" + contract + ":" + strconv.FormatUint(log.index, 10),
		TxID:            txHash,
		EventKind:       EventKindERC20Transfer,
		ContractAddress: &contract,
		LogIndex:        &logIndex,
		Effects:         effects,
	}, true, nil
}

func transferEffects(asset Asset, from, to string, unsignedAtomic *big.Int) ([]scan.Effect, error) {
	if unsignedAtomic == nil || unsignedAtomic.Sign() <= 0 {
		return nil, errors.New("transfer value must be positive")
	}
	amount, err := ledger.ExactAmountFromAtomic(unsignedAtomic, uint32(asset.Decimals))
	if err != nil {
		return nil, err
	}
	raw := unsignedAtomic.String()
	return []scan.Effect{
		{
			EffectKey:    "from:" + from,
			EffectIndex:  0,
			ChainAssetID: asset.ChainAssetID,
			Address:      from,
			Amount:       amount.Neg(),
			RawAmount:    "-" + raw,
			Kind:         models.ChainEffectKindBalanceDelta,
		},
		{
			EffectKey:    "to:" + to,
			EffectIndex:  1,
			ChainAssetID: asset.ChainAssetID,
			Address:      to,
			Amount:       amount,
			RawAmount:    raw,
			Kind:         models.ChainEffectKindBalanceDelta,
		},
	}, nil
}

func addressFromTopic(topic string) (string, error) {
	word, err := decodeFixedHex(topic, 32)
	if err != nil {
		return "", err
	}
	if !allZero(word[:12]) {
		return "", errors.New("indexed address is not canonically left-padded")
	}
	return "0x" + hex.EncodeToString(word[12:]), nil
}

func parseAtomic(field, value string) (*big.Int, error) {
	if value == "" {
		return nil, fmt.Errorf("%s is required", field)
	}
	if value == "0" {
		return new(big.Int), nil
	}
	if value[0] < '1' || value[0] > '9' {
		return nil, fmt.Errorf("%s must be a canonical unsigned decimal integer", field)
	}
	// A uint256 is at most 78 decimal digits; bound before SetString.
	if len(value) > 78 {
		return nil, fmt.Errorf("%s exceeds uint256", field)
	}
	for i := 1; i < len(value); i++ {
		if value[i] < '0' || value[i] > '9' {
			return nil, fmt.Errorf("%s must be a canonical unsigned decimal integer", field)
		}
	}
	parsed, ok := new(big.Int).SetString(value, 10)
	if !ok || parsed.BitLen() > 256 {
		return nil, fmt.Errorf("%s exceeds uint256", field)
	}
	return parsed, nil
}

func normalizeFixedHex(field, value string, byteLength int) (string, []byte, error) {
	decoded, err := decodeFixedHex(value, byteLength)
	if err != nil {
		return "", nil, fmt.Errorf("%s: %w", field, err)
	}
	return "0x" + hex.EncodeToString(decoded), decoded, nil
}

func decodeFixedHex(value string, byteLength int) ([]byte, error) {
	if len(value) != 2+byteLength*2 || !strings.HasPrefix(value, "0x") {
		return nil, fmt.Errorf("must be 0x-prefixed %d-byte hex", byteLength)
	}
	decoded, err := hex.DecodeString(value[2:])
	if err != nil {
		return nil, fmt.Errorf("must be 0x-prefixed %d-byte hex", byteLength)
	}
	return decoded, nil
}

func validateHexBytes(field, value string) error {
	if !strings.HasPrefix(value, "0x") || len(value)%2 != 0 {
		return fmt.Errorf("%s must be canonical even-length 0x-prefixed hex", field)
	}
	if _, err := hex.DecodeString(value[2:]); err != nil {
		return fmt.Errorf("%s must be canonical even-length 0x-prefixed hex", field)
	}
	return nil
}

func observationError(err error) error {
	return fmt.Errorf("%w: %v", ErrInvalidObservation, err)
}

func allZero(value []byte) bool {
	for _, b := range value {
		if b != 0 {
			return false
		}
	}
	return true
}
