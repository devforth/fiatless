package transactions

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/routes"
)

func TestBitcoinFlowRejectsInvalidRecordIDsBeforeDependencies(t *testing.T) {
	router := routes.NewRouter()
	NewHandler(nil, nil).Register(router)
	for _, id := range []string{"arbitrary-hash", "00000000-0000-0000-0000-000000000000", "0569edbb-740a-40fd-9d94-ff27c600a328"} {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/transactions/"+id+"/bitcoin-flow", nil))
		want := http.StatusBadRequest
		if id == "0569edbb-740a-40fd-9d94-ff27c600a328" {
			want = http.StatusServiceUnavailable
		}
		if response.Code != want {
			t.Fatalf("record %q status=%d, want %d", id, response.Code, want)
		}
	}
}
