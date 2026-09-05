package solana

import (
	"fiatless/internal/apperr"
	"fiatless/internal/constants"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/routes"
	"fiatless/pkg/blockchains/solana/address"
	solana_wallet "fiatless/pkg/blockchains/solana/wallet"
	"fiatless/pkg/utils"
	"net/http"
)

// walletManager is the subset of *solana.WalletManager the handlers depend on.
// Declared consumer-side so tests can inject a fake without a live node.
type walletManager interface {
	GetWallet(addr string) (*solana_wallet.SolanaWallet, error)
	GetMainWallet() (*solana_wallet.SolanaWallet, error)
}

// Handler serves the Solana endpoints with explicitly injected dependencies.
type Handler struct {
	wallets walletManager
	repos   *repositories.Repositories
	network models.SolanaNetwork
}

func NewHandler(wallets walletManager, repos *repositories.Repositories, network models.SolanaNetwork) *Handler {
	return &Handler{wallets: wallets, repos: repos, network: network}
}

// Register mounts the Solana routes on the given router.
func (h *Handler) Register(router *routes.Router) {
	router.Handle("GET /api/v1/solana/{address}/balance", apperr.Wrap(h.GetBalance))
	router.Handle("GET /api/v1/solana/tokens", apperr.Wrap(h.GetSolanaTokens))
	router.Handle("GET /api/v1/solana/main-wallet/address", apperr.Wrap(h.GetMainWalletAddress))
	router.Handle("POST /api/v1/solana/validate-address", apperr.Wrap(h.ValidateAddress))
}

func (h *Handler) GetBalance(w http.ResponseWriter, r *http.Request) error {
	solanaAddress, err := address.NewSolanaAddressFromString(r.PathValue("address"))
	if err != nil {
		return apperr.E(apperr.Invalid, "invalid address", err)
	}

	wallet, err := h.wallets.GetWallet(solanaAddress.String())
	if err != nil {
		return apperr.E(apperr.Internal, "could not get wallet", err)
	}

	balance, err := wallet.GetBalance()
	if err != nil {
		return apperr.E(apperr.Internal, "could not get balance", err)
	}

	return utils.RespondWithJSON(w, http.StatusOK, GetBalanceResponse{Balance: &balance.SOLBalance})
}

func (h *Handler) GetMainWalletAddress(w http.ResponseWriter, r *http.Request) error {
	mainWallet, err := h.wallets.GetMainWallet()
	if err != nil {
		return apperr.E(apperr.Internal, "could not get main wallet", err)
	}
	return routes.RespondMainWalletAddress(w, mainWallet.GetAddress().String())
}

func (h *Handler) GetSolanaTokens(w http.ResponseWriter, r *http.Request) error {
	includeInactive, err := routes.QueryBool(r, "includeInactive", "IncludeInactive")
	if err != nil {
		return err
	}
	resp, err := routes.ListTokensForBlockchain(r.Context(), h.repos, constants.GetSolanaBlockchainID(h.network), includeInactive)
	if err != nil {
		return apperr.E(apperr.Internal, "could not list tokens", err)
	}
	return utils.RespondWithJSON(w, http.StatusOK, resp)
}

func (h *Handler) ValidateAddress(w http.ResponseWriter, r *http.Request) error {
	return routes.RespondValidateAddress(w, r, func(addr string) error {
		_, err := address.NewSolanaAddressFromString(addr)
		return err
	})
}
