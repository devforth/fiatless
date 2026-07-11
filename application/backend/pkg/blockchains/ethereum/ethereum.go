package ethereum

import (
	"context"
	"errors"
	"fiatless/pkg/blockchains/ethereum/models"
	"fiatless/pkg/blockchains/ethereum/utils/address"
	"fiatless/pkg/blockchains/ethereum/utils/client"
	"fiatless/pkg/blockchains/ethereum/utils/withdrawal"
	"fiatless/pkg/utils/set"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/shopspring/decimal"
)

var (
	TransferSignature = common.HexToHash("0xddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef")
)

type InternalTransactionProvider interface {
	GetInternalTransactionsByBlockRange(startBlock big.Int, endBlock big.Int) ([]models.InternalTransaction, error)
}

type EthClient struct {
	rpcClient           *client.EthereumClient
	internalTxsProvider InternalTransactionProvider
	chainId             int64

	withdrawLocks keyedMutex
}

func NewEthereum(rpcClient *client.EthereumClient, internalTxsProvider InternalTransactionProvider, chainId int64) *EthClient {
	return &EthClient{
		rpcClient:           rpcClient,
		internalTxsProvider: internalTxsProvider,
		chainId:             chainId,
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

func (e *EthClient) Withdrawal(wallet withdrawal.TransactionSigner, toAddress *address.EthereumAddress, amount decimal.Decimal, tokenAddress *address.EthereumAddress) (models.EthereumWithdrawResponse, error) {
	if toAddress == nil {
		return models.EthereumWithdrawResponse{}, errors.New("to address is nil")
	}

	from := wallet.GetAddress()
	if from == nil {
		return models.EthereumWithdrawResponse{}, errors.New("wallet address is nil")
	}
	unlock := e.withdrawLocks.lock(from.Hex())
	defer unlock()

	return e.rpcClient.Withdraw(context.Background(), wallet, *toAddress, &amount, tokenAddress, big.NewInt(e.chainId))
}

// SweepNative sends the entire native balance (minus fee) from the wallet's account
// to toAddress. Like Withdrawal it serializes per from-address to avoid a nonce
// race with any concurrent withdrawal from the same account.
func (e *EthClient) SweepNative(wallet withdrawal.TransactionSigner, toAddress *address.EthereumAddress) (models.EthereumWithdrawResponse, error) {
	if toAddress == nil {
		return models.EthereumWithdrawResponse{}, errors.New("to address is nil")
	}
	from := wallet.GetAddress()
	if from == nil {
		return models.EthereumWithdrawResponse{}, errors.New("wallet address is nil")
	}
	unlock := e.withdrawLocks.lock(from.Hex())
	defer unlock()

	return e.rpcClient.SweepNative(context.Background(), wallet, *toAddress, big.NewInt(e.chainId))
}

func (e *EthClient) parseLogs(logs []types.Log, wallets *set.Set[address.EthereumAddress], tokens *set.Set[address.EthereumAddress], tokenDecimals map[address.EthereumAddress]int) (map[string][]models.WalletTransaction, error) {
	transactions := make(map[string][]models.WalletTransaction)

	for _, log := range logs {
		if !tokens.Has(log.Address) {
			continue
		}

		decimals, ok := tokenDecimals[log.Address]
		if !ok {
			return nil, fmt.Errorf("missing decimals for token %s", log.Address.Hex())
		}
		if decimals < 0 {
			return nil, fmt.Errorf("invalid decimals for token %s: %d", log.Address.Hex(), decimals)
		}

		if len(log.Topics) < 3 || log.Topics[0] != TransferSignature {
			continue
		}

		fromAddr := common.BytesToAddress(log.Topics[1].Bytes()[12:])
		toAddr := common.BytesToAddress(log.Topics[2].Bytes()[12:])

		valueInt := new(big.Int).SetBytes(log.Data)
		valueDec := decimal.NewFromBigInt(valueInt, int32(-decimals))

		txId := log.TxHash.String()
		if wallets.Has(fromAddr) {
			tx := models.WalletTransaction{
				Address: fromAddr,
				Value:   valueDec.Neg(),
				Token:   &log.Address,
			}
			transactions[txId] = append(transactions[txId], tx)
		}

		if wallets.Has(toAddr) {
			tx := models.WalletTransaction{
				Address: toAddr,
				Value:   valueDec,
				Token:   &log.Address,
			}
			transactions[txId] = append(transactions[txId], tx)
		}
	}

	return transactions, nil
}

func (e *EthClient) parseTransaction(tx *types.Transaction, wallets *set.Set[address.EthereumAddress]) ([]models.WalletTransaction, error) {
	if tx == nil {
		return nil, errors.New("transaction is nil")
	}
	if len(tx.Data()) != 0 {
		return nil, nil
	}
	from, err := types.Sender(types.LatestSignerForChainID(tx.ChainId()), tx)
	if err != nil {
		return nil, err
	}
	result := []models.WalletTransaction{}
	valueDec := decimal.NewFromBigInt(tx.Value(), -18)
	if tx.To() != nil {
		if wallets.Has(*tx.To()) {
			result = append(result, models.WalletTransaction{
				Address: *tx.To(),
				Value:   valueDec,
			})
		}
	}
	if wallets.Has(from) {
		result = append(result, models.WalletTransaction{
			Address: from,
			Value:   valueDec.Neg(),
		})
	}
	return result, nil
}

func (e *EthClient) parseInternalTransactions(internalTransactions []models.InternalTransaction, wallets *set.Set[address.EthereumAddress], tokens *set.Set[address.EthereumAddress]) (map[string][]models.WalletTransaction, error) {
	transactions := make(map[string][]models.WalletTransaction)

	for _, tx := range internalTransactions {
		contractAddress := common.HexToAddress(tx.ContractAddress)
		if !tokens.Has(contractAddress) {
			continue
		}

		fromAddr := common.HexToAddress(tx.From)
		toAddr := common.HexToAddress(tx.To)

		valueDec, err := decimal.NewFromString(tx.Value)
		if err != nil {
			continue
		}
		valueDec = valueDec.Shift(-18)
		txId := tx.Hash
		if wallets.Has(fromAddr) {
			outTx := models.WalletTransaction{
				Address: fromAddr,
				Value:   valueDec.Neg(),
			}
			transactions[txId] = append(transactions[txId], outTx)
		}

		if wallets.Has(toAddr) {
			inTx := models.WalletTransaction{
				Address: toAddr,
				Value:   valueDec,
			}
			transactions[txId] = append(transactions[txId], inTx)
		}
	}

	return transactions, nil
}

func GetByID(
	id string,
	maps ...map[string][]models.WalletTransaction,
) ([]models.WalletTransaction, bool) {

	total := 0
	for _, m := range maps {
		if txs, ok := m[id]; ok {
			total += len(txs)
		}
	}

	if total == 0 {
		return nil, false
	}

	result := make([]models.WalletTransaction, 0, total)

	for _, m := range maps {
		if txs, ok := m[id]; ok {
			result = append(result, txs...)
		}
	}

	return result, true
}

func (e *EthClient) GetTransactions(wallets, tokens *set.Set[address.EthereumAddress], tokenDecimals map[address.EthereumAddress]int, includeEth bool, startBlock, endBlock big.Int) ([]models.Transaction, error) {
	ctx := context.Background()

	parsedInternalTransactions := make(map[string][]models.WalletTransaction)
	blocks, err := e.rpcClient.GetBlocksRange(ctx, &startBlock, &endBlock)
	if err != nil {
		return nil, err
	}

	if includeEth && e.internalTxsProvider != nil {
		var err error
		internalTransactions, err := e.internalTxsProvider.GetInternalTransactionsByBlockRange(startBlock, endBlock)
		if err != nil {
			return nil, err
		}

		parsedInternalTransactions, err = e.parseInternalTransactions(internalTransactions, wallets, tokens)
		if err != nil {
			return nil, err
		}
	}

	logs, err := e.rpcClient.GetLogs(context.Background(), startBlock, &endBlock)
	if err != nil {
		return nil, err
	}

	parsedERC20Transactions, err := e.parseLogs(logs, wallets, tokens, tokenDecimals)
	if err != nil {
		return nil, err
	}

	walletTxMap := make(map[string][]models.WalletTransaction)
	txHashes := make([]common.Hash, 0)
	txMap := make(map[string]*types.Transaction)

	for _, block := range blocks {
		if block == nil {
			continue
		}
		for _, tx := range block.Transactions() {
			if tx == nil {
				continue
			}
			h := tx.Hash()
			txHashes = append(txHashes, h)
			txMap[h.Hex()] = tx

			parsed, err := e.parseTransaction(tx, wallets)
			if err != nil {
				return nil, err
			}
			if len(parsed) > 0 {
				walletTxMap[h.Hex()] = parsed
			}
		}
	}

	receipts, err := e.rpcClient.GetReceiptsByTxHashes(ctx, txHashes)
	if err != nil {
		return nil, err
	}

	// Build resulting transactions combining block, internal and ERC20 wallet txs and attach fee/from/to
	result := make([]models.Transaction, 0, len(txHashes))
	for i, h := range txHashes {
		txHashHex := h.Hex()

		// Collect wallet-related sub-transactions from block/internal/ERC20
		walletTxs := make([]models.WalletTransaction, 0)
		// Block-level parsed txs
		if btxs, ok := walletTxMap[txHashHex]; ok {
			walletTxs = append(walletTxs, btxs...)
		}
		// Internal and ERC20 txs (GetByID will combine any matches from provided maps)
		if itx, ok := GetByID(txHashHex, parsedInternalTransactions, parsedERC20Transactions); ok {
			walletTxs = append(walletTxs, itx...)
		}

		// If there are no wallet-related transactions for this tx, skip it
		if len(walletTxs) == 0 {
			continue
		}

		var from address.EthereumAddress
		var to *address.EthereumAddress
		txObj := txMap[txHashHex]
		if txObj != nil {
			// Determine sender (best-effort, if sender resolution fails leave zero value)
			if signer := types.LatestSignerForChainID(txObj.ChainId()); signer != nil {
				if f, err := types.Sender(signer, txObj); err == nil {
					from = f
				}
			}
			if txObj.To() != nil {
				t := *txObj.To()
				to = &t
			}
		}

		// Compute fee from receipt (gasUsed * effectiveGasPrice) when possible
		var fee decimal.Decimal
		if i < len(receipts) && receipts[i] != nil {
			rcpt := receipts[i]
			var effPrice *big.Int
			// Prefer receipt's EffectiveGasPrice (EIP-1559). Fallback to tx.GasPrice() if needed.
			if rcpt.EffectiveGasPrice != nil {
				effPrice = rcpt.EffectiveGasPrice
			} else if txObj != nil && txObj.GasPrice() != nil {
				effPrice = txObj.GasPrice()
			}

			if effPrice != nil {
				gasUsed := new(big.Int).SetUint64(rcpt.GasUsed)
				feeInt := new(big.Int).Mul(gasUsed, effPrice)
				fee = decimal.NewFromBigInt(feeInt, -18)
			} else {
				fee = decimal.Zero
			}
		} else {
			fee = decimal.Zero
		}

		result = append(result, models.Transaction{
			TxID:         txHashHex,
			From:         from,
			Fee:          fee,
			To:           to,
			Transactions: walletTxs,
		})
	}

	return result, nil
}

func (e *EthClient) GetChainId() int64 {
	return e.chainId
}
