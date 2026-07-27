package evm

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	"fiatless/internal/chainsync/canonical"
	chainevm "fiatless/internal/chainsync/evm"
	"fiatless/internal/historybackfill"
	"fiatless/pkg/services/etherscan"
)

func (a *Adapter) fetchNormal(
	ctx context.Context,
	job historybackfill.Job,
	boundary frozenBoundary,
	state cursor,
	snapshot AssetSnapshot,
) ([]canonical.Transaction, int, error) {
	rows, err := a.client.ListNormalTransactions(
		ctx, a.chainID, job.Address, a.config.StartBlock, boundary.Position, state.Page, a.config.PageSize,
	)
	if err != nil {
		return nil, 0, providerCall(err)
	}
	if len(rows) > a.config.PageSize {
		return nil, 0, errors.New("provider returned more normal transactions than requested")
	}
	transactions := make([]canonical.Transaction, 0, len(rows))
	for _, row := range rows {
		transaction, include, err := a.decodeNormal(ctx, row, boundary, *snapshot.Native)
		if err != nil {
			return nil, 0, err
		}
		if include {
			transactions = append(transactions, transaction)
		}
	}
	return transactions, len(rows), nil
}

func (a *Adapter) decodeNormal(
	ctx context.Context,
	row etherscan.Transaction,
	boundary frozenBoundary,
	asset chainevm.Asset,
) (canonical.Transaction, bool, error) {
	block, err := parseDecimalPosition("normal transaction block number", row.BlockNumber)
	if err != nil {
		return canonical.Transaction{}, false, err
	}
	if err := withinBoundary(block, "", boundary); err != nil {
		return canonical.Transaction{}, false, err
	}
	txHash, err := fixedHex("normal transaction hash", row.Hash, 32)
	if err != nil {
		return canonical.Transaction{}, false, err
	}
	receipt, err := a.client.GetTransactionReceipt(ctx, a.chainID, txHash)
	if err != nil {
		return canonical.Transaction{}, false, providerCall(err)
	}
	proved, err := proveReceipt(receipt, txHash, block, boundary)
	if err != nil {
		return canonical.Transaction{}, false, err
	}
	succeeded, err := reconcileSuccess(row.IsError, row.TxReceiptStatus, proved.Succeeded)
	if err != nil {
		return canonical.Transaction{}, false, err
	}
	from, err := fixedHex("normal transaction sender", row.From, 20)
	if err != nil || isZeroHex(from) {
		return canonical.Transaction{}, false, errors.New("normal transaction sender is invalid")
	}
	to, err := optionalAddress(row.To)
	if err != nil {
		return canonical.Transaction{}, false, err
	}
	if err := compareReceiptParties(receipt, from, to); err != nil {
		return canonical.Transaction{}, false, err
	}
	fee, err := receiptFee(receipt, row.GasPrice)
	if err != nil {
		return canonical.Transaction{}, false, err
	}
	input := row.Input
	if input == "" {
		input = "0x"
	}
	decoder, err := chainevm.NewDecoder(asset, nil)
	if err != nil {
		return canonical.Transaction{}, false, err
	}
	decoded, err := decoder.Decode(chainevm.Observation{
		TxHash: txHash, BlockHash: proved.BlockHash, BlockNumber: uint64(block),
		TransactionIndex: uint64(proved.TransactionIndex), From: from, To: to,
		ValueAtomic: row.Value, FeeAtomic: fee, Input: input, Succeeded: succeeded,
	})
	if err != nil {
		return canonical.Transaction{}, false, err
	}
	if len(decoded.Events) == 0 {
		return canonical.Transaction{}, false, nil
	}
	eventTime, err := parseDecimalTimestamp(row.TimeStamp)
	if err != nil {
		return canonical.Transaction{}, false, err
	}
	transaction, err := chainevm.CanonicalTransaction(decoded, nil, &eventTime, StreamTxList)
	return transaction, err == nil, err
}

func (a *Adapter) fetchInternal(
	ctx context.Context,
	job historybackfill.Job,
	boundary frozenBoundary,
	state cursor,
	snapshot AssetSnapshot,
) ([]canonical.Transaction, int, error) {
	rows, err := a.client.ListInternalTransactions(
		ctx, a.chainID, job.Address, a.config.StartBlock, boundary.Position, state.Page, a.config.PageSize,
	)
	if err != nil {
		return nil, 0, providerCall(err)
	}
	if len(rows) > a.config.PageSize {
		return nil, 0, errors.New("provider returned more internal transactions than requested")
	}
	transactions := make([]canonical.Transaction, 0, len(rows))
	for _, row := range rows {
		transaction, include, err := a.decodeInternal(ctx, row, boundary, *snapshot.Native)
		if err != nil {
			return nil, 0, err
		}
		if include {
			transactions = append(transactions, transaction)
		}
	}
	return transactions, len(rows), nil
}

func (a *Adapter) decodeInternal(
	ctx context.Context,
	row etherscan.Transaction,
	boundary frozenBoundary,
	asset chainevm.Asset,
) (canonical.Transaction, bool, error) {
	block, err := parseDecimalPosition("internal transaction block number", row.BlockNumber)
	if err != nil {
		return canonical.Transaction{}, false, err
	}
	if err := withinBoundary(block, "", boundary); err != nil {
		return canonical.Transaction{}, false, err
	}
	txHash, err := fixedHex("internal transaction hash", row.Hash, 32)
	if err != nil {
		return canonical.Transaction{}, false, err
	}
	value, err := canonicalDecimalInteger("internal transaction value", row.Value, 256)
	if err != nil {
		return canonical.Transaction{}, false, err
	}
	traceSucceeded, err := parseInternalSuccess(row.IsError)
	if err != nil {
		return canonical.Transaction{}, false, err
	}
	parentRow, err := a.client.GetTransactionByHash(ctx, a.chainID, txHash)
	if err != nil {
		return canonical.Transaction{}, false, providerCall(err)
	}
	receipt, err := a.client.GetTransactionReceipt(ctx, a.chainID, txHash)
	if err != nil {
		return canonical.Transaction{}, false, providerCall(err)
	}
	parent, err := proveParent(parentRow, receipt, txHash, block, boundary)
	if err != nil {
		return canonical.Transaction{}, false, err
	}
	if traceSucceeded && !parent.Succeeded {
		return canonical.Transaction{}, false, errors.New("successful internal trace belongs to a reverted parent")
	}
	traceFrom, err := fixedHex("internal transaction sender", row.From, 20)
	if err != nil || isZeroHex(traceFrom) {
		return canonical.Transaction{}, false, errors.New("internal transaction sender is invalid")
	}
	traceToValue := row.To
	if traceToValue == "" && strings.EqualFold(row.Type, "create") {
		traceToValue = row.ContractAddress
	}
	traceTo, err := fixedHex("internal transaction recipient", traceToValue, 20)
	if err != nil {
		return canonical.Transaction{}, false, err
	}
	decoded, err := chainevm.DecodeTraceTransfer(asset, chainevm.TraceObservation{
		Parent: parent, TracePath: row.TraceID, From: traceFrom, To: traceTo,
		ValueAtomic: value, Succeeded: traceSucceeded && parent.Succeeded,
	})
	if err != nil {
		return canonical.Transaction{}, false, err
	}
	if len(decoded.Events) == 0 {
		return canonical.Transaction{}, false, nil
	}
	eventTime, err := parseDecimalTimestamp(row.TimeStamp)
	if err != nil {
		return canonical.Transaction{}, false, err
	}
	transaction, err := chainevm.CanonicalTransaction(decoded, nil, &eventTime, StreamTxListInternal)
	return transaction, err == nil, err
}

func (a *Adapter) fetchTokenLogs(
	ctx context.Context,
	job historybackfill.Job,
	boundary frozenBoundary,
	state cursor,
	snapshot AssetSnapshot,
) ([]canonical.Transaction, int, error) {
	contracts := sortedContracts(snapshot.Tokens)
	if state.AssetIndex >= len(contracts) {
		return nil, 0, errors.New("token cursor asset index exceeds immutable snapshot")
	}
	contract := contracts[state.AssetIndex]
	outgoing := state.Direction == "outgoing"
	logs, err := a.client.ListERC20TransferLogs(
		ctx, a.chainID, contract, job.Address, outgoing,
		a.config.StartBlock, boundary.Position, state.Page, a.config.PageSize,
	)
	if err != nil {
		return nil, 0, providerCall(err)
	}
	if len(logs) > a.config.PageSize {
		return nil, 0, errors.New("provider returned more token logs than requested")
	}
	transactions := make([]canonical.Transaction, 0, len(logs))
	for _, log := range logs {
		transaction, err := a.decodeTokenLog(
			ctx, log, job.Address, outgoing, boundary, contract,
			snapshot.Tokens[contract], *snapshot.Native,
		)
		if err != nil {
			return nil, 0, err
		}
		transactions = append(transactions, transaction)
	}
	return transactions, len(logs), nil
}

func (a *Adapter) decodeTokenLog(
	ctx context.Context,
	log etherscan.TransferLog,
	wallet string,
	outgoing bool,
	boundary frozenBoundary,
	contract string,
	asset chainevm.Asset,
	native chainevm.Asset,
) (canonical.Transaction, error) {
	logContract, err := fixedHex("token log contract", log.Address, 20)
	if err != nil || logContract != contract {
		return canonical.Transaction{}, errors.New("token log contract does not match immutable asset")
	}
	block, err := parseHexPosition("token log block number", log.BlockNumber)
	if err != nil {
		return canonical.Transaction{}, err
	}
	blockHash, err := fixedHex("token log block hash", log.BlockHash, 32)
	if err != nil {
		return canonical.Transaction{}, err
	}
	if err := withinBoundary(block, blockHash, boundary); err != nil {
		return canonical.Transaction{}, err
	}
	txHash, err := fixedHex("token log transaction hash", log.TransactionHash, 32)
	if err != nil {
		return canonical.Transaction{}, err
	}
	txIndex, err := parseHexPosition("token log transaction index", log.TransactionIndex)
	if err != nil {
		return canonical.Transaction{}, err
	}
	logIndex, err := parseHexPosition("token log index", log.LogIndex)
	if err != nil {
		return canonical.Transaction{}, err
	}
	from, to, value, err := decodeTransferLog(log.Topics, log.Data)
	if err != nil {
		return canonical.Transaction{}, err
	}
	canonicalWallet, err := fixedHex("history wallet", wallet, 20)
	if err != nil {
		return canonical.Transaction{}, err
	}
	if outgoing && from != canonicalWallet {
		return canonical.Transaction{}, errors.New("outgoing token log does not debit history wallet")
	}
	if !outgoing && to != canonicalWallet {
		return canonical.Transaction{}, errors.New("incoming token log does not credit history wallet")
	}

	parentRow, err := a.client.GetTransactionByHash(ctx, a.chainID, txHash)
	if err != nil {
		return canonical.Transaction{}, providerCall(err)
	}
	receipt, err := a.client.GetTransactionReceipt(ctx, a.chainID, txHash)
	if err != nil {
		return canonical.Transaction{}, providerCall(err)
	}
	parent, err := proveParent(parentRow, receipt, txHash, block, boundary)
	if err != nil {
		return canonical.Transaction{}, err
	}
	if parent.TransactionIndex != uint64(txIndex) || parent.BlockHash != blockHash {
		return canonical.Transaction{}, errors.New("token log position does not match parent transaction")
	}
	if err := proveReceiptLog(receipt.Logs, logContract, txHash, blockHash, txIndex, logIndex, log.Topics, log.Data); err != nil {
		return canonical.Transaction{}, err
	}
	decoded, err := chainevm.DecodeERC20Transfer(asset, native, chainevm.ERC20TransferObservation{
		Parent: parent, ContractAddress: contract, LogIndex: uint64(logIndex),
		From: from, To: to, ValueAtomic: value,
	})
	if err != nil {
		return canonical.Transaction{}, err
	}
	eventTime, err := parseHexTimestamp(log.TimeStamp)
	if err != nil {
		return canonical.Transaction{}, err
	}
	return chainevm.CanonicalTransaction(decoded, nil, &eventTime, StreamTokenTx)
}

func normalizeTransactions(input []canonical.Transaction) ([]canonical.Transaction, error) {
	byHash := make(map[string]canonical.Transaction, len(input))
	for _, transaction := range input {
		incumbent, exists := byHash[transaction.TxHash]
		if !exists {
			var err error
			transaction.Events, err = normalizeEvents(transaction.Events)
			if err != nil {
				return nil, err
			}
			byHash[transaction.TxHash] = transaction
			continue
		}
		left, right := incumbent, transaction
		left.Events, right.Events = nil, nil
		if !reflect.DeepEqual(left, right) {
			return nil, fmt.Errorf("transaction %s has conflicting parent metadata", transaction.TxHash)
		}
		merged, err := normalizeEvents(append(incumbent.Events, transaction.Events...))
		if err != nil {
			return nil, err
		}
		incumbent.Events = merged
		byHash[transaction.TxHash] = incumbent
	}
	result := make([]canonical.Transaction, 0, len(byHash))
	for _, transaction := range byHash {
		result = append(result, transaction)
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].Block.Position != result[j].Block.Position {
			return result[i].Block.Position < result[j].Block.Position
		}
		if result[i].TransactionIndex != result[j].TransactionIndex {
			return result[i].TransactionIndex < result[j].TransactionIndex
		}
		return result[i].TxHash < result[j].TxHash
	})
	return result, nil
}

func normalizeEvents(events []canonical.Event) ([]canonical.Event, error) {
	byKey := make(map[string]canonical.Event, len(events))
	for _, event := range events {
		if incumbent, exists := byKey[event.EventKey]; exists {
			if !reflect.DeepEqual(incumbent, event) {
				return nil, fmt.Errorf("event %s has conflicting duplicate observations", event.EventKey)
			}
			continue
		}
		byKey[event.EventKey] = event
	}
	result := make([]canonical.Event, 0, len(byKey))
	for _, event := range byKey {
		result = append(result, event)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].EventKey < result[j].EventKey })
	return result, nil
}

func proveReceipt(
	receipt etherscan.TransactionReceipt,
	txHash string,
	block int64,
	boundary frozenBoundary,
) (provedReceipt, error) {
	receiptHash, err := fixedHex("receipt transaction hash", receipt.TransactionHash, 32)
	if err != nil || receiptHash != txHash {
		return provedReceipt{}, errors.New("receipt transaction hash does not match observation")
	}
	receiptBlock, err := parseHexPosition("receipt block number", receipt.BlockNumber)
	if err != nil || receiptBlock != block {
		return provedReceipt{}, errors.New("receipt block number does not match observation")
	}
	blockHash, err := fixedHex("receipt block hash", receipt.BlockHash, 32)
	if err != nil {
		return provedReceipt{}, err
	}
	if err := withinBoundary(receiptBlock, blockHash, boundary); err != nil {
		return provedReceipt{}, err
	}
	transactionIndex, err := parseHexPosition("receipt transaction index", receipt.TransactionIndex)
	if err != nil {
		return provedReceipt{}, err
	}
	succeeded, err := parseReceiptSuccess(receipt.Status)
	if err != nil {
		return provedReceipt{}, err
	}
	return provedReceipt{BlockHash: blockHash, TransactionIndex: transactionIndex, Succeeded: succeeded}, nil
}

type provedReceipt struct {
	BlockHash        string
	TransactionIndex int64
	Succeeded        bool
}

func proveParent(
	transaction etherscan.ProxyTransaction,
	receipt etherscan.TransactionReceipt,
	txHash string,
	block int64,
	boundary frozenBoundary,
) (chainevm.ParentTransaction, error) {
	proved, err := proveReceipt(receipt, txHash, block, boundary)
	if err != nil {
		return chainevm.ParentTransaction{}, err
	}
	parentHash, err := fixedHex("parent transaction hash", transaction.Hash, 32)
	if err != nil || parentHash != txHash {
		return chainevm.ParentTransaction{}, errors.New("parent transaction hash does not match observation")
	}
	parentBlock, err := parseHexPosition("parent transaction block number", transaction.BlockNumber)
	if err != nil || parentBlock != block {
		return chainevm.ParentTransaction{}, errors.New("parent transaction block number does not match observation")
	}
	parentBlockHash, err := fixedHex("parent transaction block hash", transaction.BlockHash, 32)
	if err != nil || parentBlockHash != proved.BlockHash {
		return chainevm.ParentTransaction{}, errors.New("parent transaction block hash does not match receipt")
	}
	parentIndex, err := parseHexPosition("parent transaction index", transaction.TransactionIndex)
	if err != nil || parentIndex != proved.TransactionIndex {
		return chainevm.ParentTransaction{}, errors.New("parent transaction index does not match receipt")
	}
	from, err := fixedHex("parent transaction sender", transaction.From, 20)
	if err != nil || isZeroHex(from) {
		return chainevm.ParentTransaction{}, errors.New("parent transaction sender is invalid")
	}
	to, err := optionalAddressPointer(transaction.To)
	if err != nil {
		return chainevm.ParentTransaction{}, err
	}
	if err := compareReceiptParties(receipt, from, to); err != nil {
		return chainevm.ParentTransaction{}, err
	}
	if _, err := hexQuantityToDecimal("parent transaction value", transaction.Value, 256); err != nil {
		return chainevm.ParentTransaction{}, err
	}
	if err := canonicalHexBytes("parent transaction input", transaction.Input); err != nil {
		return chainevm.ParentTransaction{}, err
	}
	fallbackGasPrice := ""
	if transaction.GasPrice != "" {
		fallbackGasPrice, err = hexQuantityToDecimal("parent transaction gas price", transaction.GasPrice, 256)
		if err != nil {
			return chainevm.ParentTransaction{}, err
		}
	}
	if receipt.EffectiveGasPrice == "" && fallbackGasPrice == "" {
		return chainevm.ParentTransaction{}, errors.New("parent transaction has no receipt or transaction gas price")
	}
	fee, err := receiptFee(receipt, fallbackGasPrice)
	if err != nil {
		return chainevm.ParentTransaction{}, err
	}
	return chainevm.ParentTransaction{
		TxHash: parentHash, BlockHash: parentBlockHash, BlockNumber: uint64(parentBlock),
		TransactionIndex: uint64(parentIndex), From: from, To: to,
		Input: strings.ToLower(transaction.Input), FeeAtomic: fee, Succeeded: proved.Succeeded,
	}, nil
}

func proveReceiptLog(
	receiptLogs []etherscan.ReceiptLog,
	contract, txHash, blockHash string,
	txIndex, logIndex int64,
	topics []string,
	data string,
) error {
	for _, candidate := range receiptLogs {
		candidateIndex, err := parseHexPosition("receipt log index", candidate.LogIndex)
		if err != nil || candidateIndex != logIndex {
			continue
		}
		candidateContract, contractErr := fixedHex("receipt log contract", candidate.Address, 20)
		candidateTxHash, hashErr := fixedHex("receipt log transaction hash", candidate.TransactionHash, 32)
		candidateBlockHash, blockHashErr := fixedHex("receipt log block hash", candidate.BlockHash, 32)
		candidateTxIndex, indexErr := parseHexPosition("receipt log transaction index", candidate.TransactionIndex)
		if contractErr != nil || hashErr != nil || blockHashErr != nil || indexErr != nil || candidate.Removed ||
			candidateContract != contract || candidateTxHash != txHash || candidateBlockHash != blockHash ||
			candidateTxIndex != txIndex || !equalFoldStrings(candidate.Topics, topics) ||
			!strings.EqualFold(candidate.Data, data) {
			return errors.New("receipt log conflicts with indexed token log")
		}
		return nil
	}
	return errors.New("indexed token log is absent from transaction receipt")
}

func decodeTransferLog(topics []string, data string) (string, string, string, error) {
	if len(topics) != 3 || !strings.EqualFold(topics[0], chainevm.ERC20TransferTopic) {
		return "", "", "", errors.New("token log is not a canonical ERC-20 Transfer")
	}
	from, err := indexedTopicAddress("token log sender", topics[1])
	if err != nil {
		return "", "", "", err
	}
	to, err := indexedTopicAddress("token log recipient", topics[2])
	if err != nil {
		return "", "", "", err
	}
	value, err := fixedHex("token log data", data, 32)
	if err != nil {
		return "", "", "", err
	}
	atomic := new(big.Int)
	atomic.SetString(value[2:], 16)
	return from, to, atomic.String(), nil
}

func indexedTopicAddress(field, topic string) (string, error) {
	canonical, err := fixedHex(field, topic, 32)
	if err != nil {
		return "", err
	}
	decoded, _ := hex.DecodeString(canonical[2:])
	for _, prefix := range decoded[:12] {
		if prefix != 0 {
			return "", fmt.Errorf("%s is not canonically left-padded", field)
		}
	}
	return "0x" + hex.EncodeToString(decoded[12:]), nil
}

func sortedContracts(tokens map[string]chainevm.Asset) []string {
	contracts := make([]string, 0, len(tokens))
	for contract := range tokens {
		contracts = append(contracts, contract)
	}
	sort.Strings(contracts)
	return contracts
}

func withinBoundary(block int64, blockHash string, boundary frozenBoundary) error {
	if block < 0 || block > boundary.Position {
		return fmt.Errorf("provider returned block %d outside frozen boundary %d", block, boundary.Position)
	}
	if block == boundary.Position && blockHash != "" && !strings.EqualFold(blockHash, boundary.BlockHash) {
		return errors.New("provider block at frozen boundary has a different hash")
	}
	return nil
}

func parseDecimalPosition(field, value string) (int64, error) {
	canonical, err := canonicalDecimalInteger(field, value, 63)
	if err != nil {
		return 0, err
	}
	parsed, err := strconv.ParseInt(canonical, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%s exceeds persistence range", field)
	}
	return parsed, nil
}

func parseHexPosition(field, value string) (int64, error) {
	parsed, err := parseHexQuantity(field, value, 63)
	if err != nil {
		return 0, err
	}
	return parsed.Int64(), nil
}

func canonicalDecimalInteger(field, value string, bits int) (string, error) {
	if value == "0" {
		return value, nil
	}
	if value == "" || value[0] < '1' || value[0] > '9' {
		return "", fmt.Errorf("%s must be a canonical unsigned decimal integer", field)
	}
	for _, character := range value[1:] {
		if character < '0' || character > '9' {
			return "", fmt.Errorf("%s must be a canonical unsigned decimal integer", field)
		}
	}
	parsed, ok := new(big.Int).SetString(value, 10)
	if !ok || parsed.BitLen() > bits {
		return "", fmt.Errorf("%s exceeds supported range", field)
	}
	return value, nil
}

func parseHexQuantity(field, value string, bits int) (*big.Int, error) {
	if len(value) < 3 || !strings.HasPrefix(value, "0x") || (len(value) > 3 && value[2] == '0') {
		return nil, fmt.Errorf("%s must be a canonical hex quantity", field)
	}
	for _, character := range value[2:] {
		if !((character >= '0' && character <= '9') || (character >= 'a' && character <= 'f')) {
			return nil, fmt.Errorf("%s must be a canonical lowercase hex quantity", field)
		}
	}
	parsed, ok := new(big.Int).SetString(value[2:], 16)
	if !ok || parsed.BitLen() > bits {
		return nil, fmt.Errorf("%s exceeds supported range", field)
	}
	return parsed, nil
}

func hexQuantityToDecimal(field, value string, bits int) (string, error) {
	parsed, err := parseHexQuantity(field, value, bits)
	if err != nil {
		return "", err
	}
	return parsed.String(), nil
}

func fixedHex(field, value string, bytes int) (string, error) {
	if len(value) != 2+bytes*2 || !strings.HasPrefix(value, "0x") {
		return "", fmt.Errorf("%s must be 0x-prefixed %d-byte hex", field, bytes)
	}
	decoded, err := hex.DecodeString(value[2:])
	if err != nil || len(decoded) != bytes {
		return "", fmt.Errorf("%s must be 0x-prefixed %d-byte hex", field, bytes)
	}
	return "0x" + hex.EncodeToString(decoded), nil
}

func canonicalHexBytes(field, value string) error {
	if !strings.HasPrefix(value, "0x") || len(value)%2 != 0 || strings.ToLower(value) != value {
		return fmt.Errorf("%s must be canonical lowercase even-length hex", field)
	}
	if _, err := hex.DecodeString(value[2:]); err != nil {
		return fmt.Errorf("%s must be canonical lowercase even-length hex", field)
	}
	return nil
}

func isZeroHex(value string) bool {
	for _, character := range value[2:] {
		if character != '0' {
			return false
		}
	}
	return true
}

func optionalAddress(value string) (*string, error) {
	if value == "" {
		return nil, nil
	}
	canonical, err := fixedHex("transaction recipient", value, 20)
	if err != nil {
		return nil, err
	}
	return &canonical, nil
}

func optionalAddressPointer(value *string) (*string, error) {
	if value == nil {
		return nil, nil
	}
	return optionalAddress(*value)
}

func parseReceiptSuccess(status string) (bool, error) {
	switch status {
	case "0x0":
		return false, nil
	case "0x1":
		return true, nil
	default:
		return false, errors.New("receipt status is not a canonical success quantity")
	}
}

func reconcileSuccess(isError, receiptStatus string, proved bool) (bool, error) {
	if isError != "0" && isError != "1" {
		return false, errors.New("normal transaction isError is invalid")
	}
	rowSucceeded := isError == "0"
	if receiptStatus != "" && receiptStatus != "0" && receiptStatus != "1" {
		return false, errors.New("normal transaction receipt status is invalid")
	}
	if receiptStatus != "" && (receiptStatus == "1") != proved {
		return false, errors.New("normal transaction status conflicts with receipt")
	}
	if rowSucceeded != proved {
		return false, errors.New("normal transaction error flag conflicts with receipt")
	}
	return proved, nil
}

func parseInternalSuccess(isError string) (bool, error) {
	switch isError {
	case "0":
		return true, nil
	case "1":
		return false, nil
	default:
		return false, errors.New("internal transaction isError is invalid")
	}
}

func compareReceiptParties(receipt etherscan.TransactionReceipt, from string, to *string) error {
	receiptFrom, err := fixedHex("receipt sender", receipt.From, 20)
	if err != nil || receiptFrom != from {
		return errors.New("receipt sender does not match parent transaction")
	}
	receiptTo, err := optionalAddressPointer(receipt.To)
	if err != nil || !equalOptionalString(receiptTo, to) {
		return errors.New("receipt recipient does not match parent transaction")
	}
	return nil
}

func receiptFee(receipt etherscan.TransactionReceipt, fallbackGasPrice string) (string, error) {
	gasUsed, err := parseHexQuantity("receipt gas used", receipt.GasUsed, 256)
	if err != nil {
		return "", err
	}
	var gasPrice *big.Int
	if receipt.EffectiveGasPrice != "" {
		gasPrice, err = parseHexQuantity("receipt effective gas price", receipt.EffectiveGasPrice, 256)
	} else {
		decimalPrice, decimalErr := canonicalDecimalInteger("transaction gas price", fallbackGasPrice, 256)
		if decimalErr != nil {
			return "", decimalErr
		}
		gasPrice, _ = new(big.Int).SetString(decimalPrice, 10)
	}
	fee := new(big.Int).Mul(gasUsed, gasPrice)
	if (receipt.BlobGasUsed == "") != (receipt.BlobGasPrice == "") {
		return "", errors.New("receipt blob fee components are incomplete")
	}
	if receipt.BlobGasUsed != "" {
		blobGas, blobErr := parseHexQuantity("receipt blob gas used", receipt.BlobGasUsed, 256)
		if blobErr != nil {
			return "", blobErr
		}
		blobPrice, blobErr := parseHexQuantity("receipt blob gas price", receipt.BlobGasPrice, 256)
		if blobErr != nil {
			return "", blobErr
		}
		fee.Add(fee, new(big.Int).Mul(blobGas, blobPrice))
	}
	if receipt.L1Fee != "" {
		l1Fee, l1Err := parseHexQuantity("receipt L1 fee", receipt.L1Fee, 256)
		if l1Err != nil {
			return "", l1Err
		}
		fee.Add(fee, l1Fee)
	}
	if fee.BitLen() > 256 {
		return "", errors.New("complete transaction fee exceeds uint256")
	}
	return fee.String(), nil
}

func parseDecimalTimestamp(value string) (time.Time, error) {
	seconds, err := parseDecimalPosition("transaction timestamp", value)
	if err != nil || seconds <= 0 {
		return time.Time{}, errors.New("transaction timestamp is invalid")
	}
	return time.Unix(seconds, 0).UTC(), nil
}

func parseHexTimestamp(value string) (time.Time, error) {
	seconds, err := parseHexPosition("log timestamp", value)
	if err != nil || seconds <= 0 {
		return time.Time{}, errors.New("log timestamp is invalid")
	}
	return time.Unix(seconds, 0).UTC(), nil
}

func equalOptionalString(left, right *string) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

func equalFoldStrings(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if !strings.EqualFold(left[index], right[index]) {
			return false
		}
	}
	return true
}
