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
		// Config validates this earlier; the guard keeps alternate composition
		// roots and tests from starting an unauthenticated API.
		panic(fmt.Errorf("invalid API auth configuration: %w", err))
	}

	// Outermost first: requestID before recoverPanic so the panic log carries
	// the ID; authorizeAPI runs before any decoding and fails closed for an
	// unclassified API route.
	router := routes.NewRouter(requestID, recoverPanic, limitBody, authorizeAPI(verifier, appDatabase(a)))

	router.Handle("GET /static/", http.StripPrefix("/static/", http.FileServer(http.Dir("./static/"))))

	publicAPI.Register(router)
	var rateStore publicapi.RateStore
	if a.Rates != nil {
		rateStore = a.Rates
	}
	publicapi.NewRatesHandler(rateStore, a.Config.Rates.Policy(), a.Config.Rates.Enabled).Register(router)
	// Registered here rather than with the health probes so the route-policy
	// walk covers it: a read of every project's volume must fail closed too.
	registerMetricsRoute(router, newMetricsCollector(appDatabase(a)))

	// Legacy chain-specific handlers mutate configuration or broadcast money
	// synchronously; testnet only. Mainnet exposes only the durable public API.
	if a.Config.Mode != config.ModeMainnet {
		blockchain_routes.NewHandler(
			a.Repositories,
			a.DynamicEVMProfiles,
			config.DynamicEVMAdmissionTimeout,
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
