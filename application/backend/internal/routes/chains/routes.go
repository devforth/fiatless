package chains

import (
	"net/http"

	"fiatless/internal/apperr"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/pkg/utils"

	"github.com/ggicci/httpin"
	"github.com/google/uuid"
	"github.com/gorilla/mux"
	"github.com/justinas/alice"
)

// Handler serves the logical-chain endpoints: the chain family identity and its
// concrete networks. Mounted at /api/v1/chains so the existing /api/v1/blockchains
// routes can stay network-oriented during migration.
type Handler struct {
	repos *repositories.Repositories
}

func NewHandler(repos *repositories.Repositories) *Handler {
	return &Handler{repos: repos}
}

// Register mounts the chain endpoints on the given router.
func (h *Handler) Register(router *mux.Router) {
	router.Handle("/api/v1/chains", alice.New(httpin.NewInput(GetChainsRequest{})).ThenFunc(apperr.Wrap(h.GetChains))).Methods("GET")
	router.Handle("/api/v1/chains/{chain_id}", alice.New(httpin.NewInput(GetChainRequest{})).ThenFunc(apperr.Wrap(h.GetChain))).Methods("GET")
	router.Handle("/api/v1/chains/{chain_id}/networks", alice.New(httpin.NewInput(GetChainNetworksRequest{})).ThenFunc(apperr.Wrap(h.GetChainNetworks))).Methods("GET")
}

func toChainResponse(c models.Chain) GetChainResponse {
	return GetChainResponse{
		ID:           c.ID,
		Code:         c.Code,
		Name:         c.Name,
		Symbol:       c.Symbol,
		NativeCoinID: c.NativeCoinID,
		LogoURL:      c.LogoURL,
		IsActive:     c.IsActive,
	}
}

func toNetworkResponse(b models.Blockchain, chainActive bool) GetNetworkResponse {
	return GetNetworkResponse{
		ID:          b.ID,
		ChainID:     b.ChainID,
		Name:        b.Name,
		Symbol:      b.Symbol,
		Network:     b.Network,
		IsActive:    chainActive,
		ExplorerURL: b.ExplorerURL,
	}
}

func (h *Handler) GetChains(w http.ResponseWriter, r *http.Request) error {
	request := r.Context().Value(httpin.Input).(*GetChainsRequest)
	filter := &models.Chain{}
	if !request.IncludeInactive {
		filter.IsActive = true
	}
	chainRows, err := h.repos.Chain.GetChains(r.Context(), filter)
	if err != nil {
		return apperr.E(apperr.Internal, "could not list chains", err)
	}
	resp := GetChainsResponse{}
	for _, c := range chainRows {
		resp.Chains = append(resp.Chains, toChainResponse(c))
	}
	return utils.RespondWithJSON(w, http.StatusOK, resp)
}

func (h *Handler) GetChain(w http.ResponseWriter, r *http.Request) error {
	request := r.Context().Value(httpin.Input).(*GetChainRequest)
	chainID, err := uuid.Parse(request.ChainID)
	if err != nil {
		return apperr.E(apperr.Invalid, "Invalid chain ID", err)
	}
	chain, err := h.repos.Chain.GetChain(r.Context(), &models.Chain{ID: chainID})
	if err != nil {
		return apperr.E(apperr.NotFound, "Chain not found", err)
	}
	return utils.RespondWithJSON(w, http.StatusOK, toChainResponse(*chain))
}

// GetChainNetworks returns the chain's concrete networks (active-only unless
// includeInactive).
func (h *Handler) GetChainNetworks(w http.ResponseWriter, r *http.Request) error {
	request := r.Context().Value(httpin.Input).(*GetChainNetworksRequest)
	chainID, err := uuid.Parse(request.ChainID)
	if err != nil {
		return apperr.E(apperr.Invalid, "Invalid chain ID", err)
	}
	chain, err := h.repos.Chain.GetChainWithNetworks(r.Context(), chainID)
	if err != nil {
		return apperr.E(apperr.NotFound, "Chain not found", err)
	}
	resp := GetNetworksResponse{}
	if !request.IncludeInactive && !chain.IsActive {
		return utils.RespondWithJSON(w, http.StatusOK, resp)
	}
	for _, b := range chain.Networks {
		resp.Networks = append(resp.Networks, toNetworkResponse(b, chain.IsActive))
	}
	return utils.RespondWithJSON(w, http.StatusOK, resp)
}
