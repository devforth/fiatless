package canonical_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical/canonicaltest"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

func TestCanonicalWriterPersistsNullableReceiptOutcome(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name    string
		suffix  string
		outcome *bool
	}{
		{name: "success", suffix: "a1", outcome: boolPointer(true)},
		{name: "failure", suffix: "b2", outcome: boolPointer(false)},
		{name: "no receipt evidence", suffix: "c3", outcome: nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			db := testutil.NewPostgresDB(t)
			network := canonicaltest.NewNetwork(t, db, "writer-receipt-"+test.suffix)
			writer, err := canonical.NewWriter(db,
				canonical.WithAddressMode(network.BlockchainID, canonical.AddressCaseInsensitive))
			if err != nil {
				t.Fatal(err)
			}
			batch := network.TransferBatch(t, test.suffix, 1,
				"0x"+strings.Repeat("11", 20), "0x"+strings.Repeat("22", 20), "1")
			batch.Transactions[0].Succeeded = test.outcome
			if _, err := writer.Write(context.Background(), batch); err != nil {
				t.Fatalf("write canonical transaction: %v", err)
			}

			var transaction models.ChainTransaction
			if err := db.First(&transaction, "blockchain_id = ? AND tx_hash = ?",
				network.BlockchainID, batch.Transactions[0].TxHash).Error; err != nil {
				t.Fatal(err)
			}
			if !optionalBoolEqual(transaction.Succeeded, test.outcome) {
				t.Fatalf("persisted receipt outcome = %v, want %v", transaction.Succeeded, test.outcome)
			}

			replay, err := writer.Write(context.Background(), batch)
			if err != nil {
				t.Fatalf("replay canonical transaction: %v", err)
			}
			if replay.TransactionsCreated != 0 || replay.EventsCreated != 0 || replay.EffectsCreated != 0 {
				t.Fatalf("receipt replay created canonical rows: %#v", replay)
			}
		})
	}
}

func TestCanonicalWriterRejectsConflictingReceiptOutcome(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	network := canonicaltest.NewNetwork(t, db, "writer-receipt-conflict")
	writer, err := canonical.NewWriter(db,
		canonical.WithAddressMode(network.BlockchainID, canonical.AddressCaseInsensitive))
	if err != nil {
		t.Fatal(err)
	}
	from := "0x" + strings.Repeat("33", 20)
	to := "0x" + strings.Repeat("44", 20)
	incumbent := network.TransferBatch(t, "d4", 2, from, to, "2")
	if _, err := writer.Write(context.Background(), incumbent); err != nil {
		t.Fatalf("write successful incumbent: %v", err)
	}

	conflicting := network.TransferBatch(t, "d4", 2, from, to, "2")
	conflicting.Transactions[0].Succeeded = boolPointer(false)
	_, err = writer.Write(context.Background(), conflicting)
	var conflict *canonical.ContentConflictError
	if !errors.As(err, &conflict) || !errors.Is(err, canonical.ErrContentConflict) ||
		!conflict.Persisted || conflict.Reason != "transaction_envelope_mismatch" ||
		conflict.IncumbentContentHash == conflict.ObservedContentHash {
		t.Fatalf("receipt outcome conflict = %#v, %v", conflict, err)
	}

	var transaction models.ChainTransaction
	if err := db.First(&transaction, "blockchain_id = ? AND tx_hash = ?",
		network.BlockchainID, incumbent.Transactions[0].TxHash).Error; err != nil {
		t.Fatal(err)
	}
	if transaction.Succeeded == nil || !*transaction.Succeeded {
		t.Fatalf("incumbent receipt outcome changed: %#v", transaction.Succeeded)
	}
}

func TestCanonicalWriterEnrichesUnknownReceiptOutcomeWithoutErasure(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	network := canonicaltest.NewNetwork(t, db, "writer-receipt-enrichment")
	writer, err := canonical.NewWriter(db,
		canonical.WithAddressMode(network.BlockchainID, canonical.AddressCaseInsensitive))
	if err != nil {
		t.Fatal(err)
	}
	from := "0x" + strings.Repeat("55", 20)
	to := "0x" + strings.Repeat("66", 20)
	history := network.TransferBatch(t, "e5", 3, from, to, "3")
	history.Source = models.ChainEventSourceIndexer
	history.Provider = "indexer-without-receipt"
	history.Status = models.ChainEventStatusObserved
	history.Transactions[0].Block.ID = nil
	history.Transactions[0].Succeeded = nil
	history.Transactions[0].Events[0].ObservationKey = "history:" + history.Transactions[0].Events[0].EventKey
	if _, err := writer.Write(context.Background(), history); err != nil {
		t.Fatalf("write outcome-unknown history observation: %v", err)
	}

	live := network.TransferBatch(t, "e5", 3, from, to, "3")
	live.Transactions[0].Events[0].ObservationKey = "live:" + live.Transactions[0].Events[0].EventKey
	if _, err := writer.Write(context.Background(), live); err != nil {
		t.Fatalf("enrich outcome from receipt-proven live observation: %v", err)
	}
	assertPersistedReceiptOutcome(t, network, live.Transactions[0].TxHash, boolPointer(true))
	var observations []models.ChainEventObservation
	if err := db.Where("chain_event_id = (?)",
		db.Model(&models.ChainEvent{}).Select("id").
			Where("blockchain_id = ? AND event_key = ?", network.BlockchainID, live.Transactions[0].Events[0].EventKey)).
		Order("source").Find(&observations).Error; err != nil {
		t.Fatal(err)
	}
	if len(observations) != 2 || string(observations[0].ContentHash) == string(observations[1].ContentHash) {
		t.Fatalf("unknown and proven observations lost distinct evidence: %#v", observations)
	}

	if _, err := writer.Write(context.Background(), history); err != nil {
		t.Fatalf("known outcome rejected later unknown observation: %v", err)
	}
	assertPersistedReceiptOutcome(t, network, live.Transactions[0].TxHash, boolPointer(true))
}

func TestCanonicalWriterPreservesEVMReceiptOutcomeAcrossHistoryLiveConvergence(t *testing.T) {
	t.Parallel()
	for _, historyFirst := range []bool{true, false} {
		name := "node_first"
		if historyFirst {
			name = "history_first"
		}
		t.Run(name, func(t *testing.T) {
			db := testutil.NewPostgresDB(t)
			network := canonicaltest.NewNetwork(t, db, "evm-receipt-convergence-"+name)
			tokenID, contract := seedCanonicalEVMToken(t, network)
			history, live := canonicalEVMTokenBatches(t, network, tokenID, contract)
			first, second := live, history
			if historyFirst {
				first, second = history, live
			}
			writer, err := canonical.NewWriter(db,
				canonical.WithAddressMode(network.BlockchainID, canonical.AddressCaseInsensitive))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := writer.Write(context.Background(), first); err != nil {
				t.Fatalf("write first observation: %v", err)
			}
			if _, err := writer.Write(context.Background(), second); err != nil {
				t.Fatalf("write converging observation: %v", err)
			}

			var transaction models.ChainTransaction
			if err := db.First(&transaction, "blockchain_id = ? AND tx_hash = ?",
				network.BlockchainID, live.Transactions[0].TxHash).Error; err != nil {
				t.Fatal(err)
			}
			if transaction.Succeeded == nil || !*transaction.Succeeded {
				t.Fatalf("converged receipt outcome = %#v, want true", transaction.Succeeded)
			}
		})
	}
}

func boolPointer(value bool) *bool { return &value }

func optionalBoolEqual(left, right *bool) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

func assertPersistedReceiptOutcome(
	t *testing.T,
	network canonicaltest.Network,
	txHash string,
	want *bool,
) {
	t.Helper()
	var transaction models.ChainTransaction
	if err := network.DB.First(&transaction, "blockchain_id = ? AND tx_hash = ?", network.BlockchainID, txHash).Error; err != nil {
		t.Fatal(err)
	}
	if !optionalBoolEqual(transaction.Succeeded, want) {
		t.Fatalf("persisted receipt outcome = %v, want %v", transaction.Succeeded, want)
	}
}
