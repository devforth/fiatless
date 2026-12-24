package xrpl

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
)

func readAnswer(t *testing.T, source *Source, answer string) ([]Observation, error) {
	t.Helper()
	var observations []Observation
	_, err := source.readLedger(bytes.NewReader([]byte(answer)), testBlockHeader().Position,
		func(observation Observation) error {
			observations = append(observations, observation)
			return nil
		})
	return observations, err
}

func accountSet(index int) string {
	return fmt.Sprintf(`{"Account":%q,"Fee":"12","TransactionType":"AccountSet","hash":"%064X","metaData":`+
		`{"TransactionIndex":%d,"TransactionResult":"tesSUCCESS","AffectedNodes":[]}}`, senderAddress, index+1, index)
}

// Past the count no ledger holds, the answer is a broken node's: named, and no more of it is read.
func TestALedgerListingMoreTransactionsThanAnyHoldsIsRefusedByName(t *testing.T) {
	header := testBlockHeader()
	entries := make([]json.RawMessage, 0, 4)
	for index := range 4 {
		entries = append(entries, json.RawMessage(accountSet(index)))
	}
	source := &Source{maxResponseBytes: maxLedgerResponseBytes, maxTransactionBytes: maxTransactionBytes,
		maxTransactions: 3}
	observations, err := readAnswer(t, source, string(ledgerAnswer(header, entries)))
	var named *scan.ReadFailure
	if !errors.As(err, &named) || named.Reason != NodeResponseTooLarge || len(observations) != 3 ||
		!strings.Contains(err.Error(), "more than 3 transactions") || !strings.Contains(err.Error(), "XRPL_NODE_URL") {
		t.Fatalf("4 transactions at a limit of 3 = %d read, %v; want the named refusal after 3", len(observations), err)
	}
}

// Observations carry the ledger's hash: it must come before the transactions, and the result must agree.
func TestALedgerWhoseHashIsLateOrTwofoldIsRefused(t *testing.T) {
	header := testBlockHeader()
	source := &Source{maxResponseBytes: maxLedgerResponseBytes, maxTransactionBytes: maxTransactionBytes,
		maxTransactions: maxLedgerTransactions}
	late := fmt.Sprintf(`{"result":{"ledger":{"transactions":[%s],"close_time":1,"closed":true,"ledger_hash":%q,`+
		`"ledger_index":"%d","parent_hash":%q},"status":"success","validated":true}}`,
		accountSet(0), header.Hash, header.Position, header.ParentHash)
	if observations, err := readAnswer(t, source, late); err == nil ||
		!strings.Contains(err.Error(), "transactions before its hash") || len(observations) != 0 {
		t.Fatalf("transactions before the ledger hash = %d observations, %v; want them refused", len(observations), err)
	}
	twofold := strings.Replace(string(ledgerAnswer(header, []json.RawMessage{json.RawMessage(accountSet(0))})),
		`"ledger_hash":"`+header.Hash+`","ledger_index":`+fmt.Sprint(header.Position),
		`"ledger_hash":"`+canonicalHash(77)+`","ledger_index":`+fmt.Sprint(header.Position), 1)
	if twofold == string(ledgerAnswer(header, []json.RawMessage{json.RawMessage(accountSet(0))})) {
		t.Fatal("premise: the result's own hash was not replaced")
	}
	if _, err := readAnswer(t, source, twofold); err == nil || !strings.Contains(err.Error(), "named ledger") {
		t.Fatalf("a result naming another hash than its ledger = %v, want it refused", err)
	}
}

// A trust line, an offer or a directory a transaction crosses moves no XRP, and is not carried.
func TestOnlyTheEntriesTheDecoderReadsAreCarried(t *testing.T) {
	header := testBlockHeader()
	meta := `{"TransactionIndex":0,"TransactionResult":"tesSUCCESS","AffectedNodes":[` +
		`{"ModifiedNode":{"LedgerEntryType":"AccountRoot","FinalFields":{"Account":"` + senderAddress +
		`","Balance":"99999988"},"PreviousFields":{"Balance":"100000000"}}},` +
		`{"DeletedNode":{"LedgerEntryType":"Offer","FinalFields":{"Account":"` + recipientAddress +
		`","TakerGets":"0"}}},` +
		`{"ModifiedNode":{"LedgerEntryType":"RippleState","FinalFields":{"Balance":{"currency":"USD","value":"5"}}}},` +
		`{"ModifiedNode":{"LedgerEntryType":"DirectoryNode","FinalFields":{"Owner":"` + recipientAddress + `"}}}]}`
	entry := fmt.Sprintf(`{"Account":%q,"Fee":"12","TransactionType":"OfferCreate","hash":"%064X","metaData":%s}`,
		senderAddress, 9, meta)
	observations, err := observationsOf(header, []json.RawMessage{json.RawMessage(entry)})
	if err != nil || len(observations) != 1 {
		t.Fatalf("read %d observations: %v", len(observations), err)
	}
	if nodes := observations[0].AffectedNodes; len(nodes) != 1 || nodes[0].EntryType != EntryTypeAccountRoot {
		t.Fatalf("carried %+v, want the account root alone", nodes)
	}
}
