package ethereum

import (
	"context"
	"errors"
	"fiatless/internal/apperr"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/routes"
	"fiatless/pkg/blockchains/ethereum/utils/address"
	"fiatless/pkg/registry"
	"fiatless/pkg/utils"
	"net/http"

	"github.com/go-co-op/gocron/v2"
)

// evmRegistry is the subset of *registry.Registry the handlers depend on:
// resolving a per-chain EVM wallet manager. Declared consumer-side so tests can
// inject a fake registry returning fake managers without a live node.
type evmRegistry interface {
	GetEVMManager(chainID int64) (registry.EVMWalletManager, error)
}

// Handler serves the unified EVM (Ethereum, BSC, dynamic chains) endpoints. It
// resolves the per-request chain manager from the injected registry.
type Handler struct {
	registry  evmRegistry
	repos     *repositories.Repositories
	scheduler gocron.Scheduler
}

func NewHandler(reg evmRegistry, repos *repositories.Repositories, scheduler gocron.Scheduler) *Handler {
	return &Handler{registry: reg, repos: repos, scheduler: scheduler}
}

// Register mounts the EVM routes (keyed by chain_id) on the given router.
func (h *Handler) Register(router *routes.Router) {
	router.Handle("GET /api/v1/ethereum/{chain_id}/{address}/balance", apperr.Wrap(h.GetBalance))
	router.Handle("GET /api/v1/ethereum/{chain_id}/tokens", apperr.Wrap(h.GetEthereumTokens))
	router.Handle("GET /api/v1/ethereum/{chain_id}/main-wallet/address", apperr.Wrap(h.GetMainWalletAddress))
	router.Handle("POST /api/v1/ethereum/{chain_id}/validate-address", apperr.Wrap(h.ValidateAddress))
}

func chainID(r *http.Request) (int64, error) {
	return routes.PathInt64(r, "chain_id", "ChainID")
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

func (h *Handler) GetBalance(w http.ResponseWriter, r *http.Request) error {
	chain, err := chainID(r)
	if err != nil {
		return err
	}
	includeERC20, err := routes.QueryBool(r, "include_erc20", "IncludeERC20")
	if err != nil {
		return err
	}
	includeETH, err := routes.QueryBool(r, "include_eth", "IncludeETH")
	if err != nil {
		return err
	}

	manager, err := h.registry.GetEVMManager(chain)
	if err != nil {
		return apperr.E(apperr.NotFound, "Blockchain manager not found", err)
	}

	ethereumAddress, err := address.NewEthereumAddressFromString(r.PathValue("address"))
	if err != nil {
		return apperr.E(apperr.Invalid, "invalid address", err)
	}

	response, err := h.getBalance(r.Context(), manager, ethereumAddress, includeERC20, includeETH)
	if err != nil {
		return apperr.E(apperr.Internal, "could not get balance", err)
	}

	return utils.RespondWithJSON(w, http.StatusOK, response)
}

func (h *Handler) GetEthereumTokens(w http.ResponseWriter, r *http.Request) error {
	chain, err := chainID(r)
	if err != nil {
		return err
	}
	includeInactive, err := routes.QueryBool(r, "includeInactive", "IncludeInactive")
	if err != nil {
		return err
	}

	manager, err := h.registry.GetEVMManager(chain)
	if err != nil {
		return apperr.E(apperr.NotFound, "Blockchain manager not found", err)
	}

	resp, err := routes.ListTokensForBlockchain(r.Context(), h.repos, manager.GetBlockchainID(), includeInactive)
	if err != nil {
		return apperr.E(apperr.Internal, "could not list tokens", err)
	}
	return utils.RespondWithJSON(w, http.StatusOK, resp)
}

func (h *Handler) GetMainWalletAddress(w http.ResponseWriter, r *http.Request) error {
	chain, err := chainID(r)
	if err != nil {
		return err
	}

	manager, err := h.registry.GetEVMManager(chain)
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
	return routes.RespondValidateAddress(w, r, func(addr string) error {
		_, err := address.NewEthereumAddressFromString(addr)
		return err
	})
}
