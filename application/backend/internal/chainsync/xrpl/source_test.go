package xrpl

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/httpclient"
	"github.com/devforth/fiatless/application/backend/internal/models"
)

// One transaction in rippled's two API layouts: v1 inline with metaData, v2 tx_json with meta.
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
		"TransactionIndex": 0,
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
		observation.FeeDrops != "12" || observation.TransactionIndex != 0 ||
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
	sender := observation.AffectedNodes[0]
	if sender.Balance == nil || *sender.Balance != "98999988" ||
		sender.PreviousBalance == nil || *sender.PreviousBalance != "100000000" {
		t.Fatalf("sender node = %#v", sender)
	}
	if observation.AffectedNodes[2].Balance != nil {
		t.Fatalf("issued-currency balance leaked as XRP: %#v", observation.AffectedNodes[2])
	}

	decoder, _ := testDecoder(t)
	decoded, err := decoder.Decode(observation)
	if err != nil {
		t.Fatalf("decode parsed observation: %v", err)
	}
	if len(decoded.Events) != 2 {
		t.Fatalf("decoded events = %#v, want the balance change and the fee", decoded.Events)
	}
	transfer := eventOfKind(t, decoded.Events, EventKindBalanceChange)
	if len(transfer.Effects) != 2 {
		t.Fatalf("decoded effects = %#v", transfer.Effects)
	}
	if effectFor(t, transfer.Effects, senderAddress).RawAmount != "-1000000" {
		t.Fatalf("sender debit = %#v", transfer.Effects)
	}
	burn := eventOfKind(t, decoded.Events, EventKindTransactionFee)
	if len(burn.Effects) != 1 || burn.Effects[0].Address != senderAddress ||
		burn.Effects[0].RawAmount != "-12" {
		t.Fatalf("fee burn = %#v", burn.Effects)
	}
}

func TestObservationsOfRefusesIncompleteLedgers(t *testing.T) {
	header := testBlockHeader()
	metadata := paymentMetadata(senderAddress, recipientAddress)

	for _, test := range []struct {
		name    string
		because string
		entry   string
	}{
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

	first := fmt.Sprintf(v1Transaction, senderAddress, recipientAddress, testHash(25), metadata)
	second := fmt.Sprintf(v1Transaction, senderAddress, recipientAddress, testHash(26), metadata)
	if _, err := observationsOf(header, []json.RawMessage{
		json.RawMessage(first), json.RawMessage(second),
	}); err == nil {
		t.Fatal("source accepted a duplicate transaction index")
	}
}

// Streamed in the node's SHAMap order; each keeps its TransactionIndex, by which the writer orders them.
func TestObservationsKeepTheirTransactionIndexInTheNodesOrder(t *testing.T) {
	header := testBlockHeader()
	entry := func(hash string, index int) json.RawMessage {
		meta := fmt.Sprintf(
			`{"TransactionIndex":%d,"TransactionResult":"tesSUCCESS","AffectedNodes":[]}`, index)
		return json.RawMessage(fmt.Sprintf(
			`{"Account":"%s","Fee":"12","TransactionType":"AccountSet","hash":"%s","metaData":%s}`,
			senderAddress, hash, meta))
	}
	observations, err := observationsOf(header, []json.RawMessage{
		entry(testHash(31), 2), entry(testHash(32), 0), entry(testHash(33), 1),
	})
	if err != nil {
		t.Fatalf("parse ledger: %v", err)
	}
	var indexes []uint64
	for _, observation := range observations {
		indexes = append(indexes, observation.TransactionIndex)
	}
	if !reflect.DeepEqual(indexes, []uint64{2, 0, 1}) {
		t.Fatalf("transaction indexes = %v, want the node's order 2, 0, 1", indexes)
	}
}

// The answer a validated rippled ledger holding entries would be, read as the scanner reads it.
func observationsOf(header scan.BlockHeader, entries []json.RawMessage) ([]Observation, error) {
	source := &Source{maxResponseBytes: maxLedgerResponseBytes, maxTransactionBytes: maxTransactionBytes,
		maxTransactions: maxLedgerTransactions}
	var observations []Observation
	_, err := source.readLedger(bytes.NewReader(ledgerAnswer(header, entries)), header.Position,
		func(observation Observation) error {
			observations = append(observations, observation)
			return nil
		})
	return observations, err
}

func ledgerAnswer(header scan.BlockHeader, entries []json.RawMessage) []byte {
	transactions, _ := json.Marshal(entries)
	return fmt.Appendf(nil, `{"result":{"ledger":{"close_time":%d,"closed":true,"ledger_hash":%q,`+
		`"ledger_index":"%d","parent_hash":%q,"transaction_hash":%q,"transactions":%s},"ledger_hash":%q,`+
		`"ledger_index":%d,"status":"success","validated":true}}`,
		header.BlockTime.Unix()-rippleEpochOffset, header.Hash, header.Position, header.ParentHash,
		transactionTree(len(entries)), transactions, header.Hash, header.Position)
}

// The transaction_hash a ledger of count transactions carries: zero only for none.
func transactionTree(count int) string {
	if count == 0 {
		return strings.Repeat("0", 64)
	}
	return strings.Repeat("AB", 32)
}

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

// A cut body used to decode as "unexpected EOF", a malformed node; one past the ceiling is named instead.
func TestAnAnswerPastTheCeilingIsNamedNotReadAsMalformed(t *testing.T) {
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"result":{"status":"success","validated":true,"padding":%q}}`,
			strings.Repeat("x", 4096))
	}))
	t.Cleanup(node.Close)
	source, err := NewSource(SourceConfig{URL: node.URL, Client: node.Client()})
	if err != nil {
		t.Fatal(err)
	}
	if source.maxResponseBytes != 1<<20 || source.maxTransactionBytes != 64<<20 {
		t.Fatalf("the ceilings are %d and %d bytes, want 1 and 64 MiB", source.maxResponseBytes, source.maxTransactionBytes)
	}
	visit := func(Observation) error { return nil }
	if _, err := source.Block(context.Background(), 101, visit); err == nil || errors.Is(err, errResponseTooLarge) {
		t.Fatalf("premise: an answer inside the ceiling is read and refused for what it says, got %v", err)
	}

	// A ledger is streamed, so its ceiling is per value; a header read is held whole.
	source.maxTransactionBytes = 1024
	_, blockErr := source.Block(context.Background(), 101, visit)
	source.maxTransactionBytes, source.maxResponseBytes = maxTransactionBytes, 1024
	_, headerErr := source.Header(context.Background(), 101)
	for name, err := range map[string]error{"ledger": blockErr, "header": headerErr} {
		var named *scan.ReadFailure
		// The shared refusal: wallet history reads ledgers through this source and names it the same way.
		if !errors.As(err, &named) || named.Reason != NodeResponseTooLarge || !errors.Is(err, httpclient.ErrResponseTooLarge) ||
			!strings.Contains(err.Error(), "XRPL_NODE_URL") {
			t.Fatalf("%s: an answer past the ceiling = %v, want the named wait", name, err)
		}
	}
}

// Testnet ledger 20443073: an OfferCreate that won back exactly its fee; the signer's balance held.
func TestAFeePayerWhoseBalanceDidNotMoveIsNotAMissingNode(t *testing.T) {
	const (
		issuer = "rJAboiBdfD4dJJ8AboYwFdHWRH1sfkBtBw"
		taker  = "rGYkKg6S3v8e32dPG1Eg37WEsFbrcw1sSZ"
		txHash = "30F3CD0E2EBD8851F05079D2A17677BCCABFC86AC6B98744DA0BA8AF1369F7CA"
	)
	header := scan.BlockHeader{
		Position:   20443073,
		Hash:       "810CDAA27C5E473BAA5153CF608B5AFFA3E4FD283FEC9B5457FC95A83B46E809",
		ParentHash: "C20BC4652712AC890BE7C4E2B11971A3C681905862BD8A8C52A2E67B30F24751",
		BlockTime:  time.Unix(841729922+rippleEpochOffset, 0).UTC(),
	}
	observations, err := observationsOf(header, []json.RawMessage{json.RawMessage(feeReturnedOfferCreate)})
	if err != nil {
		t.Fatalf("parse the ledger: %v", err)
	}
	if len(observations) != 1 {
		t.Fatalf("observations = %#v", observations)
	}
	observation := observations[0]
	if observation.TxHash != txHash || observation.Account != issuer ||
		observation.FeeDrops != "12" || observation.TransactionIndex != 0 {
		t.Fatalf("observation = %#v", observation)
	}

	decoder, nativeID := testDecoder(t)
	decoded, err := decoder.Decode(observation)
	if err != nil {
		t.Fatalf("decode a fee paid straight back by an offer crossing: %v", err)
	}
	if decoded.RawFee == nil || *decoded.RawFee != "12" || !decoded.Succeeded {
		t.Fatalf("transaction = %#v", decoded)
	}
	// Two events: the crossing paid the signer 12 drops and the fee took them back.
	if len(decoded.Events) != 2 {
		t.Fatalf("events = %#v, want the crossing and the fee", decoded.Events)
	}
	transfer := eventOfKind(t, decoded.Events, EventKindBalanceChange)
	if len(transfer.Effects) != 2 {
		t.Fatalf("crossing effects = %#v, want both sides", transfer.Effects)
	}
	debit := effectFor(t, transfer.Effects, taker)
	if debit.RawAmount != "-12" || debit.ChainAssetID != nativeID ||
		debit.Kind != models.ChainEffectKindBalanceDelta {
		t.Fatalf("taker debit = %#v", debit)
	}
	credit := effectFor(t, transfer.Effects, issuer)
	if credit.RawAmount != "12" || credit.ChainAssetID != nativeID ||
		credit.Kind != models.ChainEffectKindBalanceDelta {
		t.Fatalf("signer credit = %#v", credit)
	}
	burnEvent := eventOfKind(t, decoded.Events, EventKindTransactionFee)
	if len(burnEvent.Effects) != 1 {
		t.Fatalf("fee effects = %#v, want the payer's burn alone", burnEvent.Effects)
	}
	burn := burnEvent.Effects[0]
	if burn.Address != issuer || burn.RawAmount != "-12" ||
		burn.ChainAssetID != nativeID || burn.Kind != models.ChainEffectKindFee {
		t.Fatalf("fee burn = %#v", burn)
	}
	kept := new(big.Int)
	for _, event := range decoded.Events {
		for _, effect := range event.Effects {
			if effect.Address != issuer {
				continue
			}
			drops, ok := new(big.Int).SetString(effect.RawAmount, 10)
			if !ok {
				t.Fatalf("effect raw amount %q is not drops", effect.RawAmount)
			}
			kept.Add(kept, drops)
		}
	}
	if kept.Sign() != 0 {
		t.Fatalf("the signer's effects sum to %s drops, want the balance it really kept", kept)
	}
}

// Testnet transaction 30F3CD0E..., as rippled (v1 layout) expands it in ledger 20443073, at TransactionIndex 0 for 2:
// read alone, a ledger lists its transactions from 0.
const feeReturnedOfferCreate = `{
 "Account": "rJAboiBdfD4dJJ8AboYwFdHWRH1sfkBtBw",
 "Fee": "12",
 "Flags": 0,
 "LastLedgerSequence": 20443091,
 "Sequence": 20443065,
 "SigningPubKey": "ED8E3DCE6846EB74C0A81C73FBABD95218F03B3025A6991F711B583DB3139D3805",
 "TakerGets": {
  "currency": "USD",
  "issuer": "rJAboiBdfD4dJJ8AboYwFdHWRH1sfkBtBw",
  "value": "1"
 },
 "TakerPays": "12",
 "TransactionType": "OfferCreate",
 "TxnSignature": "C91D8ACF0A94D3DEA2D327C1718C653DADE220EF1CD531924CF26A091CC513AE93B7B0B59EC1FD25C418981F9506CF6A903C93C1D3587691ED0BD53A656BFA07",
 "hash": "30F3CD0E2EBD8851F05079D2A17677BCCABFC86AC6B98744DA0BA8AF1369F7CA",
 "metaData": {
  "AffectedNodes": [
   {
    "ModifiedNode": {
     "FinalFields": {
      "Balance": {
       "currency": "USD",
       "issuer": "rrrrrrrrrrrrrrrrrrrrBZbvji",
       "value": "1"
      },
      "Flags": 2162688,
      "HighLimit": {
       "currency": "USD",
       "issuer": "rJAboiBdfD4dJJ8AboYwFdHWRH1sfkBtBw",
       "value": "0"
      },
      "HighNode": "0",
      "LowLimit": {
       "currency": "USD",
       "issuer": "rGYkKg6S3v8e32dPG1Eg37WEsFbrcw1sSZ",
       "value": "1000"
      },
      "LowNode": "0"
     },
     "LedgerEntryType": "RippleState",
     "LedgerIndex": "29E36BFDDB30505183501C926BD18D1507DD7D7509B65A2AFE8B49943D9ED4FE",
     "PreviousFields": {
      "Balance": {
       "currency": "USD",
       "issuer": "rrrrrrrrrrrrrrrrrrrrBZbvji",
       "value": "0"
      }
     },
     "PreviousTxnID": "CDA6C31A10CABBF270E9EE584602E1D80768A76CE4AFDF204947476BBE720D5A",
     "PreviousTxnLgrSeq": 20443069
    }
   },
   {
    "ModifiedNode": {
     "FinalFields": {
      "Flags": 0,
      "Owner": "rGYkKg6S3v8e32dPG1Eg37WEsFbrcw1sSZ",
      "RootIndex": "31A94100532E139E2F223D0363C2EAC0863B03199FBCA4E3C8C0EF9B60DFEE64"
     },
     "LedgerEntryType": "DirectoryNode",
     "LedgerIndex": "31A94100532E139E2F223D0363C2EAC0863B03199FBCA4E3C8C0EF9B60DFEE64",
     "PreviousTxnID": "EB41B34FAE97E017E31792BA41CA31E5A8C2032669B9B7A95231307978C3146B",
     "PreviousTxnLgrSeq": 20443071
    }
   },
   {
    "DeletedNode": {
     "FinalFields": {
      "ExchangeRate": "531d9b1f5d20d556",
      "Flags": 0,
      "PreviousTxnID": "EB41B34FAE97E017E31792BA41CA31E5A8C2032669B9B7A95231307978C3146B",
      "PreviousTxnLgrSeq": 20443071,
      "RootIndex": "585D9EB4948FAF49FC5A6098605C1399B49E625BB75AB26C531D9B1F5D20D556",
      "TakerGetsCurrency": "0000000000000000000000000000000000000000",
      "TakerGetsIssuer": "0000000000000000000000000000000000000000",
      "TakerPaysCurrency": "0000000000000000000000005553440000000000",
      "TakerPaysIssuer": "C4CDA80253624126E0CF55A7218CF8B1431A673A"
     },
     "LedgerEntryType": "DirectoryNode",
     "LedgerIndex": "585D9EB4948FAF49FC5A6098605C1399B49E625BB75AB26C531D9B1F5D20D556"
    }
   },
   {
    "DeletedNode": {
     "FinalFields": {
      "Account": "rGYkKg6S3v8e32dPG1Eg37WEsFbrcw1sSZ",
      "BookDirectory": "585D9EB4948FAF49FC5A6098605C1399B49E625BB75AB26C531D9B1F5D20D556",
      "BookNode": "0",
      "Flags": 0,
      "OwnerNode": "0",
      "PreviousTxnID": "EB41B34FAE97E017E31792BA41CA31E5A8C2032669B9B7A95231307978C3146B",
      "PreviousTxnLgrSeq": 20443071,
      "Sequence": 20443068,
      "TakerGets": "0",
      "TakerPays": {
       "currency": "USD",
       "issuer": "rJAboiBdfD4dJJ8AboYwFdHWRH1sfkBtBw",
       "value": "0"
      }
     },
     "LedgerEntryType": "Offer",
     "LedgerIndex": "5A629CAC622B7C0302DAC3CCECA4950956D3ABC27F2E82491849800AB9B685E9",
     "PreviousFields": {
      "TakerGets": "12",
      "TakerPays": {
       "currency": "USD",
       "issuer": "rJAboiBdfD4dJJ8AboYwFdHWRH1sfkBtBw",
       "value": "1"
      }
     }
    }
   },
   {
    "ModifiedNode": {
     "FinalFields": {
      "Account": "rJAboiBdfD4dJJ8AboYwFdHWRH1sfkBtBw",
      "Balance": "100000000",
      "Flags": 0,
      "OwnerCount": 0,
      "Sequence": 20443066
     },
     "LedgerEntryType": "AccountRoot",
     "LedgerIndex": "60F8747E39518E843706E0ABB324C44FD21941DB0C09B02C673FBF1504C02A04",
     "PreviousFields": {
      "Sequence": 20443065
     },
     "PreviousTxnID": "CDA6C31A10CABBF270E9EE584602E1D80768A76CE4AFDF204947476BBE720D5A",
     "PreviousTxnLgrSeq": 20443069
    }
   },
   {
    "ModifiedNode": {
     "FinalFields": {
      "Account": "rGYkKg6S3v8e32dPG1Eg37WEsFbrcw1sSZ",
      "Balance": "99999964",
      "Flags": 0,
      "OwnerCount": 1,
      "Sequence": 20443069
     },
     "LedgerEntryType": "AccountRoot",
     "LedgerIndex": "81C515E678F61EE3EA0F220925EB00435FD7112CB8FD32CE75A77056C9FDAE83",
     "PreviousFields": {
      "Balance": "99999976",
      "OwnerCount": 2
     },
     "PreviousTxnID": "EB41B34FAE97E017E31792BA41CA31E5A8C2032669B9B7A95231307978C3146B",
     "PreviousTxnLgrSeq": 20443071
    }
   }
  ],
  "TransactionIndex": 0,
  "TransactionResult": "tesSUCCESS"
 }
}`
