package publicapi

import (
	"net/http"
	"testing"

	"github.com/google/uuid"
)

// The decision route is the console's: without the audit row the console wrote, it is refused before any read.
func TestThePaymentDoorRouteTakesTheConsolesCallOnly(t *testing.T) {
	request := jsonRequest(http.MethodPost, "/", `{"chain_asset_id":"`+uuid.NewString()+`","decision":"accept",`+
		`"incidents":1,"amount":"1","review":"0123456789abcdef","reason":"checked"}`, false)
	request.SetPathValue("id", uuid.NewString())
	response := execute(t, NewPaymentArrivalsHandler(nil).Resolve, withPublicAPIPrincipal(t, request))
	assertCodedError(t, response, http.StatusBadRequest, "invalid_request", "public-api-test")
}
