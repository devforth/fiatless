// Package tron normalizes Tron transaction observations into source-independent
// canonical events and signed exact ledger effects. Like the EVM package it
// contains no RPC or persistence concerns: a node adapter and a historical
// adapter must produce the same observation and therefore converge on the same
// canonical keys.
package tron

import (
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"math/big"
	"sort"
	"strings"

	"fiatless/internal/chainsync/scan"
	"fiatless/internal/ledger"
	"fiatless/internal/models"
	tronaddress "fiatless/pkg/blockchains/tron/address"

	"github.com/google/uuid"
)

const (
	// TRC20TransferTopic is keccak256("Transfer(address,address,uint256)"). The
	// TVM is EVM-compatible, so the signature is identical to ERC-20's; only the
	// address encoding differs.
	TRC20TransferTopic = "0xddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef"

	EventKindNativeTransfer = "tron_native_transfer"
	EventKindTRC20Transfer  = "tron_trc20_transfer"
	EventKindTransactionFee = "tron_transaction_fee"

	// ContractTypeTransfer moves TRX itself. Every other contract type moves
	// value only through logs, if at all.
	ContractTypeTransfer      = "TransferContract"
	ContractTypeTriggerSmart  = "TriggerSmartContract"
	ContractTypeTransferAsset = "TransferAssetContract"

	// ZeroAddress is Tron's black-hole account, the base58check spelling of
	// 0x41 followed by twenty zero bytes. It is a real counterparty on chain:
	// TRX burns are transfers to it, and TRC-20 mints and burns log it as the
	// sender or recipient. It can never sign, so it is refused only as a
	// sender. The schema's burn exclusions name this exact spelling.
	ZeroAddress = "T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb"
)

var (
	ErrInvalidConfiguration = errors.New("invalid Tron decoder configuration")
	ErrInvalidObservation   = errors.New("invalid Tron observation")
)

// Asset identifies an allowlisted chain asset. Decimals is the display scale
// used to convert unsigned Tron atomic integers into ExactAmount values; TRX
// itself has 6.
type Asset struct {
	ChainAssetID uuid.UUID
	Decimals     uint8
}

// Observation is the source-neutral input for one included Tron transaction.
//
// Addresses may be supplied base58check ("T...") or hex; both are normalized to
// base58check, which is the form deposit wallets and operators use. ValueSun
// and FeeSun must be canonical unsigned base-10 integers. FeeSun is the total
// charged to the sender, covering both bandwidth and energy — the adapter is
// responsible for summing Tron's fee components before calling Decode.
type Observation struct {
	TxHash           string
	BlockHash        string
	BlockNumber      uint64
	TransactionIndex uint64
	ContractType     string
	From             string
	To               *string
	ValueSun         string
	FeeSun           string
	Succeeded        bool
	Logs             []LogObservation
}

// LogObservation carries the fields required to identify a TRC-20 Transfer.
// ContractAddress may be base58check or hex; topics and data are hex as the
// node reports them. LogIndex is the transaction-info-wide index.
type LogObservation struct {
	ContractAddress string
	Topics          []string
	Data            string
	LogIndex        uint64
}

// Decoder is immutable after construction and safe for concurrent use.
type Decoder struct {
	native Asset
	tokens map[string]Asset
}

// NewDecoder validates and snapshots the native asset and TRC-20 allowlist.
// Contract keys may be base58check or hex; they are stored base58check.
func NewDecoder(native Asset, tokenAllowlist map[string]Asset) (*Decoder, error) {
	if native.ChainAssetID == uuid.Nil {
		return nil, fmt.Errorf("%w: native chain asset ID is required", ErrInvalidConfiguration)
	}

	tokens := make(map[string]Asset, len(tokenAllowlist))
	assetContracts := map[uuid.UUID]string{native.ChainAssetID: "native"}
	for configuredContract, asset := range tokenAllowlist {
		contract, err := NormalizeAddress(configuredContract)
		if err != nil {
			return nil, fmt.Errorf("%w: token contract %q: %v",
				ErrInvalidConfiguration, configuredContract, err)
		}
		if asset.ChainAssetID == uuid.Nil {
			return nil, fmt.Errorf("%w: token %s chain asset ID is required",
				ErrInvalidConfiguration, contract)
		}
		if _, exists := tokens[contract]; exists {
			return nil, fmt.Errorf("%w: duplicate canonical token contract %s",
				ErrInvalidConfiguration, contract)
		}
		if other, exists := assetContracts[asset.ChainAssetID]; exists {
			return nil, fmt.Errorf("%w: chain asset %s is assigned to both %s and %s",
				ErrInvalidConfiguration, asset.ChainAssetID, other, contract)
		}
		tokens[contract] = asset
		assetContracts[asset.ChainAssetID] = contract
	}

	return &Decoder{native: native, tokens: tokens}, nil
}

// Decode validates an observation and emits deterministic events, ordered as
// native root transfer, TRC-20 transfers by log index, then fee. A failed
// transaction emits only its fee event: Tron charges for failed energy, and
// that charge is real money leaving the account.
func (d *Decoder) Decode(observation Observation) (scan.DecodedTransaction, error) {
	if d == nil || d.native.ChainAssetID == uuid.Nil {
		return scan.DecodedTransaction{}, fmt.Errorf(
			"%w: decoder is not initialized", ErrInvalidConfiguration)
	}

	txHash, err := normalizeHash("transaction hash", observation.TxHash)
	if err != nil {
		return scan.DecodedTransaction{}, observationError(err)
	}
	blockHash, err := normalizeHash("block hash", observation.BlockHash)
	if err != nil {
		return scan.DecodedTransaction{}, observationError(err)
	}
	if observation.BlockNumber > math.MaxInt64 {
		return scan.DecodedTransaction{}, observationError(
			errors.New("block number exceeds persistence range"))
	}
	if observation.TransactionIndex > math.MaxInt64 {
		return scan.DecodedTransaction{}, observationError(
			errors.New("transaction index exceeds persistence range"))
	}
	if strings.TrimSpace(observation.ContractType) == "" {
		return scan.DecodedTransaction{}, observationError(
			errors.New("contract type is required"))
	}

	from, err := NormalizeAddress(observation.From)
	if err != nil {
		return scan.DecodedTransaction{}, observationError(
			fmt.Errorf("sender address: %w", err))
	}
	if from == ZeroAddress {
		return scan.DecodedTransaction{}, observationError(
			errors.New("sender address cannot be zero"))
	}
	var to *string
	if observation.To != nil {
		normalized, normalizeErr := NormalizeAddress(*observation.To)
		if normalizeErr != nil {
			return scan.DecodedTransaction{}, observationError(
				fmt.Errorf("recipient address: %w", normalizeErr))
		}
		to = &normalized
	}

	value, err := parseAtomic("transaction value", observation.ValueSun)
	if err != nil {
		return scan.DecodedTransaction{}, observationError(err)
	}
	fee, err := parseAtomic("transaction fee", observation.FeeSun)
	if err != nil {
		return scan.DecodedTransaction{}, observationError(err)
	}
	// Only TransferContract moves TRX directly. A positive value on any other
	// contract type would mean the adapter mapped something it should not have.
	if value.Sign() > 0 && observation.ContractType != ContractTypeTransfer {
		return scan.DecodedTransaction{}, observationError(fmt.Errorf(
			"contract type %s cannot carry a native TRX value", observation.ContractType))
	}
	if observation.Succeeded && value.Sign() > 0 && to == nil {
		return scan.DecodedTransaction{}, observationError(
			errors.New("successful positive-value transaction has no recipient"))
	}

	logs, err := d.validateAndOrderLogs(observation.Logs)
	if err != nil {
		return scan.DecodedTransaction{}, err
	}
	if !observation.Succeeded && len(logs) != 0 {
		return scan.DecodedTransaction{}, observationError(
			errors.New("failed transaction contains event logs"))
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

	if observation.Succeeded && value.Sign() > 0 {
		effects, effectErr := transferEffects(d.native, from, *to, value)
		if effectErr != nil {
			return scan.DecodedTransaction{}, observationError(
				fmt.Errorf("native value: %w", effectErr))
		}
		decoded.Events = append(decoded.Events, scan.Event{
			EventKey:  "tron:" + txHash + ":native:root",
			TxID:      txHash,
			EventKind: EventKindNativeTransfer,
			Effects:   effects,
		})
	}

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

	if fee.Sign() > 0 {
		feeAmount, amountErr := ledger.ExactAmountFromAtomic(fee, uint32(d.native.Decimals))
		if amountErr != nil {
			return scan.DecodedTransaction{}, observationError(
				fmt.Errorf("transaction fee: %w", amountErr))
		}
		rawFee := fee.String()
		decoded.Fee = &feeAmount
		decoded.RawFee = &rawFee
		decoded.Events = append(decoded.Events, scan.Event{
			EventKey:  "tron:" + txHash + ":fee",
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
	logIndex uint64
}

func (d *Decoder) validateAndOrderLogs(logs []LogObservation) ([]validatedLog, error) {
	ordered := make([]validatedLog, 0, len(logs))
	seen := make(map[uint64]struct{}, len(logs))
	for _, log := range logs {
		contract, err := NormalizeAddress(log.ContractAddress)
		if err != nil {
			return nil, observationError(fmt.Errorf("log contract address: %w", err))
		}
		if _, duplicate := seen[log.LogIndex]; duplicate {
			return nil, observationError(fmt.Errorf("duplicate log index %d", log.LogIndex))
		}
		seen[log.LogIndex] = struct{}{}
		topics := make([]string, 0, len(log.Topics))
		for index, topic := range log.Topics {
			normalized, _, topicErr := normalizeFixedHex(
				fmt.Sprintf("log topic %d", index), topic, 32)
			if topicErr != nil {
				return nil, observationError(topicErr)
			}
			topics = append(topics, normalized)
		}
		if err := validateHexBytes("log data", log.Data); err != nil {
			return nil, observationError(err)
		}
		ordered = append(ordered, validatedLog{
			contract: contract, topics: topics,
			data: strings.ToLower(strings.TrimSpace(log.Data)), logIndex: log.LogIndex,
		})
	}
	sort.Slice(ordered, func(i, j int) bool {
		return ordered[i].logIndex < ordered[j].logIndex
	})
	return ordered, nil
}

// decodeTransferLog reports (event, true, nil) for an allowlisted TRC-20
// Transfer and (_, false, nil) for anything else. An unallowlisted contract is
// silently ignored: the allowlist is what makes an asset canonical.
func (d *Decoder) decodeTransferLog(txHash string, log validatedLog) (scan.Event, bool, error) {
	asset, allowlisted := d.tokens[log.contract]
	if !allowlisted {
		return scan.Event{}, false, nil
	}
	if len(log.topics) != 3 || log.topics[0] != TRC20TransferTopic {
		return scan.Event{}, false, nil
	}
	from, err := AddressFromTopic(log.topics[1])
	if err != nil {
		return scan.Event{}, false, observationError(fmt.Errorf("log sender: %w", err))
	}
	to, err := AddressFromTopic(log.topics[2])
	if err != nil {
		return scan.Event{}, false, observationError(fmt.Errorf("log recipient: %w", err))
	}
	value, err := parseHexAtomic("log value", log.data)
	if err != nil {
		return scan.Event{}, false, observationError(err)
	}
	if value.Sign() == 0 || from == to {
		// A self-transfer moves nothing, and TRC-20 contracts log it all the
		// same (Nile block 70617189). No balance event; the fee is separate.
		return scan.Event{}, false, nil
	}
	effects, err := transferEffects(asset, from, to, value)
	if err != nil {
		return scan.Event{}, false, observationError(fmt.Errorf("token value: %w", err))
	}
	contract := log.contract
	logIndex := log.logIndex
	return scan.Event{
		EventKey:        fmt.Sprintf("tron:%s:log:%d", txHash, log.logIndex),
		TxID:            txHash,
		EventKind:       EventKindTRC20Transfer,
		ContractAddress: &contract,
		LogIndex:        &logIndex,
		Effects:         effects,
	}, true, nil
}

func transferEffects(asset Asset, from, to string, unsignedAtomic *big.Int) ([]scan.Effect, error) {
	if unsignedAtomic == nil || unsignedAtomic.Sign() <= 0 {
		return nil, errors.New("transfer value must be positive")
	}
	if from == to {
		return nil, errors.New("transfer sender and recipient must differ")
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

// NormalizeAddress converts any accepted Tron address encoding to base58check.
// Deposit wallets, operator configuration and the public API all use that form,
// so admitting hex here and normalizing once keeps a single canonical spelling
// in the ledger.
//
// The returned string comes from TronAddress.String(), which appends the
// base58check checksum. TronAddress.Base58() looks like the obvious choice and
// is not: it encodes the raw bytes with no checksum, producing a string that
// cannot be parsed back. Deposit wallets are stored with String(), so emitting
// anything else here would make every Tron deposit fail to match its wallet.
//
// The all-zero account normalizes like any other, to ZeroAddress. Whether a
// zero address is acceptable is the caller's question: a burn observed on
// chain must be read, a withdrawal to it must be refused. Refusing it here
// once froze a whole chain on one stranger's burn (Nile block 70199763).
func NormalizeAddress(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", errors.New("address is required")
	}
	if !strings.HasPrefix(value, "0x") && !isHexString(value) {
		parsed, err := tronaddress.NewTronAddressFromBase58(value)
		if err != nil {
			return "", fmt.Errorf("invalid base58check address: %w", err)
		}
		return parsed.String(), nil
	}

	trimmed := strings.TrimPrefix(strings.ToLower(value), "0x")
	raw, err := hex.DecodeString(trimmed)
	if err != nil {
		return "", fmt.Errorf("invalid hex address: %w", err)
	}
	switch len(raw) {
	case 21:
		if raw[0] != 0x41 {
			return "", errors.New("21-byte address must start with the 0x41 mainnet prefix")
		}
	case 20:
		// TVM log topics carry bare 20-byte addresses; Tron's canonical form
		// prepends the network prefix.
		raw = append([]byte{0x41}, raw...)
	default:
		return "", fmt.Errorf("hex address must be 20 or 21 bytes, got %d", len(raw))
	}
	parsed, err := tronaddress.NewTronAddressFromBytes(raw)
	if err != nil {
		return "", err
	}
	return parsed.String(), nil
}

// AddressFromTopic reads the low 20 bytes of a 32-byte topic word.
func AddressFromTopic(topic string) (string, error) {
	raw, err := hex.DecodeString(strings.TrimPrefix(topic, "0x"))
	if err != nil || len(raw) != 32 {
		return "", errors.New("topic is not a 32-byte word")
	}
	if !allZero(raw[:12]) {
		return "", errors.New("topic is not a left-padded address")
	}
	return NormalizeAddress(hex.EncodeToString(raw[12:]))
}

func parseAtomic(field, value string) (*big.Int, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		value = "0"
	}
	if strings.HasPrefix(value, "+") || strings.HasPrefix(value, "-") {
		return nil, fmt.Errorf("%s must be an unsigned integer", field)
	}
	if len(value) > 1 && strings.HasPrefix(value, "0") {
		return nil, fmt.Errorf("%s must not have leading zeros", field)
	}
	parsed, ok := new(big.Int).SetString(value, 10)
	if !ok {
		return nil, fmt.Errorf("%s is not a base-10 integer", field)
	}
	return parsed, nil
}

func parseHexAtomic(field, value string) (*big.Int, error) {
	trimmed := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(value)), "0x")
	if trimmed == "" {
		return big.NewInt(0), nil
	}
	if len(trimmed)%2 != 0 {
		return nil, fmt.Errorf("%s must contain whole bytes", field)
	}
	raw, err := hex.DecodeString(trimmed)
	if err != nil {
		return nil, fmt.Errorf("%s is not hexadecimal", field)
	}
	if len(raw) > 32 {
		return nil, fmt.Errorf("%s exceeds one 32-byte word", field)
	}
	return new(big.Int).SetBytes(raw), nil
}

func normalizeHash(field, value string) (string, error) {
	normalized, raw, err := normalizeFixedHex(field, value, 32)
	if err != nil {
		return "", err
	}
	if allZero(raw) {
		return "", fmt.Errorf("%s cannot be zero", field)
	}
	return normalized, nil
}

func normalizeFixedHex(field, value string, byteLength int) (string, []byte, error) {
	trimmed := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(value)), "0x")
	raw, err := hex.DecodeString(trimmed)
	if err != nil || len(raw) != byteLength {
		return "", nil, fmt.Errorf("%s must be %d hexadecimal bytes", field, byteLength)
	}
	return "0x" + trimmed, raw, nil
}

func validateHexBytes(field, value string) error {
	trimmed := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(value)), "0x")
	if trimmed == "" {
		return nil
	}
	if _, err := hex.DecodeString(trimmed); err != nil {
		return fmt.Errorf("%s is not hexadecimal", field)
	}
	return nil
}

func isHexString(value string) bool {
	trimmed := strings.TrimPrefix(strings.ToLower(value), "0x")
	if trimmed == "" || len(trimmed)%2 != 0 {
		return false
	}
	_, err := hex.DecodeString(trimmed)
	return err == nil
}

func observationError(err error) error {
	return fmt.Errorf("%w: %v", ErrInvalidObservation, err)
}

func allZero(value []byte) bool {
	for _, singleByte := range value {
		if singleByte != 0 {
			return false
		}
	}
	return true
}
