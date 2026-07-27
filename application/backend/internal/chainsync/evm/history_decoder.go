package evm

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"fiatless/internal/ledger"
)

// ParentTransaction is canonical metadata for the EVM transaction containing
// an internal trace or token log. Historical account endpoints omit some of
// these fields, so adapters must enrich and prove them before decoding.
type ParentTransaction struct {
	TxHash           string
	BlockHash        string
	BlockNumber      uint64
	TransactionIndex uint64
	From             string
	To               *string
	Input            string
	// FeeAtomic is the complete receipt-proven native fee, including any
	// blob/L1 component exposed by the network. Carrying it on every history
	// stream makes token/internal observations converge with normal history and
	// the node scanner regardless of delivery order.
	FeeAtomic string
	Succeeded bool
}

// TraceObservation is one non-root native value transfer. TracePath is the
// Etherscan/Parity path rendered as canonical underscore-separated unsigned
// decimal indexes (for example "0_1").
type TraceObservation struct {
	Parent      ParentTransaction
	TracePath   string
	From        string
	To          string
	ValueAtomic string
	Succeeded   bool
}

// ERC20TransferObservation is one already-proven Transfer log. From and To
// are decoded indexed addresses; LogIndex is the receipt's block-wide index.
type ERC20TransferObservation struct {
	Parent          ParentTransaction
	ContractAddress string
	LogIndex        uint64
	From            string
	To              string
	ValueAtomic     string
}

// DecodeTraceTransfer creates the same stable native-trace event that a node
// trace scanner emits. Failed and zero-value traces are valid observations but
// have no balance event.
func DecodeTraceTransfer(asset Asset, observation TraceObservation) (DecodedTransaction, error) {
	parent, err := decodeParent(observation.Parent, asset)
	if err != nil {
		return DecodedTransaction{}, err
	}
	path, err := canonicalTracePath(observation.TracePath)
	if err != nil {
		return DecodedTransaction{}, observationError(err)
	}
	from, fromBytes, err := normalizeFixedHex("trace sender address", observation.From, 20)
	if err != nil || allZero(fromBytes) {
		if err == nil {
			err = errors.New("trace sender address cannot be zero")
		}
		return DecodedTransaction{}, observationError(err)
	}
	to, _, err := normalizeFixedHex("trace recipient address", observation.To, 20)
	if err != nil {
		return DecodedTransaction{}, observationError(err)
	}
	value, err := parseAtomic("trace value", observation.ValueAtomic)
	if err != nil {
		return DecodedTransaction{}, observationError(err)
	}
	if asset.ChainAssetID == [16]byte{} {
		return DecodedTransaction{}, fmt.Errorf("%w: native chain asset ID is required", ErrInvalidConfiguration)
	}
	if !observation.Succeeded || value.Sign() == 0 {
		return parent, nil
	}
	effects, err := transferEffects(asset, from, to, value)
	if err != nil {
		return DecodedTransaction{}, observationError(fmt.Errorf("trace value: %w", err))
	}
	parent.Events = []Event{{
		EventKey:  "evm:" + parent.TxHash + ":native:trace:" + path,
		TxID:      parent.TxHash,
		EventKind: EventKindNativeTransfer,
		Effects:   effects,
	}}
	return parent, nil
}

// DecodeERC20Transfer creates a single canonical ERC-20 log event. The native
// asset is used only to represent the receipt-proven parent fee exactly; this
// function does not invent or emit a fee event for a token-only stream.
func DecodeERC20Transfer(asset, native Asset, observation ERC20TransferObservation) (DecodedTransaction, error) {
	parent, err := decodeParent(observation.Parent, native)
	if err != nil {
		return DecodedTransaction{}, err
	}
	if !parent.Succeeded {
		return DecodedTransaction{}, observationError(errors.New("successful Transfer log belongs to a reverted parent transaction"))
	}
	contract, contractBytes, err := normalizeFixedHex("token contract", observation.ContractAddress, 20)
	if err != nil || allZero(contractBytes) {
		if err == nil {
			err = errors.New("token contract cannot be zero")
		}
		return DecodedTransaction{}, observationError(err)
	}
	if observation.LogIndex > math.MaxInt64 {
		return DecodedTransaction{}, observationError(errors.New("log index exceeds persistence range"))
	}
	from, err := normalizeHistoryAddress("token sender address", observation.From)
	if err != nil {
		return DecodedTransaction{}, observationError(err)
	}
	to, err := normalizeHistoryAddress("token recipient address", observation.To)
	if err != nil {
		return DecodedTransaction{}, observationError(err)
	}
	value, err := parseAtomic("token value", observation.ValueAtomic)
	if err != nil {
		return DecodedTransaction{}, observationError(err)
	}
	if asset.ChainAssetID == [16]byte{} {
		return DecodedTransaction{}, fmt.Errorf("%w: token chain asset ID is required", ErrInvalidConfiguration)
	}
	effects := []Effect{}
	if value.Sign() > 0 {
		effects, err = transferEffects(asset, from, to, value)
		if err != nil {
			return DecodedTransaction{}, observationError(fmt.Errorf("token value: %w", err))
		}
	}
	logIndex := observation.LogIndex
	parent.Events = []Event{{
		EventKey:        "evm:" + parent.TxHash + ":erc20:" + contract + ":" + strconv.FormatUint(logIndex, 10),
		TxID:            parent.TxHash,
		EventKind:       EventKindERC20Transfer,
		ContractAddress: &contract,
		LogIndex:        &logIndex,
		Effects:         effects,
	}}
	return parent, nil
}

func decodeParent(parent ParentTransaction, native Asset) (DecodedTransaction, error) {
	if native.ChainAssetID == [16]byte{} {
		return DecodedTransaction{}, fmt.Errorf("%w: native chain asset ID is required", ErrInvalidConfiguration)
	}
	txHash, txHashBytes, err := normalizeFixedHex("transaction hash", parent.TxHash, 32)
	if err != nil || allZero(txHashBytes) {
		if err == nil {
			err = errors.New("transaction hash cannot be zero")
		}
		return DecodedTransaction{}, observationError(err)
	}
	blockHash, blockHashBytes, err := normalizeFixedHex("block hash", parent.BlockHash, 32)
	if err != nil || allZero(blockHashBytes) {
		if err == nil {
			err = errors.New("block hash cannot be zero")
		}
		return DecodedTransaction{}, observationError(err)
	}
	if parent.BlockNumber > math.MaxInt64 || parent.TransactionIndex > math.MaxInt64 {
		return DecodedTransaction{}, observationError(errors.New("parent transaction position exceeds persistence range"))
	}
	from, fromBytes, err := normalizeFixedHex("sender address", parent.From, 20)
	if err != nil || allZero(fromBytes) {
		if err == nil {
			err = errors.New("sender address cannot be zero")
		}
		return DecodedTransaction{}, observationError(err)
	}
	var to *string
	if parent.To != nil {
		canonicalTo, _, normalizeErr := normalizeFixedHex("recipient address", *parent.To, 20)
		if normalizeErr != nil {
			return DecodedTransaction{}, observationError(normalizeErr)
		}
		to = &canonicalTo
	}
	if err := validateHexBytes("transaction input", parent.Input); err != nil {
		return DecodedTransaction{}, observationError(err)
	}
	fee, err := parseAtomic("transaction fee", parent.FeeAtomic)
	if err != nil {
		return DecodedTransaction{}, observationError(err)
	}
	decoded := DecodedTransaction{
		TxHash: txHash, BlockHash: blockHash, BlockNumber: parent.BlockNumber,
		TransactionIndex: parent.TransactionIndex, SenderAddress: from,
		RecipientAddress: to, Succeeded: parent.Succeeded,
	}
	if fee.Sign() > 0 {
		amount, amountErr := ledger.ExactAmountFromAtomic(fee, uint32(native.Decimals))
		if amountErr != nil {
			return DecodedTransaction{}, observationError(fmt.Errorf("transaction fee: %w", amountErr))
		}
		rawFee := fee.String()
		decoded.Fee = &amount
		decoded.RawFee = &rawFee
	}
	return decoded, nil
}

func normalizeHistoryAddress(field, address string) (string, error) {
	canonical, _, err := normalizeFixedHex(field, address, 20)
	return canonical, err
}

func canonicalTracePath(path string) (string, error) {
	if path == "" || path != strings.TrimSpace(path) {
		return "", errors.New("trace path is required")
	}
	parts := strings.Split(path, "_")
	for _, part := range parts {
		if part == "" || (len(part) > 1 && part[0] == '0') {
			return "", errors.New("trace path must contain canonical unsigned decimal indexes")
		}
		for _, character := range part {
			if character < '0' || character > '9' {
				return "", errors.New("trace path must contain canonical unsigned decimal indexes")
			}
		}
		if _, err := strconv.ParseUint(part, 10, 63); err != nil {
			return "", errors.New("trace path index exceeds persistence range")
		}
	}
	return path, nil
}
