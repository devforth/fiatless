package testutil

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/apiauth"
)

// The request as the server's auth middleware passes it on, authenticated as the API key keyID.
func AsAPIKey(t testing.TB, request *http.Request, keyID string) *http.Request {
	t.Helper()
	digest := sha256.Sum256([]byte(keyID + "-secret"))
	verifier, err := apiauth.NewVerifier(fmt.Sprintf(`[{"id":%q,"sha256":%q,"scopes":["admin:chains"]}]`,
		keyID, hex.EncodeToString(digest[:])))
	if err != nil {
		t.Fatal(err)
	}
	principal, ok := verifier.Authenticate(keyID + "-secret")
	if !ok {
		t.Fatal("authenticate the test key")
	}
	return request.WithContext(apiauth.WithPrincipal(request.Context(), principal))
}
