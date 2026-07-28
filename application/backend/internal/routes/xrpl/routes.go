package xrpl

import (
	"errors"
	"fiatless/internal/apperr"
	"fiatless/internal/constants"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/routes"
	xrpl_wallet "fiatless/pkg/blockchains/xrpl/wallet"
	"fiatless/pkg/utils"
	"net/http"

	addresscodec "github.com/Peersyst/xrpl-go/address-codec"
	"github.com/ggicci/httpin"
	"github.com/gorilla/mux"
	"github.com/justinas/alice"
)

// walletManager is the subset of *xrpl.WalletManager the handlers depend on.
// Declared consumer-side so tests can inject a fake without a live node.
type walletManager interface {
	CreateWallet() (*xrpl_wallet.XRPLWallet, error)
	GetWallet(addr string) (*xrpl_wallet.XRPLWallet, error)
	GetMainWallet() (*xrpl_wallet.XRPLWallet, error)
}

// Handler serves the XRPL endpoints with explicitly injected dependencies.
type Handler struct {
	wallets walletManager
	repos   *repositories.Repositories
	network models.XRPLNetwork
}

func NewHandler(wallets walletManager, repos *repositories.Repositories, network models.XRPLNetwork) *Handler {
	return &Handler{wallets: wallets, repos: repos, network: network}
}

// Register mounts the XRPL subrouter on the given router.
func (h *Handler) Register(router *mux.Router) {
	s := router.PathPrefix("/api/v1/xrpl").Subrouter()
	s.Handle("/{address}/balance", alice.New(httpin.NewInput(GetBalanceRequest{})).ThenFunc(apperr.Wrap(h.GetBalance))).Methods("GET")
	s.Handle("/create-wallet", alice.New(httpin.NewInput(CreateWalletRequest{})).ThenFunc(apperr.Wrap(h.CreateWallet))).Methods("POST")
	s.Handle("/tokens", alice.New(httpin.NewInput(routes.GetTokensRequest{})).ThenFunc(apperr.Wrap(h.GetXRPLTokens))).Methods("GET")
	s.Handle("/main-wallet/address", alice.New(httpin.NewInput(routes.GetMainWalletAddressRequest{})).ThenFunc(apperr.Wrap(h.GetMainWalletAddress))).Methods("GET")
	s.Handle("/validate-address", alice.New(httpin.NewInput(routes.ValidateAddressRequest{})).ThenFunc(apperr.Wrap(h.ValidateAddress))).Methods("POST")
}

func (h *Handler) CreateWallet(w http.ResponseWriter, r *http.Request) error {
	request := r.Context().Value(httpin.Input).(*CreateWalletRequest)
	if request.Payload == nil {
		return apperr.E(apperr.Invalid, "request body is required", nil)
	}

	wallet, err := h.wallets.CreateWallet()
	if err != nil {
		return apperr.E(apperr.Internal, "could not create wallet", err)
	}
	response := CreateWalletResponse{
		Address: wallet.GetAddress(),
		TagID:   request.Payload.TagID,
	}

	return utils.RespondWithJSON(w, http.StatusOK, response)
}

func (h *Handler) GetBalance(w http.ResponseWriter, r *http.Request) error {
	request := r.Context().Value(httpin.Input).(*GetBalanceRequest)

	wallet, err := h.wallets.GetWallet(request.Address)
	if err != nil {
		return apperr.E(apperr.Internal, "could not get wallet", err)
	}

	balance, err := wallet.GetBalance()
	if err != nil {
		return apperr.E(apperr.Internal, "could not get balance", err)
	}

	return utils.RespondWithJSON(w, http.StatusOK, GetBalanceResponse{Balance: balance.Balance})
}

func (h *Handler) GetMainWalletAddress(w http.ResponseWriter, r *http.Request) error {
	mainWallet, err := h.wallets.GetMainWallet()
	if err != nil {
		return apperr.E(apperr.Internal, "could not get main wallet", err)
	}
	return routes.RespondMainWalletAddress(w, mainWallet.GetAddress().String())
}

func (h *Handler) GetXRPLTokens(w http.ResponseWriter, r *http.Request) error {
	request := r.Context().Value(httpin.Input).(*routes.GetTokensRequest)
	resp, err := routes.ListTokensForBlockchain(r.Context(), h.repos, constants.GetXRPLBlockchainID(h.network), request.IncludeInactive)
	if err != nil {
		return apperr.E(apperr.Internal, "could not list tokens", err)
	}
	return utils.RespondWithJSON(w, http.StatusOK, resp)
}

func (h *Handler) ValidateAddress(w http.ResponseWriter, r *http.Request) error {
	request := r.Context().Value(httpin.Input).(*routes.ValidateAddressRequest)
	return routes.RespondValidateAddress(w, request.Payload, func(addr string) error {
		if !addresscodec.IsValidClassicAddress(addr) {
			return errors.New("invalid XRPL address")
		}
		return nil
	})
}
