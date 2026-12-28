package server

import (
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/apiauth"
)

// A route that signs from the request goroutine has no durable intent: a crash plus a client retry pays twice.
func TestOnlyTheGenericWithdrawalRouteMovesMoney(t *testing.T) {
	for _, definition := range apiRoutePolicyDefinitions {
		spendsMoney := false
		for _, scope := range definition.scopes {
			if scope == apiauth.ScopePayoutsWrite {
				spendsMoney = true
			}
		}
		if !spendsMoney {
			continue
		}
		// The answer for a held payment sends nothing: it changes one row, and the sweep lane moves the money.
		if definition.path == "/api/v1/held-payments/{id}/decision" {
			continue
		}
		if definition.path != "/api/v1/payouts" {
			t.Fatalf(
				"%s %s grants payouts:write; only POST /api/v1/payouts may move money, "+
					"because it is the only path with a durable intent, holds and recovery",
				definition.method, definition.path)
		}
	}
}
