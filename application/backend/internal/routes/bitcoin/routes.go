package bitcoin

import (
	"context"
	"fiatless/internal/apperr"
	"fiatless/internal/constants"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/routes"
	"fiatless/pkg/blockchains/bitcoin/address"
	bitcoin_wallet "fiatless/pkg/blockchains/bitcoin/wallet"
	"fiatless/pkg/utils"
	"net/http"

	"github.com/shopspring/decimal"
)

// walletManager is the subset of *bitcoin.WalletManager the handlers depend on.
// Declared consumer-side so tests can inject a fake without a live node.
type walletManager interface {
	GetMainWallet() (*bitcoin_wallet.BitcoinWallet, error)
	GetAllAddresses() ([]address.BitcoinAddress, error)
}

// Handler serves the Bitcoin endpoints with explicitly injected dependencies.
type Handler struct {
	wallets walletManager
	repos   *repositories.Repositories
	network models.BitcoinNetwork
}

func NewHandler(wallets walletManager, repos *repositories.Repositories, network models.BitcoinNetwork) *Handler {
	return &Handler{wallets: wallets, repos: repos, network: network}
}

// Register mounts the Bitcoin routes on the given router.
func (h *Handler) Register(router *routes.Router) {
	router.Handle("GET /api/v1/bitcoin/{address}/balance", apperr.Wrap(h.GetBalance))
	router.Handle("GET /api/v1/bitcoin/tokens", apperr.Wrap(h.GetBitcoinTokens))
	router.Handle("GET /api/v1/bitcoin/main-wallet/address", apperr.Wrap(h.GetMainWalletAddress))
	router.Handle("POST /api/v1/bitcoin/validate-address", apperr.Wrap(h.ValidateAddress))
}

func (h *Handler) getBalance(ctx context.Context, address *address.BitcoinAddress) (*decimal.Decimal, error) {
	balance, err := h.repos.UTXO.GetBalance(ctx, address.String())
	if err != nil {
		return nil, err
	}

	return balance, nil
}

func (h *Handler) GetBalance(w http.ResponseWriter, r *http.Request) error {
	bitcoinAddress, err := address.NewBitcoinAddressFromString(r.PathValue("address"), h.network)
	if err != nil {
		return apperr.E(apperr.Invalid, "invalid bitcoin address", err)
	}

	balance, err := h.getBalance(r.Context(), bitcoinAddress)
	if err != nil {
		return apperr.E(apperr.Internal, "could not get balance", err)
	}

	return utils.RespondWithJSON(w, http.StatusOK, GetBalanceResponse{
		Balance: balance,
	})
}

func (h *Handler) GetMainWalletAddress(w http.ResponseWriter, r *http.Request) error {
	mainWallet, err := h.wallets.GetMainWallet()
	if err != nil {
		return apperr.E(apperr.Internal, "could not get main wallet address", err)
	}
	return routes.RespondMainWalletAddress(w, mainWallet.GetAddress().String())
}

func (h *Handler) GetBitcoinTokens(w http.ResponseWriter, r *http.Request) error {
	includeInactive, err := routes.QueryBool(r, "includeInactive", "IncludeInactive")
	if err != nil {
		return err
	}
	resp, err := routes.ListTokensForBlockchain(r.Context(), h.repos, constants.GetBitcoinBlockchainID(h.network), includeInactive)
	if err != nil {
		return apperr.E(apperr.Internal, "could not list tokens", err)
	}
	return utils.RespondWithJSON(w, http.StatusOK, resp)
}

func (h *Handler) ValidateAddress(w http.ResponseWriter, r *http.Request) error {
	return routes.RespondValidateAddress(w, r, func(addr string) error {
		_, err := address.NewBitcoinAddressFromString(addr, h.network)
		return err
	})
}
