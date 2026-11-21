package server

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"fiatless/internal/app"
	"fiatless/internal/app/chains"
	"fiatless/internal/config"
	"fiatless/internal/repositories"
	"fiatless/internal/routes/publicapi"
	"fiatless/internal/testutil"
	"fiatless/internal/treasurycustody"

	"github.com/google/uuid"
)

// A composed chain whose payout lane learns its ceilings while it runs, as Solana's learns the rent minimums.
type learningChain struct {
	stubChain
	asked *int
}

func (c learningChain) PayoutCeilings() map[uuid.UUID]treasurycustody.PayoutCeiling {
	*c.asked++
	return nil
}

// Codex R08 (round 30 SOLANA review): the router took the lanes' payout ceilings once, at startup, so one a lane learns
// while it runs (Solana's rent minimums) never reached the treasury overview. The route asks them at every request.
func TestTheTreasuryRouteAsksTheLanesForTheirCeilingsAtEveryRequest(t *testing.T) {
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		t.Fatalf("start postgres: %v", err)
	}
	t.Cleanup(cleanup)
	asked := 0
	digest := sha256.Sum256([]byte("treasury-secret"))
	router := newRouter(&app.App{
		Config: &config.Config{Mode: config.ModeMainnet, APIAuth: config.APIAuthConfig{KeysJSON: fmt.Sprintf(
			`[{"id":"treasury","sha256":%q,"scopes":["admin:chains"]}]`, hex.EncodeToString(digest[:]))}},
		Repositories: repositories.NewRepositories(testutil.NewPostgresDB(t)),
		Chains:       []chains.Chain{learningChain{asked: &asked}},
	}, publicapi.NewHandler(nil, config.WebhookConfig{}))
	for request := 1; request <= 2; request++ {
		get := httptest.NewRequest(http.MethodGet, "/api/v1/admin/treasury", nil)
		get.Header.Set("Authorization", "Bearer treasury-secret")
		response := httptest.NewRecorder()
		router.ServeHTTP(response, get)
		if response.Code != http.StatusOK || asked != request {
			t.Fatalf("request %d answered %d (%s) having asked the lanes %d times", request, response.Code,
				response.Body.String(), asked)
		}
	}
}
