package tron

import (
	"fiatless/pkg/blockchains/tron/address"
)

type CreateWalletRequestBody struct {
	TagID string `json:"tag_id,omitempty"`
}

type CreateWalletRequest struct {
	Payload *CreateWalletRequestBody `in:"body=json"`
}

type CreateWalletResponse struct {
	Address address.TronAddress `json:"address"`
	TagID   string              `json:"tag_id,omitempty"`
}

type GetBalanceRequest struct {
	Address          string `in:"path=address"`
	IncludeTRX       bool   `in:"query=include_trx"`
	IncludeResources bool   `in:"query=include_resources"`
	IncludeTRC20     bool   `in:"query=include_trc20"`
	IncludeTRC10     bool   `in:"query=include_trc10"`
}
