package publicapi

import (
	"net/http"

	"github.com/devforth/fiatless/application/backend/internal/apiauth"
	"github.com/devforth/fiatless/application/backend/internal/routes"
)

// KeyHandler answers which key signs the call and its scopes, so a client learns what it may call without trying it.
type KeyHandler struct{}

func (KeyHandler) Register(router *routes.Router) {
	router.Handle("GET /api/v1/key", adaptError(getKey))
}

type keyResponse struct {
	ID     string          `json:"id"`
	Scopes []apiauth.Scope `json:"scopes"`
}

func getKey(w http.ResponseWriter, r *http.Request) error {
	principal, err := principalFromRequest(r)
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, keyResponse{ID: principal.KeyID(), Scopes: principal.Scopes()})
}
