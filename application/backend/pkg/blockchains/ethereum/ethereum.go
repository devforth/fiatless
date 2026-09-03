package ethereum

import (
	"context"
	"fiatless/pkg/blockchains/ethereum/models"
	"fiatless/pkg/blockchains/ethereum/utils/address"
	"fiatless/pkg/blockchains/ethereum/utils/client"
)

type EthClient struct {
	rpcClient *client.EthereumClient
	chainId   int64
}

func NewEthereum(rpcClient *client.EthereumClient, chainId int64) *EthClient {
	return &EthClient{
		rpcClient: rpcClient,
		chainId:   chainId,
	}
}

func (e *EthClient) GetBalance(address address.EthereumAddress, includeETH bool, erc20Tokens []address.EthereumAddress) (models.EthereumWalletBalance, error) {
	ctx := context.Background()
	balance, err := e.rpcClient.GetBalance(ctx, address, includeETH, erc20Tokens)
	if err != nil {
		return models.EthereumWalletBalance{}, err
	}

	return balance, nil
}

func (e *EthClient) LatestBlockNumber(ctx context.Context) (uint64, error) {
	return e.rpcClient.BlockNumber(ctx)
}

func (e *EthClient) GetChainId() int64 {
	return e.chainId
}
