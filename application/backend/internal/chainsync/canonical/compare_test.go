package canonical

import (
	"testing"

	"github.com/google/uuid"

	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"
)

func amount(t *testing.T, text string) ledger.ExactAmount {
	t.Helper()
	parsed, err := ledger.ParseExactAmount(text)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

// The halt's text is the only record of what changed: each field that makes two answers differ is the one named, with
// both values, and two spellings of one amount or one metadata name nothing.
func TestAConflictNamesTheFieldThatDiffers(t *testing.T) {
	transactionID, assetID, otherID := uuid.New(), uuid.New(), uuid.New()
	storedEvent := models.ChainEvent{ChainTransactionID: &transactionID, EventKey: "key", TxID: "tx", EventKind: "transfer",
		Metadata: []byte(`{"a":1, "b":2}`)}
	var storedEffects []models.ChainEffect
	storedEffects = append(storedEffects, models.ChainEffect{EffectKey: "to", EffectIndex: 1, ChainAssetID: assetID,
		Address: "0xaa", Amount: amount(t, "2.00"), RawAmount: "200", Kind: models.ChainEffectKindBalanceDelta})
	transaction := models.ChainTransaction{ID: transactionID}
	for _, test := range []struct {
		change func(*Event)
		want   difference
	}{
		{func(e *Event) { e.TxID = "other" }, difference{"tx_id", "tx", "other"}},
		{func(e *Event) { e.EventKind = "fee" }, difference{"event_kind", "transfer", "fee"}},
		{func(e *Event) { e.Metadata = []byte(`{"a":1}`) }, difference{"metadata", `{"a":1,"b":2}`, `{"a":1}`}},
		{func(e *Event) { e.Effects[0].EffectKey = "from" }, difference{"effect to effect_key", "to", "from"}},
		{func(e *Event) { e.Effects[0].EffectIndex = 3 }, difference{"effect to effect_index", "1", "3"}},
		{func(e *Event) { e.Effects[0].ChainAssetID = otherID },
			difference{"effect to chain_asset_id", assetID.String(), otherID.String()}},
		{func(e *Event) { e.Effects[0].Address = "0xbb" }, difference{"effect to address", "0xaa", "0xbb"}},
		{func(e *Event) { e.Effects[0].Amount = amount(t, "9") }, difference{"effect to amount", "2", "9"}},
		{func(e *Event) { e.Effects[0].RawAmount = "900" }, difference{"effect to raw_amount", "200", "900"}},
		{func(e *Event) { e.Effects[0].Kind = models.ChainEffectKindFee }, difference{"effect to kind",
			string(models.ChainEffectKindBalanceDelta), string(models.ChainEffectKindFee)}},
		{func(e *Event) { e.Effects[0].Metadata = []byte(`{"n":1}`) }, difference{"effect to metadata", "{}", `{"n":1}`}},
		{func(e *Event) { e.Effects = nil }, difference{"effect count", "1", "0"}},
	} {
		incoming := Event{EventKey: "key", TxID: "tx", EventKind: "transfer", Metadata: []byte(`{"b":2,"a":1}`),
			Effects: []Effect{{EffectKey: "to", EffectIndex: 1, ChainAssetID: assetID, Address: "0xaa",
				Amount: amount(t, "2"), RawAmount: "200", Kind: models.ChainEffectKindBalanceDelta}}}
		if !eventHeaderMatches(&storedEvent, &transaction, &incoming) || !effectsMatch(storedEffects, &incoming) {
			t.Fatal("premise: the two answers differ before the change")
		}
		test.change(&incoming)
		if eventHeaderMatches(&storedEvent, &transaction, &incoming) && effectsMatch(storedEffects, &incoming) {
			t.Errorf("a changed %s still agrees", test.want.field)
		}
		if got := eventDifference(&storedEvent, storedEffects, &transaction, &incoming); got != test.want {
			t.Errorf("the conflict names %+v, want %+v", got, test.want)
		}
	}
	if got := eventDifference(&storedEvent, storedEffects, &models.ChainTransaction{ID: otherID},
		&Event{TxID: "other"}); got != (difference{"chain_transaction_id", transactionID.String(), otherID.String()}) {
		t.Errorf("an event of another transaction names %+v", got)
	}

	yes, no, a, b, rawTwo, rawNine := true, false, "0xaa", "0xbb", "200", "900"
	two, nine := amount(t, "2.00"), amount(t, "9")
	stored := models.ChainTransaction{SenderAddress: &a, Succeeded: &yes, Fee: &two, RawFee: &rawTwo}
	for _, test := range []struct {
		incoming Transaction
		want     difference
	}{
		{Transaction{SenderAddress: &b, Succeeded: &no}, difference{"transaction sender_address", "0xaa", "0xbb"}},
		{Transaction{SenderAddress: &a, RecipientAddress: &b}, difference{"transaction recipient_address", "none", "0xbb"}},
		{Transaction{SenderAddress: &a, Succeeded: &no}, difference{"transaction succeeded", "true", "false"}},
		// The outcome this answer does not know is not what differs.
		{Transaction{SenderAddress: &a, Fee: &nine, RawFee: &rawNine}, difference{"transaction fee", "2", "9"}},
		{Transaction{SenderAddress: &a, Fee: &two, RawFee: &rawNine}, difference{"transaction raw_fee", "200", "900"}},
	} {
		if transactionEnvelopeMatches(&stored, &test.incoming) {
			t.Errorf("a changed %s still agrees", test.want.field)
		}
		if got := transactionDifference(&stored, &test.incoming); got != test.want {
			t.Errorf("the conflict names %+v, want %+v", got, test.want)
		}
	}
}
