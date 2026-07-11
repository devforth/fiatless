package ethereum

import (
	"context"
	"encoding/json"
	"errors"
	"fiatless/internal/apperr"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/routes"
	"fiatless/internal/tasks"
	"fiatless/pkg/blockchains/ethereum/utils/address"
	eth_wallet "fiatless/pkg/blockchains/ethereum/utils/wallet"
	"fiatless/pkg/registry"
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

// evmRegistry is the subset of *registry.Registry the handlers depend on:
// resolving a per-chain EVM wallet manager. Declared consumer-side so tests can
// inject a fake registry returning fake managers without a live node.
type evmRegistry interface {
	GetEVMManager(chainID int64) (registry.EVMWalletManager, error)
}

// WalletBackfillTrigger schedules the one-time history download for a freshly
// created wallet. nil when wallet history sync is disabled.
type WalletBackfillTrigger func(chainID int64, walletAddress string)

// Handler serves the unified EVM (Ethereum, BSC, dynamic chains) endpoints. It
// resolves the per-request chain manager from the injected registry.
type Handler struct {
	registry    evmRegistry
	repos       *repositories.Repositories
	scheduler   gocron.Scheduler
	taskFactory *tasks.TaskFactory
	backfill    WalletBackfillTrigger
}

func NewHandler(reg evmRegistry, repos *repositories.Repositories, scheduler gocron.Scheduler, taskFactory *tasks.TaskFactory, backfill WalletBackfillTrigger) *Handler {
	return &Handler{registry: reg, repos: repos, scheduler: scheduler, taskFactory: taskFactory, backfill: backfill}
}

// Register mounts the EVM subrouter (keyed by chain_id) on the given router.
func (h *Handler) Register(router *mux.Router) {
	s := router.PathPrefix("/api/v1/ethereum/{chain_id}").Subrouter()
	s.Handle("/create-wallet", alice.New(httpin.NewInput(CreateWalletRequest{})).ThenFunc(apperr.Wrap(h.CreateWallet))).Methods("POST")
	s.Handle("/{address}/balance", alice.New(httpin.NewInput(GetBalanceRequest{})).ThenFunc(apperr.Wrap(h.GetBalance))).Methods("GET")
	s.Handle("/withdraw", alice.New(httpin.NewInput(WithdrawRequest{})).ThenFunc(apperr.Wrap(h.Withdraw))).Methods("POST")
	s.Handle("/start-sweeping", alice.New(httpin.NewInput(StartSweepingRequest{})).ThenFunc(apperr.Wrap(h.StartSweeping))).Methods("POST")
	s.Handle("/tokens", alice.New(httpin.NewInput(GetTokensRequest{})).ThenFunc(apperr.Wrap(h.GetEthereumTokens))).Methods("GET")
	s.Handle("/main-wallet/address", alice.New(httpin.NewInput(GetMainWalletAddressRequest{})).ThenFunc(apperr.Wrap(h.GetMainWalletAddress))).Methods("GET")
	s.Handle("/validate-address", alice.New(httpin.NewInput(routes.ValidateAddressRequest{})).ThenFunc(apperr.Wrap(h.ValidateAddress))).Methods("POST")
}

func (h *Handler) getBalance(ctx context.Context, manager registry.EVMWalletManager, addrs *address.EthereumAddress, includeERC20 bool, includeETH bool) (*GetBalanceResponse, error) {
	wallet, err := manager.GetWallet(addrs.String())
	if err != nil {
		return nil, err
	}

	if !includeETH && !includeERC20 {
		return nil, errors.New("no include parameters provided")
	}

	blockchainID := manager.GetBlockchainID()
	tokens, err := h.repos.Token.GetTokensByTypeAndBlockchain(ctx, models.TokenTypeERC20, blockchainID)
	if err != nil {
		return nil, err
	}
	bep20Tokens, err := h.repos.Token.GetTokensByTypeAndBlockchain(ctx, models.TokenTypeBEP20, blockchainID)
	if err != nil {
		return nil, err
	}
	tokens = append(tokens, bep20Tokens...)

	response := GetBalanceResponse{}
	erc20Tokens := []address.EthereumAddress{}
	tokensMap := make(map[string]models.Token)
	if includeERC20 {
		for _, token := range tokens {
			erc20Token, err := address.NewEthereumAddressFromString(*token.ContractAddress)
			if err != nil {
				return nil, err
			}
			erc20Tokens = append(erc20Tokens, *erc20Token)
			tokensMap[erc20Token.String()] = token
		}
	}

	balance, err := wallet.GetBalance(includeETH, erc20Tokens)
	if err != nil {
		return nil, err
	}

	response.Balance = &balance.ETHBalance
	for _, token := range balance.ERC20Balances {
		response.ERC20Balances = append(response.ERC20Balances, ERC20Balance{
			TokenID: tokensMap[token.ContractAddress.String()].ID,
			Balance: token.Balance,
		})
	}

	return &response, nil
}

func (h *Handler) CreateWallet(w http.ResponseWriter, r *http.Request) error {
	request := r.Context().Value(httpin.Input).(*CreateWalletRequest)
	if request.Payload == nil {
		return apperr.E(apperr.Invalid, "request body is required", nil)
	}

	manager, err := h.registry.GetEVMManager(request.ChainID)
	if err != nil {
		return apperr.E(apperr.NotFound, "Blockchain manager not found", err)
	}

	wallet, err := manager.CreateWallet()
	if err != nil {
		return apperr.E(apperr.Internal, "could not create wallet", err)
	}

	// Download the address's history right away instead of rescanning old
	// blocks: a derived address may already carry transactions the
	// forward-only scanner will never see.
	if h.backfill != nil && wallet.GetAddress() != nil {
		h.backfill(request.ChainID, wallet.GetAddress().String())
	}

	response := CreateWalletResponse{
		Address: *wallet.GetAddress(),
		TagID:   request.Payload.TagID,
	}

	return utils.RespondWithJSON(w, http.StatusOK, response)
}

func (h *Handler) GetBalance(w http.ResponseWriter, r *http.Request) error {
	request := r.Context().Value(httpin.Input).(*GetBalanceRequest)

	manager, err := h.registry.GetEVMManager(request.ChainID)
	if err != nil {
		return apperr.E(apperr.NotFound, "Blockchain manager not found", err)
	}

	ethereumAddress, err := address.NewEthereumAddressFromString(request.Address)
	if err != nil {
		return apperr.E(apperr.Invalid, "invalid address", err)
	}

	response, err := h.getBalance(r.Context(), manager, ethereumAddress, request.IncludeERC20, request.IncludeETH)
	if err != nil {
		return apperr.E(apperr.Internal, "could not get balance", err)
	}

	return utils.RespondWithJSON(w, http.StatusOK, response)
}

func withdrawETH(ctx context.Context, manager registry.EVMWalletManager, fromWallet *eth_wallet.EthereumWallet, toAddress address.EthereumAddress, amount decimal.Decimal, token *models.Token) (*models.Transaction, error) {
	tx, err := fromWallet.Withdraw(&toAddress, amount, nil)
	if err != nil {
		return nil, err
	}

	return &models.Transaction{
		ID:        uuid.New(),
		TxID:      tx.TransactionID,
		Fee:       decimal.Zero,
		TokenID:   token.ID,
		ToAddress: toAddress.String(),
		Amount:    amount,
		Type:      models.TransactionTypeWithdraw,
	}, nil
}

func withdrawERC20(ctx context.Context, manager registry.EVMWalletManager, fromWallet *eth_wallet.EthereumWallet, toAddress address.EthereumAddress, amount decimal.Decimal, token *models.Token) (*models.Transaction, error) {
	if token.ContractAddress == nil || (token.Type != models.TokenTypeERC20 && token.Type != models.TokenTypeBEP20) {
		return nil, errors.New("invalid EVM token")
	}

	tokenAddress, err := address.NewEthereumAddressFromString(*token.ContractAddress)
	if err != nil {
		return nil, err
	}

	tx, err := fromWallet.Withdraw(&toAddress, amount, tokenAddress)
	if err != nil {
		return nil, err
	}

	return &models.Transaction{
		ID:        uuid.New(),
		TxID:      tx.TransactionID,
		Fee:       decimal.Zero,
		TokenID:   token.ID,
		ToAddress: toAddress.String(),
		Amount:    amount,
		Type:      models.TransactionTypeWithdraw,
	}, nil
}

func (h *Handler) Withdraw(w http.ResponseWriter, r *http.Request) error {
	request := r.Context().Value(httpin.Input).(*WithdrawRequest)
	if request.Payload == nil {
		return apperr.E(apperr.Invalid, "request body is required", nil)
	}

	manager, err := h.registry.GetEVMManager(request.ChainID)
	if err != nil {
		return apperr.E(apperr.NotFound, "Blockchain manager not found", err)
	}

	ethereumAddress, err := address.NewEthereumAddressFromString(request.Payload.Address)
	if err != nil {
		return apperr.E(apperr.Invalid, "invalid address", err)
	}

	amount, err := decimal.NewFromString(request.Payload.Amount)
	if err != nil {
		return apperr.E(apperr.Invalid, "invalid amount", err)
	}
	if err := routes.ValidateAmount(amount); err != nil {
		return err
	}

	mainWallet, err := manager.GetMainWallet()
	if err != nil {
		return apperr.E(apperr.Internal, "withdrawal failed", err)
	}

	if mainWallet.GetAddress().String() == ethereumAddress.String() {
		return apperr.E(apperr.Invalid, "Cannot withdraw to main wallet", nil)
	}

	var transaction *models.Transaction

	if request.Payload.TokenID != "" {
		id, err := uuid.Parse(request.Payload.TokenID)
		if err != nil {
			return apperr.E(apperr.Invalid, "invalid token id", err)
		}
		token, err := h.repos.Token.GetToken(r.Context(), &models.Token{ID: id})
		if err != nil {
			var appErr *apperr.Error
			if errors.As(err, &appErr) && appErr.Kind == apperr.NotFound {
				return apperr.E(apperr.NotFound, "token not found", err)
			}
			return apperr.E(apperr.Internal, "could not get token", err)
		}

		transaction, err = withdrawERC20(r.Context(), manager, mainWallet, *ethereumAddress, amount, token)
		if err != nil {
			return apperr.E(apperr.Internal, "withdrawal failed", err)
		}
	} else {
		nativeTokens, err := h.repos.Token.GetActiveTokens(r.Context(), &models.Token{BlockchainID: manager.GetBlockchainID(), Type: models.TokenTypeNative})
		if err != nil {
			return apperr.E(apperr.Internal, "could not load native token", err)
		}
		if len(nativeTokens) == 0 {
			return apperr.E(apperr.Invalid, "native token not configured", nil)
		}
		transaction, err = withdrawETH(r.Context(), manager, mainWallet, *ethereumAddress, amount, &nativeTokens[0])
		if err != nil {
			return apperr.E(apperr.Internal, "withdrawal failed", err)
		}
	}

	if err := h.repos.Transaction.CreateTransaction(r.Context(), transaction); err != nil {
		return apperr.E(apperr.Internal, "could not record transaction", err)
	}
	blockchainID := manager.GetBlockchainID()
	blockchain, err := h.repos.Blockchain.GetBlockchain(r.Context(), &models.Blockchain{ID: blockchainID})
	if err != nil {
		return apperr.E(apperr.Internal, "withdrawal failed", err)
	}

	response := WithdrawResponse{
		TransactionID: transaction.TxID,
		ExplorerURL:   strings.Replace(blockchain.ExplorerURL, "{{tx_id}}", transaction.TxID, 1),
	}

	return utils.RespondWithJSON(w, http.StatusOK, response)
}

func (h *Handler) StartSweeping(w http.ResponseWriter, r *http.Request) error {
	request := r.Context().Value(httpin.Input).(*StartSweepingRequest)

	manager, err := h.registry.GetEVMManager(request.ChainID)
	if err != nil {
		return apperr.E(apperr.NotFound, "Blockchain manager not found", err)
	}
	if request.Payload == nil || request.Payload.MinAmount == nil {
		return apperr.E(apperr.Invalid, "min_amount is required", nil)
	}

	tokenID, err := uuid.Parse(request.Payload.TokenID)
	if err != nil {
		return apperr.E(apperr.Invalid, "invalid token ID", err)
	}
	token, err := h.repos.Token.GetToken(r.Context(), &models.Token{ID: tokenID, BlockchainID: manager.GetBlockchainID()})
	if err != nil {
		return apperr.E(apperr.Internal, "could not load token", err)
	}

	mainWallet, err := manager.GetMainWallet()
	if err != nil {
		return apperr.E(apperr.Internal, "could not load main wallet", err)
	}
	walletDb, err := h.repos.Wallet.GetWalletByAddress(r.Context(), mainWallet.GetAddress().String())
	if err != nil {
		return apperr.E(apperr.Internal, "could not load wallet", err)
	}

	// Target wallet: where swept funds are sent. Defaults to the main wallet when
	// not provided; an arbitrary external address is accepted (format-validated
	// only, not required to be a wallet we own). Persisted in the session Meta.
	var targetAddress *address.EthereumAddress
	if request.Payload.TargetWallet != "" {
		targetAddress, err = address.NewEthereumAddressFromString(request.Payload.TargetWallet)
		if err != nil {
			return apperr.E(apperr.Invalid, "invalid target wallet address", err)
		}
	} else {
		targetAddress = mainWallet.GetAddress()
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

	wallets, err := manager.GetWallets(true)
	if err != nil {
		return apperr.E(apperr.Internal, "could not load wallets", err)
	}
	if err := tasks.Schedule(h.scheduler, h.taskFactory.CreateEVMSweepingTask(sweepingSession, wallets, mainWallet, targetAddress, 30*time.Second, h.repos)); err != nil {
		return apperr.E(apperr.Internal, "could not schedule sweeping task", err)
	}

	return utils.RespondWithJSON(w, http.StatusOK, StartSweepingResponse{
		SessionID: sweepingSession.ID.String(),
	})
}

func (h *Handler) GetEthereumTokens(w http.ResponseWriter, r *http.Request) error {
	request := r.Context().Value(httpin.Input).(*GetTokensRequest)

	manager, err := h.registry.GetEVMManager(request.ChainID)
	if err != nil {
		return apperr.E(apperr.NotFound, "Blockchain manager not found", err)
	}

	resp, err := routes.ListTokensForBlockchain(r.Context(), h.repos, manager.GetBlockchainID(), request.IncludeInactive)
	if err != nil {
		return apperr.E(apperr.Internal, "could not list tokens", err)
	}
	return utils.RespondWithJSON(w, http.StatusOK, resp)
}

func (h *Handler) GetMainWalletAddress(w http.ResponseWriter, r *http.Request) error {
	request := r.Context().Value(httpin.Input).(*GetMainWalletAddressRequest)

	manager, err := h.registry.GetEVMManager(request.ChainID)
	if err != nil {
		return apperr.E(apperr.NotFound, "Blockchain manager not found", err)
	}

	mainWallet, err := manager.GetMainWallet()
	if err != nil {
		return apperr.E(apperr.Internal, "could not get main wallet", err)
	}
	return routes.RespondMainWalletAddress(w, mainWallet.GetAddress().String())
}

func (h *Handler) ValidateAddress(w http.ResponseWriter, r *http.Request) error {
	request := r.Context().Value(httpin.Input).(*routes.ValidateAddressRequest)
	return routes.RespondValidateAddress(w, request.Payload, func(addr string) error {
		_, err := address.NewEthereumAddressFromString(addr)
		return err
	})
}
