package ethereum

import (
	"fiatless/pkg/blockchains/ethereum/utils/address"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
)

type CreateWalletRequestBody struct {
	TagID string `json:"tag_id,omitempty"`
}

type CreateWalletRequest struct {
	ChainID int64                    `in:"path=chain_id"`
	Payload *CreateWalletRequestBody `in:"body=json"`
}

type CreateWalletResponse struct {
	Address address.EthereumAddress `json:"address"`
	TagID   string                  `json:"tag_id,omitempty"`
}

type GetBalanceRequest struct {
	ChainID      int64  `in:"path=chain_id"`
	Address      string `in:"path=address"`
	IncludeERC20 bool   `in:"query=include_erc20"`
	IncludeETH   bool   `in:"query=include_eth"`
}

type GetTokensRequest struct {
	ChainID         int64 `in:"path=chain_id"`
	IncludeInactive bool  `in:"query=includeInactive"`
}

type GetMainWalletAddressRequest struct {
	ChainID int64 `in:"path=chain_id"`
}

type ERC20Balance struct {
	TokenID uuid.UUID       `json:"token_id"`
	Balance decimal.Decimal `json:"balance"`
}

type GetBalanceResponse struct {
	Balance       *decimal.Decimal `json:"eth_balance,omitempty"`
	ERC20Balances []ERC20Balance   `json:"erc20_balances,omitempty"`
}
