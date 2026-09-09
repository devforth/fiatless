package evm

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"reflect"
	"sort"
	"strings"

	"fiatless/internal/chainsync/canonical"
	chainevm "fiatless/internal/chainsync/evm"
	"fiatless/internal/chainsync/scan"
	"fiatless/internal/historybackfill"
	"fiatless/pkg/services/etherscan"
)

// An indexer contributes exactly one thing to this adapter: WHICH transactions
// to read. Every value written comes from the node through the live scanner's
// RPCSource and Decoder; an indexer can only make this adapter read a
// transaction or fail to mention one, which the terminal coverage verifier
// exists to catch.

func (a *Adapter) fetchNormal(
	ctx context.Context,
	job historybackfill.Job,
	boundary historybackfill.FrozenBoundary,
	state cursor,
	snapshot AssetSnapshot,
) ([]canonical.Transaction, int, error) {
	rows, err := a.client.ListNormalTransactions(
		ctx, a.chainID, job.Address, a.config.StartBlock, boundary.Position, state.Page, a.config.PageSize,
	)
	if err != nil {
		return nil, 0, err
	}
	if len(rows) > a.config.PageSize {
		return nil, 0, errors.New("provider returned more normal transactions than requested")
	}
	hashes, err := transactionCandidates("normal transaction hash", rows)
	if err != nil {
		return nil, 0, err
	}
	transactions, err := a.importCandidates(ctx, job, boundary, snapshot, hashes, StreamTxList)
	return transactions, len(rows), err
}

func (a *Adapter) fetchTokenLogs(
	ctx context.Context,
	job historybackfill.Job,
	boundary historybackfill.FrozenBoundary,
	state cursor,
	snapshot AssetSnapshot,
) ([]canonical.Transaction, int, error) {
	contracts := sortedContracts(snapshot.Tokens)
	if state.AssetIndex >= len(contracts) {
		return nil, 0, historybackfill.PermanentFailure("history_evm_invalid_cursor",
			errors.New("token cursor asset index exceeds immutable snapshot"))
	}
	contract := contracts[state.AssetIndex]
	outgoing := state.Direction == "outgoing"
	logs, err := a.client.ListERC20TransferLogs(
		ctx, a.chainID, contract, job.Address, outgoing,
		a.config.StartBlock, boundary.Position, state.Page, a.config.PageSize,
	)
	if err != nil {
		return nil, 0, err
	}
	if len(logs) > a.config.PageSize {
		return nil, 0, errors.New("provider returned more token logs than requested")
	}
	hashes := make([]string, 0, len(logs))
	for _, log := range logs {
		hash, hashErr := fixedHex("token log transaction hash", log.TransactionHash, 32)
		if hashErr != nil {
			return nil, 0, hashErr
		}
		hashes = append(hashes, hash)
	}
	transactions, err := a.importCandidates(ctx, job, boundary, snapshot, hashes, StreamTokenTx)
	return transactions, len(logs), err
}

// importCandidates reads each candidate transaction from the node and keeps
// the ones that touch this wallet, decoded with the live scanner's decoder
// built from the job's immutable asset snapshot.
func (a *Adapter) importCandidates(
	ctx context.Context,
	job historybackfill.Job,
	boundary historybackfill.FrozenBoundary,
	snapshot AssetSnapshot,
	hashes []string,
	stream string,
) ([]canonical.Transaction, error) {
	if len(hashes) == 0 {
		return nil, nil
	}
	decoder, err := chainevm.NewDecoder(*snapshot.Native, snapshot.Tokens)
	if err != nil {
		return nil, err
	}
	wallet, err := fixedHex("history wallet", job.Address, 20)
	if err != nil {
		return nil, historybackfill.PermanentFailure("history_evm_invalid_wallet", err)
	}

	var transactions []canonical.Transaction
	for _, hash := range dedupeHashes(hashes) {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		evidence, err := a.canonicalEvidence(ctx, hash, boundary)
		if err != nil {
			return nil, err
		}
		decoded, err := decoder.Decode(evidence.Observation)
		if err != nil {
			return nil, err
		}
		if len(decoded.Events) == 0 || !touchesAddress(decoded, wallet) {
			continue
		}
		eventTime := evidence.BlockTime
		transaction, err := scan.CanonicalTransaction(decoded, nil, &eventTime, stream)
		if err != nil {
			return nil, historybackfill.PermanentFailure("history_evm_batch_invalid", err)
		}
		transactions = append(transactions, transaction)
	}
	return transactions, nil
}

// canonicalEvidence reads one transaction from the node and holds it to the
// frozen boundary; there is never an indexer-shaped fallback.
func (a *Adapter) canonicalEvidence(
	ctx context.Context,
	hash string,
	boundary historybackfill.FrozenBoundary,
) (chainevm.CanonicalTransactionEvidence, error) {
	evidence, err := a.node.TransactionByHash(ctx, hash)
	if err != nil {
		return chainevm.CanonicalTransactionEvidence{}, err
	}
	// Evidence that contradicts the request or the boundary is permanent.
	observation := evidence.Observation
	if observation.TxHash != hash {
		return chainevm.CanonicalTransactionEvidence{}, historybackfill.PermanentFailure(
			"history_evm_malformed_observation", fmt.Errorf(
				"canonical node returned transaction %s for requested %s", observation.TxHash, hash))
	}
	if observation.BlockNumber > uint64(boundary.Position) {
		return chainevm.CanonicalTransactionEvidence{}, historybackfill.PermanentFailure(
			"history_evm_conflicting_observation", fmt.Errorf(
				"provider returned block %d outside frozen boundary %d", observation.BlockNumber, boundary.Position))
	}
	if err := withinBoundary(int64(observation.BlockNumber), observation.BlockHash, boundary); err != nil {
		return chainevm.CanonicalTransactionEvidence{}, historybackfill.PermanentFailure(
			"history_evm_conflicting_observation", err)
	}
	if evidence.BlockTime.IsZero() {
		return chainevm.CanonicalTransactionEvidence{}, historybackfill.PermanentFailure(
			"history_evm_malformed_observation", errors.New("canonical transaction evidence has no block time"))
	}
	return evidence, nil
}

// transactionCandidates keeps the transaction hash of every indexer row and
// discards the rest of the row unread.
func transactionCandidates(field string, rows []etherscan.Transaction) ([]string, error) {
	hashes := make([]string, 0, len(rows))
	for _, row := range rows {
		hash, err := fixedHex(field, row.Hash, 32)
		if err != nil {
			return nil, err
		}
		hashes = append(hashes, hash)
	}
	return hashes, nil
}

// dedupeHashes preserves order; one transaction can appear on several token
// log rows.
func dedupeHashes(hashes []string) []string {
	seen := make(map[string]struct{}, len(hashes))
	unique := make([]string, 0, len(hashes))
	for _, hash := range hashes {
		if _, duplicate := seen[hash]; duplicate {
			continue
		}
		seen[hash] = struct{}{}
		unique = append(unique, hash)
	}
	return unique
}

// touchesAddress reports whether any decoded effect names this wallet.
func touchesAddress(decoded scan.DecodedTransaction, wallet string) bool {
	for _, event := range decoded.Events {
		for _, effect := range event.Effects {
			if strings.EqualFold(effect.Address, wallet) {
				return true
			}
		}
	}
	return false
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

func sortedContracts(tokens map[string]chainevm.Asset) []string {
	contracts := make([]string, 0, len(tokens))
	for contract := range tokens {
		contracts = append(contracts, contract)
	}
	sort.Strings(contracts)
	return contracts
}

func withinBoundary(block int64, blockHash string, boundary historybackfill.FrozenBoundary) error {
	if block < 0 || block > boundary.Position {
		return fmt.Errorf("provider returned block %d outside frozen boundary %d", block, boundary.Position)
	}
	if block == boundary.Position && blockHash != "" && !strings.EqualFold(blockHash, boundary.BlockHash) {
		return errors.New("provider block at frozen boundary has a different hash")
	}
	return nil
}

func parseHexPosition(field, value string) (int64, error) {
	if len(value) < 3 || !strings.HasPrefix(value, "0x") || (len(value) > 3 && value[2] == '0') {
		return 0, fmt.Errorf("%s must be a canonical hex quantity", field)
	}
	for _, character := range value[2:] {
		if !((character >= '0' && character <= '9') || (character >= 'a' && character <= 'f')) {
			return 0, fmt.Errorf("%s must be a canonical lowercase hex quantity", field)
		}
	}
	parsed, ok := new(big.Int).SetString(value[2:], 16)
	if !ok || parsed.BitLen() > 63 {
		return 0, fmt.Errorf("%s exceeds supported range", field)
	}
	return parsed.Int64(), nil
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
