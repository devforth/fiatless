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

	"github.com/ggicci/httpin"
	"github.com/go-co-op/gocron/v2"
	"github.com/gorilla/mux"
	"github.com/justinas/alice"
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

// Register mounts the Tron subrouter on the given router.
func (h *Handler) Register(router *mux.Router) {
	s := router.PathPrefix("/api/v1/tron").Subrouter()
	s.Handle("/main-wallet/address", alice.New(httpin.NewInput(routes.GetMainWalletAddressRequest{})).ThenFunc(apperr.Wrap(h.GetMainWalletAddress))).Methods("GET")
	s.Handle("/tokens", alice.New(httpin.NewInput(routes.GetTokensRequest{})).ThenFunc(apperr.Wrap(h.GetTronTokens))).Methods("GET")
	s.Handle("/validate-address", alice.New(httpin.NewInput(routes.ValidateAddressRequest{})).ThenFunc(apperr.Wrap(h.ValidateAddress))).Methods("POST")
}

func (h *Handler) GetMainWalletAddress(w http.ResponseWriter, r *http.Request) error {
	mainWallet, err := h.wallets.GetMainWallet()
	if err != nil {
		return apperr.E(apperr.Internal, "could not load main wallet", err)
	}
	return routes.RespondMainWalletAddress(w, mainWallet.GetAddress().String())
}

func (h *Handler) GetTronTokens(w http.ResponseWriter, r *http.Request) error {
	request := r.Context().Value(httpin.Input).(*routes.GetTokensRequest)
	resp, err := routes.ListTokensForBlockchain(r.Context(), h.repos, constants.GetTronBlockchainID(h.network), request.IncludeInactive)
	if err != nil {
		return apperr.E(apperr.Internal, "could not load tokens", err)
	}
	return utils.RespondWithJSON(w, http.StatusOK, resp)
}

func (h *Handler) ValidateAddress(w http.ResponseWriter, r *http.Request) error {
	request := r.Context().Value(httpin.Input).(*routes.ValidateAddressRequest)
	return routes.RespondValidateAddress(w, request.Payload, func(addr string) error {
		_, err := address.NewTronAddressFromBase58(addr)
		return err
	})
}
