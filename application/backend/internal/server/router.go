package server

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"

	"fiatless/internal/app"
	"fiatless/internal/app/chains"
	"fiatless/internal/apperr"
	"fiatless/internal/routes"
	blockchain_routes "fiatless/internal/routes/blockchains"
	chain_routes "fiatless/internal/routes/chains"
	coin_routes "fiatless/internal/routes/coins"

	"github.com/ggicci/httpin/core"
	httpin_integration "github.com/ggicci/httpin/integration"
	"github.com/gorilla/mux"
)

// strictJSONBody is an httpin body decoder that rejects unknown fields, so a
// typo'd or unexpected JSON field becomes a 4xx error instead of being silently
// dropped — which, for the token-vs-native withdrawal discriminator, could
// otherwise change what actually gets sent.
type strictJSONBody struct{}

func (strictJSONBody) Decode(src io.Reader, dst any) error {
	dec := json.NewDecoder(src)
	dec.DisallowUnknownFields()
	return dec.Decode(dst)
}

func (strictJSONBody) Encode(src any) (io.Reader, error) {
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(src); err != nil {
		return nil, err
	}
	return &buf, nil
}

// NewRouter builds the application's HTTP router from the wired-up app, mounting
// the always-on routes plus the routes contributed by each enabled chain.
func NewRouter(a *app.App) *mux.Router {
	httpin_integration.UseGorillaMux("path", mux.Vars)
	// Route httpin decode/validation failures through the shared error body so
	// the API has a single error shape (handler errors + decode errors alike).
	core.RegisterErrorHandler(apperr.HandleHTTPInError)
	// Reject unknown JSON fields (force-replacing httpin's default lenient JSON
	// decoder) so a typo'd field fails loudly instead of being silently ignored.
	core.RegisterBodyFormat("json", strictJSONBody{}, true)

	router := mux.NewRouter()
	// Outermost first: requestID sets the correlation ID so recoverPanic (and
	// every handler) can read it; recoverPanic turns a panic into a logged 500;
	// limitBody caps request body size before any handler reads it.
	router.Use(requestID, recoverPanic, limitBody)

	staticFileDirectory := http.Dir("./static/")
	staticFileHandler := http.StripPrefix("/static/", http.FileServer(staticFileDirectory))
	router.PathPrefix("/static/").Handler(staticFileHandler).Methods("GET")

	// Always-on routes: dynamic-chain management, the cross-chain token list,
	// and the logical coin/chain resources.
	blockchain_routes.NewHandler(a.Repositories).Register(router)
	routes.NewHandler(a.Repositories, a.TokenBlockchainIDs).Register(router)
	coin_routes.NewHandler(a.Repositories).Register(router)
	chain_routes.NewHandler(a.Repositories).Register(router)

	// Per-chain routes: each enabled chain that implements RouteProvider mounts
	// its own subrouter.
	for _, chain := range a.Chains {
		if provider, ok := chain.(chains.RouteProvider); ok {
			provider.RegisterRoutes(router)
		}
	}

	return router
}
