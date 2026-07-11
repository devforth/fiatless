package tron

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"fiatless/internal/models"
	tron_wallet "fiatless/pkg/blockchains/tron/wallet"

	httpin_integration "github.com/ggicci/httpin/integration"
	"github.com/gorilla/mux"
)

// fakeWalletManager is a node-free stand-in for *tron.WalletManager. It exists
// to prove the consumer-side walletManager interface lets the handlers be
// driven by a fake — no live Tron node, no real key derivation — so error
// branches that are otherwise hard to trigger become trivial to test.
type fakeWalletManager struct {
	createErr error
}

func (f *fakeWalletManager) CreateWallet() (*tron_wallet.TronWallet, error) {
	return nil, f.createErr
}

func (f *fakeWalletManager) GetWallet(string) (*tron_wallet.TronWallet, error) {
	return nil, errors.New("not implemented in fake")
}

func (f *fakeWalletManager) GetMainWallet() (*tron_wallet.TronWallet, error) {
	return nil, errors.New("not implemented in fake")
}

func (f *fakeWalletManager) GetWallets(bool) ([]*tron_wallet.TronWallet, error) {
	return nil, errors.New("not implemented in fake")
}

// TestCreateWallet_ManagerErrorReturns500 drives the create-wallet handler with
// a fake manager whose CreateWallet fails, asserting the failure surfaces as a
// 500. The create-wallet path touches neither the database nor a node, so this
// runs purely against the fake.
func TestCreateWallet_ManagerErrorReturns500(t *testing.T) {
	httpinOnce.Do(func() {
		httpin_integration.UseGorillaMux("path", mux.Vars)
	})

	router := mux.NewRouter()
	// repos/scheduler/taskFactory/backfill are unused by this error path, so nil is safe.
	NewHandler(&fakeWalletManager{createErr: errors.New("boom")}, nil, models.TronTestnetNile, nil, nil, nil).Register(router)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/tron/create-wallet", bytes.NewBufferString(`{"tag_id":"x"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d: %s", rec.Code, rec.Body.String())
	}
}
