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
)

// walletManager is the subset of *xrpl.WalletManager the handlers depend on.
// Declared consumer-side so tests can inject a fake without a live node.
type walletManager interface {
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

// Register mounts the XRPL routes on the given router.
func (h *Handler) Register(router *routes.Router) {
	router.Handle("GET /api/v1/xrpl/{address}/balance", apperr.Wrap(h.GetBalance))
	router.Handle("GET /api/v1/xrpl/tokens", apperr.Wrap(h.GetXRPLTokens))
	router.Handle("GET /api/v1/xrpl/main-wallet/address", apperr.Wrap(h.GetMainWalletAddress))
	router.Handle("POST /api/v1/xrpl/validate-address", apperr.Wrap(h.ValidateAddress))
}

func (h *Handler) GetBalance(w http.ResponseWriter, r *http.Request) error {
	wallet, err := h.wallets.GetWallet(r.PathValue("address"))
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
	includeInactive, err := routes.QueryBool(r, "includeInactive", "IncludeInactive")
	if err != nil {
		return err
	}
	resp, err := routes.ListTokensForBlockchain(r.Context(), h.repos, constants.GetXRPLBlockchainID(h.network), includeInactive)
	if err != nil {
		return apperr.E(apperr.Internal, "could not list tokens", err)
	}
	return utils.RespondWithJSON(w, http.StatusOK, resp)
}

func (h *Handler) ValidateAddress(w http.ResponseWriter, r *http.Request) error {
	return routes.RespondValidateAddress(w, r, func(addr string) error {
		if !addresscodec.IsValidClassicAddress(addr) {
			return errors.New("invalid XRPL address")
		}
		return nil
	})
}
