package ethereum

import (
	"github.com/google/uuid"
	"github.com/shopspring/decimal"
)

type ERC20Balance struct {
	TokenID uuid.UUID       `json:"token_id"`
	Balance decimal.Decimal `json:"balance"`
}

type GetBalanceResponse struct {
	Balance       *decimal.Decimal `json:"eth_balance,omitempty"`
	ERC20Balances []ERC20Balance   `json:"erc20_balances,omitempty"`
}
