package xrpl

import (
	xrpl_types "github.com/Peersyst/xrpl-go/xrpl/transaction/types"
)

type CreateWalletRequestBody struct {
	TagID string `json:"tag_id,omitempty"`
}

type CreateWalletRequest struct {
	Payload *CreateWalletRequestBody `in:"body=json"`
}

type CreateWalletResponse struct {
	Address xrpl_types.Address `json:"address"`
	TagID   string             `json:"tag_id,omitempty"`
}

type GetBalanceRequest struct {
	Address string `in:"path=address"`
}

type GetBalanceResponse struct {
	Balance string `json:"xrp_balance"`
}
