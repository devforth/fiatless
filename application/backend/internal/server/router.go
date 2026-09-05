package server

import (
	"fmt"
	"net/http"

	"fiatless/internal/apiauth"
	"fiatless/internal/app"
	"fiatless/internal/app/chains"
	"fiatless/internal/config"
	"fiatless/internal/routes"
	blockchain_routes "fiatless/internal/routes/blockchains"
	chain_routes "fiatless/internal/routes/chains"
	coin_routes "fiatless/internal/routes/coins"
	"fiatless/internal/routes/publicapi"

	"gorm.io/gorm"
)

// NewRouter builds the application's HTTP router from the wired-up app, mounting
// the always-on routes plus the routes contributed by each enabled chain.
func NewRouter(a *app.App) *routes.Router {
	// One constructor, on the App that owns every input. See App.PublicAPIStore.
	store, err := a.PublicAPIStore()
	if err != nil {
		panic(err)
	}
	handler := publicapi.NewHandler(store, a.Config.APICursor, a.Config.Webhooks)
	router := newRouter(a, handler)
	registerHealthRoutes(router, newReadinessProbe(a))
	return router
}

// appDatabase tolerates a partially wired app so an alternate composition root
// still gets a route that fails closed rather than panicking at registration.
func appDatabase(a *app.App) *gorm.DB {
	if a == nil || a.Repositories == nil {
		return nil
	}
	return a.Repositories.DB
}

type routeRegistrar interface {
	Register(*routes.Router)
}

func newRouter(a *app.App, publicAPI routeRegistrar) *routes.Router {
	verifier, err := apiauth.NewVerifier(a.Config.APIAuth.KeysJSON)
	if err != nil {
		// LoadConfig validates this before the app is constructed. Keeping this
		// guard here ensures alternate composition roots and tests also fail
		// closed rather than starting an unauthenticated API.
		panic(fmt.Errorf("invalid API auth configuration: %w", err))
	}

	// Outermost first: requestID sets the correlation ID so recoverPanic (and
	// every handler) can read it; recoverPanic turns a panic into a logged 500;
	// limitBody caps request body size; authorizeAPI runs before any request
	// decoding or handler and fails closed for an unclassified API route.
	router := routes.NewRouter(requestID, recoverPanic, limitBody, authorizeAPI(verifier, appDatabase(a)))

	router.Handle("GET /static/", http.StripPrefix("/static/", http.FileServer(http.Dir("./static/"))))

	// The chain-neutral contract is backed only by durable commands and
	// project-scoped read models. It is registered independently from the
	// legacy chain-specific compatibility handlers below.
	publicAPI.Register(router)
	// Registered here rather than alongside the health probes so the route-policy
	// walk covers it: an operational read of every project's volume must fail
	// closed exactly like the money routes do.
	registerMetricsRoute(router, newMetricsCollector(appDatabase(a)))

	// Legacy configuration and chain-specific handlers synchronously mutate
	// configuration or broadcast money. They remain available only for testnet
	// compatibility until their durable v1 replacements pass the chain exit
	// gates. Mainnet exposes only the neutral, durable public API above.
	if a.Config.Mode != config.ModeMainnet {
		blockchain_routes.NewHandler(
			a.Repositories,
			a.DynamicEVMProfiles,
			a.Config.DynamicEVM.AdmissionTimeout,
		).Register(router)
		routes.NewHandler(a.Repositories, a.TokenBlockchainIDs).Register(router)
		coin_routes.NewHandler(a.Repositories).Register(router)
		chain_routes.NewHandler(a.Repositories).Register(router)

		for _, chain := range a.Chains {
			if provider, ok := chain.(chains.RouteProvider); ok {
				provider.RegisterRoutes(router)
			}
		}
	}

	return router
}
