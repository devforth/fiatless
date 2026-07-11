package tron

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"fiatless/pkg/blockchains/tron/address"
)

// postCreateWallet issues a POST /create-wallet request with the given JSON body
// against the test router and returns the recorder.
func postCreateWallet(t *testing.T, env *testEnv, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/tron/create-wallet", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	env.Router.ServeHTTP(rec, req)
	return rec
}

// TestCreateWallet_ReturnsValidPersistedAddress is the happy path: a valid
// request returns 200 with a valid Tron address that is persisted in the DB and
// echoes back the supplied tag_id.
func TestCreateWallet_ReturnsValidPersistedAddress(t *testing.T) {
	env := setupTestEnv(t)

	rec := postCreateWallet(t, env, `{"tag_id":"order-123"}`)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp CreateWalletResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v; body=%s", err, rec.Body.String())
	}

	if resp.TagID != "order-123" {
		t.Errorf("tag_id: got %q, want %q", resp.TagID, "order-123")
	}

	addr := resp.Address.String()
	if _, err := address.NewTronAddressFromBase58(addr); err != nil {
		t.Errorf("response address %q is not a valid Tron address: %v", addr, err)
	}

	// The new deposit address must be persisted and linked to a derivation
	// index past the main wallet (index 0).
	dbWallet, err := env.Repositories.Wallet.GetWalletByAddress(context.Background(), addr)
	if err != nil {
		t.Fatalf("created wallet not found in db: %v", err)
	}
	if dbWallet.Index == 0 {
		t.Errorf("expected a derived deposit index > 0 (index 0 is the main wallet), got 0")
	}
}

// TestCreateWallet_WithoutTagID verifies tag_id is optional: an empty JSON body
// still produces a wallet, with an empty tag_id in the response.
func TestCreateWallet_WithoutTagID(t *testing.T) {
	env := setupTestEnv(t)

	rec := postCreateWallet(t, env, `{}`)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp CreateWalletResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v; body=%s", err, rec.Body.String())
	}

	if resp.TagID != "" {
		t.Errorf("tag_id: got %q, want empty", resp.TagID)
	}
	if _, err := address.NewTronAddressFromBase58(resp.Address.String()); err != nil {
		t.Errorf("response address %q is not a valid Tron address: %v", resp.Address.String(), err)
	}
}

// TestCreateWallet_AllocatesUniqueIncrementingAddresses verifies each call hands
// out a distinct deposit address backed by a strictly increasing derivation
// index, so concurrent deposits never collide.
func TestCreateWallet_AllocatesUniqueIncrementingAddresses(t *testing.T) {
	env := setupTestEnv(t)

	first := decodeWallet(t, postCreateWallet(t, env, `{}`))
	second := decodeWallet(t, postCreateWallet(t, env, `{}`))

	if first.Address.String() == second.Address.String() {
		t.Fatalf("expected distinct addresses, both were %q", first.Address.String())
	}

	ctx := context.Background()
	w1, err := env.Repositories.Wallet.GetWalletByAddress(ctx, first.Address.String())
	if err != nil {
		t.Fatalf("first wallet not found: %v", err)
	}
	w2, err := env.Repositories.Wallet.GetWalletByAddress(ctx, second.Address.String())
	if err != nil {
		t.Fatalf("second wallet not found: %v", err)
	}
	if w2.Index != w1.Index+1 {
		t.Errorf("expected second index %d to be first index %d + 1", w2.Index, w1.Index)
	}
}

func decodeWallet(t *testing.T, rec *httptest.ResponseRecorder) CreateWalletResponse {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var resp CreateWalletResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v; body=%s", err, rec.Body.String())
	}
	return resp
}
