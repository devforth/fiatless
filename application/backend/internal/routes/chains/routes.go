package chains

import (
	"net/http"

	"fiatless/internal/apperr"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/routes"
	"fiatless/pkg/utils"

	"github.com/google/uuid"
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
func (h *Handler) Register(router *routes.Router) {
	router.Handle("GET /api/v1/chains", apperr.Wrap(h.GetChains))
	router.Handle("GET /api/v1/chains/{chain_id}", apperr.Wrap(h.GetChain))
	router.Handle("GET /api/v1/chains/{chain_id}/networks", apperr.Wrap(h.GetChainNetworks))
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
	includeInactive, err := routes.QueryBool(r, "includeInactive", "IncludeInactive")
	if err != nil {
		return err
	}
	filter := &models.Chain{}
	if !includeInactive {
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
	chainID, err := uuid.Parse(r.PathValue("chain_id"))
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
	includeInactive, err := routes.QueryBool(r, "includeInactive", "IncludeInactive")
	if err != nil {
		return err
	}
	chainID, err := uuid.Parse(r.PathValue("chain_id"))
	if err != nil {
		return apperr.E(apperr.Invalid, "Invalid chain ID", err)
	}
	chain, err := h.repos.Chain.GetChainWithNetworks(r.Context(), chainID)
	if err != nil {
		return apperr.E(apperr.NotFound, "Chain not found", err)
	}
	resp := GetNetworksResponse{}
	if !includeInactive && !chain.IsActive {
		return utils.RespondWithJSON(w, http.StatusOK, resp)
	}
	for _, b := range chain.Networks {
		resp.Networks = append(resp.Networks, toNetworkResponse(b, chain.IsActive))
	}
	return utils.RespondWithJSON(w, http.StatusOK, resp)
}
