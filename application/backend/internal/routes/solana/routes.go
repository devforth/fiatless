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
	"strings"

	"github.com/ggicci/httpin"
	"github.com/google/uuid"
	"github.com/gorilla/mux"
	"github.com/justinas/alice"
	"github.com/shopspring/decimal"
)

// walletManager is the subset of *solana.WalletManager the handlers depend on.
// Declared consumer-side so tests can inject a fake without a live node.
type walletManager interface {
	CreateWallet() (*solana_wallet.SolanaWallet, error)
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

// Register mounts the Solana subrouter on the given router.
func (h *Handler) Register(router *mux.Router) {
	s := router.PathPrefix("/api/v1/solana").Subrouter()
	s.Handle("/create-wallet", alice.New(httpin.NewInput(CreateWalletRequest{})).ThenFunc(apperr.Wrap(h.CreateWallet))).Methods("POST")
	s.Handle("/{address}/balance", alice.New(httpin.NewInput(GetBalanceRequest{})).ThenFunc(apperr.Wrap(h.GetBalance))).Methods("GET")
	s.Handle("/withdraw", alice.New(httpin.NewInput(WithdrawRequest{})).ThenFunc(apperr.Wrap(h.Withdraw))).Methods("POST")
	s.Handle("/tokens", alice.New(httpin.NewInput(routes.GetTokensRequest{})).ThenFunc(apperr.Wrap(h.GetSolanaTokens))).Methods("GET")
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
		Address: *wallet.GetAddress(),
		TagID:   request.Payload.TagID,
	}

	return utils.RespondWithJSON(w, http.StatusOK, response)
}

func (h *Handler) GetBalance(w http.ResponseWriter, r *http.Request) error {
	request := r.Context().Value(httpin.Input).(*GetBalanceRequest)

	solanaAddress, err := address.NewSolanaAddressFromString(request.Address)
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

func (h *Handler) Withdraw(w http.ResponseWriter, r *http.Request) error {
	request := r.Context().Value(httpin.Input).(*WithdrawRequest)
	if request.Payload == nil {
		return apperr.E(apperr.Invalid, "request body is required", nil)
	}

	amount, err := decimal.NewFromString(request.Payload.Amount)
	if err != nil {
		return apperr.E(apperr.Invalid, "invalid amount", err)
	}

	if err := routes.ValidateAmount(amount); err != nil {
		return err
	}

	wallet, err := h.wallets.GetMainWallet()
	if err != nil {
		return apperr.E(apperr.Internal, "could not get main wallet", err)
	}

	toAddress, err := address.NewSolanaAddressFromString(request.Payload.Address)
	if err != nil {
		return apperr.E(apperr.Invalid, "invalid address", err)
	}

	tx, err := wallet.Withdraw(toAddress, amount)
	if err != nil {
		return apperr.E(apperr.Internal, "withdrawal failed", err)
	}

	blockchainID := constants.GetSolanaBlockchainID(h.network)
	blockchain, err := h.repos.Blockchain.GetBlockchain(r.Context(), &models.Blockchain{ID: blockchainID})
	if err != nil {
		return apperr.E(apperr.Internal, "could not get blockchain", err)
	}

	solanaToken := constants.GetSolanaTokenID(h.network)
	tokenID, err := uuid.Parse(solanaToken)
	if err != nil {
		return apperr.E(apperr.Internal, "invalid configured SOL token", err)
	}
	if err := h.repos.Transaction.CreateTransaction(r.Context(), &models.Transaction{
		ID:        uuid.New(),
		TxID:      tx.TransactionID,
		Fee:       decimal.Zero,
		TokenID:   tokenID,
		ToAddress: toAddress.String(),
		Amount:    amount,
		Type:      models.TransactionTypeWithdraw,
	}); err != nil {
		return apperr.E(apperr.Internal, "could not record transaction", err)
	}

	response := WithdrawResponse{
		TransactionID: tx.TransactionID,
		ExplorerURL:   strings.Replace(blockchain.ExplorerURL, "{{tx_id}}", tx.TransactionID, 1),
	}

	return utils.RespondWithJSON(w, http.StatusOK, response)
}

func (h *Handler) GetMainWalletAddress(w http.ResponseWriter, r *http.Request) error {
	mainWallet, err := h.wallets.GetMainWallet()
	if err != nil {
		return apperr.E(apperr.Internal, "could not get main wallet", err)
	}
	return routes.RespondMainWalletAddress(w, mainWallet.GetAddress().String())
}

func (h *Handler) GetSolanaTokens(w http.ResponseWriter, r *http.Request) error {
	request := r.Context().Value(httpin.Input).(*routes.GetTokensRequest)
	resp, err := routes.ListTokensForBlockchain(r.Context(), h.repos, constants.GetSolanaBlockchainID(h.network), request.IncludeInactive)
	if err != nil {
		return apperr.E(apperr.Internal, "could not list tokens", err)
	}
	return utils.RespondWithJSON(w, http.StatusOK, resp)
}

func (h *Handler) ValidateAddress(w http.ResponseWriter, r *http.Request) error {
	request := r.Context().Value(httpin.Input).(*routes.ValidateAddressRequest)
	return routes.RespondValidateAddress(w, request.Payload, func(addr string) error {
		_, err := address.NewSolanaAddressFromString(addr)
		return err
	})
}
