package repositoriestest

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/repositories"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A credit as transaction.* events and getTransaction name it.
type NamedCredit struct {
	WalletID   string `json:"wallet_id"`
	ExternalID string `json:"external_id"`
	AssetID    string `json:"asset_id"`
	Amount     string `json:"amount"`
}

// The customer address over an internal wallet row, credited one amount of one asset.
func CustomerWallet(t *testing.T, db *gorm.DB, walletID, assetID uuid.UUID, amount string) NamedCredit {
	t.Helper()
	var deposit struct {
		ID         uuid.UUID `gorm:"column:id"`
		ExternalID string    `gorm:"column:external_id"`
	}
	if err := db.Raw(`SELECT id, external_id FROM deposit_wallets WHERE wallet_id = ?`, walletID).
		Scan(&deposit).Error; err != nil || deposit.ID == uuid.Nil {
		t.Fatalf("load the customer address of wallet %s: %+v (err %v)", walletID, deposit, err)
	}
	return NamedCredit{WalletID: deposit.ID.String(), ExternalID: deposit.ExternalID, AssetID: assetID.String(), Amount: amount}
}

func AssertTransactionWallets(t *testing.T, db *gorm.DB, transactionID uuid.UUID, want ...NamedCredit) {
	t.Helper()
	store, err := repositories.NewSQLExternalAPIStore(db, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	record, err := store.GetTransaction(t.Context(), transactionID)
	if err != nil {
		t.Fatalf("getTransaction: %v", err)
	}
	got := []NamedCredit{}
	for _, credit := range record.Credits {
		got = append(got, NamedCredit{WalletID: credit.WalletID.String(), ExternalID: credit.ExternalID,
			AssetID: credit.ChainAssetID.String(), Amount: credit.Amount.String()})
	}
	if want == nil {
		want = []NamedCredit{}
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("getTransaction credits = %+v, want %+v", got, want)
	}
}

// Each event's credits, oldest first.
func TransactionEventWallets(t *testing.T, db *gorm.DB, transactionID uuid.UUID, eventType string) [][]NamedCredit {
	t.Helper()
	var payloads []string
	if err := db.Raw(`
		SELECT (payload->'credits')::text FROM outbox_events
		 WHERE aggregate_id = ? AND event_type = ?
		 ORDER BY occurred_at, id`, transactionID.String(), eventType).Scan(&payloads).Error; err != nil {
		t.Fatal(err)
	}
	lists := make([][]NamedCredit, len(payloads))
	for index, payload := range payloads {
		if err := json.Unmarshal([]byte(payload), &lists[index]); err != nil {
			t.Fatalf("%s credits %q: %v", eventType, payload, err)
		}
	}
	return lists
}
