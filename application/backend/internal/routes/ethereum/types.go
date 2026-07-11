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

type WithdrawRequestBody struct {
	Address string `json:"address"`
	Amount  string `json:"amount"`
	TokenID string `json:"token_id,omitempty"`
}

type WithdrawRequest struct {
	ChainID int64                `in:"path=chain_id"`
	Payload *WithdrawRequestBody `in:"body=json"`
}

type WithdrawResponse struct {
	TransactionID string `json:"transaction_id"`
	ExplorerURL   string `json:"explorer_url"`
}

type StartSweepingRequestBody struct {
	MinAmount    *decimal.Decimal `json:"min_amount,omitempty"`
	TokenID      string           `json:"token_id"`
	TargetWallet string           `json:"target_wallet,omitempty"`
}

type StartSweepingRequest struct {
	ChainID int64                     `in:"path=chain_id"`
	Payload *StartSweepingRequestBody `in:"body=json"`
}

type StartSweepingResponse struct {
	SessionID string `json:"session_id"`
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
