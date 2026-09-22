package server

import (
	"strings"
	"testing"

	"fiatless/internal/apiauth"
)

// A route that signs from the request goroutine has no durable intent: a crash plus a client retry pays twice.
func TestOnlyTheGenericWithdrawalRouteMovesMoney(t *testing.T) {
	for _, definition := range apiRoutePolicyDefinitions {
		spendsMoney := false
		for _, scope := range definition.scopes {
			if scope == apiauth.ScopeWithdrawalsWrite {
				spendsMoney = true
			}
		}
		if !spendsMoney {
			continue
		}
		if definition.path != "/api/v1/withdrawals" {
			t.Fatalf(
				"%s %s grants withdrawals:write; only POST /api/v1/withdrawals may move money, "+
					"because it is the only path with a durable intent, holds and recovery",
				definition.method, definition.path)
		}
	}

	// Gone, not merely unauthorized: a mounted handler is one policy edit away from being reachable.
	for _, definition := range apiRoutePolicyDefinitions {
		if strings.HasSuffix(definition.path, "/withdraw") {
			t.Fatalf("legacy money route %s is still in the policy", definition.path)
		}
	}
}
