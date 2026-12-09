package publicapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/repositories"
)

// The merchant learns why a payout of a listed asset is refused, still under asset_unavailable.
func TestAPayoutOfAnAssetWhosePayoutsAreOffSaysSo(t *testing.T) {
	for err, message := range map[error]string{
		repositories.ErrWithdrawalsOff:   "payouts of this asset are off",
		repositories.ErrAssetUnavailable: "asset is not available for this operation",
	} {
		handler := newTestHandler(&fakePublicAPIStore{err: fmt.Errorf("wrapped store error: %w", err)})
		request := withPublicAPIPrincipal(t, httptest.NewRequest(http.MethodGet, "/api/v1/networks", nil))
		response := execute(t, handler.ListNetworks, request)
		body := response.Body.String()
		assertCodedError(t, response, http.StatusUnprocessableEntity, "asset_unavailable", "public-api-test")
		if !strings.Contains(body, `"message":"`+message+`"`) {
			t.Fatalf("%v answers %s, want the message %q", err, body, message)
		}
	}
}
