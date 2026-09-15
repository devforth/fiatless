package xrpl

import (
	"encoding/json"
	"fmt"
	"math/big"
	"reflect"
	"strings"
	"testing"
	"time"

	"fiatless/internal/chainsync/scan"
	"fiatless/internal/models"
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
	if len(decoded.Events) != 2 {
		t.Fatalf("decoded events = %#v, want the balance change and the fee", decoded.Events)
	}
	transfer := eventOfKind(t, decoded.Events, EventKindBalanceChange)
	if len(transfer.Effects) != 2 {
		t.Fatalf("decoded effects = %#v", transfer.Effects)
	}
	// The transfer alone: the 12-drop fee is the sibling event's, and together
	// they are the 1000012 drops that left the sender.
	if effectFor(t, transfer.Effects, senderAddress).RawAmount != "-1000000" {
		t.Fatalf("sender debit = %#v", transfer.Effects)
	}
	burn := eventOfKind(t, decoded.Events, EventKindTransactionFee)
	if len(burn.Effects) != 1 || burn.Effects[0].Address != senderAddress ||
		burn.Effects[0].RawAmount != "-12" {
		t.Fatalf("fee burn = %#v", burn.Effects)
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

// TestAFeePayerWhoseBalanceDidNotMoveIsNotAMissingNode pins XRPL testnet
// ledger 20443073, transaction 30F3CD0E...: an OfferCreate by rJAboiBd... that
// crossed a resting bid and took back exactly its 12-drop fee, so the signer's
// XRP balance ended where it started. rippled lists only the fields a
// transaction changed in PreviousFields, so the signer's AccountRoot carries a
// final Balance and no previous one. The decoder read that as "the fee payer's
// delta is missing" and refused the whole ledger. No delta reported IS no
// delta: the node is present, the fee is recorded from the Fee field, and the
// only XRP that moved is the counterparty's 12 drops.
func TestAFeePayerWhoseBalanceDidNotMoveIsNotAMissingNode(t *testing.T) {
	const (
		issuer = "rJAboiBdfD4dJJ8AboYwFdHWRH1sfkBtBw"
		taker  = "rGYkKg6S3v8e32dPG1Eg37WEsFbrcw1sSZ"
		txHash = "30F3CD0E2EBD8851F05079D2A17677BCCABFC86AC6B98744DA0BA8AF1369F7CA"
	)
	header := scan.BlockHeader{
		Position:   20443073,
		Hash:       "0x810cdaa27c5e473baa5153cf608b5affa3e4fd283fec9b5457fc95a83b46e809",
		ParentHash: "0xc20bc4652712ac890be7c4e2b11971a3c681905862bd8a8c52a2e67b30f24751",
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
		observation.FeeDrops != "12" || observation.TransactionIndex != 2 {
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
	// Two events, because two things happened: the crossing paid the signer 12
	// drops and the fee took them straight back. Reporting only the net, as this
	// decoder used to, hid a real movement in both directions and left the
	// consolidation settlement with no network_fee posting to charge its hold
	// against. The signer's AccountRoot still ends where it started, and the
	// sum below is what says so.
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
	// Across both events, everything attributed to the signer sums to nothing,
	// which is exactly what its AccountRoot reported.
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

// feeReturnedOfferCreate is testnet transaction 30F3CD0E... exactly as rippled
// (API v1 layout) expands it inside ledger 20443073.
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
  "TransactionIndex": 2,
  "TransactionResult": "tesSUCCESS"
 }
}`
