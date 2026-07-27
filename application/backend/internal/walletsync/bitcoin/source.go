// Package bitcoin adapts the Esplora address index to the wallet history sync
// engine.
//
// # Why this cannot reuse walletsync.MapTransfer
//
// MapTransfer models one transfer with a sender and a recipient, and emits a
// debit for one and a credit for the other. That is the account model. A Bitcoin
// transaction has N inputs and M outputs, and a single address can appear on
// BOTH sides of the same transaction — spending two of its coins and receiving
// change back is the ordinary case, not an edge case.
//
// So this source computes, per transaction and per controlled address, a single
// NET signed movement: everything that address received minus everything it
// spent. That is the only number that is true for a UTXO chain, and it matches
// what a balance query would show.
package bitcoin

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"fiatless/internal/models"
	"fiatless/internal/walletsync"
	"fiatless/pkg/services/esplora"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
)

// ProviderEsplora names this history provider in the durable cursor. It is a
// distinct provider from the node: a cursor written against one index must not
// be resumed against another whose pagination differs.
const ProviderEsplora walletsync.Provider = "esplora"

// StreamBitcoinAddress is Bitcoin's single history stream. There are no tokens
// on this chain, so unlike EVM and Tron there is exactly one stream per wallet.
const StreamBitcoinAddress walletsync.Stream = "bitcoin_address"

// bitcoinDecimals is fixed by the protocol: 10^8 satoshis to the coin.
const bitcoinDecimals = 8

// esploraPageSize is what the API returns per page. It is not configurable
// server-side, so a short page is the signal that a stream is caught up.
const esploraPageSize = 25

type Config struct {
	// MaxPagesPerRun bounds one FetchWindow call so a wallet with years of
	// history cannot monopolise an engine cycle and starve every other wallet.
	MaxPagesPerRun int
}

func (c Config) withDefaults() Config {
	if c.MaxPagesPerRun <= 0 {
		c.MaxPagesPerRun = 4
	}
	return c
}

// AddressLister is the slice of the Esplora client this source needs. Narrowing
// it keeps the tests free of HTTP without a mock framework.
type AddressLister interface {
	ListAddressTransactions(ctx context.Context, address, lastSeenTxID string) ([]esplora.Transaction, error)
}

type Source struct {
	blockchainID  uuid.UUID
	nativeTokenID uuid.UUID
	addresses     func() ([]string, error)
	client        AddressLister
	config        Config
}

func NewSource(
	blockchainID uuid.UUID,
	nativeTokenID uuid.UUID,
	addresses func() ([]string, error),
	client AddressLister,
	config Config,
) (*Source, error) {
	if blockchainID == uuid.Nil {
		return nil, errors.New("bitcoin wallet sync requires a blockchain ID")
	}
	if nativeTokenID == uuid.Nil {
		return nil, errors.New("bitcoin wallet sync requires the native token ID")
	}
	if addresses == nil || client == nil {
		return nil, errors.New("bitcoin wallet sync requires an address source and a client")
	}
	return &Source{
		blockchainID: blockchainID, nativeTokenID: nativeTokenID,
		addresses: addresses, client: client, config: config.withDefaults(),
	}, nil
}

func (s *Source) Provider() walletsync.Provider { return ProviderEsplora }
func (s *Source) BlockchainID() uuid.UUID       { return s.blockchainID }

// Jobs enumerates one stream per wallet address.
func (s *Source) Jobs(context.Context) ([]walletsync.StreamJob, error) {
	addresses, err := s.addresses()
	if err != nil {
		return nil, fmt.Errorf("list bitcoin wallet addresses: %w", err)
	}
	jobs := make([]walletsync.StreamJob, 0, len(addresses))
	for _, address := range addresses {
		trimmed := strings.TrimSpace(address)
		if trimmed == "" {
			continue
		}
		jobs = append(jobs, walletsync.StreamJob{
			Stream: StreamBitcoinAddress,
			// EXACTLY as stored, never folded. A Bitcoin address is base58check
			// or bech32; both are case-significant, and the ledger address is
			// also the dedup identity — so a folded spelling would both fail to
			// match and double-count.
			WalletAddress: trimmed,
			TokenID:       s.nativeTokenID,
			TokenDecimals: bitcoinDecimals,
		})
	}
	return jobs, nil
}

// FetchWindow walks one address's confirmed history from the cursor.
//
// The cursor is a TRANSACTION ID, not a height, because that is how Esplora
// pages. A height cursor cannot resume inside a block, and a busy address can
// have more than a page of history in one block — so a height-based resume would
// silently skip the remainder of that block.
//
// # Why there are two cursor fields, and why one of them is held back
//
// Esplora returns NEWEST FIRST and pages BACKWARDS through last_seen_txid. That
// makes the obvious cursor — "the last transaction I walked" — exactly wrong:
// the last one walked is the OLDEST, and resuming from it asks for history older
// still. A stream cursored that way completes its backfill once and then returns
// nothing forever, never seeing another deposit, with no error anywhere.
//
// So the two positions are kept apart, the same way the Solana source keeps
// them:
//
//   - LastTxID is the HIGH-WATER: the newest transaction this stream has fully
//     recorded. The next run walks down from the top until it meets it.
//   - LastPageToken is the in-progress walk — where to resume paging backwards,
//     plus the newest transaction seen since this walk began.
//
// The newest is held in the token rather than promoted immediately because a
// walk can be cut short by the page budget. Committing it early would put the
// high-water above history that has not been read yet, and the next run would
// start below it and never go back.
func (s *Source) FetchWindow(
	ctx context.Context, job walletsync.StreamJob, cursor walletsync.Cursor,
) (walletsync.WindowResult, error) {
	if job.Stream != StreamBitcoinAddress {
		return walletsync.WindowResult{}, fmt.Errorf(
			"bitcoin wallet sync cannot serve stream %q", job.Stream)
	}
	highWater := ""
	if cursor.LastTxID != nil {
		highWater = strings.TrimSpace(*cursor.LastTxID)
	}
	lastSeen, pendingNewest := parseToken(cursor.LastPageToken)

	var movements []walletsync.Movement
	done, reachedKnown := false, false
walk:
	for page := 0; page < s.config.MaxPagesPerRun; page++ {
		transactions, err := s.client.ListAddressTransactions(ctx, job.WalletAddress, lastSeen)
		if err != nil {
			return walletsync.WindowResult{}, err
		}
		for _, transaction := range transactions {
			// Meeting the high-water means everything below is already recorded.
			// This is Esplora's stand-in for the "until" parameter other indexes
			// offer, and it is what makes a resumed run cheap.
			if highWater != "" && transaction.TxID == highWater {
				reachedKnown = true
				break walk
			}
			// Only confirmed money. An unconfirmed transaction that later
			// vanishes would leave a credit with no chain behind it, and the
			// engine's writes are not conditional on a later re-check.
			//
			// The /txs/chain endpoint excludes the mempool, so this is
			// unreachable in practice; lastSeen still advances past it so a
			// changed endpoint contract cannot stall pagination on one row.
			if !transaction.Status.Confirmed {
				lastSeen = transaction.TxID
				continue
			}
			// The first confirmed transaction of a fresh walk is the newest one
			// this stream will have seen when the walk completes.
			if pendingNewest == "" {
				pendingNewest = transaction.TxID
			}
			movement, ok, movementErr := s.movement(job, transaction)
			if movementErr != nil {
				return walletsync.WindowResult{}, movementErr
			}
			if ok {
				movements = append(movements, movement)
			}
			lastSeen = transaction.TxID
		}
		// A short page means the index has nothing further for this address.
		if len(transactions) < esploraPageSize {
			done = true
			break
		}
	}

	next := cursor
	if done || reachedKnown {
		// The walk reached the bottom of history or met what it already had, so
		// nothing is unread below the newest and it can finally be promoted.
		if pendingNewest != "" {
			newest := pendingNewest
			next.LastTxID = &newest
		}
		next.LastPageToken = nil
		return walletsync.WindowResult{Movements: movements, Next: next, Done: true}, nil
	}
	// Mid-walk. LastTxID is left exactly as it was: advancing it now would put
	// the high-water above transactions this run has not read.
	token := formatToken(lastSeen, pendingNewest)
	next.LastPageToken = &token
	return walletsync.WindowResult{Movements: movements, Next: next, Done: false}, nil
}

// The drain token is "<lastSeen>|<pendingNewest>". A Bitcoin transaction id here
// is 0x followed by 64 lowercase hex characters, so "|" cannot occur inside
// either half.
func formatToken(lastSeen, pendingNewest string) string {
	return lastSeen + "|" + pendingNewest
}

// parseToken is deliberately forgiving: a token it cannot read yields two empty
// strings, which restarts the walk from the top. Restarting re-reads history the
// engine's insert is idempotent about, whereas guessing at a malformed position
// would skip it.
func parseToken(token *string) (lastSeen, pendingNewest string) {
	if token == nil {
		return "", ""
	}
	parts := strings.SplitN(strings.TrimSpace(*token), "|", 2)
	if len(parts) != 2 {
		return "", ""
	}
	return parts[0], parts[1]
}

// movement reduces one transaction to this address's NET signed change.
//
// Both sides are summed because a Bitcoin transaction routinely spends an
// address's coins and pays change back to it. Reporting only the credit would
// overstate the balance by the amount spent; reporting only the debit would
// understate it by the change. Neither is a rounding error — both are the whole
// amount.
//
// The second return reports whether this address moved at all: a transaction can
// appear in an address's history because of a sibling output, and a zero-net
// movement is not a ledger entry.
func (s *Source) movement(
	job walletsync.StreamJob, transaction esplora.Transaction,
) (walletsync.Movement, bool, error) {
	txID := strings.TrimSpace(transaction.TxID)
	if txID == "" {
		return walletsync.Movement{}, false, errors.New("esplora returned a transaction with no id")
	}

	received := big.NewInt(0)
	for _, output := range transaction.Vout {
		if output.ScriptPubKeyAddress != job.WalletAddress {
			continue
		}
		if output.Value < 0 {
			return walletsync.Movement{}, false, fmt.Errorf(
				"transaction %s has a negative output value %d", txID, output.Value)
		}
		received.Add(received, big.NewInt(output.Value))
	}

	spent := big.NewInt(0)
	for _, input := range transaction.Vin {
		// A coinbase input has no prevout at all. Its absence here is correct,
		// not missing data.
		if input.IsCoinbase || input.Prevout == nil {
			continue
		}
		if input.Prevout.ScriptPubKeyAddress != job.WalletAddress {
			continue
		}
		if input.Prevout.Value < 0 {
			return walletsync.Movement{}, false, fmt.Errorf(
				"transaction %s has a negative input value %d", txID, input.Prevout.Value)
		}
		spent.Add(spent, big.NewInt(input.Prevout.Value))
	}

	net := new(big.Int).Sub(received, spent)
	if net.Sign() == 0 {
		return walletsync.Movement{}, false, nil
	}

	amount := satoshisToDecimal(net)
	// The fee is attributed only when this address SPENT something. On a
	// transaction where it merely received, the fee was paid by whoever funded
	// the inputs, and recording it here would charge a payee for their payer's
	// costs.
	fee := decimal.Zero
	movementType := models.TransactionTypeDeposit
	if spent.Sign() > 0 {
		fee = satoshisToDecimal(big.NewInt(transaction.Fee))
		movementType = models.TransactionTypeWithdraw
	}

	var blockTime *time.Time
	if transaction.Status.BlockTime > 0 {
		stamp := time.Unix(transaction.Status.BlockTime, 0).UTC()
		blockTime = &stamp
	}

	return walletsync.Movement{
		TxID:          txID,
		TokenID:       job.TokenID,
		LedgerAddress: job.WalletAddress,
		Amount:        amount,
		Fee:           fee,
		Type:          movementType,
		BlockTime:     blockTime,
	}, true, nil
}

// satoshisToDecimal scales an integer satoshi count into ledger units.
//
// It goes through decimal.NewFromBigInt with a fixed exponent rather than any
// float step: 21 million BTC in satoshis exceeds float64's exact-integer range,
// so a float round-trip loses satoshis on large amounts.
func satoshisToDecimal(sats *big.Int) decimal.Decimal {
	return decimal.NewFromBigInt(sats, -bitcoinDecimals)
}
