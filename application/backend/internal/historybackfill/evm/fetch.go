package evm

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	chainevm "github.com/devforth/fiatless/application/backend/internal/chainsync/evm"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
)

// One decoder for native and token assets, so a transaction's native and token records relink in one pass.
func (a *Adapter) importCandidates(
	ctx context.Context,
	job historybackfill.Job,
	boundary historybackfill.FrozenBoundary,
	snapshot AssetSnapshot,
	hashes []string,
) ([]canonical.Transaction, []canonical.BlockReference, error) {
	if len(hashes) == 0 {
		return nil, nil, nil
	}
	decoder, err := chainevm.NewDecoder(*snapshot.Native, snapshot.Tokens)
	if err != nil {
		return nil, nil, err
	}
	wallet, err := fixedHex("history wallet", job.Address, 20)
	if err != nil {
		return nil, nil, historybackfill.PermanentFailure("history_evm_invalid_wallet", err)
	}

	var transactions []canonical.Transaction
	var read []canonical.BlockReference
	for _, hash := range dedupeHashes(hashes) {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, nil, ctxErr
		}
		evidence, err := a.canonicalEvidence(ctx, hash, boundary)
		if err != nil {
			return nil, nil, err
		}
		decoded, err := decoder.Decode(evidence.Observation)
		if err != nil {
			return nil, nil, err
		}
		// On a fork the transaction may have failed and moved nothing, so its block is fenced even when skipped.
		read = append(read, canonical.BlockReference{Position: int64(decoded.BlockNumber), Hash: decoded.BlockHash}) //nolint:gosec // G115: canonicalEvidence held it to the boundary
		if len(decoded.Events) == 0 || !touchesAddress(decoded, wallet) {
			continue
		}
		eventTime := evidence.BlockTime
		// Keyed by block: a re-inclusion elsewhere, at another fee, is a new observation, as the scanner records it.
		transaction, err := scan.CanonicalTransaction(decoded, nil, &eventTime, ProviderNode+":block:"+decoded.BlockHash)
		if err != nil {
			return nil, nil, historybackfill.PermanentFailure("history_evm_batch_invalid", err)
		}
		transactions = append(transactions, transaction)
	}
	return transactions, read, nil
}

// No indexer-shaped fallback, ever: every written value comes from the node.
func (a *Adapter) canonicalEvidence(
	ctx context.Context,
	hash string,
	boundary historybackfill.FrozenBoundary,
) (chainevm.CanonicalTransactionEvidence, error) {
	evidence, err := a.node.TransactionByHash(ctx, hash)
	if err != nil {
		return chainevm.CanonicalTransactionEvidence{}, err
	}
	observation := evidence.Observation
	if observation.TxHash != hash {
		return chainevm.CanonicalTransactionEvidence{}, historybackfill.PermanentFailure(
			"history_evm_malformed_observation", fmt.Errorf(
				"canonical node returned transaction %s for requested %s", observation.TxHash, hash))
	}
	if observation.BlockNumber > uint64(boundary.Position) { //nolint:gosec // G115: ParseBoundary refused it below 0
		return chainevm.CanonicalTransactionEvidence{}, historybackfill.PermanentFailure(
			"history_evm_conflicting_observation", fmt.Errorf(
				"provider returned block %d outside frozen boundary %d", observation.BlockNumber, boundary.Position))
	}
	if err := withinBoundary(int64(observation.BlockNumber), observation.BlockHash, boundary); err != nil { //nolint:gosec // G115: at most the boundary, above
		return chainevm.CanonicalTransactionEvidence{}, historybackfill.PermanentFailure(
			"history_evm_conflicting_observation", err)
	}
	if evidence.BlockTime.IsZero() {
		return chainevm.CanonicalTransactionEvidence{}, historybackfill.PermanentFailure(
			"history_evm_malformed_observation", errors.New("canonical transaction evidence has no block time"))
	}
	return evidence, nil
}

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

// Case-insensitive, unlike historybackfill.TouchesAddress: EVM hex addresses may be checksummed.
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
