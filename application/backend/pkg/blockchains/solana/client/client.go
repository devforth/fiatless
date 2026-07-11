package client

import (
	"context"
	"fiatless/pkg/blockchains/solana/address"
	"log/slog"

	"fmt"
	"math/big"

	models "fiatless/pkg/blockchains/solana/models"

	bin "github.com/gagliardetto/binary"

	solana_go "github.com/gagliardetto/solana-go"
	solana_system "github.com/gagliardetto/solana-go/programs/system"
	solana_rpc "github.com/gagliardetto/solana-go/rpc"
	"github.com/shopspring/decimal"
)

type Solana struct {
	rpcClient *solana_rpc.Client
}

func NewSolana(rpcClient *solana_rpc.Client) *Solana {
	return &Solana{rpcClient: rpcClient}
}

func (c *Solana) RPC() *solana_rpc.Client { return c.rpcClient }

func (c *Solana) GetLatestSlot(ctx context.Context) (uint64, error) {
	slot, err := c.rpcClient.GetSlot(ctx, solana_rpc.CommitmentFinalized)
	if err != nil {
		return 0, err
	}
	return slot, nil
}

func (c *Solana) GetBlocks(ctx context.Context, start uint64, end uint64) ([]*solana_rpc.GetBlockResult, error) {
	results := []*solana_rpc.GetBlockResult{}
	var v0 uint64 = 0
	for slot := start; slot <= end; slot++ {
		blk, err := c.rpcClient.GetBlockWithOpts(ctx, slot, &solana_rpc.GetBlockOpts{
			Encoding:                       solana_go.EncodingBase64,
			Commitment:                     solana_rpc.CommitmentFinalized,
			TransactionDetails:             solana_rpc.TransactionDetailsFull,
			MaxSupportedTransactionVersion: &v0,
		})
		if err != nil || blk == nil {
			if err != nil {
				slog.Warn("solana: skipping slot, fetch failed", "slot", slot, "err", err)
			}
			continue
		}
		results = append(results, blk)
	}
	return results, nil
}

func (c *Solana) ParseBlock(ctx context.Context, walletAddresses []address.SolanaAddress, tokenID string, block *solana_rpc.GetBlockResult) ([]models.SolanaDeposit, error) {
	if block == nil {
		return nil, nil
	}
	addrSet := map[string]struct{}{}
	for _, a := range walletAddresses {
		addrSet[a.String()] = struct{}{}
	}
	deposits := []models.SolanaDeposit{}
	for _, etx := range block.Transactions {
		if etx.Meta == nil || etx.Transaction == nil {
			continue
		}
		binTx := etx.Transaction.GetBinary()
		if binTx == nil {
			continue
		}
		tx, err := solana_go.TransactionFromDecoder(bin.NewBinDecoder(binTx))
		if err != nil {
			continue
		}
		// Block data is untrusted RPC input: PreBalances/PostBalances/AccountKeys
		// may disagree in length and a decoded tx may have no signatures. Guard
		// every index so a malformed block can't panic the block scanner.
		for i := range etx.Meta.PostBalances {
			if i >= len(etx.Meta.PreBalances) {
				continue
			}
			if etx.Meta.PostBalances[i] > etx.Meta.PreBalances[i] {
				if i >= len(tx.Message.AccountKeys) || len(tx.Signatures) == 0 {
					continue
				}
				addrStr := tx.Message.AccountKeys[i].String()
				if _, ok := addrSet[addrStr]; !ok {
					continue
				}
				inc := etx.Meta.PostBalances[i] - etx.Meta.PreBalances[i]
				amount := decimal.NewFromBigInt(new(big.Int).SetUint64(inc), -int32(models.SolanaDecimals)).String()
				ts := int64(0)
				if block.BlockTime != nil {
					ts = int64(*block.BlockTime)
				}
				deposits = append(deposits, models.SolanaDeposit{
					TxID:      tx.Signatures[0].String(),
					TokenID:   tokenID,
					ToAddress: addrStr,
					Amount:    amount,
					Timestamp: ts,
				})
			}
		}
	}
	return deposits, nil
}

func (c *Solana) GetBalance(ctx context.Context, addr address.SolanaAddress) (uint64, error) {
	pub, err := solana_go.PublicKeyFromBase58(addr.String())
	if err != nil {
		return 0, fmt.Errorf("invalid address: %w", err)
	}
	out, err := c.rpcClient.GetBalance(ctx, pub, solana_rpc.CommitmentConfirmed)
	if err != nil {
		return 0, fmt.Errorf("getBalance: %w", err)
	}
	return uint64(out.Value), nil
}

func (c *Solana) LamportsToSOL(lamports uint64) decimal.Decimal {
	return decimal.NewFromInt(int64(lamports)).Shift(-int32(models.SolanaDecimals))
}

func (c *Solana) TransferSOL(ctx context.Context, privKey []byte, to address.SolanaAddress, amount decimal.Decimal) (map[string]string, error) {
	priv := solana_go.PrivateKey(privKey)
	payer := priv.PublicKey()
	recent, err := c.rpcClient.GetLatestBlockhash(ctx, solana_rpc.CommitmentFinalized)
	if err != nil {
		return nil, fmt.Errorf("getLatestBlockhash: %w", err)
	}

	toPub, err := solana_go.PublicKeyFromBase58(to.String())
	if err != nil {
		return nil, fmt.Errorf("invalid destination address: %w", err)
	}
	// Guard the money conversion: a negative or out-of-range amount would wrap
	// modulo 2^64 in Uint64() and broadcast a wrong lamport count.
	lamportsBig := amount.Shift(int32(models.SolanaDecimals)).BigInt()
	if lamportsBig.Sign() < 0 || !lamportsBig.IsUint64() {
		return nil, fmt.Errorf("invalid transfer amount %s", amount.String())
	}
	lamports := lamportsBig.Uint64()
	ix := solana_system.NewTransferInstruction(lamports, payer, toPub).Build()

	tx, err := solana_go.NewTransaction(
		[]solana_go.Instruction{ix},
		recent.Value.Blockhash,
		solana_go.TransactionPayer(payer),
	)
	if err != nil {
		return nil, fmt.Errorf("new transaction: %w", err)
	}

	_, err = tx.Sign(func(key solana_go.PublicKey) *solana_go.PrivateKey {
		if key.Equals(payer) {
			pk := solana_go.PrivateKey(priv)
			return &pk
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("sign: %w", err)
	}

	sig, err := c.rpcClient.SendTransactionWithOpts(ctx, tx, solana_rpc.TransactionOpts{
		SkipPreflight:       false,
		PreflightCommitment: solana_rpc.CommitmentFinalized,
	})
	if err != nil {
		return nil, fmt.Errorf("sendTransaction: %w", err)
	}
	return map[string]string{"transaction_id": sig.String()}, nil
}

func (c *Solana) GetWalletSignatures(ctx context.Context, walletAddress address.SolanaAddress, latestTransactionId *string) ([]solana_go.Signature, error) {
	until := solana_go.Signature{}
	if latestTransactionId != nil {
		until, _ = solana_go.SignatureFromBase58(*latestTransactionId)
	}
	limit := models.SolanaLimitTransactions
	signatures, err := c.rpcClient.GetSignaturesForAddressWithOpts(ctx, solana_go.PublicKeyFromBytes(walletAddress.Raw()), &solana_rpc.GetSignaturesForAddressOpts{
		Limit: &limit,
		Until: until,
	})
	if err != nil {
		return nil, fmt.Errorf("getSignaturesForAddress: %w", err)
	}
	signaturesStr := []solana_go.Signature{}
	for _, signature := range signatures {
		signaturesStr = append(signaturesStr, signature.Signature)
	}
	return signaturesStr, nil
}

func (c *Solana) GetTransaction(ctx context.Context, signature solana_go.Signature) (*solana_rpc.GetTransactionResult, error) {
	transaction, err := c.rpcClient.GetTransaction(ctx, signature, &solana_rpc.GetTransactionOpts{
		Commitment: solana_rpc.CommitmentFinalized,
	})
	if err != nil {
		return nil, fmt.Errorf("getTransaction: %w", err)
	}
	return transaction, nil
}

func (c *Solana) GetTransactions(ctx context.Context, signatures []solana_go.Signature) ([]*solana_rpc.GetTransactionResult, error) {
	transactions := []*solana_rpc.GetTransactionResult{}
	for _, signature := range signatures {
		transaction, err := c.GetTransaction(ctx, signature)
		if err != nil {
			return nil, fmt.Errorf("getTransaction: %w", err)
		}
		transactions = append(transactions, transaction)
	}
	return transactions, nil
}

func (c *Solana) ParseBlocks(ctx context.Context, walletAddresses []address.SolanaAddress, tokenID string, lastBlockNumber *uint64) (*models.SolanaParseBlocksResponse, error) {
	currentSlot, err := c.GetLatestSlot(ctx)
	if err != nil {
		return nil, err
	}

	start := currentSlot
	if lastBlockNumber != nil {
		start = *lastBlockNumber + 1
	}

	if start > currentSlot {
		return &models.SolanaParseBlocksResponse{LastBlockNumber: currentSlot}, nil
	}

	end := currentSlot
	if end-start > 10 {
		end = start + 10
	}

	blocks, err := c.GetBlocks(ctx, start, end)
	if err != nil {
		return nil, err
	}

	var allDeposits []models.SolanaDeposit
	for _, block := range blocks {
		if block == nil {
			continue
		}
		deposits, err := c.ParseBlock(ctx, walletAddresses, tokenID, block)
		if err != nil {
			return nil, err
		}
		allDeposits = append(allDeposits, deposits...)
	}

	return &models.SolanaParseBlocksResponse{
		Deposits:        allDeposits,
		LastBlockNumber: end,
	}, nil
}

func (c *Solana) GetWalletTransactions(ctx context.Context, addr address.SolanaAddress, lastTxID *string) (*models.SolanaGetWalletTransactionsResponse, error) {
	sigs, err := c.GetWalletSignatures(ctx, addr, lastTxID)
	if err != nil {
		return nil, err
	}

	txs, err := c.GetTransactions(ctx, sigs)
	if err != nil {
		return nil, err
	}

	var transactions []models.SolanaTransaction
	for i, tx := range txs {
		if tx == nil {
			continue
		}
		// logic to extract amount/fee/time from tx
		// simplified mapping for now based on what service likely did
		// Need to parse transaction meta/data similar to ParseBlock but for history
		// Assuming simple transfer check or just listing

		// For now, populate basic info available in GetTransactionResult
		ts := int64(0)
		if tx.BlockTime != nil {
			ts = int64(*tx.BlockTime)
		}

		// Fee
		fee := decimal.Zero
		if tx.Meta != nil {
			fee = decimal.NewFromInt(int64(tx.Meta.Fee)).Shift(-int32(models.SolanaDecimals))
		}

		transactions = append(transactions, models.SolanaTransaction{
			TxID:      sigs[i].String(),
			Address:   addr.String(),
			Fee:       fee,
			Amount:    decimal.Zero, // Complex to determine "amount" for a generic tx without context
			Timestamp: ts,
		})
	}

	return &models.SolanaGetWalletTransactionsResponse{
		Transactions: transactions,
	}, nil
}
