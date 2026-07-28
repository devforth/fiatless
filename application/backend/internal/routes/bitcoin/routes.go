package bitcoin

import (
	"context"
	"fiatless/internal/apperr"
	"fiatless/internal/constants"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/routes"
	"fiatless/pkg/blockchains/bitcoin/address"
	bitcoin_models "fiatless/pkg/blockchains/bitcoin/models"
	bitcoin_wallet "fiatless/pkg/blockchains/bitcoin/wallet"
	"fiatless/pkg/utils"
	"net/http"

	"github.com/ggicci/httpin"
	"github.com/gorilla/mux"
	"github.com/justinas/alice"
	"github.com/shopspring/decimal"
)

// walletManager is the subset of *bitcoin.WalletManager the handlers depend on.
// Declared consumer-side so tests can inject a fake without a live node.
type walletManager interface {
	CreateWallet() (*bitcoin_wallet.BitcoinWallet, error)
	GetMainWallet() (*bitcoin_wallet.BitcoinWallet, error)
	GetAllAddresses() ([]address.BitcoinAddress, error)
	Withdraw(to *address.BitcoinAddress, amount decimal.Decimal) (bitcoin_models.BitcoinWithdrawResponse, error)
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

// Register mounts the Bitcoin subrouter on the given router.
func (h *Handler) Register(router *mux.Router) {
	s := router.PathPrefix("/api/v1/bitcoin").Subrouter()
	s.Handle("/{address}/balance", alice.New(httpin.NewInput(GetBalanceRequest{})).ThenFunc(apperr.Wrap(h.GetBalance))).Methods("GET")
	s.Handle("/create-wallet", alice.New(httpin.NewInput(CreateWalletRequest{})).ThenFunc(apperr.Wrap(h.CreateWallet))).Methods("POST")
	s.Handle("/tokens", alice.New(httpin.NewInput(routes.GetTokensRequest{})).ThenFunc(apperr.Wrap(h.GetBitcoinTokens))).Methods("GET")
	s.Handle("/main-wallet/address", alice.New(httpin.NewInput(routes.GetMainWalletAddressRequest{})).ThenFunc(apperr.Wrap(h.GetMainWalletAddress))).Methods("GET")
	s.Handle("/validate-address", alice.New(httpin.NewInput(routes.ValidateAddressRequest{})).ThenFunc(apperr.Wrap(h.ValidateAddress))).Methods("POST")
}

func (h *Handler) getBalance(ctx context.Context, address *address.BitcoinAddress) (*decimal.Decimal, error) {
	balance, err := h.repos.UTXO.GetBalance(ctx, address.String())
	if err != nil {
		return nil, err
	}

	return balance, nil
}

func (h *Handler) GetBalance(w http.ResponseWriter, r *http.Request) error {
	request := r.Context().Value(httpin.Input).(*GetBalanceRequest)

	bitcoinAddress, err := address.NewBitcoinAddressFromString(request.Address, h.network)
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
		Address: *wallet.GetAddress(),
		TagID:   request.Payload.TagID,
	}

	return utils.RespondWithJSON(w, http.StatusOK, response)
}

func (h *Handler) GetMainWalletAddress(w http.ResponseWriter, r *http.Request) error {
	mainWallet, err := h.wallets.GetMainWallet()
	if err != nil {
		return apperr.E(apperr.Internal, "could not get main wallet address", err)
	}
	return routes.RespondMainWalletAddress(w, mainWallet.GetAddress().String())
}

func (h *Handler) GetBitcoinTokens(w http.ResponseWriter, r *http.Request) error {
	request := r.Context().Value(httpin.Input).(*routes.GetTokensRequest)
	resp, err := routes.ListTokensForBlockchain(r.Context(), h.repos, constants.GetBitcoinBlockchainID(h.network), request.IncludeInactive)
	if err != nil {
		return apperr.E(apperr.Internal, "could not list tokens", err)
	}
	return utils.RespondWithJSON(w, http.StatusOK, resp)
}

func (h *Handler) ValidateAddress(w http.ResponseWriter, r *http.Request) error {
	request := r.Context().Value(httpin.Input).(*routes.ValidateAddressRequest)
	return routes.RespondValidateAddress(w, request.Payload, func(addr string) error {
		_, err := address.NewBitcoinAddressFromString(addr, h.network)
		return err
	})
}
