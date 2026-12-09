package server

import (
	"fmt"
	"net/http"

	"github.com/devforth/fiatless/application/backend/internal/apiauth"
	"github.com/devforth/fiatless/application/backend/internal/app"
	"github.com/devforth/fiatless/application/backend/internal/app/chains"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/confirmationworker"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/routes"
	asset_routes "github.com/devforth/fiatless/application/backend/internal/routes/assets"
	blockchain_routes "github.com/devforth/fiatless/application/backend/internal/routes/blockchains"
	coin_routes "github.com/devforth/fiatless/application/backend/internal/routes/coins"
	"github.com/devforth/fiatless/application/backend/internal/routes/publicapi"
	sweep_routes "github.com/devforth/fiatless/application/backend/internal/routes/sweeps"
	transaction_routes "github.com/devforth/fiatless/application/backend/internal/routes/transactions"
	"github.com/devforth/fiatless/application/backend/internal/treasurycustody"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

func NewRouter(a *app.App) *routes.Router {
	store, err := a.PublicAPIStore()
	if err != nil {
		panic(err)
	}
	handler := publicapi.NewHandler(store, a.Config.Webhooks)
	router := newRouter(a, handler)
	// newRouter refused an invalid key set already.
	verifier, _ := apiauth.NewVerifier(a.Config.APIAuth.KeysJSON)
	registerHealthRoutes(router, newReadinessProbe(a), metricsReader(verifier))
	return router
}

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
		// Config validates earlier; this keeps other composition roots from serving an unauthenticated API.
		panic(fmt.Errorf("invalid API auth configuration: %w", err))
	}

	// Outermost first: requestID before recoverPanic so the panic log has the ID; auth before any decoding.
	router := routes.NewRouter(requestID, recoverPanic, limitBody, authorizeAPI(verifier))

	router.Handle("GET /static/", http.StripPrefix("/static/", http.FileServer(http.Dir("./static/"))))

	publicAPI.Register(router)
	var rateStore publicapi.RateStore
	if a.Rates != nil {
		rateStore = a.Rates
	}
	publicapi.NewRatesHandler(rateStore, a.Config.Rates.Policy(), a.Config.Rates.Enabled).Register(router)
	publicapi.KeyHandler{}.Register(router)
	// Here, not with the health probes, so the route-policy walk covers it.
	metrics := newMetricsCollector(appDatabase(a), a.Scheduler, newReadinessProbe(a))
	metrics.kept.passes = true
	metrics.halts = func() []provisioning.TreasuryHalt { return chains.CollectTreasuryHalts(a.Chains) }
	registerMetricsRoute(router, metrics)
	// Operator doors, mounted in every mode: counting treasury money.
	publicapi.NewLiveTreasuryHandler(appDatabase(a), func() map[uuid.UUID]treasurycustody.PayoutCeiling {
		return chains.CollectPayoutCeilings(a.Chains)
	}, confirmationworker.PostingPaths()).Register(router)
	// So is pricing a payout before it is sent: each lane's own dry run, which signs and holds nothing.
	publicapi.NewPayoutFeeHandler(appDatabase(a), func() map[uuid.UUID]treasurycustody.PayoutCeiling {
		return chains.CollectPayoutCeilings(a.Chains)
	}, func() map[uuid.UUID]outbound.FeeEstimator {
		return chains.CollectPayoutFeeEstimators(a.Chains)
	}).Register(router)
	// So is ending a payout whose nonce another transaction took.
	publicapi.NewConsumedPayoutHandler(appDatabase(a)).Register(router)
	// And one that can never be paid.
	publicapi.NewFailPayoutHandler(appDatabase(a)).Register(router)
	// And the doors that replaced CLI commands: a halt, a case, an asset's capabilities, payout sends, a release.
	publicapi.NewConsoleDoorsHandler(appDatabase(a)).Register(router)
	// And the install's payout approval: its mode and limits, and approving or rejecting a payout that waits.
	publicapi.NewPayoutApprovalHandler(appDatabase(a), a.Config.Rates.Enabled).Register(router)
	// And crediting a deposit no decoder understood.
	publicapi.NewDepositGapHandler(appDatabase(a)).Register(router)
	// And deciding what one payment left at many customer addresses.
	publicapi.NewPaymentArrivalsHandler(appDatabase(a)).Register(router)
	// And which private addresses webhooks may reach.
	publicapi.NewWebhookPrivateAddressesHandler(appDatabase(a)).Register(router)
	// And moving a halted network to the treasury this seed derives.
	publicapi.NewTreasuryBindingHandler(appDatabase(a), func() []provisioning.TreasuryHalt {
		return chains.CollectTreasuryHalts(a.Chains)
	}).Register(router)
	// And the most an EVM network's payouts and sweeps may spend in fees.
	blockchain_routes.NewFeePolicyHandler(appDatabase(a)).Register(router)

	// So is controlling sweeping: its policies, a network's auto sweep, Sweep now.
	openers := make(map[uuid.UUID]sweep_routes.SessionOpener)
	for networkID, opener := range chains.CollectSweepSessionOpeners(a.Chains) {
		openers[networkID] = opener
	}
	sweep_routes.NewHandler(appDatabase(a), openers, chains.CollectSweepMinimums(a.Chains)).Register(router)
	// And reading a Bitcoin transaction's inputs and outputs.
	transaction_routes.NewHandler(appDatabase(a), chains.CollectBitcoinTransactionReaders(a.Chains)).Register(router)

	blockchains := blockchain_routes.NewHandler(
		a.Repositories, a.DynamicEVMProfiles, config.DynamicEVMAdmissionTimeout, a.Config.Mode,
	)
	// And changing a network's confirmation count.
	blockchains.RegisterConfirmationPolicy(router)
	// And adding an EVM network, coins and tokens.
	blockchains.Register(router)
	coin_routes.NewHandler(a.Repositories).Register(router)
	asset_routes.NewHandler(appDatabase(a), chains.CollectTokenDescribers(a.Chains)).Register(router)

	return router
}
