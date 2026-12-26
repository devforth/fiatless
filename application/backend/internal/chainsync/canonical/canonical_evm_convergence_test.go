package canonical_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical/canonicaltest"
	chainevm "github.com/devforth/fiatless/application/backend/internal/chainsync/evm"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm/clause"
)

func TestCanonicalWriterConvergesEVMTokenHistoryAndNodeInEitherOrder(t *testing.T) {
	t.Parallel()
	for _, historyFirst := range []bool{true, false} {
		name := "node_first"
		if historyFirst {
			name = "history_first"
		}
		t.Run(name, func(t *testing.T) {
			db := testutil.NewPostgresDB(t)
			network := canonicaltest.NewNetwork(t, db, "evm-convergence-"+name)
			tokenID, contract := seedCanonicalEVMToken(t, network)
			historyBatch, nodeBatch := canonicalEVMTokenBatches(t, network, tokenID, contract)

			writer, err := canonical.NewWriter(db,
				canonical.WithAddressMode(network.BlockchainID, canonical.AddressCaseInsensitive))
			if err != nil {
				t.Fatal(err)
			}
			first, second := nodeBatch, historyBatch
			if historyFirst {
				first, second = historyBatch, nodeBatch
			}
			if _, err := writer.Write(context.Background(), first); err != nil {
				t.Fatalf("write first %s batch: %v", name, err)
			}
			if _, err := writer.Write(context.Background(), second); err != nil {
				t.Fatalf("write converging second %s batch: %v", name, err)
			}

			var transaction models.ChainTransaction
			if err := db.First(&transaction, "blockchain_id = ? AND tx_hash = ?",
				network.BlockchainID, nodeBatch.Transactions[0].TxHash).Error; err != nil {
				t.Fatal(err)
			}
			if transaction.InclusionBlockID == nil || *transaction.InclusionBlockID != network.BlockID ||
				transaction.Fee == nil || transaction.Fee.String() != "0.000021" ||
				transaction.RawFee == nil || *transaction.RawFee != "21000000000000" {
				t.Fatalf("converged transaction = %#v", transaction)
			}

			var events []models.ChainEvent
			if err := db.Where("chain_transaction_id = ?", transaction.ID).Order("event_key").Find(&events).Error; err != nil {
				t.Fatal(err)
			}
			if len(events) != 2 {
				t.Fatalf("converged event count = %d, want token + fee", len(events))
			}
			var tokenEvent models.ChainEvent
			for _, event := range events {
				if event.EventKind == chainevm.EventKindERC20Transfer {
					tokenEvent = event
				}
			}
			if tokenEvent.ID == uuid.Nil || tokenEvent.Status != models.ChainEventStatusCanonical ||
				tokenEvent.BlockID == nil || *tokenEvent.BlockID != network.BlockID {
				t.Fatalf("converged token event = %#v", tokenEvent)
			}

			var effects []models.ChainEffect
			if err := db.Where("blockchain_id = ?", network.BlockchainID).Order("raw_amount").Find(&effects).Error; err != nil {
				t.Fatal(err)
			}
			if len(effects) != 3 {
				t.Fatalf("converged effects = %#v", effects)
			}
		})
	}
}

func seedCanonicalEVMToken(t *testing.T, network canonicaltest.Network) (uuid.UUID, string) {
	t.Helper()
	tokenID := uuid.New()
	tokenCoinID := uuid.New()
	contract := "0x" + strings.Repeat("34", 20)
	now := time.Now().UTC().Truncate(time.Microsecond)
	if err := network.DB.Omit(clause.Associations).Create(&models.Coin{
		ID: tokenCoinID, Code: "evm-convergence-token-" + uuid.NewString(),
		Name: "EVM convergence token", Symbol: "ECT",
	}).Error; err != nil {
		t.Fatalf("seed EVM convergence token coin: %v", err)
	}
	manifest := datatypes.JSON(fmt.Appendf(nil,
		`[
			{"asset_id":"%s","asset_key":"native","standard":"native","amount_model":"atomic_integer","decimals":18,"identity":{"kind":"native"}},
			{"asset_id":"%s","asset_key":"evm:erc20:%s","standard":"evm_erc20","amount_model":"atomic_integer","decimals":6,"identity":{"contract_address":"%s"}}
		]`,
		network.AssetID, tokenID, contract, contract,
	))
	if err := network.DB.Omit(clause.Associations).Create(&models.AssetAllowlistRevision{
		BlockchainID: network.BlockchainID, Revision: 2, Manifest: manifest,
		ContentHash: "sha256:" + uuid.NewString(), CreatedBy: "evm-convergence-test",
		ActivatedAt: now, CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed EVM convergence allowlist: %v", err)
	}
	decimals := 6
	if err := network.DB.Omit(clause.Associations).Create(&models.CanonicalAsset{
		ID: tokenID, CoinID: tokenCoinID, BlockchainID: network.BlockchainID,
		AssetKey: "evm:erc20:" + contract, Standard: models.AssetStandardEVMERC20,
		AmountModel: ledger.AmountModelAtomicInteger, Decimals: &decimals,
		Identity:           datatypes.JSON([]byte(`{"contract_address":"` + contract + `"}`)),
		RegisteredRevision: 2, CreatedAt: now,
		State: models.ChainAssetStateActive, VerifiedPosition: new(int64), Verification: datatypes.JSON("{}"),
	}).Error; err != nil {
		t.Fatalf("seed EVM convergence token: %v", err)
	}
	return tokenID, contract
}

func canonicalEVMTokenBatches(
	t *testing.T,
	network canonicaltest.Network,
	tokenID uuid.UUID,
	contract string,
) (canonical.Batch, canonical.Batch) {
	t.Helper()
	native := chainevm.Asset{ChainAssetID: network.AssetID, Decimals: 18}
	token := chainevm.Asset{ChainAssetID: tokenID, Decimals: 6}
	decoder, err := chainevm.NewDecoder(native, map[string]chainevm.Asset{contract: token})
	if err != nil {
		t.Fatal(err)
	}
	from := "0x" + strings.Repeat("11", 20)
	to := "0x" + strings.Repeat("22", 20)
	txHash := "0x" + strings.Repeat("56", 32)
	nodeDecoded, err := decoder.Decode(chainevm.Observation{
		TxHash: txHash, BlockHash: network.BlockHash, BlockNumber: 100, TransactionIndex: 4,
		From: from, To: &to, ValueAtomic: "0", FeeAtomic: "21000000000000", Input: "0x", Succeeded: true,
		Logs: []chainevm.LogObservation{{
			ContractAddress: contract, LogIndex: 7,
			Topics: []string{chainevm.ERC20TransferTopic, testutil.EVMAddressTopic(from), testutil.EVMAddressTopic(to)},
			Data:   testutil.EVMUint256Word("12d687"),
		}},
	})
	if err != nil {
		t.Fatalf("decode node token observation: %v", err)
	}
	eventTime := time.Now().UTC().Truncate(time.Microsecond)
	historyTx, err := scan.CanonicalTransaction(nodeDecoded, nil, &eventTime)
	if err != nil {
		t.Fatal(err)
	}
	nodeTx, err := scan.CanonicalTransaction(nodeDecoded, &network.BlockID, &eventTime)
	if err != nil {
		t.Fatal(err)
	}
	return canonical.Batch{
		BlockchainID: network.BlockchainID, AllowlistRevision: 2,
		Source: models.ChainEventSourceIndexer, Provider: "etherscan_v2",
		Status: models.ChainEventStatusObserved, Finality: models.ChainFinalityProvisional,
		Transactions: []canonical.Transaction{historyTx},
	}, canonical.Batch{
		BlockchainID: network.BlockchainID, AllowlistRevision: 2,
		Source: models.ChainEventSourceNode, Provider: "geth:test",
		Status: models.ChainEventStatusCanonical, Finality: models.ChainFinalityProvisional,
		Transactions: []canonical.Transaction{nodeTx},
	}
}

// Production has no order: both writers can read "absent" before either writes.
func TestHistoryAndLiveArriveConcurrentlyOnOneTransaction(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	network := canonicaltest.NewNetwork(t, db, "evm-concurrent-arrival")
	tokenID, contract := seedCanonicalEVMToken(t, network)
	historyBatch, nodeBatch := canonicalEVMTokenBatches(t, network, tokenID, contract)

	writer, err := canonical.NewWriter(db,
		canonical.WithAddressMode(network.BlockchainID, canonical.AddressCaseInsensitive))
	if err != nil {
		t.Fatal(err)
	}

	// A serialization failure is a legitimate loss the caller retries, so retry rather than fail.
	start := make(chan struct{})
	done := make(chan error, 2)
	for _, batch := range []canonical.Batch{historyBatch, nodeBatch} {
		go func(batch canonical.Batch) {
			<-start
			var lastErr error
			for range 5 {
				if _, err := writer.Write(context.Background(), batch); err == nil {
					done <- nil
					return
				} else {
					lastErr = err
				}
			}
			done <- lastErr
		}(batch)
	}
	close(start)
	for range 2 {
		if err := <-done; err != nil {
			t.Fatalf("a converging writer never succeeded: %v", err)
		}
	}

	var transaction models.ChainTransaction
	if err := db.First(&transaction, "blockchain_id = ? AND tx_hash = ?",
		network.BlockchainID, nodeBatch.Transactions[0].TxHash).Error; err != nil {
		t.Fatal(err)
	}

	var tokenEvents []models.ChainEvent
	if err := db.Where("chain_transaction_id = ? AND event_kind = ?",
		transaction.ID, chainevm.EventKindERC20Transfer).Find(&tokenEvents).Error; err != nil {
		t.Fatal(err)
	}
	if len(tokenEvents) != 1 {
		t.Fatalf("concurrent arrival produced %d token events for one transfer; "+
			"two writers both read 'absent' and both inserted", len(tokenEvents))
	}

	// By count and total: two half-value rows would keep the count honest and the balance wrong.
	var effects []models.ChainEffect
	if err := db.Where("event_id = ?", tokenEvents[0].ID).Find(&effects).Error; err != nil {
		t.Fatal(err)
	}
	if int64(len(effects)) == 0 {
		t.Fatal("concurrent arrival wrote no effects at all")
	}
	var perEffect int64
	if err := db.Raw(`
		SELECT count(*) FROM chain_effects WHERE event_id = ? GROUP BY effect_key
		 ORDER BY count(*) DESC LIMIT 1
	`, tokenEvents[0].ID).Row().Scan(&perEffect); err != nil {
		t.Fatal(err)
	}
	if perEffect != 1 {
		t.Fatalf("one effect key was written %d times; a duplicated movement doubles "+
			"the customer's credited balance and every row still looks correct",
			perEffect)
	}
}
