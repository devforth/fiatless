package xrpl

import (
	"bytes"
	"encoding/json"
	"fmt"
	"testing"
)

// Read ahead of the scanner, a panic in reading or decoding a node's ledger kills the whole process, so no answer may
// raise one. testdata holds round 29's crasher, an Account of invalid UTF-8.
func FuzzALedgerAnswerNeverPanics(f *testing.F) {
	header := testBlockHeader()
	metadata := paymentMetadata(senderAddress, recipientAddress)
	f.Add(ledgerAnswer(header, []json.RawMessage{json.RawMessage(fmt.Sprintf(
		v1Transaction, senderAddress, recipientAddress, testHash(21), metadata))}))
	f.Add(ledgerAnswer(header, []json.RawMessage{json.RawMessage(fmt.Sprintf(
		v2Transaction, testHash(22), senderAddress, recipientAddress, metadata))}))
	f.Add(ledgerAnswer(header, []json.RawMessage{json.RawMessage(feeReturnedOfferCreate)}))
	decoder, err := NewDecoder(Asset{ChainAssetID: [16]byte{1}},
		IssuedAsset{ChainAssetID: [16]byte{2}, Currency: "USD", Issuer: "rJAboiBdfD4dJJ8AboYwFdHWRH1sfkBtBw"})
	if err != nil {
		f.Fatal(err)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		source := &Source{maxResponseBytes: maxLedgerResponseBytes, maxTransactionBytes: maxTransactionBytes,
			maxTransactions: maxLedgerTransactions}
		_, _ = source.readLedger(bytes.NewReader(data), header.Position, func(observation Observation) error {
			_, _ = decoder.Decode(observation)
			return nil
		})
	})
}
