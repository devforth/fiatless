// Package evm adapts Etherscan V2 to the wallet history sync engine: one
// Source per EVM blockchain (built-in Ethereum/BSC and dynamic chains alike),
// serving the evm_txlist, evm_txlistinternal and evm_tokentx streams.
package evm

import (
	"context"
	"fmt"
	"math/big"
	"strconv"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/walletsync"
	"fiatless/pkg/services/etherscan"
)

// nativeFeeDecimals is the denomination of gas fees. Gas is paid in the
// chain's native currency, which is 18-decimal on EVM chains regardless of
// any token's decimals.
const nativeFeeDecimals = 18

// Config bounds one FetchWindow call.
type Config struct {
	// Confirmations is the safety lag: sync stops at latestBlock - Confirmations.
	Confirmations int64
	// PageSize is the Etherscan offset parameter.
	PageSize int
	// MaxPages caps Etherscan calls per FetchWindow. Etherscan additionally
	// rejects page*offset > 10000, which the source respects on its own.
	MaxPages int
}

func (c Config) withDefaults() Config {
	if c.Confirmations < 0 {
		c.Confirmations = 0
	}
	if c.PageSize <= 0 {
		c.PageSize = 100
	}
	if c.MaxPages <= 0 {
		c.MaxPages = 5
	}
	if c.MaxPages*c.PageSize > 10000 {
		c.MaxPages = 10000 / c.PageSize
	}
	return c
}

type Source struct {
	chainID      int64
	blockchainID uuid.UUID
	// walletAddresses returns every controlled address in ledger form
	// (EIP-55 checksummed) — the form the block scanner writes.
	walletAddresses func() ([]string, error)
	latestBlock     func(context.Context) (uint64, error)
	client          *etherscan.Client
	repos           *repositories.Repositories
	cfg             Config
}

func NewSource(
	chainID int64,
	blockchainID uuid.UUID,
	walletAddresses func() ([]string, error),
	latestBlock func(context.Context) (uint64, error),
	client *etherscan.Client,
	repos *repositories.Repositories,
	cfg Config,
) *Source {
	return &Source{
		chainID:         chainID,
		blockchainID:    blockchainID,
		walletAddresses: walletAddresses,
		latestBlock:     latestBlock,
		client:          client,
		repos:           repos,
		cfg:             cfg.withDefaults(),
	}
}

func (s *Source) Provider() walletsync.Provider { return walletsync.ProviderEtherscanV2 }
func (s *Source) BlockchainID() uuid.UUID       { return s.blockchainID }

// Jobs is the wallet × stream matrix: txlist + txlistinternal per wallet when
// a native token is configured, plus tokentx per wallet per active
// ERC20/BEP20 contract.
func (s *Source) Jobs(ctx context.Context) ([]walletsync.StreamJob, error) {
	addresses, err := s.walletAddresses()
	if err != nil {
		return nil, fmt.Errorf("list evm wallets: %w", err)
	}
	tokens, err := s.repos.Token.GetActiveTokens(ctx, &models.Token{BlockchainID: s.blockchainID})
	if err != nil {
		return nil, fmt.Errorf("load active evm tokens: %w", err)
	}

	var native *models.Token
	var contractTokens []models.Token
	for i := range tokens {
		switch tokens[i].Type {
		case models.TokenTypeNative:
			native = &tokens[i]
		case models.TokenTypeERC20, models.TokenTypeBEP20:
			if tokens[i].ContractAddress != nil {
				contractTokens = append(contractTokens, tokens[i])
			}
		}
	}

	var jobs []walletsync.StreamJob
	for _, addr := range addresses {
		if native != nil {
			jobs = append(jobs,
				walletsync.StreamJob{Stream: walletsync.StreamEVMTxList, WalletAddress: addr, TokenID: native.ID, TokenDecimals: native.Decimals},
				walletsync.StreamJob{Stream: walletsync.StreamEVMTxListInternal, WalletAddress: addr, TokenID: native.ID, TokenDecimals: native.Decimals},
			)
		}
		for _, token := range contractTokens {
			contract := *token.ContractAddress
			jobs = append(jobs, walletsync.StreamJob{
				Stream:        walletsync.StreamEVMTokenTx,
				WalletAddress: addr,
				TokenID:       token.ID,
				TokenContract: &contract,
				TokenDecimals: token.Decimals,
			})
		}
	}
	return jobs, nil
}

// FetchWindow pulls up to MaxPages ascending pages of [cursor+1, safeHead] for
// one job and reports the consumed position. Each wallet's streams observe
// only that wallet's side of a transfer: the counterparty — if controlled —
// has its own streams producing the matching row, and the ledger's dedup
// identity collapses any overlap. That keeps the mapping free of cross-wallet
// state.
func (s *Source) FetchWindow(ctx context.Context, job walletsync.StreamJob, cur walletsync.Cursor) (walletsync.WindowResult, error) {
	latest, err := s.latestBlock(ctx)
	if err != nil {
		return walletsync.WindowResult{}, fmt.Errorf("latest block: %w", err)
	}
	safeHead := int64(latest) - s.cfg.Confirmations
	start := int64(0)
	if cur.LastBlockNumber != nil {
		start = *cur.LastBlockNumber + 1
	}
	if safeHead < start {
		return walletsync.WindowResult{Next: cur, Done: true}, nil
	}

	var movements []walletsync.Movement
	lastRowBlock := int64(-1)
	for page := 1; page <= s.cfg.MaxPages; page++ {
		rows, err := s.listPage(ctx, job, start, safeHead, page)
		if err != nil {
			return walletsync.WindowResult{}, err
		}
		pageMovements, maxBlock, err := normalizeRows(job, rows)
		if err != nil {
			return walletsync.WindowResult{}, err
		}
		movements = append(movements, pageMovements...)
		if maxBlock > lastRowBlock {
			lastRowBlock = maxBlock
		}
		if len(rows) < s.cfg.PageSize {
			// Window fully consumed: everything up to safeHead is processed.
			head := safeHead
			return walletsync.WindowResult{
				Movements: movements,
				Next:      walletsync.Cursor{LastBlockNumber: &head},
				Done:      true,
			}, nil
		}
	}

	// Page budget spent mid-window. Blocks before the last row are fully
	// consumed; the last row's block may be split across the page boundary,
	// so resume from just before it. If the entire budget landed inside one
	// block (pathological: >MaxPages*PageSize transfers of one wallet in one
	// block), the cursor stays put and the next run retries — idempotent
	// inserts make the refetch harmless.
	next := cur
	if resume := lastRowBlock - 1; cur.LastBlockNumber == nil || resume > *cur.LastBlockNumber {
		next = walletsync.Cursor{LastBlockNumber: &resume}
	}
	return walletsync.WindowResult{Movements: movements, Next: next, Done: false}, nil
}

func (s *Source) listPage(ctx context.Context, job walletsync.StreamJob, start, end int64, page int) ([]etherscan.Transaction, error) {
	switch job.Stream {
	case walletsync.StreamEVMTxList:
		return s.client.ListNormalTransactions(ctx, s.chainID, job.WalletAddress, start, end, page, s.cfg.PageSize)
	case walletsync.StreamEVMTxListInternal:
		return s.client.ListInternalTransactions(ctx, s.chainID, job.WalletAddress, start, end, page, s.cfg.PageSize)
	case walletsync.StreamEVMTokenTx:
		if job.TokenContract == nil {
			return nil, fmt.Errorf("tokentx stream without contract")
		}
		return s.client.ListTokenTransfers(ctx, s.chainID, job.WalletAddress, *job.TokenContract, start, end, page, s.cfg.PageSize)
	default:
		return nil, fmt.Errorf("unknown evm stream %q", job.Stream)
	}
}

// normalizeRows maps provider rows onto ledger movements for the job's wallet
// and returns the highest block number seen.
func normalizeRows(job walletsync.StreamJob, rows []etherscan.Transaction) ([]walletsync.Movement, int64, error) {
	var movements []walletsync.Movement
	maxBlock := int64(-1)
	wallet := common.HexToAddress(job.WalletAddress)
	controlled := func(addr string) bool {
		return common.HexToAddress(addr) == wallet
	}

	for _, row := range rows {
		block, err := strconv.ParseInt(row.BlockNumber, 10, 64)
		if err != nil {
			return nil, 0, fmt.Errorf("row %s: bad block number %q", row.Hash, row.BlockNumber)
		}
		if block > maxBlock {
			maxBlock = block
		}

		amount, ok := scaleRaw(row.Value, job.TokenDecimals)
		if !ok {
			return nil, 0, fmt.Errorf("row %s: bad value %q", row.Hash, row.Value)
		}

		var blockTime *time.Time
		if ts, err := strconv.ParseInt(row.TimeStamp, 10, 64); err == nil && ts > 0 {
			t := time.Unix(ts, 0).UTC()
			blockTime = &t
		}

		ev := walletsync.TransferEvent{
			TxID: row.Hash,
			// Ledger form: EIP-55 checksummed, matching the block scanner.
			From:      common.HexToAddress(row.From).String(),
			To:        common.HexToAddress(row.To).String(),
			Amount:    amount,
			Fee:       gasFee(row),
			BlockTime: blockTime,
			Reverted:  row.IsError == "1" || row.TxReceiptStatus == "0",
		}
		movements = append(movements, walletsync.MapTransfer(ev, job.TokenID, controlled)...)
	}
	return movements, maxBlock, nil
}

// gasFee computes gasUsed*gasPrice in native units. Internal transactions
// carry no gas price and yield zero, matching their nature (the parent tx
// paid the gas).
func gasFee(row etherscan.Transaction) decimal.Decimal {
	if row.GasUsed == "" || row.GasPrice == "" {
		return decimal.Zero
	}
	gasUsed, ok1 := new(big.Int).SetString(row.GasUsed, 10)
	gasPrice, ok2 := new(big.Int).SetString(row.GasPrice, 10)
	if !ok1 || !ok2 {
		return decimal.Zero
	}
	wei := new(big.Int).Mul(gasUsed, gasPrice)
	return decimal.NewFromBigInt(wei, -nativeFeeDecimals)
}

// scaleRaw converts a raw integer amount string into ledger units.
func scaleRaw(raw string, decimals int) (decimal.Decimal, bool) {
	if raw == "" {
		return decimal.Zero, true
	}
	n, ok := new(big.Int).SetString(raw, 10)
	if !ok {
		return decimal.Zero, false
	}
	return decimal.NewFromBigInt(n, -int32(decimals)), true
}
