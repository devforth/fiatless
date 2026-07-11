package utils

import (
	"context"
	"encoding/hex"
	"fiatless/pkg/blockchains/tron/address"
	"fiatless/pkg/blockchains/tron/client/grpc/utils"
	tron_models "fiatless/pkg/blockchains/tron/models"
	api_tronpb "fiatless/pkg/proto/tron/api"
	core_tronpb "fiatless/pkg/proto/tron/core"
	common_utils "fiatless/pkg/utils"
	"fmt"
	"sync"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/holiman/uint256"
	"github.com/shopspring/decimal"
)

type WithdrawProcessor struct {
	BaseWithdrawProcessor
	Wallet       *BaseTronWallet
	OwnerAddress *address.TronAddress
}

func NewWithdrawProcessor(client api_tronpb.WalletClient, wallet *BaseTronWallet) *WithdrawProcessor {
	return &WithdrawProcessor{
		BaseWithdrawProcessor: *NewBaseWithdrawProcessor(client),
		Wallet:                wallet,
		OwnerAddress:          wallet.GetAddress(),
	}
}

func (w *WithdrawProcessor) EstimateEnergy(ctx context.Context, contractData *core_tronpb.TriggerSmartContract) (int64, error) {
	tx, err := w.Client.TriggerConstantContract(ctx, contractData)
	if err != nil {
		return 0, fmt.Errorf("failed to trigger constant contract: %w", err)
	}

	return tx.EnergyUsed, nil
}

func (w *WithdrawProcessor) DetermineFeeLimit(ctx context.Context, chainParams *utils.ChainParams, energyUsed int64) (int64, error) {
	energyPrice, err := chainParams.GetChainParameter(ctx, "getEnergyFee")
	if err != nil {
		return 0, fmt.Errorf("failed to get energy price: %w", err)
	}

	return energyUsed * energyPrice, nil
}

func (w *WithdrawProcessor) TransferTRC20Token(ctx context.Context, contractAddress *address.TronAddress, to *address.TronAddress, amount decimal.Decimal, decimals int) (tron_models.TronWithdrawResponse, error) {
	contract, err := NewTRC20Contract(w.Client, contractAddress)
	if err != nil {
		return tron_models.TronWithdrawResponse{}, fmt.Errorf("failed to create TRC20 contract: %w", err)
	}

	balanceMethod, err := contract.Functions.Get("balanceOf")
	if err != nil {
		return tron_models.TronWithdrawResponse{}, fmt.Errorf("failed to get balance method: %w", err)
	}

	// 1. Resolve token decimals and read the on-chain balance.
	// decimals is immutable under the TRC20 standard, so a caller-supplied value
	// (cached in our DB) is authoritative and lets us skip an RPC — which matters
	// against strict free-node rate limits. It is read on-chain only as a fallback
	// when no valid value was provided (decimals <= 0). The balance always comes
	// from chain: it changes, and re-reading it guards against broadcasting a
	// doomed transfer when our DB is ahead of the chain.
	var wg sync.WaitGroup
	var balanceResult []any
	var balanceErr error
	var decimalsResult []any
	var decimalsErr error
	fetchDecimals := decimals <= 0

	wg.Add(1)
	go func() {
		defer wg.Done()
		balanceResult, balanceErr = balanceMethod.Call(ctx, w.OwnerAddress.Bytes())
	}()

	if fetchDecimals {
		decimalsMethod, mErr := contract.Functions.Get("decimals")
		if mErr != nil {
			return tron_models.TronWithdrawResponse{}, fmt.Errorf("failed to get decimals method: %w", mErr)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			decimalsResult, decimalsErr = decimalsMethod.Call(ctx)
		}()
	}

	wg.Wait()

	if fetchDecimals {
		if decimalsErr != nil {
			return tron_models.TronWithdrawResponse{}, fmt.Errorf("failed to get decimals: %w", decimalsErr)
		}
		if len(decimalsResult) == 0 {
			return tron_models.TronWithdrawResponse{}, fmt.Errorf("decimals call returned no data")
		}
		onChainDecimals, ok := decimalsResult[0].(uint8)
		if !ok {
			return tron_models.TronWithdrawResponse{}, fmt.Errorf("unexpected decimals type %T", decimalsResult[0])
		}
		decimals = int(onChainDecimals)
	}

	if balanceErr != nil {
		return tron_models.TronWithdrawResponse{}, fmt.Errorf("failed to get balance: %w", balanceErr)
	}
	if len(balanceResult) == 0 {
		return tron_models.TronWithdrawResponse{}, fmt.Errorf("balance call returned no data")
	}
	balanceBytes, ok := balanceResult[0].([]byte)
	if !ok {
		return tron_models.TronWithdrawResponse{}, fmt.Errorf("unexpected balance type %T", balanceResult[0])
	}
	// 2. Convert balance and amount to decimals
	balanceWithDecimals := uint256.NewInt(0).SetBytes(balanceBytes)
	amountWithDecimals := uint256.NewInt(0).SetBytes(amount.Mul(decimal.NewFromInt(10).Pow(decimal.NewFromInt(int64(decimals)))).BigInt().Bytes())

	balanceDec, err := decimal.NewFromString(balanceWithDecimals.String())
	if err != nil {
		return tron_models.TronWithdrawResponse{}, fmt.Errorf("failed to convert balance to decimal: %w", err)
	}
	// balanceDec is the raw integer balance; the human-readable balance is it
	// shifted right by `decimals` (i.e. divided by 10^decimals), NOT divided by
	// the decimals count. Getting this wrong breaks the insufficient-balance guard.
	balance := balanceDec.Shift(-int32(decimals))

	if amount.GreaterThan(balance) {
		return tron_models.TronWithdrawResponse{}, fmt.Errorf("insufficient token balance. Need %s tokens, have %s tokens",
			amount.String(), balance.String())
	}

	// 3. Prepare contract call data
	method := "transfer"
	addressType, _ := abi.NewType("address", "", nil)
	uint256Type, _ := abi.NewType("uint256", "", nil)
	arguments := abi.Arguments{
		{Type: addressType},
		{Type: uint256Type},
	}

	data, err := arguments.Pack(to, amountWithDecimals)
	if err != nil {
		return tron_models.TronWithdrawResponse{}, fmt.Errorf("failed to pack function data for transfer: %w", err)
	}

	selector := common_utils.GetFunctionSelector(method + "(address,uint256)")
	callData := append(selector, data...)

	// 4. Build transaction
	builder := NewTronTransactionBuilder(w.Wallet)
	block, err := w.Client.GetNowBlock2(ctx, &api_tronpb.EmptyMessage{})
	if err != nil {
		return tron_models.TronWithdrawResponse{}, fmt.Errorf("failed to get current block: %w", err)
	}
	builder.SetReferenceBlock(block)

	contractData := core_tronpb.TriggerSmartContract{
		OwnerAddress:    w.OwnerAddress.Bytes(),
		ContractAddress: contractAddress.Bytes(),
		Data:            callData,
		CallValue:       0,
	}

	builder.SetContractType(core_tronpb.Transaction_Contract_TriggerSmartContract)
	builder.SetContractData(&contractData)

	// 5. Estimate energy and set fee limit
	estimateEnergy, err := w.EstimateEnergy(ctx, &contractData)
	if err != nil {
		return tron_models.TronWithdrawResponse{}, fmt.Errorf("failed to estimate energy: %w", err)
	}

	chainParams := utils.NewChainParams(w.Client)
	err = chainParams.InitChainParams(ctx)
	if err != nil {
		return tron_models.TronWithdrawResponse{}, fmt.Errorf("failed to initialize chain params: %w", err)
	}

	feeLimit, err := w.DetermineFeeLimit(ctx, chainParams, estimateEnergy)
	if err != nil {
		return tron_models.TronWithdrawResponse{}, fmt.Errorf("failed to determine fee limit: %w", err)
	}

	builder.SetFeeLimit(feeLimit)

	// 6. Build and sign transaction
	tx, err := builder.Build()
	if err != nil {
		return tron_models.TronWithdrawResponse{}, fmt.Errorf("failed to build transaction: %w", err)
	}

	_, err = builder.Sign()
	if err != nil {
		return tron_models.TronWithdrawResponse{}, fmt.Errorf("failed to sign transaction: %w", err)
	}

	// 7. Calculate required resources
	estimateBandwidth, err := builder.CalculateBandwidth()
	if err != nil {
		return tron_models.TronWithdrawResponse{}, fmt.Errorf("failed to calculate bandwidth: %w", err)
	}

	bandwidthCost, energyCost, _, err := w.CalculateResources(ctx, chainParams, w.OwnerAddress, nil, estimateBandwidth, estimateEnergy)
	if err != nil {
		return tron_models.TronWithdrawResponse{}, fmt.Errorf("failed to calculate resources: %w", err)
	}

	requiredTRX := bandwidthCost.Add(energyCost)

	// 8. Check TRX balance is sufficient for fees
	trxBalance, err := w.GetAccountTRXBalance(ctx, w.OwnerAddress)
	if err != nil {
		return tron_models.TronWithdrawResponse{}, fmt.Errorf("failed to get TRX balance: %w", err)
	}

	if requiredTRX.GreaterThan(trxBalance) {
		return tron_models.TronWithdrawResponse{}, fmt.Errorf("insufficient TRX balance for fees. Need %s TRX, have %s TRX",
			requiredTRX.String(), trxBalance.String())
	}

	// 9. Derive txID before broadcast. If it cannot be derived, abort before any
	// network side effect so callers can safely retry.
	txID, err := GetTxID(tx)
	if err != nil {
		return tron_models.TronWithdrawResponse{}, fmt.Errorf("failed to derive transaction ID: %w", err)
	}

	err = w.BroadcastTransaction(ctx, tx)
	if err != nil {
		return tron_models.TronWithdrawResponse{}, fmt.Errorf("failed to broadcast transaction: %w", err)
	}

	// tx.Ret is populated by the network on the result; a locally built tx may
	// have an empty Ret, so guard before indexing to avoid a panic.
	var fee decimal.Decimal
	if len(tx.Ret) > 0 {
		fee = decimal.NewFromInt(tx.Ret[0].GetFee()).Div(decimal.NewFromInt(1000000))
	}

	return tron_models.TronWithdrawResponse{
		TransactionID: txID,
		Fee:           fee,
	}, nil
}

func (w *WithdrawProcessor) Withdraw(ctx context.Context, toAddress *address.TronAddress, amount decimal.Decimal) (tron_models.TronWithdrawResponse, error) {
	// 1. Build transaction
	builder := NewTronTransactionBuilder(w.Wallet)
	block, err := w.Client.GetNowBlock2(ctx, nil)
	if err != nil {
		return tron_models.TronWithdrawResponse{}, fmt.Errorf("failed to get block: %w", err)
	}

	amountBigInt := amount.Mul(decimal.NewFromInt(1000000)).BigInt()

	builder.SetReferenceBlock(block)
	tx, err := builder.
		TransferTRX(toAddress, amountBigInt).
		Build()
	if err != nil {
		return tron_models.TronWithdrawResponse{}, fmt.Errorf("failed to create transaction: %w", err)
	}

	_, err = builder.Sign()
	if err != nil {
		return tron_models.TronWithdrawResponse{}, fmt.Errorf("failed to sign transaction: %w", err)
	}

	// 2. Calculate required bandwidth
	txBandwidth, err := builder.CalculateBandwidth()
	if err != nil {
		return tron_models.TronWithdrawResponse{}, fmt.Errorf("failed to calculate bandwidth: %w", err)
	}

	// 3. Calculate fees
	chainParams := utils.NewChainParams(w.Client)
	err = chainParams.InitChainParams(ctx)
	if err != nil {
		return tron_models.TronWithdrawResponse{}, fmt.Errorf("failed to initialize chain params: %w", err)
	}

	bandwidthCost, _, activationFee, err := w.CalculateResources(ctx, chainParams, w.OwnerAddress, toAddress, txBandwidth, 0)
	if err != nil {
		return tron_models.TronWithdrawResponse{}, fmt.Errorf("failed to calculate resources: %w", err)
	}

	// 4. Calculate total cost
	totalCost := amount.Add(activationFee).Add(bandwidthCost)

	// 5. Check if balance is sufficient
	accountBalance, err := w.GetAccountTRXBalance(ctx, w.OwnerAddress)
	if err != nil {
		return tron_models.TronWithdrawResponse{}, fmt.Errorf("failed to get account balance: %w", err)
	}

	if totalCost.GreaterThan(accountBalance) {
		return tron_models.TronWithdrawResponse{}, fmt.Errorf("insufficient balance. Need %s TRX, have %s TRX",
			totalCost.String(), accountBalance.String())
	}

	// 6. Derive txID before broadcast. If it cannot be derived, abort before any
	// network side effect so callers can safely retry.
	txID, err := GetTxID(tx)
	if err != nil {
		return tron_models.TronWithdrawResponse{}, fmt.Errorf("failed to derive transaction ID: %w", err)
	}

	err = w.BroadcastTransaction(ctx, tx)
	if err != nil {
		return tron_models.TronWithdrawResponse{}, fmt.Errorf("failed to broadcast transaction: %w", err)
	}

	// 8. Get transaction. GetTransactionInfoById wants the raw 32-byte hash, not
	// the hex string, so decode txID first.
	txIDBytes, err := hex.DecodeString(txID)
	if err != nil {
		return tron_models.TronWithdrawResponse{}, fmt.Errorf("failed to decode transaction id: %w", err)
	}
	txInfo, err := w.Client.GetTransactionInfoById(ctx, &api_tronpb.BytesMessage{Value: txIDBytes})
	if err != nil {
		return tron_models.TronWithdrawResponse{}, fmt.Errorf("failed to get transaction: %w", err)
	}

	txFee := decimal.NewFromInt(txInfo.Fee).Div(decimal.NewFromInt(1000000))

	return tron_models.TronWithdrawResponse{
		TransactionID: txID,
		Fee:           txFee,
	}, nil
}

// WithdrawMax sweeps the entire TRX balance (minus bandwidth/activation fees) to
// toAddress. A normal Withdraw of the full balance can never succeed because the
// fees are charged on top of the amount. It estimates the fees from a
// representative transaction (tx size, hence bandwidth, is independent of the
// amount) and then defers to Withdraw for the actual fee re-check and broadcast.
func (w *WithdrawProcessor) WithdrawMax(ctx context.Context, toAddress *address.TronAddress) (tron_models.TronWithdrawResponse, error) {
	balance, err := w.GetAccountTRXBalance(ctx, w.OwnerAddress)
	if err != nil {
		return tron_models.TronWithdrawResponse{}, fmt.Errorf("failed to get account balance: %w", err)
	}

	builder := NewTronTransactionBuilder(w.Wallet)
	block, err := w.Client.GetNowBlock2(ctx, nil)
	if err != nil {
		return tron_models.TronWithdrawResponse{}, fmt.Errorf("failed to get block: %w", err)
	}
	builder.SetReferenceBlock(block)
	if _, err := builder.TransferTRX(toAddress, balance.Mul(decimal.NewFromInt(SUN_TO_TRX)).BigInt()).Build(); err != nil {
		return tron_models.TronWithdrawResponse{}, fmt.Errorf("failed to build transaction: %w", err)
	}
	if _, err := builder.Sign(); err != nil {
		return tron_models.TronWithdrawResponse{}, fmt.Errorf("failed to sign transaction: %w", err)
	}
	txBandwidth, err := builder.CalculateBandwidth()
	if err != nil {
		return tron_models.TronWithdrawResponse{}, fmt.Errorf("failed to calculate bandwidth: %w", err)
	}

	chainParams := utils.NewChainParams(w.Client)
	if err := chainParams.InitChainParams(ctx); err != nil {
		return tron_models.TronWithdrawResponse{}, fmt.Errorf("failed to initialize chain params: %w", err)
	}
	bandwidthCost, _, activationFee, err := w.CalculateResources(ctx, chainParams, w.OwnerAddress, toAddress, txBandwidth, 0)
	if err != nil {
		return tron_models.TronWithdrawResponse{}, fmt.Errorf("failed to calculate resources: %w", err)
	}

	fees := bandwidthCost.Add(activationFee)
	sendAmount := balance.Sub(fees)
	if sendAmount.LessThanOrEqual(decimal.Zero) {
		return tron_models.TronWithdrawResponse{}, fmt.Errorf("balance %s does not cover sweep fees %s", balance, fees)
	}

	return w.Withdraw(ctx, toAddress, sendAmount)
}
