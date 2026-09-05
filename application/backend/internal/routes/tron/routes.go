package tron

import (
	"fiatless/internal/apperr"
	"fiatless/internal/constants"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/routes"
	"fiatless/pkg/blockchains/tron/address"
	tron_wallet "fiatless/pkg/blockchains/tron/wallet"
	"fiatless/pkg/utils"
	"net/http"

	"github.com/go-co-op/gocron/v2"
)

// walletManager is the subset of *tron.WalletManager the handlers depend on.
// Declaring it consumer-side (here, not in the tron package) keeps the contract
// minimal and lets tests inject a fake without a live node.
type walletManager interface {
	GetMainWallet() (*tron_wallet.TronWallet, error)
}

// Handler serves the Tron endpoints with explicitly injected dependencies.
type Handler struct {
	wallets   walletManager
	repos     *repositories.Repositories
	network   models.TronNetwork
	scheduler gocron.Scheduler
}

func NewHandler(wallets walletManager, repos *repositories.Repositories, network models.TronNetwork, scheduler gocron.Scheduler) *Handler {
	return &Handler{
		wallets:   wallets,
		repos:     repos,
		network:   network,
		scheduler: scheduler,
	}
}

// Register mounts the Tron routes on the given router.
func (h *Handler) Register(router *routes.Router) {
	router.Handle("GET /api/v1/tron/main-wallet/address", apperr.Wrap(h.GetMainWalletAddress))
	router.Handle("GET /api/v1/tron/tokens", apperr.Wrap(h.GetTronTokens))
	router.Handle("POST /api/v1/tron/validate-address", apperr.Wrap(h.ValidateAddress))
}

func (h *Handler) GetMainWalletAddress(w http.ResponseWriter, r *http.Request) error {
	mainWallet, err := h.wallets.GetMainWallet()
	if err != nil {
		return apperr.E(apperr.Internal, "could not load main wallet", err)
	}
	return routes.RespondMainWalletAddress(w, mainWallet.GetAddress().String())
}

func (h *Handler) GetTronTokens(w http.ResponseWriter, r *http.Request) error {
	includeInactive, err := routes.QueryBool(r, "includeInactive", "IncludeInactive")
	if err != nil {
		return err
	}
	resp, err := routes.ListTokensForBlockchain(r.Context(), h.repos, constants.GetTronBlockchainID(h.network), includeInactive)
	if err != nil {
		return apperr.E(apperr.Internal, "could not load tokens", err)
	}
	return utils.RespondWithJSON(w, http.StatusOK, resp)
}

func (h *Handler) ValidateAddress(w http.ResponseWriter, r *http.Request) error {
	return routes.RespondValidateAddress(w, r, func(addr string) error {
		_, err := address.NewTronAddressFromBase58(addr)
		return err
	})
}
