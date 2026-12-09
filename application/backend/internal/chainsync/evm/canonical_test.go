package evm

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"

	"github.com/google/uuid"
)

func TestCanonicalTransactionMapsSourceNeutralIdentityAndProvenance(t *testing.T) {
	nativeID := uuid.New()
	tokenID := uuid.New()
	decoder := mustDecoder(t, Asset{ChainAssetID: nativeID, Decimals: 18}, map[string]Asset{
		testToken: {ChainAssetID: tokenID, Decimals: 6},
	})
	observation := baseObservation(true)
	observation.ValueAtomic = "0"
	observation.Logs = []LogObservation{{
		ContractAddress: testToken,
		Topics:          []string{ERC20TransferTopic, addressTopic(testFrom), addressTopic(testTo)},
		Data:            uint256Word("12d687"),
		LogIndex:        19,
	}}
	decoded, err := decoder.Decode(observation)
	if err != nil {
		t.Fatal(err)
	}
	blockID := uuid.New()
	eventTime := time.Date(2026, 7, 13, 12, 30, 0, 0, time.FixedZone("test", 7200))

	transaction, err := scan.CanonicalTransaction(decoded, &blockID, &eventTime, "node:"+strings.ToLower(testBlockHash)+":2")
	if err != nil {
		t.Fatal(err)
	}
	if transaction.Block.ID == nil || *transaction.Block.ID != blockID || transaction.Block.Position != 100 ||
		transaction.Block.Hash != strings.ToLower(testBlockHash) || transaction.TransactionIndex != 2 {
		t.Fatalf("unexpected block mapping: %#v", transaction)
	}
	if transaction.SenderAddress == nil || *transaction.SenderAddress != strings.ToLower(testFrom) ||
		transaction.RecipientAddress == nil || *transaction.RecipientAddress != strings.ToLower(testTo) ||
		transaction.Succeeded == nil || !*transaction.Succeeded {
		t.Fatalf("unexpected transaction mapping: %#v", transaction)
	}
	if transaction.Fee == nil || transaction.Fee.String() != "0.000000000000021" ||
		transaction.RawFee == nil || *transaction.RawFee != "21000" {
		t.Fatalf("unexpected exact fee mapping: %#v", transaction)
	}
	if len(transaction.Events) != 2 {
		t.Fatalf("event count = %d, want 2", len(transaction.Events))
	}
	for _, event := range transaction.Events {
		if !strings.HasPrefix(event.ObservationKey, "node:"+strings.ToLower(testBlockHash)+":2:evm:") {
			t.Fatalf("observation key is not provenance-bound: %s", event.ObservationKey)
		}
		if event.EventTime == nil || !event.EventTime.Equal(eventTime) || event.EventTime.Location() != time.UTC {
			t.Fatalf("event time is not an independent UTC copy: %v", event.EventTime)
		}
	}
	var metadata struct {
		ContractAddress string `json:"contract_address"`
		LogIndex        uint64 `json:"log_index"`
	}
	if err := json.Unmarshal(transaction.Events[0].Metadata, &metadata); err != nil {
		t.Fatal(err)
	}
	if metadata.ContractAddress != strings.ToLower(testToken) || metadata.LogIndex != 19 {
		t.Fatalf("unexpected EVM event metadata: %#v", metadata)
	}
	if len(transaction.Events[0].Effects) != 2 || transaction.Events[0].Effects[0].Amount.String() != "-1.234567" {
		t.Fatalf("unexpected exact effects: %#v", transaction.Events[0].Effects)
	}

	decoded.Events[0].Effects[0].RawAmount = "mutated"
	if transaction.Events[0].Effects[0].RawAmount == "mutated" {
		t.Fatal("canonical transaction aliases mutable decoder effect data")
	}
}

func TestCanonicalTransactionRequiresObservationIdentity(t *testing.T) {
	decoded, err := mustDecoder(t, Asset{ChainAssetID: uuid.New(), Decimals: 18}, nil).Decode(baseObservation(true))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := scan.CanonicalTransaction(decoded, nil, nil, "  "); err == nil {
		t.Fatal("empty observation identity was accepted")
	}
}
