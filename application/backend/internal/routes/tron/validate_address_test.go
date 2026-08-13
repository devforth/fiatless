package tron

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"fiatless/internal/routes"

	"github.com/google/uuid"
)

// postValidateAddress issues a POST /validate-address request with the given
// JSON body against the test router and returns the recorder.
func postValidateAddress(t *testing.T, env *testEnv, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/tron/validate-address", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	env.Router.ServeHTTP(rec, req)
	return rec
}

func decodeValidate(t *testing.T, rec *httptest.ResponseRecorder) routes.ValidateAddressResponse {
	t.Helper()
	// The handler reports validity in the body, not the status code, so any
	// non-200 is an unexpected failure.
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var resp routes.ValidateAddressResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v; body=%s", err, rec.Body.String())
	}
	return resp
}

// TestValidateAddress_Valid checks that well-formed Tron base58 addresses are
// reported valid with no error.
func TestValidateAddress_Valid(t *testing.T) {
	env := setupTestEnv(t)

	// Well-known, real Tron base58check addresses (the USDT TRC20 contract and
	// a Tron foundation address) — valid prefix, length and checksum.
	valid := []string{
		"TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t",
		"TLa2f6VPqDgRE67v1736s7bJ8Ray5wYjU7",
	}

	for _, addr := range valid {
		t.Run(addr, func(t *testing.T) {
			resp := decodeValidate(t, postValidateAddress(t, env, `{"address":"`+addr+`"}`))
			if !resp.Valid {
				t.Errorf("expected %q to be valid, got invalid: %q", addr, resp.Error)
			}
			if resp.Error != "" {
				t.Errorf("expected no error for valid address, got %q", resp.Error)
			}
		})
	}
}

// TestValidateAddress_Invalid checks that malformed input is reported invalid
// with a non-empty error, and never crashes the handler.
func TestValidateAddress_Invalid(t *testing.T) {
	env := setupTestEnv(t)

	cases := map[string]string{
		"empty":            "",
		"garbage":          "not-an-address",
		"ethereum style":   "0x52908400098527886E0F7030069857D2E4169EE7",
		"bad checksum":     "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6T", // last char flipped
		"too short":        "TR7NHqje",
		"non-base58 chars": "T0OIl00000000000000000000000000000",
	}

	for name, addr := range cases {
		t.Run(name, func(t *testing.T) {
			resp := decodeValidate(t, postValidateAddress(t, env, `{"address":"`+addr+`"}`))
			if resp.Valid {
				t.Errorf("expected %q to be invalid, got valid", addr)
			}
			if resp.Error == "" {
				t.Errorf("expected a non-empty error for invalid address %q", addr)
			}
		})
	}
}

// TestValidateAddress_AcceptsCreatedWallet round-trips a freshly derived deposit
// address back through validation, guarding against any address-format drift
// between wallet generation and validation. The address comes from
// CreateWalletWithID, the allocation path the chain-neutral POST /api/v1/wallets
// uses, because that is the only way a deposit address is issued.
func TestValidateAddress_AcceptsCreatedWallet(t *testing.T) {
	env := setupTestEnv(t)

	created, err := env.Manager.CreateWalletWithID(context.Background(), uuid.New())
	if err != nil {
		t.Fatalf("derive deposit wallet: %v", err)
	}
	addr := created.GetAddress().String()

	resp := decodeValidate(t, postValidateAddress(t, env, `{"address":"`+addr+`"}`))
	if !resp.Valid {
		t.Errorf("freshly created address %q reported invalid: %q", addr, resp.Error)
	}
}
