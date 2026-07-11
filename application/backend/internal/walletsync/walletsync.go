// Package walletsync is the chain-agnostic wallet history sync engine. It runs
// beside the RPC block scanners: per-wallet history sources (public indexers
// like Etherscan/Tronscan, or native history RPCs) reconcile and backfill the
// transactions ledger without rescanning old blocks — most importantly right
// after a wallet is created, when its address may already carry history the
// forward-only scanners will never see.
//
// The split: a Source (one per chain family, under internal/walletsync/<family>)
// owns everything chain-specific — enumerating wallet×token×stream jobs and
// fetching one window of history. The Engine owns everything generic — cursor
// rows, ledger persistence, forward-only advancement and error recording.
// Sources never write the ledger; the ledger's uq_transactions_dedup identity
// is what makes scanner/sync overlap safe.
package walletsync

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	"fiatless/internal/models"
)

// Provider identifies where history rows come from; it is part of the cursor
// key, so renaming one orphans its cursors.
type Provider string

const (
	ProviderEtherscanV2 Provider = "etherscan_v2"
	ProviderTronscan    Provider = "tronscan"
)

// Stream is one kind of history a provider serves. Part of the cursor key.
type Stream string

const (
	StreamEVMTxList         Stream = "evm_txlist"
	StreamEVMTxListInternal Stream = "evm_txlistinternal"
	StreamEVMTokenTx        Stream = "evm_tokentx"
	StreamTronTRC20         Stream = "tron_trc20"
	StreamTronTRX           Stream = "tron_trx"
)

// StreamJob is one unit of sync work: one stream for one wallet and, for token
// streams, one token contract.
type StreamJob struct {
	Stream Stream
	// WalletAddress must be in the exact form the block scanners write into
	// transactions.to_address (EIP-55 checksummed for EVM, base58 for Tron):
	// the ledger address doubles as the dedup identity, so a formatting
	// mismatch would double-count balances.
	WalletAddress string
	WalletID      *uuid.UUID
	// TokenID is the ledger token this stream credits/debits (the native
	// token for native streams).
	TokenID uuid.UUID
	// TokenContract is nil for native streams; set for token streams.
	TokenContract *string
	// TokenDecimals converts raw provider amounts to ledger units.
	TokenDecimals int
}

// Cursor is a StreamJob's resume position. Which fields carry meaning depends
// on the stream: EVM streams advance by block number, Tron streams by block
// timestamp, signature/marker-paginated chains by tx id or page token.
type Cursor struct {
	LastBlockNumber    *int64
	LastBlockTimestamp *int64 // milliseconds
	LastTxID           *string
	LastPageToken      *string
}

// Movement is one ledger-ready balance effect: signed amount on the controlled
// wallet's address, exactly as the scanners would have written it.
type Movement struct {
	TxID          string
	TokenID       uuid.UUID
	LedgerAddress string
	Amount        decimal.Decimal // signed: deposits positive, withdrawals negative
	Fee           decimal.Decimal
	Type          models.TransactionType
	BlockTime     *time.Time
}

// WindowResult is one FetchWindow outcome. Next is a candidate position — the
// engine merges it forward-only, so a source may return a stale cursor without
// regressing progress. Done reports the stream is fully caught up to its safe
// head; if false the engine (or the next cycle) calls again from Next.
type WindowResult struct {
	Movements []Movement
	Next      Cursor
	Done      bool
}

// Source adapts one chain family's history API to the engine. Implementations
// bound their own page budget per FetchWindow call and must be safe to re-run:
// returning the same rows twice is fine (persistence is idempotent), skipping
// rows is not.
type Source interface {
	Provider() Provider
	BlockchainID() uuid.UUID
	// Jobs enumerates the current wallet×token×stream matrix. It is called at
	// the start of every engine run, so newly created wallets and tokens are
	// picked up without restarts.
	Jobs(ctx context.Context) ([]StreamJob, error)
	FetchWindow(ctx context.Context, job StreamJob, cur Cursor) (WindowResult, error)
}
