package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"fiatless/internal/apiauth"
	"fiatless/internal/app"
	"fiatless/internal/app/chains"
	"fiatless/internal/apperr"
	"fiatless/internal/config"
	"fiatless/internal/repositories"
	"fiatless/internal/routes"
	blockchain_routes "fiatless/internal/routes/blockchains"
	chain_routes "fiatless/internal/routes/chains"
	coin_routes "fiatless/internal/routes/coins"
	"fiatless/internal/routes/publicapi"

	"github.com/ggicci/httpin/core"
	httpin_integration "github.com/ggicci/httpin/integration"
	"github.com/gorilla/mux"
	"gorm.io/gorm"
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
	runtimeAssetCapabilities, err := chains.CollectPublicAssetCapabilities(
		a.Chains,
		a.DepositWalletAllocationTask != nil,
		// This flag governs the chains that publish capabilities here, which
		// today is EVM only — and EVM_SWEEP_ENABLED still aborts startup, so
		// false remains correct for them.
		//
		// Tron composes a real sweep worker behind TRON_SWEEP_ENABLED, but it
		// does not implement PublicAssetCapabilityProvider at all, so it never
		// reaches this flag. Whether a Tron asset is actually swept is decided
		// by chain_asset_states.sweep_enabled in the database, which is the
		// authority the sweep lane itself reads; this flag only controls what
		// the public API advertises. When Tron does start publishing
		// capabilities, this argument has to become per-chain rather than
		// process-wide, or enabling one chain's sweep would advertise every
		// chain's.
		false,
	)
	if err != nil {
		panic(fmt.Errorf("collect chain-neutral API capabilities: %w", err))
	}
	store, err := repositories.NewExternalAPIStore(
		a.Repositories.Blockchain,
		chains.EnabledBlockchainIDs(a.Chains),
		a.DepositWalletAddressTypes,
		runtimeAssetCapabilities,
	)
	if err != nil {
		panic(fmt.Errorf("initialize chain-neutral API store: %w", err))
	}
	handler := publicapi.NewHandler(store, a.Config.APICursor, a.Config.Webhooks)
	router := newRouter(a, handler)
	registerHealthRoutes(router, databaseReadinessCheck(a.Repositories.DB))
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
	Register(*mux.Router)
}

func newRouter(a *app.App, publicAPI routeRegistrar) *mux.Router {
	httpin_integration.UseGorillaMux("path", mux.Vars)
	// Route httpin decode/validation failures through the shared error body so
	// the API has a single error shape (handler errors + decode errors alike).
	core.RegisterErrorHandler(apperr.HandleHTTPInError)
	// Reject unknown JSON fields (force-replacing httpin's default lenient JSON
	// decoder) so a typo'd field fails loudly instead of being silently ignored.
	core.RegisterBodyFormat("json", strictJSONBody{}, true)

	verifier, err := apiauth.NewVerifier(a.Config.APIAuth.KeysJSON)
	if err != nil {
		// LoadConfig validates this before the app is constructed. Keeping this
		// guard here ensures alternate composition roots and tests also fail
		// closed rather than starting an unauthenticated API.
		panic(fmt.Errorf("invalid API auth configuration: %w", err))
	}

	router := mux.NewRouter()
	// Outermost first: requestID sets the correlation ID so recoverPanic (and
	// every handler) can read it; recoverPanic turns a panic into a logged 500;
	// limitBody caps request body size; authorizeAPI runs before any httpin body
	// decoder or handler and fails closed for an unclassified API route.
	router.Use(requestID, recoverPanic, limitBody, authorizeAPI(verifier))

	staticFileDirectory := http.Dir("./static/")
	staticFileHandler := http.StripPrefix("/static/", http.FileServer(staticFileDirectory))
	router.PathPrefix("/static/").Handler(staticFileHandler).Methods("GET")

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
