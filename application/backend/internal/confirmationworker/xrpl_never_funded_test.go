package confirmationworker

import (
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/treasuryreaders"
	"github.com/devforth/fiatless/application/backend/internal/xrploutbound"

	"github.com/google/uuid"
)

// XRPL-UNFUNDED-ZERO: an account the validated ledger never held (actNotFound there) reads 0 for funding, so a
// completed walk with nothing in it proves the treasury and its gate opens. An answer naming no validated ledger, any
// other refusal, or a reading that holds coins the walk never saw proves nothing.
func TestANeverFundedXRPLTreasuryProvesItsFundingAtTheLedgerItWasAbsentAt(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, answer     string
		proven, readFail bool
	}{
		{"absent at a validated ledger", `"error":"actNotFound","ledger_index":900,"validated":true`, true, false},
		{"absent at no validated ledger", `"error":"actNotFound","ledger_current_index":901,"validated":false`, false,
			false},
		{"another refusal", `"error":"noNetwork"`, false, true},
		{"a reading that holds coins", "", false, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f := seedTreasuryNetwork(t, xrplTreasury)
			f.completeHistory(t, 1, f.assetID)
			if test.answer == "" {
				// A node reading of 5 XRP that no walked transfer explains, and no account reading beside it.
				if err := treasuryreaders.RecordNative(t.Context(), f.db, f.blockchainID, f.network.treasury, 900,
					big.NewInt(5_000_000)); err != nil {
					t.Fatal(err)
				}
			} else {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					_, _ = w.Write([]byte(`{"result":{"account":"` + xrplTreasury.treasury + `",` + test.answer +
						`,"status":"error"}}`))
				}))
				t.Cleanup(server.Close)
				node, err := xrploutbound.NewNodeRPC(server.URL, server.Client())
				if err != nil {
					t.Fatal(err)
				}
				store, err := xrploutbound.NewStore(f.db)
				if err != nil {
					t.Fatal(err)
				}
				observer, err := xrploutbound.NewReserveObserver(store, node, f.network.treasury,
					[]uuid.UUID{f.blockchainID})
				if err != nil {
					t.Fatal(err)
				}
				// An absence that names no validated ledger records nothing and fails nothing; a refusal fails the read.
				if err := observer.Refresh(t.Context()); (err != nil) != test.readFail {
					t.Fatalf("the observer's read = %v", err)
				}
			}
			if !test.proven {
				f.requireReason(t, f.assetID, "history_unproven")
				f.requireIdle(t)
				if _, opened := f.gate(t, f.assetID); opened {
					t.Fatal("the gate opened on a treasury nothing proved")
				}
				return
			}
			f.requireReason(t, f.assetID, "catching_up")
			f.drain(t)
			if position, opened := f.gate(t, f.assetID); !opened || position != -1 {
				t.Fatalf("gate = %d/%t, want opened with no backlog", position, opened)
			}
			if status := f.status(t, f.assetID); !status.Counted {
				t.Fatalf("funding = %+v, want counted", status)
			}
		})
	}
}
