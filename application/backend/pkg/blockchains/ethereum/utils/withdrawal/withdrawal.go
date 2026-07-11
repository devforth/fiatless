package withdrawal

import (
	"context"
	"fmt"
	"math/big"
	"regexp"
	"strconv"
	"sync"

	"fiatless/pkg/blockchains/ethereum/utils/address"
	"fiatless/pkg/blockchains/ethereum/utils/contract"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/shopspring/decimal"
)

type TransactionSigner interface {
	GetAddress() *address.EthereumAddress
	SignTransaction(tx *types.Transaction, chainID *big.Int) (*types.Transaction, error)
}

type WithdrawProcessor struct {
	Client *ethclient.Client
	Wallet TransactionSigner
	From   common.Address
	// ChainID is the configured chain id used for signing. It is authoritative
	// over the node's NetworkID (which can differ from the chain id on some
	// networks); signing with the wrong one yields a rejected or cross-chain
	// replayable transaction.
	ChainID *big.Int
}

func NewWithdrawalProcessor(client *ethclient.Client, wallet TransactionSigner, chainID *big.Int) *WithdrawProcessor {
	from := wallet.GetAddress()
	return &WithdrawProcessor{
		Client:  client,
		Wallet:  wallet,
		From:    common.HexToAddress(from.String()),
		ChainID: chainID,
	}
}

func (w *WithdrawProcessor) TransferToken(ctx context.Context, contract *contract.Contract, to common.Address, amount *decimal.Decimal) (*types.Transaction, error) {
	balanceOfFunc, err := contract.Functions.Get("balanceOf")
	if err != nil {
		return nil, fmt.Errorf("balanceOf method not found: %w", err)
	}

	decimalsFunc, err := contract.Functions.Get("decimals")
	if err != nil {
		return nil, fmt.Errorf("decimals method not found: %w", err)
	}

	transferFunc, err := contract.Functions.Get("transfer")
	if err != nil {
		return nil, fmt.Errorf("transfer method not found: %w", err)
	}

	var wg sync.WaitGroup
	var balanceOfCall []any
	var balanceEthWithDecimals *big.Int
	var gasPrice *big.Int
	var gasLimit uint64
	var nonce uint64
	var decimalsOfCall []any

	var BalanceErr error
	var BalanceEthErr error
	var GasPriceErr error
	var GasLimitErr error
	var NonceErr error
	var DecimalsErr error
	wg.Add(4)

	go func() {
		defer wg.Done()
		balanceEthWithDecimals, BalanceEthErr = w.Client.BalanceAt(ctx, w.From, nil)
	}()

	go func() {
		defer wg.Done()
		balanceOfCall, BalanceErr = balanceOfFunc.Call(ctx, w.From)
	}()

	go func() {
		defer wg.Done()
		decimalsOfCall, DecimalsErr = decimalsFunc.Call(ctx)
	}()

	go func() {
		defer wg.Done()
		gasPrice, GasPriceErr = w.Client.SuggestGasPrice(ctx)
	}()

	wg.Wait()

	if BalanceEthErr != nil {
		return nil, fmt.Errorf("failed to get balance: %w", BalanceEthErr)
	}

	if BalanceErr != nil {
		return nil, fmt.Errorf("failed to get balance: %w", BalanceErr)
	}
	if GasPriceErr != nil {
		return nil, fmt.Errorf("failed to get gas price: %w", GasPriceErr)
	}

	if DecimalsErr != nil {
		return nil, fmt.Errorf("failed to get decimals: %w", DecimalsErr)
	}

	if len(decimalsOfCall) == 0 {
		return nil, fmt.Errorf("decimals call returned no data")
	}
	decimals, ok := decimalsOfCall[0].(uint8)
	if !ok {
		return nil, fmt.Errorf("unexpected decimals type %T", decimalsOfCall[0])
	}
	if len(balanceOfCall) == 0 {
		return nil, fmt.Errorf("balance call returned no data")
	}
	balanceWithDecimals, ok := balanceOfCall[0].(*big.Int)
	if !ok || balanceWithDecimals == nil {
		return nil, fmt.Errorf("unexpected balance type %T", balanceOfCall[0])
	}
	amountWithDecimals := amount.Mul(decimal.NewFromInt(10).Pow(decimal.NewFromInt(int64(decimals))))
	balance := decimal.NewFromBigInt(balanceWithDecimals, -int32(decimals))

	if balance.Cmp(*amount) < 0 {
		return nil, fmt.Errorf("insufficient token balance. Need: %v, Have: %v", amount, balance)
	}
	data, err := transferFunc.ABIEntry.Inputs.Pack(to, amountWithDecimals.BigInt())
	if err != nil {
		return nil, err
	}
	txData := append(transferFunc.ABIEntry.ID, data...)

	gasLimit, GasLimitErr = w.Client.EstimateGas(ctx, ethereum.CallMsg{
		From:  w.From,
		To:    &contract.Address,
		Value: nil,
		Data:  txData,
	})
	if GasLimitErr != nil {
		re := regexp.MustCompile(`failed with (\d+) gas`)
		match := re.FindStringSubmatch(GasLimitErr.Error())
		if len(match) > 1 {
			parsedGasLimit, parseErr := strconv.ParseUint(match[1], 10, 64)
			if parseErr != nil {
				return nil, fmt.Errorf("parse estimated gas limit: %w", parseErr)
			}
			gasLimit = parsedGasLimit
		} else {
			return nil, fmt.Errorf("failed to estimate gas: %w", GasLimitErr)
		}
	}

	balanceEth := decimal.NewFromBigInt(balanceEthWithDecimals, int32(-18))
	finalAmountEth := decimal.NewFromBigInt(new(big.Int).Mul(big.NewInt(int64(gasLimit)), gasPrice), int32(-18))

	if balanceEth.Cmp(finalAmountEth) < 0 {
		return nil, fmt.Errorf("insufficient eth balance. Need: %v, Have: %v", finalAmountEth, balanceEth)
	}

	nonce, NonceErr = w.Client.PendingNonceAt(ctx, w.From)
	if NonceErr != nil {
		return nil, fmt.Errorf("failed to get nonce: %w", NonceErr)
	}

	// Prepare transaction
	tx := types.NewTransaction(
		nonce,
		contract.Address,
		big.NewInt(0),
		gasLimit,
		gasPrice,
		txData,
	)

	// Sign with the configured chain id (not the node's NetworkID, which can
	// differ on some chains and would produce a rejected or replayable tx).
	signedTx, err := w.Wallet.SignTransaction(tx, w.ChainID)
	if err != nil {
		return nil, err
	}

	// Send
	err = w.Client.SendTransaction(ctx, signedTx)
	if err != nil {
		return nil, err
	}

	return signedTx, nil
}

func (w *WithdrawProcessor) TransferETH(ctx context.Context, to common.Address, amount *decimal.Decimal) (*types.Transaction, error) {
	var wg sync.WaitGroup
	var balanceWithDecimals *big.Int
	var gasPrice *big.Int
	var gasLimit uint64
	var nonce uint64

	var BalanceErr error
	var GasPriceErr error
	var GasLimitErr error
	var NonceErr error

	wg.Add(3)
	amountWithDecimals := amount.Mul(decimal.NewFromInt(10).Pow(decimal.NewFromInt(18))).BigInt()
	go func() {
		defer wg.Done()
		balanceWithDecimals, BalanceErr = w.Client.BalanceAt(ctx, w.From, nil)
	}()

	go func() {
		defer wg.Done()
		gasPrice, GasPriceErr = w.Client.SuggestGasPrice(ctx)
	}()

	go func() {
		defer wg.Done()
		gasLimit, GasLimitErr = w.Client.EstimateGas(ctx, ethereum.CallMsg{
			From:  w.From,
			To:    &to,
			Value: amountWithDecimals,
			Data:  nil,
		})
	}()

	wg.Wait()

	if BalanceErr != nil {
		return nil, fmt.Errorf("failed to get balance: %w", BalanceErr)
	}
	if GasPriceErr != nil {
		return nil, fmt.Errorf("failed to get gas price: %w", GasPriceErr)
	}
	if GasLimitErr != nil {
		re := regexp.MustCompile(`failed with (\d+) gas`)
		match := re.FindStringSubmatch(GasLimitErr.Error())
		if len(match) > 1 {
			parsedGasLimit, parseErr := strconv.ParseUint(match[1], 10, 64)
			if parseErr != nil {
				return nil, fmt.Errorf("parse estimated gas limit: %w", parseErr)
			}
			gasLimit = parsedGasLimit
		} else {
			return nil, fmt.Errorf("failed to estimate gas: %w", GasLimitErr)
		}
	}

	finalAmount := decimal.NewFromBigInt(new(big.Int).Mul(big.NewInt(int64(gasLimit)), gasPrice), int32(-18)).Add(*amount)
	balance := decimal.NewFromBigInt(balanceWithDecimals, int32(-18))
	if balance.Cmp(finalAmount) < 0 {
		return nil, fmt.Errorf("insufficient balance. Need: %v, Have: %v", finalAmount, balance)
	}

	nonce, NonceErr = w.Client.PendingNonceAt(ctx, w.From)
	if NonceErr != nil {
		return nil, fmt.Errorf("failed to get nonce: %w", NonceErr)
	}

	// Prepare transaction
	tx := types.NewTransaction(
		nonce,
		to,
		amountWithDecimals,
		gasLimit,
		gasPrice,
		nil,
	)

	// Sign with the configured chain id (not the node's NetworkID, which can
	// differ on some chains and would produce a rejected or replayable tx).
	signedTx, err := w.Wallet.SignTransaction(tx, w.ChainID)
	if err != nil {
		return nil, err
	}

	// Send
	err = w.Client.SendTransaction(ctx, signedTx)
	if err != nil {
		return nil, err
	}

	return signedTx, nil
}

// TransferETHMax sends the entire native balance minus the network fee to `to`.
// It is the sweep / "send max" path: a plain TransferETH of the full balance can
// never succeed because the fee is charged on top of the amount, so a full-balance
// sweep must subtract the fee from the value sent.
func (w *WithdrawProcessor) TransferETHMax(ctx context.Context, to common.Address) (*types.Transaction, error) {
	var wg sync.WaitGroup
	var balanceWithDecimals, gasPrice *big.Int
	var nonce uint64
	var BalanceErr, GasPriceErr, NonceErr error

	wg.Add(3)
	go func() {
		defer wg.Done()
		balanceWithDecimals, BalanceErr = w.Client.BalanceAt(ctx, w.From, nil)
	}()
	go func() {
		defer wg.Done()
		gasPrice, GasPriceErr = w.Client.SuggestGasPrice(ctx)
	}()
	go func() {
		defer wg.Done()
		nonce, NonceErr = w.Client.PendingNonceAt(ctx, w.From)
	}()
	wg.Wait()

	if BalanceErr != nil {
		return nil, fmt.Errorf("failed to get balance: %w", BalanceErr)
	}
	if GasPriceErr != nil {
		return nil, fmt.Errorf("failed to get gas price: %w", GasPriceErr)
	}
	if NonceErr != nil {
		return nil, fmt.Errorf("failed to get nonce: %w", NonceErr)
	}

	// Intrinsic gas for a plain value transfer to an account is fixed at 21000.
	// Using it directly (instead of EstimateGas, which can fail when the value is
	// the whole balance) lets us compute the exact fee to leave behind.
	const gasLimit = uint64(21000)
	fee := new(big.Int).Mul(new(big.Int).SetUint64(gasLimit), gasPrice)
	if balanceWithDecimals.Cmp(fee) <= 0 {
		return nil, fmt.Errorf("balance %s does not cover the network fee %s", balanceWithDecimals, fee)
	}
	value := new(big.Int).Sub(balanceWithDecimals, fee)

	tx := types.NewTransaction(nonce, to, value, gasLimit, gasPrice, nil)
	signedTx, err := w.Wallet.SignTransaction(tx, w.ChainID)
	if err != nil {
		return nil, err
	}
	if err := w.Client.SendTransaction(ctx, signedTx); err != nil {
		return nil, err
	}
	return signedTx, nil
}
