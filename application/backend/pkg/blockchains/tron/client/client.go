package client

import (
	"context"
	"crypto/ecdsa"
	"encoding/hex"
	"errors"
	"fiatless/pkg/blockchains/tron/address"
	"fiatless/pkg/blockchains/tron/client/grpc"
	tron_models "fiatless/pkg/blockchains/tron/models"
	api_tronpb "fiatless/pkg/proto/tron/api"
	"fiatless/pkg/proto/tron/core"
	"fmt"
	"log/slog"

	"github.com/shopspring/decimal"
	"google.golang.org/protobuf/proto"
)

type Tron struct {
	grpcClient *grpc.TronClient
}

func NewTron(grpcClient *grpc.TronClient) *Tron {
	return &Tron{grpcClient: grpcClient}
}

func (t *Tron) GetRawClient() api_tronpb.WalletClient {
	return t.grpcClient.GetRawClient()
}

func (t *Tron) GetAccount(addr string) (*core.Account, error) {
	tronAddress, err := address.NewTronAddressFromBase58(addr)
	if err != nil {
		return nil, fmt.Errorf("invalid tron address: %w", err)
	}
	return t.grpcClient.GetAccount(context.Background(), &core.Account{Address: tronAddress.Bytes()})
}

func (t *Tron) GetAccountBalance(addr string) (decimal.Decimal, error) {
	account, err := t.GetAccount(addr)
	if err != nil {
		return decimal.Zero, err
	}
	if account == nil {
		return decimal.Zero, nil
	}
	return decimal.NewFromInt(account.Balance).Shift(-6), nil
}

func (t *Tron) WithdrawTRX(privateKey *ecdsa.PrivateKey, toAddress *address.TronAddress, amount decimal.Decimal) (tron_models.TronWithdrawResponse, error) {
	fromAddress, err := address.NewTronAddressFromPrivateKey(privateKey)
	if err != nil {
		return tron_models.TronWithdrawResponse{}, err
	}

	tx, err := t.grpcClient.Transfer(fromAddress, toAddress, amount.Shift(6).IntPart())
	if err != nil {
		return tron_models.TronWithdrawResponse{}, err
	}

	signedTx, err := grpc.SignTx(tx.Transaction, privateKey)
	if err != nil {
		return tron_models.TronWithdrawResponse{}, err
	}

	result, err := t.grpcClient.BroadcastTransaction(context.Background(), signedTx)
	if err != nil {
		return tron_models.TronWithdrawResponse{}, err
	}

	if !result.Result {
		return tron_models.TronWithdrawResponse{}, errors.New("transaction failed: " + string(result.Message))
	}

	return tron_models.TronWithdrawResponse{TransactionID: hex.EncodeToString(tx.Txid)}, nil
}

func (t *Tron) ParseBlocks(ctx context.Context, wallets []address.TronAddress, tokens map[string]tron_models.TronParseBlocksToken, lastBlockNumber *uint64) (*tron_models.TronParseBlocksResponse, error) {
	latestBlock := t.grpcClient.GetNowBlock()
	if latestBlock == nil || latestBlock.BlockHeader == nil {
		return nil, errors.New("failed to get latest block")
	}
	latestBlockNum := uint64(latestBlock.BlockHeader.RawData.Number)

	start := latestBlockNum
	if lastBlockNumber != nil {
		start = *lastBlockNumber + 1
	}

	if start > latestBlockNum {
		return &tron_models.TronParseBlocksResponse{LastBlockNumber: latestBlockNum}, nil
	}

	end := latestBlockNum
	if end-start > 10 {
		end = start + 10
	}

	// Build lookup set for wallets
	walletSet := make(map[string]struct{})
	for _, w := range wallets {
		walletSet[w.String()] = struct{}{}
	}

	var allDeposits []tron_models.Deposit
	for i := start; i <= end; i++ {
		block := t.grpcClient.GetBlockByNum(int64(i))
		if block == nil {
			continue
		}
		deposits, err := t.ParseBlock(ctx, walletSet, tokens, block) // Pass generic set or slice?
		// I'll update ParseBlock to accept map[string]struct{}
		if err != nil {
			slog.Warn("tron: skipping block, parse failed", "block", i, "err", err)
			continue
		}
		allDeposits = append(allDeposits, deposits...)
	}

	return &tron_models.TronParseBlocksResponse{
		Deposits:        allDeposits,
		LastBlockNumber: end,
	}, nil
}

func (t *Tron) ParseBlock(ctx context.Context, wallets map[string]struct{}, tokens map[string]tron_models.TronParseBlocksToken, block *api_tronpb.BlockExtention) ([]tron_models.Deposit, error) {
	if block == nil || block.BlockHeader == nil {
		return nil, nil
	}

	deposits := []tron_models.Deposit{}
	blockTime := block.BlockHeader.RawData.Timestamp

	for _, tx := range block.Transactions {
		if tx.Transaction == nil || tx.Transaction.RawData == nil || len(tx.Transaction.RawData.Contract) == 0 {
			continue
		}
		contract := tx.Transaction.RawData.Contract[0]
		txID := hex.EncodeToString(tx.Txid)

		if contract.Type == core.Transaction_Contract_TransferContract {
			var transferCtx core.TransferContract
			if err := proto.Unmarshal(contract.Parameter.Value, &transferCtx); err != nil {
				continue
			}

			amount := decimal.NewFromInt(transferCtx.Amount).Shift(-6)
			toAddrBytes := transferCtx.ToAddress
			toAddrObj, err := address.NewTronAddressFromBytes(toAddrBytes)
			if err != nil {
				continue
			}
			toAddrStr := toAddrObj.String()

			if _, ok := wallets[toAddrStr]; !ok {
				continue
			}

			if tkn, ok := tokens[""]; ok {
				deposits = append(deposits, tron_models.Deposit{
					TxID:      txID,
					TokenID:   tkn.ID.String(),
					ToAddress: toAddrStr,
					Amount:    amount.String(),
					Timestamp: blockTime,
				})
			}

		} else if contract.Type == core.Transaction_Contract_TriggerSmartContract {
			var triggerCtx core.TriggerSmartContract
			if err := proto.Unmarshal(contract.Parameter.Value, &triggerCtx); err != nil {
				continue
			}
			contractAddrObj, err := address.NewTronAddressFromBytes(triggerCtx.ContractAddress)
			if err != nil {
				continue
			}
			contractAddr := contractAddrObj.String()
			if tkn, ok := tokens[contractAddr]; ok {
				// Check if data implies transfer to one of our wallets
				// Placeholder
				deposits = append(deposits, tron_models.Deposit{
					TxID:    txID,
					TokenID: tkn.ID.String(),
					// ...
				})
			}
		}
	}
	return deposits, nil
}
