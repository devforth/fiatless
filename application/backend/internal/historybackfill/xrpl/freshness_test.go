package xrpl

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
)

// account_info as rippled answers it: by ledger, actNotFound where the account did not exist yet.
func accountInfoNode(t *testing.T, existsNow bool, existedAtFloor *bool) string {
	t.Helper()
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Params []map[string]any `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&request)
		exists := existsNow
		if ledger := request.Params[0]["ledger_index"]; ledger != "validated" {
			if existedAtFloor == nil {
				_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{
					"error": "lgrNotFound", "status": "error"}})
				return
			}
			exists = *existedAtFloor
		}
		result := map[string]any{"error": "actNotFound", "status": "error", "validated": true}
		if exists {
			result = map[string]any{"status": "success", "validated": true,
				"account_data": map[string]any{"Account": request.Params[0]["account"]}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"result": result})
	}))
	t.Cleanup(node.Close)
	return node.URL
}

func TestAnXRPLAddressIsFreshOnlyWhenItHadNoAccountInItsFloorLedger(t *testing.T) {
	t.Parallel()
	yes, no := true, false
	for _, tc := range []struct {
		name           string
		existsNow      bool
		existedAtFloor *bool
		want           string
		waits          bool
	}{
		{name: "never funded", want: ""},
		// A first payment after the floor creates the account: today's ledger has it, the floor's does not.
		{name: "funded by a payment after the floor", existsNow: true, existedAtFloor: &no},
		{name: "an account in the floor ledger", existsNow: true, existedAtFloor: &yes,
			want: historybackfill.UsedBeforeCode},
		{name: "a node that no longer holds the floor ledger", existsNow: true, waits: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			discovery, err := NewNodeDiscovery(accountInfoNode(t, tc.existsNow, tc.existedAtFloor), http.DefaultClient)
			if err != nil {
				t.Fatal(err)
			}
			probe, err := NewFreshness(discovery)
			if err != nil {
				t.Fatal(err)
			}
			err = probe.Fresh(context.Background(), "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh", 5_000)
			var safe *historybackfill.SafeError
			switch {
			case tc.waits:
				if !errors.As(err, &safe) || !safe.BackPressure {
					t.Fatalf("probe = %v, want a wait that spends nothing", err)
				}
			case tc.want == "":
				if err != nil {
					t.Fatalf("probe = %v, want fresh", err)
				}
			case !errors.As(err, &safe) || safe.Code != tc.want || safe.Retryable:
				t.Fatalf("probe = %v, want the permanent verdict %s", err, tc.want)
			}
		})
	}
}
