package repositories

import (
	"encoding/json"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
)

func TestMarshalWithdrawalRecordShowsNoInternalField(t *testing.T) {
	t.Parallel()
	record := WithdrawalRecord{
		ID: uuid.New(), NetworkID: uuid.New(), AssetID: uuid.New(),
		Amount:             testutil.MustParseExactAmount("1"),
		Status:             models.WithdrawalStatusConfirmed,
		DestinationAddress: "0x52908400098527886E0F7030069857D2E4169EE7",
	}
	body, err := marshalWithdrawalRecord(record)
	if err != nil {
		t.Fatal(err)
	}
	var document map[string]any
	if err := json.Unmarshal(body, &document); err != nil {
		t.Fatal(err)
	}
	if document["status"] != "confirmed" {
		t.Fatalf("marshalled withdrawal = %#v, want its own status", document)
	}
	for _, forbidden := range []string{"signed_transaction_bytes", "signed_bytes", "case_id", "reason_code"} {
		if _, exposed := document[forbidden]; exposed {
			t.Fatalf("marshalled withdrawal exposed internal field %q", forbidden)
		}
	}
}
