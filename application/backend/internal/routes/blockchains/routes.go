package blockchains

import (
	"encoding/json"
	"errors"
	"fiatless/internal/apperr"
	"fiatless/internal/constants"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/pkg/blockchains/evm/chainsource"
	"fiatless/pkg/utils"
	"fmt"
	"net/http"
	"strings"

	"github.com/ggicci/httpin"
	"github.com/gorilla/mux"
	"github.com/justinas/alice"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

// Handler serves the dynamic EVM-chain management endpoints.
type Handler struct {
	repos    *repositories.Repositories
	provider *chainsource.ChainIDNetworkProvider
}

func NewHandler(repos *repositories.Repositories) *Handler {
	return &Handler{
		repos:    repos,
		provider: chainsource.NewChainIDNetworkProvider(),
	}
}

// Register mounts the blockchain-management routes on the given router.
func (h *Handler) Register(router *mux.Router) {
	router.Handle("/api/v1/blockchains/evm/available", alice.New(httpin.NewInput(GetAvailableEVMChainsRequest{})).ThenFunc(apperr.Wrap(h.GetAvailableEVMChains))).Methods("GET")
	router.Handle("/api/v1/blockchains", alice.New(httpin.NewInput(CreateEVMChainRequest{})).ThenFunc(apperr.Wrap(h.CreateEVMChain))).Methods("POST")
}

func (h *Handler) GetAvailableEVMChains(w http.ResponseWriter, r *http.Request) error {
	chains, err := h.provider.GetAvailableChains(r.Context())
	if err != nil {
		return apperr.E(apperr.Internal, "could not list available chains", err)
	}

	response := GetAvailableEVMChainsResponse{
		Chains: chains,
	}

	return utils.RespondWithJSON(w, http.StatusOK, response)
}

func (h *Handler) CreateEVMChain(w http.ResponseWriter, r *http.Request) error {
	request := r.Context().Value(httpin.Input).(*CreateEVMChainRequest)

	if request.Payload == nil {
		return apperr.E(apperr.Invalid, "Invalid request body", nil)
	}

	req := request.Payload

	// Resolve native-coin metadata, falling back to the chain's own name/symbol
	// and the EVM-standard 18 decimals when the chain source didn't supply them.
	nativeName := req.NativeName
	if nativeName == "" {
		nativeName = req.Name
	}
	nativeSymbol := req.NativeSymbol
	if nativeSymbol == "" {
		nativeSymbol = req.Symbol
	}
	nativeDecimals := req.NativeDecimals
	if nativeDecimals <= 0 {
		nativeDecimals = 18
	}

	// Native coin for this EVM chain. Without it a dynamically added chain has no
	// tokens at all — not even its native coin — so it can't be used for balances,
	// withdrawals, or sweeping. The ID is derived from the numeric chain id, so
	// re-adding the same network reuses the coin instead of duplicating it
	// (matching the chain row below). Created before the chain so the chain can
	// reference it as its native coin.
	nativeCoinCode := fmt.Sprintf("evm-%d-native", req.ChainID)
	nativeCoinID := constants.DeriveCoinID(nativeCoinCode)
	existingCoin, err := h.repos.Coin.GetCoin(r.Context(), &models.Coin{ID: nativeCoinID})
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return apperr.E(apperr.Internal, "Failed to look up native coin", err)
	}
	if existingCoin == nil {
		if err := h.repos.Coin.AddCoin(r.Context(), &models.Coin{
			ID:       nativeCoinID,
			Code:     nativeCoinCode,
			Name:     nativeName,
			Symbol:   nativeSymbol,
			IsActive: true,
		}); err != nil {
			return apperr.E(apperr.Internal, "Failed to create native coin", err)
		}
	}

	meta := map[string]interface{}{
		"chain_id":  req.ChainID,
		"rpc_url":   req.RPCURL,
		"variables": req.Variables,
	}
	if req.Slip44 > 0 {
		// The dynamic EVM manager reads meta.slip44 to choose the BIP44 coin type
		// for key derivation (it defaults to Ethereum's 60 when absent).
		meta["slip44"] = req.Slip44
	}
	metaBytes, err := json.Marshal(meta)
	if err != nil {
		return apperr.E(apperr.Internal, "Failed to marshal meta", err)
	}
	metaJSON := datatypes.JSON(metaBytes)

	// Every blockchain network needs a logical chain parent (chain_id is NOT
	// NULL). A dynamically added EVM network is its own chain family, keyed by
	// its numeric EVM chain id so re-adding the same network resolves to the
	// same logical chain instead of creating a duplicate.
	chainCode := fmt.Sprintf("evm-%d", req.ChainID)
	chainID := constants.DeriveChainID(chainCode)
	if _, err := h.repos.Chain.GetChain(r.Context(), &models.Chain{ID: chainID}); err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return apperr.E(apperr.Internal, "Failed to look up chain", err)
		}
		if err := h.repos.Chain.AddChain(r.Context(), &models.Chain{
			ID:           chainID,
			Code:         chainCode,
			Name:         req.Name,
			Symbol:       req.Symbol,
			NativeCoinID: &nativeCoinID,
			IsActive:     true,
		}); err != nil {
			return apperr.E(apperr.Internal, "Failed to create chain", err)
		}
	}

	// EIP3091 explorers expose transactions at /tx/<hash>; store the same
	// {{tx_id}} template the seeded chains use so explorer links render correctly
	// (the chain source supplies only the base explorer URL).
	explorerURL := req.ExplorerURL
	if explorerURL != "" && !strings.Contains(explorerURL, "{{tx_id}}") {
		explorerURL = strings.TrimRight(explorerURL, "/") + "/tx/{{tx_id}}"
	}

	// Derive the blockchain id from the chain code so re-adding the same network
	// resolves to the same row instead of inserting a duplicate.
	blockchainID := constants.DeriveBlockchainID(chainCode)
	existingBlockchain, err := h.repos.Blockchain.GetBlockchainByID(r.Context(), blockchainID)
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return apperr.E(apperr.Internal, "Failed to look up blockchain", err)
	}

	blockchain := models.Blockchain{
		ID:          blockchainID,
		ChainID:     chainID,
		Name:        req.Name,
		Symbol:      req.Symbol,
		Network:     "EVM", // Use generic EVM network indicator
		ExplorerURL: explorerURL,
		Meta:        &metaJSON,
	}

	if existingBlockchain == nil {
		if err := h.repos.Blockchain.AddBlockchain(r.Context(), &blockchain); err != nil {
			return apperr.E(apperr.Internal, "Failed to create blockchain", err)
		}
	}

	// Native token: the native coin's deployment on this blockchain. An empty
	// contract address marks it native.
	nativeTokenID := constants.DeriveTokenID(blockchain.ID, "")
	existingToken, err := h.repos.Token.GetToken(r.Context(), &models.Token{ID: nativeTokenID})
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return apperr.E(apperr.Internal, "Failed to look up native token", err)
	}
	if existingToken == nil {
		if err := h.repos.Token.AddToken(r.Context(), &models.Token{
			ID:           nativeTokenID,
			CoinID:       nativeCoinID,
			Name:         nativeName,
			Symbol:       nativeSymbol,
			Type:         models.TokenTypeNative,
			Decimals:     nativeDecimals,
			BlockchainID: blockchain.ID,
		}); err != nil {
			return apperr.E(apperr.Internal, "Failed to create native token", err)
		}
	}

	return utils.RespondWithJSON(w, http.StatusCreated, CreateEVMChainResponse{
		ID: blockchain.ID.String(),
	})
}
