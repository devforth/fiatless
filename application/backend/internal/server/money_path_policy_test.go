package server

import (
	"strings"
	"testing"

	"fiatless/internal/apiauth"
)

// TestOnlyTheGenericWithdrawalRouteMovesMoney.
//
// Five chain-specific `/withdraw` routes used to be mounted and authorized with
// withdrawals:write. Each signed and broadcast directly from the request
// goroutine — no durable intent, no reservation, no request idempotency, no
// fenced attempt, and therefore no recovery: a crash after send plus an
// ordinary client retry pays twice, and nothing in the system can tell that it
// did. The audit found Tron's; all five had it.
//
// The v1 contract is that POST /api/v1/withdrawals is the only path that moves
// money. This test states that as an invariant rather than as five deletions,
// so re-adding a chain-specific money route fails here instead of shipping.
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

	// The routes themselves must be gone, not merely unauthorized: an
	// unregistered path fails closed at authentication, but a mounted handler
	// is still one policy edit away from being reachable again.
	for _, definition := range apiRoutePolicyDefinitions {
		if strings.HasSuffix(definition.path, "/withdraw") {
			t.Fatalf("legacy money route %s is still in the policy", definition.path)
		}
	}
}
