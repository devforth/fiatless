package xrpl

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"fiatless/internal/chainsync/scan"
)

// v1Transaction and v2Transaction are the same transaction as rippled spells it
// under each API version: inline fields with metaData, versus tx_json with meta.
const (
	v1Transaction = `{
		"Account": "%s",
		"Destination": "%s",
		"DestinationTag": 42,
		"Fee": "12",
		"TransactionType": "Payment",
		"hash": "%s",
		"metaData": %s
	}`
	v2Transaction = `{
		"hash": "%s",
		"tx_json": {
			"Account": "%s",
			"Destination": "%s",
			"DestinationTag": 42,
			"Fee": "12",
			"TransactionType": "Payment"
		},
		"meta": %s
	}`
)

func testBlockHeader() scan.BlockHeader {
	return scan.BlockHeader{
		Position:   90_000_000,
		Hash:       canonicalHash(41),
		ParentHash: canonicalHash(42),
		BlockTime:  time.Unix(800000000+rippleEpochOffset, 0).UTC(),
	}
}

func paymentMetadata(sender, recipient string) string {
	return fmt.Sprintf(`{
		"TransactionIndex": 3,
		"TransactionResult": "tesSUCCESS",
		"AffectedNodes": [
			{"ModifiedNode": {
				"LedgerEntryType": "AccountRoot",
				"FinalFields": {"Account": "%[1]s", "Balance": "98999988"},
				"PreviousFields": {"Balance": "100000000"}
			}},
			{"ModifiedNode": {
				"LedgerEntryType": "AccountRoot",
				"FinalFields": {"Account": "%[2]s", "Balance": "21000000"},
				"PreviousFields": {"Balance": "20000000"}
			}},
			{"ModifiedNode": {
				"LedgerEntryType": "RippleState",
				"FinalFields": {"Balance": {"currency": "USD", "issuer": "%[2]s", "value": "5"}},
				"PreviousFields": {"Balance": {"currency": "USD", "issuer": "%[2]s", "value": "3"}}
			}}
		]
	}`, sender, recipient)
}

// TestObservationsOfAcceptsBothRippledLayouts is the guard against the quietest
// possible failure here: parsing the wrong API version yields a zero-valued
// struct — empty hash, empty metadata — rather than an error, and a ledger of
// empty observations commits as a ledger in which nothing happened.
func TestObservationsOfAcceptsBothRippledLayouts(t *testing.T) {
	hash := testHash(21)
	metadata := paymentMetadata(senderAddress, recipientAddress)
	header := testBlockHeader()

	version1 := []json.RawMessage{json.RawMessage(fmt.Sprintf(
		v1Transaction, senderAddress, recipientAddress, hash, metadata))}
	version2 := []json.RawMessage{json.RawMessage(fmt.Sprintf(
		v2Transaction, hash, senderAddress, recipientAddress, metadata))}

	fromV1, err := observationsOf(header, version1)
	if err != nil {
		t.Fatalf("parse API v1 ledger: %v", err)
	}
	fromV2, err := observationsOf(header, version2)
	if err != nil {
		t.Fatalf("parse API v2 ledger: %v", err)
	}
	if !reflect.DeepEqual(fromV1, fromV2) {
		t.Fatalf("layouts disagree:\nv1 %#v\nv2 %#v", fromV1, fromV2)
	}

	observation := fromV1[0]
	if observation.TxHash != hash || observation.Account != senderAddress ||
		observation.Destination == nil || *observation.Destination != recipientAddress ||
		observation.FeeDrops != "12" || observation.TransactionIndex != 3 ||
		observation.TransactionResult != ResultSuccess {
		t.Fatalf("observation = %#v", observation)
	}
	if observation.LedgerHash != header.Hash || observation.LedgerIndex != header.Position {
		t.Fatalf("observation is not bound to its ledger: %#v", observation)
	}
	if observation.DestinationTag == nil || *observation.DestinationTag != 42 {
		t.Fatalf("destination tag = %v", observation.DestinationTag)
	}
	if len(observation.AffectedNodes) != 3 {
		t.Fatalf("affected nodes = %#v", observation.AffectedNodes)
	}
	// An AccountRoot balance is a drops string; a RippleState balance is an
	// object and must arrive as "no XRP moved" rather than as a parse failure
	// that would take the whole ledger down.
	sender := observation.AffectedNodes[0]
	if sender.Balance == nil || *sender.Balance != "98999988" ||
		sender.PreviousBalance == nil || *sender.PreviousBalance != "100000000" {
		t.Fatalf("sender node = %#v", sender)
	}
	if observation.AffectedNodes[2].Balance != nil {
		t.Fatalf("issued-currency balance leaked as XRP: %#v", observation.AffectedNodes[2])
	}

	// End to end: the parsed observation must decode into the same money the
	// decoder tests assert on hand-built input.
	decoder, _ := testDecoder(t)
	decoded, err := decoder.Decode(observation)
	if err != nil {
		t.Fatalf("decode parsed observation: %v", err)
	}
	if len(decoded.Events) != 1 || len(decoded.Events[0].Effects) != 2 {
		t.Fatalf("decoded events = %#v", decoded.Events)
	}
	if effectFor(t, decoded.Events[0].Effects, senderAddress).RawAmount != "-1000012" {
		t.Fatalf("sender debit = %#v", decoded.Events[0].Effects)
	}
}

// TestObservationsOfRefusesIncompleteLedgers pins the reads that would silently
// erase a ledger's payments.
func TestObservationsOfRefusesIncompleteLedgers(t *testing.T) {
	header := testBlockHeader()
	metadata := paymentMetadata(senderAddress, recipientAddress)

	for _, test := range []struct {
		name    string
		because string
		entry   string
	}{
		// expand=true was ignored, so every transaction is a bare hash.
		{"unexpanded transaction", "is not expanded", `"` + testHash(22) + `"`},
		{"transaction without metadata", "has no metadata", fmt.Sprintf(
			`{"Account":"%s","Fee":"12","TransactionType":"Payment","hash":"%s"}`,
			senderAddress, testHash(23))},
		{"transaction without a hash", "has no hash", fmt.Sprintf(
			`{"Account":"%s","Fee":"12","TransactionType":"Payment","metaData":%s}`,
			senderAddress, metadata)},
		{"metadata without a result", "no result", fmt.Sprintf(
			`{"Account":"%s","Fee":"12","hash":"%s","metaData":{"TransactionIndex":0,"AffectedNodes":[]}}`,
			senderAddress, testHash(24))},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := observationsOf(header, []json.RawMessage{json.RawMessage(test.entry)})
			if err == nil {
				t.Fatal("source accepted an incomplete ledger")
			}
			if !strings.Contains(err.Error(), test.because) {
				t.Fatalf("error = %q, want it to name %q", err, test.because)
			}
		})
	}

	// One transaction index may appear only once: a repeat means the ledger was
	// misassembled, and the two rows would collide on the canonical position.
	first := fmt.Sprintf(v1Transaction, senderAddress, recipientAddress, testHash(25), metadata)
	second := fmt.Sprintf(v1Transaction, senderAddress, recipientAddress, testHash(26), metadata)
	if _, err := observationsOf(header, []json.RawMessage{
		json.RawMessage(first), json.RawMessage(second),
	}); err == nil {
		t.Fatal("source accepted a duplicate transaction index")
	}
}

// TestObservationsOfSortsByTransactionIndex proves the SHAMap order the node
// returns is replaced by the metadata's execution order.
func TestObservationsOfSortsByTransactionIndex(t *testing.T) {
	header := testBlockHeader()
	entry := func(hash string, index int) json.RawMessage {
		meta := fmt.Sprintf(
			`{"TransactionIndex":%d,"TransactionResult":"tesSUCCESS","AffectedNodes":[]}`, index)
		return json.RawMessage(fmt.Sprintf(
			`{"Account":"%s","Fee":"12","TransactionType":"AccountSet","hash":"%s","metaData":%s}`,
			senderAddress, hash, meta))
	}
	observations, err := observationsOf(header, []json.RawMessage{
		entry(testHash(31), 7), entry(testHash(32), 2), entry(testHash(33), 5),
	})
	if err != nil {
		t.Fatalf("parse ledger: %v", err)
	}
	if len(observations) != 3 {
		t.Fatalf("observations = %d", len(observations))
	}
	for index, observation := range observations {
		if index > 0 && observations[index-1].TransactionIndex >= observation.TransactionIndex {
			t.Fatalf("observations are not ordered: %#v", observations)
		}
	}
}

// TestHeaderOfNormalizesIdentityAndTime pins the three conversions a reader
// would get wrong: rippled's uppercase bare-hex hashes, its ledger_index spelled
// as a quoted string, and close_time counted from the Ripple epoch.
func TestHeaderOfNormalizesIdentityAndTime(t *testing.T) {
	var result ledgerResult
	body := fmt.Sprintf(`{
		"ledger": {
			"ledger_hash": "%[1]s", "ledger_index": "90000000", "parent_hash": "%[2]s",
			"close_time": 800000000, "closed": true
		},
		"ledger_hash": "%[1]s", "ledger_index": 90000000, "validated": true
	}`, testHash(41), testHash(42))
	if err := json.Unmarshal([]byte(body), &result); err != nil {
		t.Fatalf("decode ledger result: %v", err)
	}

	header, err := headerOf(result)
	if err != nil {
		t.Fatalf("read ledger header: %v", err)
	}
	if header.Position != 90_000_000 {
		t.Fatalf("position = %d", header.Position)
	}
	if header.Hash != canonicalHash(41) || header.ParentHash != canonicalHash(42) {
		t.Fatalf("hashes = %s / %s", header.Hash, header.ParentHash)
	}
	if want := time.Unix(800000000+rippleEpochOffset, 0).UTC(); !header.BlockTime.Equal(want) {
		t.Fatalf("block time = %s, want %s", header.BlockTime, want)
	}

	// A ledger the network has not validated is not final and must never be
	// committed: XRPL offers no reorg path to take it back out again.
	unvalidated := result
	unvalidated.Validated = false
	if _, err := headerOf(unvalidated); err == nil {
		t.Fatal("source accepted an unvalidated ledger")
	}
	unclosed := result
	unclosed.Ledger.Closed = false
	if _, err := headerOf(unclosed); err == nil {
		t.Fatal("source accepted an open ledger")
	}
}

func TestNewSourceRequiresEndpointAndClient(t *testing.T) {
	if _, err := NewSource(SourceConfig{URL: "  "}); err == nil {
		t.Fatal("source accepted an empty URL")
	}
	if _, err := NewSource(SourceConfig{URL: "http://node.invalid:51234"}); err == nil {
		t.Fatal("source accepted a nil HTTP client")
	}
}
