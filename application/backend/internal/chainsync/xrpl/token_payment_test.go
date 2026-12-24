package xrpl

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

const (
	payerFeeOnly = `{"ModifiedNode":{"LedgerEntryType":"AccountRoot","FinalFields":{"Account":"%s","Balance":"99999988"},` +
		`"PreviousFields":{"Balance":"100000000"}}}`
	tokenPayment = `{"Account":%q,"Destination":%q,"Fee":"12","TransactionType":"Payment","hash":"%064X",` +
		`"Amount":{"currency":"USD","issuer":%q,"value":"3"},` +
		`"metaData":{"TransactionIndex":0,"TransactionResult":"tesSUCCESS","AffectedNodes":[%s]}}`
)

// A trust line moves no XRP, so nothing in it may stop the scanner: its currency, its sides and its numbers are
// whatever a stranger opened it with. The payer's XRP fee is the only movement of a token payment.
func TestATokenPaymentPostsItsFeeAlone(t *testing.T) {
	decoder, native := testDecoder(t)
	line := func(currency, value, low, high string) string {
		return fmt.Sprintf(`{"ModifiedNode":{"LedgerEntryType":"RippleState","FinalFields":{"Balance":`+
			`{"currency":%q,"issuer":"rrrrrrrrrrrrrrrrrrrrBZbvji","value":%q},"LowLimit":%s,"HighLimit":%s},`+
			`"PreviousFields":{"Balance":{"currency":%q,"issuer":"rrrrrrrrrrrrrrrrrrrrBZbvji","value":"1"}}}}`,
			currency, value, low, high, currency)
	}
	side := func(account string) string {
		return fmt.Sprintf(`{"currency":"USD","issuer":%q,"value":"0"}`, account)
	}
	sender, issuer := side(senderAddress), side(issuerAddress)
	for name, node := range map[string]string{
		"a readable line":           line("USD", "4", sender, issuer),
		"a reserved currency":       line("0000000000000001000000005553440000000000", "4", sender, issuer),
		"the hex spelling of XRP":   line("0000000000000000000000005852500000000000", "4", sender, issuer),
		"a currency of no length":   line("USDT", "4", sender, issuer),
		"seventeen digits":          line("USD", "1234567890123456.7", sender, issuer),
		"a value that is no value":  line("USD", "many", sender, issuer),
		"an unreadable side":        line("USD", "4", side("nobody"), issuer),
		"a side of another type":    line("USD", "4", `"nobody"`, `7`),
		"no side at all":            line("USD", "4", `null`, `null`),
		"a balance of a number":     `{"ModifiedNode":{"LedgerEntryType":"RippleState","FinalFields":{"Balance":4}}}`,
		"a new line without fields": `{"CreatedNode":{"LedgerEntryType":"RippleState"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			payer := fmt.Sprintf(payerFeeOnly, senderAddress)
			observations, err := observationsOf(testBlockHeader(), []json.RawMessage{json.RawMessage(fmt.Sprintf(tokenPayment,
				senderAddress, recipientAddress, 9, issuerAddress, payer+","+node))})
			if err != nil || len(observations) != 1 {
				t.Fatalf("read %d observations: %v", len(observations), err)
			}
			decoded, err := decoder.Decode(observations[0])
			if err != nil {
				t.Fatalf("a token payment stopped the scanner: %v", err)
			}
			if len(decoded.Events) != 1 || len(decoded.Events[0].Effects) != 1 {
				t.Fatalf("events = %#v, want the fee alone", decoded.Events)
			}
			if fee := decoded.Events[0].Effects[0]; decoded.Events[0].EventKind != EventKindTransactionFee ||
				fee.Address != senderAddress || fee.RawAmount != "-12" || fee.ChainAssetID != native {
				t.Fatalf("effect = %#v, want the payer's 12 drops", fee)
			}
		})
	}
}

// A trust line beside it does not stand in for the payer's missing fee debit.
func TestATrustLineDoesNotVouchForAMissingFeeDebit(t *testing.T) {
	decoder, _ := testDecoder(t)
	destination := recipientAddress
	_, err := decoder.Decode(Observation{
		TxHash: testHash(7), LedgerHash: testHash(8), LedgerIndex: 90_000_100,
		TransactionIndex: 1, Account: senderAddress, Destination: &destination,
		TransactionType: "Payment", FeeDrops: "12", TransactionResult: ResultSuccess,
		AffectedNodes: []AffectedNode{{EntryType: "RippleState", Account: senderAddress, Balance: new("99999988"),
			PreviousBalance: new("100000000")}},
	})
	if err == nil || !strings.Contains(err.Error(), "records no balance change") {
		t.Fatalf("a trust line stood in for the payer's fee debit, got %v", err)
	}
}
