package tron

import (
	"fiatless/internal/apperr"
	"fiatless/internal/constants"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/routes"
	"fiatless/internal/tasks"
	"fiatless/pkg/blockchains/tron/address"
	tron_wallet "fiatless/pkg/blockchains/tron/wallet"
	"fiatless/pkg/utils"
	"net/http"
	"strings"

	"github.com/ggicci/httpin"
	"github.com/go-co-op/gocron/v2"
	"github.com/google/uuid"
	"github.com/gorilla/mux"
	"github.com/justinas/alice"
	"github.com/shopspring/decimal"
)

// walletManager is the subset of *tron.WalletManager the handlers depend on.
// Declaring it consumer-side (here, not in the tron package) keeps the contract
// minimal and lets tests inject a fake without a live node.
type walletManager interface {
	CreateWallet() (*tron_wallet.TronWallet, error)
	GetWallet(addr string) (*tron_wallet.TronWallet, error)
	GetMainWallet() (*tron_wallet.TronWallet, error)
	GetWallets(excludeMainWallet bool) ([]*tron_wallet.TronWallet, error)
}

// WalletBackfillTrigger schedules the one-time history download for a freshly
// created wallet. nil when wallet history sync is disabled.
type WalletBackfillTrigger func(walletAddress string)

// Handler serves the Tron endpoints with explicitly injected dependencies. The
// scheduler/factory are needed by StartSweeping to schedule sweeping jobs.
type Handler struct {
	wallets     walletManager
	repos       *repositories.Repositories
	network     models.TronNetwork
	scheduler   gocron.Scheduler
	taskFactory *tasks.TaskFactory
	backfill    WalletBackfillTrigger
}

func NewHandler(wallets walletManager, repos *repositories.Repositories, network models.TronNetwork, scheduler gocron.Scheduler, taskFactory *tasks.TaskFactory, backfill WalletBackfillTrigger) *Handler {
	return &Handler{
		wallets:     wallets,
		repos:       repos,
		network:     network,
		scheduler:   scheduler,
		taskFactory: taskFactory,
		backfill:    backfill,
	}
}

// Register mounts the Tron subrouter on the given router.
func (h *Handler) Register(router *mux.Router) {
	s := router.PathPrefix("/api/v1/tron").Subrouter()
	s.Handle("/create-wallet", alice.New(httpin.NewInput(CreateWalletRequest{})).ThenFunc(apperr.Wrap(h.CreateWallet))).Methods("POST")
	s.Handle("/{address}/balance", alice.New(httpin.NewInput(GetBalanceRequest{})).ThenFunc(apperr.Wrap(h.GetBalance))).Methods("GET")
	s.Handle("/withdraw", alice.New(httpin.NewInput(WithdrawRequest{})).ThenFunc(apperr.Wrap(h.Withdraw))).Methods("POST")
	s.Handle("/main-wallet/address", alice.New(httpin.NewInput(routes.GetMainWalletAddressRequest{})).ThenFunc(apperr.Wrap(h.GetMainWalletAddress))).Methods("GET")
	s.Handle("/tokens", alice.New(httpin.NewInput(routes.GetTokensRequest{})).ThenFunc(apperr.Wrap(h.GetTronTokens))).Methods("GET")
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

	// Download the address's history right away instead of rescanning old
	// blocks: a derived address may already carry transactions the
	// forward-only scanner will never see.
	if h.backfill != nil {
		h.backfill(wallet.GetAddress().String())
	}

	response := CreateWalletResponse{
		Address: *wallet.GetAddress(),
		TagID:   request.Payload.TagID,
	}

	return utils.RespondWithJSON(w, http.StatusOK, response)
}

func (h *Handler) GetBalance(w http.ResponseWriter, r *http.Request) error {
	request := r.Context().Value(httpin.Input).(*GetBalanceRequest)

	if !request.IncludeResources && !request.IncludeTRC20 && !request.IncludeTRC10 && !request.IncludeTRX {
		return apperr.E(apperr.Invalid, "no include parameters provided", nil)
	}

	tronAddress, err := address.NewTronAddressFromBase58(request.Address)
	if err != nil {
		return apperr.E(apperr.Invalid, "invalid address", err)
	}
	wallet, err := h.wallets.GetWallet(tronAddress.String())
	if err != nil {
		return apperr.E(apperr.Internal, "could not load wallet", err)
	}

	response := make(map[string]interface{})

	if request.IncludeTRX {
		balance, err := wallet.GetBalance()
		if err != nil {
			return apperr.E(apperr.Internal, "could not get balance", err)
		}
		response["TRX"] = balance
	}

	// TRC-20 has no on-chain balance read here. The referenced
	// GetBalanceOffChain does not exist; the legacy DB sum it pointed at drifts
	// upward by cumulative gas and has no callers on purpose (see
	// SQLTransactionRepository.GetBalance). A project's real balance comes from
	// project_asset_postings.
	if request.IncludeTRC20 {
		blockchain, err := h.repos.Blockchain.GetBlockchainBySymbolAndNetwork(r.Context(), "TRX", models.BlockchainNetwork(h.network))
		if err != nil {
			return apperr.E(apperr.Internal, "could not load blockchain", err)
		}

		tokens, err := h.repos.Token.GetTokensByTypeAndBlockchain(r.Context(), models.TokenTypeTRC20, blockchain.ID)
		if err != nil {
			return apperr.E(apperr.Internal, "could not load tokens", err)
		}
		trc20Balances := make(map[string]decimal.Decimal)
		for _, token := range tokens {
			if token.ContractAddress == nil {
				continue
			}
			bal, err := h.repos.Wallet.Balance(r.Context(), wallet.GetAddress().String(), token.ID)
			if err != nil {
				return apperr.E(apperr.Internal, "could not get token balance", err)
			}
			if bal == nil {
				trc20Balances[*token.ContractAddress] = decimal.Zero
			} else {
				trc20Balances[*token.ContractAddress] = *bal
			}
		}
		response["TRC20"] = trc20Balances
	}

	return utils.RespondWithJSON(w, http.StatusOK, response)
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
		return apperr.E(apperr.Internal, "could not load main wallet", err)
	}

	tronAddress, err := address.NewTronAddressFromBase58(request.Payload.Address)
	if err != nil {
		return apperr.E(apperr.Invalid, "invalid address", err)
	}

	var transactionID string
	var tokenID uuid.UUID
	if request.Payload.ContractAddress != "" {
		tokenAddress, err := address.NewTronAddressFromBase58(request.Payload.ContractAddress)
		if err != nil {
			return apperr.E(apperr.Invalid, "invalid token address", err)
		}
		// Load the token first: we need its decimals to skip an on-chain
		// decimals() lookup, and resolving it up front means an unknown token
		// fails before we broadcast (and pay fees) rather than after.
		tIdentifier := request.Payload.ContractAddress
		token, err := h.repos.Token.GetTokenByBlockchainAndContractAddress(r.Context(), constants.GetTronBlockchainID(h.network), &tIdentifier)
		if err != nil {
			return apperr.E(apperr.Internal, "could not load token", err)
		}
		tokenID = token.ID

		resp, err := wallet.WithdrawTRC20(tronAddress, tokenAddress, amount, token.Decimals)
		if err != nil {
			return apperr.E(apperr.Internal, "could not withdraw token", err)
		}
		transactionID = resp.TransactionID
	} else {
		resp, err := wallet.Withdraw(tronAddress, amount)
		if err != nil {
			return apperr.E(apperr.Internal, "could not withdraw TRX", err)
		}
		transactionID = resp.TransactionID

		tID := constants.GetTRXTokenID(h.network)
		tokenID, err = uuid.Parse(tID)
		if err != nil {
			return apperr.E(apperr.Internal, "invalid configured TRX token", err)
		}
		if _, err := h.repos.Token.GetToken(r.Context(), &models.Token{ID: tokenID}); err != nil {
			return apperr.E(apperr.Internal, "could not load token", err)
		}
	}

	// Record the outflow as a debit on the main (source) wallet — the balance
	// ledger is keyed by the wallet whose funds moved, not the external recipient.
	if _, err := h.repos.Transaction.RecordWithdrawal(r.Context(), tokenID, wallet.GetAddress().String(), amount, decimal.Zero, transactionID); err != nil {
		return apperr.E(apperr.Internal, "could not record transaction", err)
	}

	blockchainID := constants.GetTronBlockchainID(h.network)
	blockchain, err := h.repos.Blockchain.GetBlockchain(r.Context(), &models.Blockchain{ID: blockchainID})
	if err != nil {
		return apperr.E(apperr.Internal, "could not load blockchain", err)
	}

	response := WithdrawResponse{
		TransactionID: transactionID,
		ExplorerURL:   strings.Replace(blockchain.ExplorerURL, "{{tx_id}}", transactionID, 1),
	}

	return utils.RespondWithJSON(w, http.StatusOK, response)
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
