package chains

import (
	"fiatless/internal/models"

	"github.com/google/uuid"
)

type GetChainsRequest struct {
	IncludeInactive bool `in:"query=includeInactive"`
}

type GetChainRequest struct {
	ChainID string `in:"path=chain_id"`
}

type GetChainNetworksRequest struct {
	ChainID         string `in:"path=chain_id"`
	IncludeInactive bool   `in:"query=includeInactive"`
}

type GetChainResponse struct {
	ID           uuid.UUID  `json:"id"`
	Code         string     `json:"code"`
	Name         string     `json:"name"`
	Symbol       string     `json:"symbol"`
	NativeCoinID *uuid.UUID `json:"nativeCoinId,omitempty"`
	LogoURL      string     `json:"logoUrl"`
	IsActive     bool       `json:"isActive"`
}

type GetChainsResponse struct {
	Chains []GetChainResponse `json:"chains"`
}

// GetNetworkResponse is a concrete blockchain network of a chain. isActive is
// inherited from the logical chain because networks do not have a separate
// activation flag.
type GetNetworkResponse struct {
	ID          uuid.UUID                `json:"id"`
	ChainID     uuid.UUID                `json:"chainId"`
	Name        string                   `json:"name"`
	Symbol      string                   `json:"symbol"`
	Network     models.BlockchainNetwork `json:"network"`
	IsActive    bool                     `json:"isActive"`
	ExplorerURL string                   `json:"explorerUrl"`
}

type GetNetworksResponse struct {
	Networks []GetNetworkResponse `json:"networks"`
}
