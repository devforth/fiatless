package solana

import (
	"fiatless/pkg/blockchains/solana/address"

	"github.com/shopspring/decimal"
)

type CreateWalletRequestBody struct {
	TagID string `json:"tag_id,omitempty"`
}

type CreateWalletRequest struct {
	Payload *CreateWalletRequestBody `in:"body=json"`
}

type CreateWalletResponse struct {
	Address address.SolanaAddress `json:"address"`
	TagID   string                `json:"tag_id,omitempty"`
}

type GetBalanceRequest struct {
	Address string `in:"path=address"`
}

type GetBalanceResponse struct {
	Balance *decimal.Decimal `json:"sol_balance,omitempty"`
}
