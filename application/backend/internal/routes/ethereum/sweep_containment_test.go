package ethereum

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"fiatless/internal/routes"
)

func TestRegisterDoesNotExposeLegacyEVMSweeping(t *testing.T) {
	router := routes.NewRouter()
	NewHandler(nil, nil, nil).Register(router)

	request := httptest.NewRequest(http.MethodPost, "/api/v1/ethereum/1/start-sweeping", nil)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)

	if response.Code != http.StatusNotFound {
		t.Fatalf("POST legacy EVM sweep status = %d, want %d", response.Code, http.StatusNotFound)
	}
}
