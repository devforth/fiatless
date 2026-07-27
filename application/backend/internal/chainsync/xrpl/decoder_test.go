package xrpl

import (
	"encoding/hex"
	"errors"
	"strings"
	"testing"

	"fiatless/internal/chainsync/scan"
	"fiatless/internal/models"

	addresscodec "github.com/Peersyst/xrpl-go/address-codec"
	"github.com/google/uuid"
)

// Addresses are derived rather than pasted so every one carries a real
// base58check checksum on the ripple alphabet; a hand-typed literal that failed
// validation would look like a decoder bug.
var (
	senderAddress    = mustTestAddress(0x01)
	recipientAddress = mustTestAddress(0x02)
	issuerAddress    = mustTestAddress(0x03)
)

func mustTestAddress(seed byte) string {
	accountID := make([]byte, 20)
	accountID[19] = seed
	address, err := addresscodec.EncodeAccountIDToClassicAddress(accountID)
	if err != nil {
		panic(err)
	}
	return address
}

// testHash mimics rippled, which returns hashes as UPPERCASE bare hex.
func testHash(seed byte) string {
	raw := make([]byte, 32)
	raw[31] = seed
	return strings.ToUpper(hex.EncodeToString(raw))
}

func canonicalHash(seed byte) string {
	return "0x" + strings.ToLower(testHash(seed))
}

func testDecoder(t *testing.T) (*Decoder, uuid.UUID) {
	t.Helper()
	nativeID := uuid.New()
	decoder, err := NewDecoder(Asset{ChainAssetID: nativeID})
	if err != nil {
		t.Fatalf("new XRPL decoder: %v", err)
	}
	return decoder, nativeID
}

func drops(value string) *string { return &value }

func accountRoot(account string, previous, final string) AffectedNode {
	return AffectedNode{
		EntryType:       EntryTypeAccountRoot,
		Account:         account,
		Balance:         drops(final),
		PreviousBalance: drops(previous),
	}
}

func effectFor(t *testing.T, effects []scan.Effect, address string) scan.Effect {
	t.Helper()
	for _, effect := range effects {
		if effect.Address == address {
			return effect
		}
	}
	t.Fatalf("no effect for %s in %#v", address, effects)
	return scan.Effect{}
}

// TestDecodePaymentDebitsSenderIncludingFee proves the core money shape and the
// rule that separates XRPL from the account-model decoders: the sender's debit
// is amount PLUS fee because that is what left the account, and there is no
// second fee effect that would post the same drops twice.
func TestDecodePaymentDebitsSenderIncludingFee(t *testing.T) {
	decoder, nativeID := testDecoder(t)
	destination := recipientAddress
	decoded, err := decoder.Decode(Observation{
		TxHash: testHash(1), LedgerHash: testHash(2), LedgerIndex: 90_000_000,
		TransactionIndex: 3, Account: senderAddress, Destination: &destination,
		TransactionType: "Payment", FeeDrops: "12", TransactionResult: ResultSuccess,
		AffectedNodes: []AffectedNode{
			accountRoot(senderAddress, "100000000", "98999988"),
			accountRoot(recipientAddress, "20000000", "21000000"),
		},
	})
	if err != nil {
		t.Fatalf("decode payment: %v", err)
	}
	if decoded.TxHash != canonicalHash(1) || decoded.BlockHash != canonicalHash(2) {
		t.Fatalf("hashes = %s / %s", decoded.TxHash, decoded.BlockHash)
	}
	if !decoded.Succeeded || decoded.SenderAddress != senderAddress ||
		decoded.RecipientAddress == nil || *decoded.RecipientAddress != recipientAddress {
		t.Fatalf("transaction identity = %#v", decoded)
	}
	if len(decoded.Events) != 1 || decoded.Events[0].EventKind != EventKindBalanceChange {
		t.Fatalf("events = %#v", decoded.Events)
	}
	event := decoded.Events[0]
	if event.EventKey != "xrpl:"+canonicalHash(1) || event.TxID != canonicalHash(1) {
		t.Fatalf("event identity = %#v", event)
	}
	// Exactly two: the fee is inside the sender's delta, never a third effect.
	if len(event.Effects) != 2 {
		t.Fatalf("effects = %d, want debit + credit only", len(event.Effects))
	}

	debit := effectFor(t, event.Effects, senderAddress)
	credit := effectFor(t, event.Effects, recipientAddress)
	if debit.RawAmount != "-1000012" || credit.RawAmount != "1000000" {
		t.Fatalf("raw drops = %s / %s", debit.RawAmount, credit.RawAmount)
	}
	// 6 decimals: 1000012 drops is 1.000012 XRP.
	if debit.Amount.String() != "-1.000012" || credit.Amount.String() != "1" {
		t.Fatalf("display amounts = %s / %s", debit.Amount.String(), credit.Amount.String())
	}
	if debit.Kind != models.ChainEffectKindBalanceDelta ||
		credit.Kind != models.ChainEffectKindBalanceDelta {
		t.Fatalf("effect kinds = %s / %s", debit.Kind, credit.Kind)
	}
	if debit.ChainAssetID != nativeID || credit.ChainAssetID != nativeID {
		t.Fatal("payment used a non-native asset")
	}
	if debit.EffectKey != "account:"+senderAddress || credit.EffectKey != "account:"+recipientAddress {
		t.Fatalf("effect keys = %s / %s", debit.EffectKey, credit.EffectKey)
	}
	if decoded.RawFee == nil || *decoded.RawFee != "12" ||
		decoded.Fee == nil || decoded.Fee.String() != "0.000012" {
		t.Fatalf("transaction fee = %v", decoded.RawFee)
	}

	// EffectIndex must follow one canonical order so the same transaction read
	// from a second node cannot produce a different content digest.
	for index, effect := range event.Effects {
		if effect.EffectIndex != index {
			t.Fatalf("effect %d carries index %d", index, effect.EffectIndex)
		}
		if index > 0 && event.Effects[index-1].Address >= effect.Address {
			t.Fatalf("effects are not ordered by address: %#v", event.Effects)
		}
	}
}

// TestDecodeFailedTransactionPostsOnlyTheFee proves XRPL's distinctive rule: a
// tec-class failure is still in the ledger and still burns its fee, and that
// lone debit is a network fee rather than a transfer.
func TestDecodeFailedTransactionPostsOnlyTheFee(t *testing.T) {
	decoder, _ := testDecoder(t)
	destination := recipientAddress
	decoded, err := decoder.Decode(Observation{
		TxHash: testHash(4), LedgerHash: testHash(5), LedgerIndex: 90_000_001,
		TransactionIndex: 0, Account: senderAddress, Destination: &destination,
		TransactionType: "Payment", FeeDrops: "12",
		TransactionResult: "tecUNFUNDED_PAYMENT",
		AffectedNodes: []AffectedNode{
			accountRoot(senderAddress, "100000000", "99999988"),
		},
	})
	if err != nil {
		t.Fatalf("decode failed transaction: %v", err)
	}
	if decoded.Succeeded {
		t.Fatal("a tec result decoded as success")
	}
	if len(decoded.Events) != 1 || len(decoded.Events[0].Effects) != 1 {
		t.Fatalf("events = %#v", decoded.Events)
	}
	burn := decoded.Events[0].Effects[0]
	if burn.Kind != models.ChainEffectKindFee || burn.RawAmount != "-12" ||
		burn.Address != senderAddress {
		t.Fatalf("fee burn = %#v", burn)
	}
}

// TestDecodeIgnoresIssuedCurrencyNodes proves the XRP-only ceiling is a filter
// rather than a parse failure: a trust-line movement is skipped while the XRP
// that really left the account is still posted.
func TestDecodeIgnoresIssuedCurrencyNodes(t *testing.T) {
	decoder, _ := testDecoder(t)
	decoded, err := decoder.Decode(Observation{
		TxHash: testHash(6), LedgerHash: testHash(7), LedgerIndex: 90_000_002,
		Account: senderAddress, TransactionType: "Payment", FeeDrops: "12",
		TransactionResult: ResultSuccess,
		AffectedNodes: []AffectedNode{
			// A RippleState node: the Source reports no drops because its Balance
			// is a {currency,issuer,value} object, not an XRP string.
			{EntryType: "RippleState", Account: issuerAddress},
			// A DirectoryNode carries no balance at all.
			{EntryType: "DirectoryNode"},
			accountRoot(senderAddress, "100000000", "99999988"),
		},
	})
	if err != nil {
		t.Fatalf("decode issued-currency payment: %v", err)
	}
	if len(decoded.Events) != 1 || len(decoded.Events[0].Effects) != 1 {
		t.Fatalf("events = %#v", decoded.Events)
	}
	if decoded.Events[0].Effects[0].Address != senderAddress {
		t.Fatalf("effect = %#v", decoded.Events[0].Effects[0])
	}
}

// TestDecodeCreatedAccountRootCreditsWholeBalance proves a funded-into-existence
// account is credited its entire opening balance. A created entry has no
// PreviousFields, and reading that as "balance unchanged" would lose the whole
// deposit that created the account.
func TestDecodeCreatedAccountRootCreditsWholeBalance(t *testing.T) {
	decoder, _ := testDecoder(t)
	destination := recipientAddress
	decoded, err := decoder.Decode(Observation{
		TxHash: testHash(8), LedgerHash: testHash(9), LedgerIndex: 90_000_003,
		Account: senderAddress, Destination: &destination,
		TransactionType: "Payment", FeeDrops: "12", TransactionResult: ResultSuccess,
		AffectedNodes: []AffectedNode{
			{
				EntryType: EntryTypeAccountRoot, Created: true,
				Account: recipientAddress, Balance: drops("10000000"),
			},
			accountRoot(senderAddress, "100000000", "89999988"),
		},
	})
	if err != nil {
		t.Fatalf("decode account creation: %v", err)
	}
	credit := effectFor(t, decoded.Events[0].Effects, recipientAddress)
	if credit.RawAmount != "10000000" || credit.Amount.String() != "10" {
		t.Fatalf("created account credit = %#v", credit)
	}
}

// TestDecodePseudoTransactionProducesNoEvents proves flag ledgers do not halt
// the scanner. EnableAmendment and friends are signed by ACCOUNT_ZERO, charge
// nothing, and move nothing; refusing them would stall ingestion roughly every
// fifteen minutes.
func TestDecodePseudoTransactionProducesNoEvents(t *testing.T) {
	decoder, _ := testDecoder(t)
	accountZero := mustTestAddress(0x00)
	decoded, err := decoder.Decode(Observation{
		TxHash: testHash(10), LedgerHash: testHash(11), LedgerIndex: 90_000_004,
		Account: accountZero, TransactionType: "EnableAmendment", FeeDrops: "0",
		TransactionResult: ResultSuccess,
	})
	if err != nil {
		t.Fatalf("decode pseudo-transaction: %v", err)
	}
	if len(decoded.Events) != 0 {
		t.Fatalf("pseudo-transaction produced %d events", len(decoded.Events))
	}
}

// TestNormalizeAddressNeverFoldsCase pins convention 2. Classic addresses are
// base58check on a case-significant alphabet, so a folded address is a string
// no valid account equals and every predicate over it matches nothing.
func TestNormalizeAddressNeverFoldsCase(t *testing.T) {
	canonical, err := normalizeAddress("sender", senderAddress)
	if err != nil || canonical != senderAddress {
		t.Fatalf("canonical round trip = %q, %v", canonical, err)
	}
	folded := strings.ToLower(senderAddress)
	if folded == senderAddress {
		t.Fatalf("test address %q has no case to fold", senderAddress)
	}
	if _, err := normalizeAddress("sender", folded); !errors.Is(err, ErrInvalidObservation) {
		t.Fatalf("case-folded address was accepted: %v", err)
	}
}

// TestDecodeRejectsInconsistentObservations pins the refusals. Each of these
// would otherwise write a wrong or unattributable amount into the ledger.
func TestDecodeRejectsInconsistentObservations(t *testing.T) {
	decoder, _ := testDecoder(t)
	destination := recipientAddress
	base := Observation{
		TxHash: testHash(12), LedgerHash: testHash(13), LedgerIndex: 90_000_005,
		TransactionIndex: 1, Account: senderAddress, Destination: &destination,
		TransactionType: "Payment", FeeDrops: "12", TransactionResult: ResultSuccess,
		AffectedNodes: []AffectedNode{
			accountRoot(senderAddress, "100000000", "98999988"),
			accountRoot(recipientAddress, "20000000", "21000000"),
		},
	}

	// because pins WHICH refusal fired. "The decoder returned an error" passes on
	// a typo that rejects for an unrelated reason, and a negative test that can
	// pass for the wrong reason is not a test.
	for _, test := range []struct {
		name    string
		because string
		mutate  func(*Observation)
	}{
		{"zero transaction hash", "zero hash",
			func(o *Observation) { o.TxHash = strings.Repeat("0", 64) }},
		{"short transaction hash", "want 64",
			func(o *Observation) { o.TxHash = "ABCD" }},
		{"non-hex ledger hash", "not hexadecimal",
			func(o *Observation) { o.LedgerHash = strings.Repeat("Z", 64) }},
		{"missing transaction result", "transaction result is required",
			func(o *Observation) { o.TransactionResult = "" }},
		{"unparsable sender", "sender classic address",
			func(o *Observation) { o.Account = "not-an-address" }},
		{"case-folded sender", "sender",
			func(o *Observation) { o.Account = strings.ToLower(senderAddress) }},
		{"unparsable destination", "destination classic address", func(o *Observation) {
			bad := "rNotAnAddress"
			o.Destination = &bad
		}},
		{"signed fee", "unsigned integer", func(o *Observation) { o.FeeDrops = "-12" }},
		{"leading-zero fee", "leading zeros", func(o *Observation) { o.FeeDrops = "0012" }},
		{"non-numeric fee", "base-10 integer", func(o *Observation) { o.FeeDrops = "1e3" }},
		{"negative balance", "unsigned integer", func(o *Observation) {
			o.AffectedNodes[0].Balance = drops("-1")
		}},
		{"balance beyond the supply", "total XRP supply", func(o *Observation) {
			o.AffectedNodes[0].Balance = drops("100000000000000001")
		}},
		{"unparsable affected account", "classic address", func(o *Observation) {
			o.AffectedNodes[0].Account = "rubbish"
		}},
		{"one account in two nodes", "two affected nodes", func(o *Observation) {
			o.AffectedNodes = append(o.AffectedNodes, accountRoot(senderAddress, "1", "2"))
		}},
		{"fee charged with no balance change", "records no balance change for it",
			func(o *Observation) { o.AffectedNodes = nil }},
	} {
		t.Run(test.name, func(t *testing.T) {
			observation := base
			observation.Destination = &destination
			observation.AffectedNodes = append([]AffectedNode(nil), base.AffectedNodes...)
			test.mutate(&observation)
			_, err := decoder.Decode(observation)
			if err == nil {
				t.Fatal("decoder accepted an inconsistent observation")
			}
			if !errors.Is(err, ErrInvalidObservation) {
				t.Fatalf("error = %v, want ErrInvalidObservation", err)
			}
			if !strings.Contains(err.Error(), test.because) {
				t.Fatalf("error = %q, want it to name %q", err, test.because)
			}
		})
	}
}

func TestNewDecoderRequiresNativeAsset(t *testing.T) {
	if _, err := NewDecoder(Asset{}); !errors.Is(err, ErrInvalidConfiguration) {
		t.Fatalf("missing native asset error = %v", err)
	}
	var uninitialized *Decoder
	if _, err := uninitialized.Decode(Observation{}); !errors.Is(err, ErrInvalidConfiguration) {
		t.Fatalf("nil decoder error = %v", err)
	}
}

// TestAMissingFeePayerDebitIsRefusedEvenWhenOthersMoved is the regression test
// for a guard that was far too weak.
//
// The check used to be `len(effects) == 0 && fee > 0`, so it fired only when
// NOTHING moved. A transaction where some OTHER account's delta was recorded but
// the signer's own was missing passed silently — and every XRPL transaction
// charges its fee to the signer, so that absence means the metadata we decoded
// is incomplete. Committing it records everyone else's movement while quietly
// losing the payer's.
func TestAMissingFeePayerDebitIsRefusedEvenWhenOthersMoved(t *testing.T) {
	decoder, _ := testDecoder(t)
	destination := recipientAddress
	observation := Observation{
		TxHash: testHash(12), LedgerHash: testHash(13), LedgerIndex: 90_000_005,
		TransactionIndex: 1, Account: senderAddress, Destination: &destination,
		TransactionType: "Payment", FeeDrops: "12", TransactionResult: ResultSuccess,
		AffectedNodes: []AffectedNode{
			accountRoot(senderAddress, "100000000", "98999988"),
			accountRoot(recipientAddress, "20000000", "21000000"),
		},
	}
	// Drop ONLY the sender's affected node, leaving the destination's in place.
	// The old guard saw a non-empty effect list and accepted this.
	kept := make([]AffectedNode, 0, len(observation.AffectedNodes))
	for _, node := range observation.AffectedNodes {
		if node.Account == observation.Account {
			continue
		}
		kept = append(kept, node)
	}
	if len(kept) == len(observation.AffectedNodes) {
		t.Fatal("the fixture has no node for the fee payer, so this proves nothing")
	}
	if len(kept) == 0 {
		t.Fatal("the fixture left no other movement, so this is the old empty case")
	}
	observation.AffectedNodes = kept

	_, err := decoder.Decode(observation)
	if err == nil {
		t.Fatal("a transaction charging a fee with no payer debit was accepted")
	}
	if !strings.Contains(err.Error(), "records no balance change for it") {
		t.Fatalf("refused for an unrelated reason: %v", err)
	}
}
