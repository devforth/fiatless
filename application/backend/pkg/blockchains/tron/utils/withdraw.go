package utils

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fiatless/pkg/blockchains/tron/address"
	"fiatless/pkg/blockchains/tron/client/grpc/utils"
	api_tronpb "fiatless/pkg/proto/tron/api"
	core_tronpb "fiatless/pkg/proto/tron/core"
	"fmt"

	"github.com/shopspring/decimal"
	"google.golang.org/protobuf/proto"
)

const (
	SUN_TO_TRX = 1000000 // 1 TRX = 1,000,000 SUN
)

type BaseWithdrawProcessor struct {
	Client api_tronpb.WalletClient
}

func NewBaseWithdrawProcessor(client api_tronpb.WalletClient) *BaseWithdrawProcessor {
	return &BaseWithdrawProcessor{
		Client: client,
	}
}

func (w *BaseWithdrawProcessor) GetAccountResource(ctx context.Context, addr *address.TronAddress) (*api_tronpb.AccountResourceMessage, error) {
	return w.Client.GetAccountResource(ctx, &core_tronpb.Account{Address: addr.Bytes()})
}

func (w *BaseWithdrawProcessor) GetAccount(ctx context.Context, addr *address.TronAddress) (*core_tronpb.Account, error) {
	return w.Client.GetAccount(ctx, &core_tronpb.Account{Address: addr.Bytes()})
}

func (w *BaseWithdrawProcessor) GetAccountTRXBalance(ctx context.Context, addr *address.TronAddress) (decimal.Decimal, error) {
	account, err := w.GetAccount(ctx, addr)
	if err != nil {
		return decimal.Zero, fmt.Errorf("failed to get account: %w", err)
	}
	balance := decimal.NewFromInt(account.Balance).Div(decimal.NewFromInt(SUN_TO_TRX))
	return balance, nil
}

func (w *BaseWithdrawProcessor) BroadcastTransaction(ctx context.Context, tx *core_tronpb.Transaction) error {
	broadcastResult, err := w.Client.BroadcastTransaction(ctx, tx)
	if err != nil {
		txID, _ := GetTxID(tx)
		if broadcastResult != nil {
			return fmt.Errorf("failed to broadcast transaction (txID: %s): %v, result code: %s, message: %s",
				txID, err, broadcastResult.GetCode().String(), string(broadcastResult.GetMessage()))
		} else {
			return fmt.Errorf("failed to broadcast transaction (txID: %s): %w", txID, err)
		}
	}

	if !broadcastResult.GetResult() {
		txID, _ := GetTxID(tx)
		return fmt.Errorf("broadcast successful but transaction failed (txID: %s): result code: %s, message: %s",
			txID, broadcastResult.GetCode().String(), string(broadcastResult.GetMessage()))
	}

	return nil
}

// CalculateResources calculates all required resources (bandwidth, energy, activation fees) in a single call
func (w *BaseWithdrawProcessor) CalculateResources(ctx context.Context, chainParams *utils.ChainParams, fromAddr *address.TronAddress, toAddr *address.TronAddress, requiredBandwidth int64, requiredEnergy int64) (bandwidthCost decimal.Decimal, energyCost decimal.Decimal, activationFee decimal.Decimal, err error) {
	// Get resource information once
	fromResource, err := w.GetAccountResource(ctx, fromAddr)
	if err != nil {
		return decimal.Zero, decimal.Zero, decimal.Zero, fmt.Errorf("failed to get account resource: %w", err)
	}

	recipientRequiresActivation := false
	if toAddr != nil {
		toAccount, err := w.GetAccount(ctx, toAddr)
		if err != nil {
			return decimal.Zero, decimal.Zero, decimal.Zero, fmt.Errorf("failed to get recipient account: %w", err)
		}
		recipientRequiresActivation = toAccount == nil || len(toAccount.GetAddress()) == 0
	}

	availableBandwidth := fromResource.GetFreeNetLimit() + fromResource.GetNetLimit() - fromResource.GetFreeNetUsed() - fromResource.GetNetUsed()
	availableAccountBandwidth := fromResource.GetNetLimit() - fromResource.GetNetUsed()

	// Calculate bandwidth cost. Account activation uses the separate
	// create-account bandwidth flow, not normal/free transaction bandwidth.
	if !recipientRequiresActivation && availableBandwidth < requiredBandwidth {
		bandwidthPrice, err := chainParams.GetChainParameter(ctx, "getTransactionFee")
		if err != nil {
			return decimal.Zero, decimal.Zero, decimal.Zero, fmt.Errorf("failed to get bandwidth price: %w", err)
		}
		bandwidthCost = decimal.NewFromInt(requiredBandwidth * bandwidthPrice).Div(decimal.NewFromInt(SUN_TO_TRX))
	}

	// Calculate energy cost
	availableEnergy := fromResource.EnergyLimit - fromResource.EnergyUsed
	if availableEnergy < requiredEnergy {
		energyPrice, err := chainParams.GetChainParameter(ctx, "getEnergyFee")
		if err != nil {
			return decimal.Zero, decimal.Zero, decimal.Zero, fmt.Errorf("failed to get energy price: %w", err)
		}
		energyNeeded := requiredEnergy - availableEnergy
		energyCost = decimal.NewFromInt(energyNeeded * energyPrice).Div(decimal.NewFromInt(SUN_TO_TRX))
	}

	// Calculate activation fee if needed
	if recipientRequiresActivation {
		createAccountCost, err := chainParams.GetChainParameter(ctx, "getCreateNewAccountFeeInSystemContract")
		if err != nil {
			return decimal.Zero, decimal.Zero, decimal.Zero, fmt.Errorf("failed to get create account fee: %w", err)
		}
		activationFee = decimal.NewFromInt(createAccountCost).Div(decimal.NewFromInt(SUN_TO_TRX))

		createAccountBandwidthRate, err := chainParams.GetChainParameter(ctx, "getCreateNewAccountBandwidthRate")
		if err != nil {
			return decimal.Zero, decimal.Zero, decimal.Zero, fmt.Errorf("failed to get create account bandwidth rate: %w", err)
		}
		requiredCreateAccountBandwidth := requiredBandwidth * createAccountBandwidthRate

		if availableAccountBandwidth < requiredCreateAccountBandwidth {
			createAccountFee, err := chainParams.GetChainParameter(ctx, "getCreateAccountFee")
			if err != nil {
				return decimal.Zero, decimal.Zero, decimal.Zero, fmt.Errorf("failed to get create account fee: %w", err)
			}
			bandwidthFee := decimal.NewFromInt(createAccountFee).Div(decimal.NewFromInt(SUN_TO_TRX))
			activationFee = activationFee.Add(bandwidthFee)
		}
	}

	return bandwidthCost, energyCost, activationFee, nil
}
func GetTxID(tx *core_tronpb.Transaction) (string, error) {
	rawData, err := proto.Marshal(tx.GetRawData())
	if err != nil {
		return "", fmt.Errorf("failed to marshal transaction raw data: %w", err)
	}
	txHash := sha256.Sum256(rawData)
	txID := hex.EncodeToString(txHash[:])
	return txID, nil
}
