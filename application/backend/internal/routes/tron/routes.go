package tron

import (
	"encoding/json"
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
	"time"

	"github.com/ggicci/httpin"
	"github.com/go-co-op/gocron/v2"
	"github.com/google/uuid"
	"github.com/gorilla/mux"
	"github.com/justinas/alice"
	"github.com/shopspring/decimal"
	"gorm.io/datatypes"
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
	s.Handle("/start-sweeping", alice.New(httpin.NewInput(StartSweepingRequest{})).ThenFunc(apperr.Wrap(h.StartSweeping))).Methods("POST")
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

	// For TRC20, we currently only support off-chain balance (from DB) via GetBalanceOffChain.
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

func (h *Handler) StartSweeping(w http.ResponseWriter, r *http.Request) error {
	request := r.Context().Value(httpin.Input).(*StartSweepingRequest)
	if request.Payload == nil || request.Payload.MinAmount == nil {
		return apperr.E(apperr.Invalid, "min_amount is required", nil)
	}

	wallet, err := h.wallets.GetMainWallet()
	if err != nil {
		return apperr.E(apperr.Internal, "could not load main wallet", err)
	}
	tokenID, err := uuid.Parse(request.Payload.TokenID)
	if err != nil {
		return apperr.E(apperr.Invalid, "invalid token ID", err)
	}
	token, err := h.repos.Token.GetToken(r.Context(), &models.Token{ID: tokenID})
	if err != nil {
		return apperr.E(apperr.Internal, "could not load token", err)
	}
	walletDb, err := h.repos.Wallet.GetWalletByAddress(r.Context(), wallet.GetAddress().String())
	if err != nil {
		return apperr.E(apperr.Internal, "could not load wallet", err)
	}

	// Target wallet: where swept funds are sent. Defaults to the main wallet when
	// not provided; an arbitrary external address is accepted (format-validated
	// only, not required to be a wallet we own). Persisted in the session Meta.
	var targetAddress *address.TronAddress
	if request.Payload.TargetWallet != "" {
		targetAddress, err = address.NewTronAddressFromBase58(request.Payload.TargetWallet)
		if err != nil {
			return apperr.E(apperr.Invalid, "invalid target wallet address", err)
		}
	} else {
		targetAddress = wallet.GetAddress()
	}
	sessionMetaBytes, _ := json.Marshal(map[string]string{"target_wallet": targetAddress.String()})
	sessionMeta := datatypes.JSON(sessionMetaBytes)

	sweepingSession, err := h.repos.SweepingSession.CreateSweepingSession(r.Context(), &models.SweepingSession{
		ID:                 uuid.New(),
		WalletMetaID:       walletDb.MetaID,
		TokenID:            token.ID,
		MinAmountThreshold: *request.Payload.MinAmount,
		Meta:               &sessionMeta,
		CreatedAt:          time.Now(),
		Status:             models.SweepingSessionStatusPending,
	})
	if err != nil {
		return apperr.E(apperr.Internal, "could not create sweeping session", err)
	}
	wallets, err := h.wallets.GetWallets(true)
	if err != nil {
		return apperr.E(apperr.Internal, "could not load wallets", err)
	}
	mainWallet, err := h.wallets.GetMainWallet()
	if err != nil {
		return apperr.E(apperr.Internal, "could not load main wallet", err)
	}
	trxTokenID, err := uuid.Parse(constants.GetTRXTokenID(h.network))
	if err != nil {
		return apperr.E(apperr.Internal, "invalid configured TRX token", err)
	}
	if err := tasks.Schedule(h.scheduler, h.taskFactory.CreateTronSweepingTask(sweepingSession, wallets, *mainWallet, *mainWallet, targetAddress, 1*time.Hour, h.repos, trxTokenID)); err != nil {
		return apperr.E(apperr.Internal, "could not schedule sweeping task", err)
	}

	return utils.RespondWithJSON(w, http.StatusOK, StartSweepingResponse{
		SessionID: sweepingSession.ID.String(),
	})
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
