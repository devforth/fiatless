package ethereum

import (
	"context"
	"math/big"

	"fiatless/pkg/blockchains/ethereum/models"
	"fiatless/pkg/services/etherscan"
)

// etherscanInternalTxProvider adapts the chain-agnostic Etherscan V2 client to
// the InternalTransactionProvider interface the block scanner consumes. It
// pins the chainid the V2 API requires, which also fixes the old V1 behavior
// of always querying mainnet regardless of the configured network.
type etherscanInternalTxProvider struct {
	client  *etherscan.Client
	chainID int64
}

func NewEtherscanInternalTxProvider(client *etherscan.Client, chainID int64) InternalTransactionProvider {
	return &etherscanInternalTxProvider{client: client, chainID: chainID}
}

func (p *etherscanInternalTxProvider) GetInternalTransactionsByBlockRange(startBlock big.Int, endBlock big.Int) ([]models.InternalTransaction, error) {
	rows, err := p.client.ListInternalTransactionsByBlockRange(context.Background(), p.chainID, startBlock.Int64(), endBlock.Int64(), 0, 0)
	if err != nil {
		return nil, err
	}
	out := make([]models.InternalTransaction, 0, len(rows))
	for _, r := range rows {
		out = append(out, models.InternalTransaction{
			BlockNumber:     r.BlockNumber,
			TimeStamp:       r.TimeStamp,
			Hash:            r.Hash,
			From:            r.From,
			To:              r.To,
			Value:           r.Value,
			ContractAddress: r.ContractAddress,
			Input:           r.Input,
			Type:            r.Type,
			Gas:             r.Gas,
			GasUsed:         r.GasUsed,
			TraceId:         r.TraceID,
			IsError:         r.IsError,
			ErrCode:         r.ErrCode,
		})
	}
	return out, nil
}
