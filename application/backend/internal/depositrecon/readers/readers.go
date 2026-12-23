// Package readers reads deposit wallets on chain for the reconciliation, through each family's existing client.
package readers

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/depositrecon"
	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/treasurycustody"
	"github.com/devforth/fiatless/application/backend/internal/treasuryreaders"
	"github.com/devforth/fiatless/application/backend/internal/xrploutbound"

	"github.com/ethereum/go-ethereum/common"
	"github.com/gagliardetto/solana-go"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A scanner this far behind its head is catching up: the EVM reads share its limiter, so they wait.
const evmCatchUpBlocks = 32

// At the scanner's newest finalized canonical block, as the treasury is read, one request per asset.
func EVM(db *gorm.DB, networkID uuid.UUID, node treasuryreaders.EVMNode) depositrecon.Reader {
	return func(ctx context.Context, wallets []depositrecon.Wallet) ([]depositrecon.Reading, error) {
		var catchingUp bool
		if err := db.WithContext(ctx).Raw(`
			SELECT EXISTS (
			    SELECT 1 FROM chain_sync_checkpoints AS checkpoint
			     WHERE checkpoint.blockchain_id = ? AND checkpoint.stream ~ '^live:[a-z0-9-]+:canonical:v1$'
			       AND (checkpoint.scanner_stale OR checkpoint.scanner_lag IS NULL OR checkpoint.scanner_lag > ?))`,
			networkID, evmCatchUpBlocks).Row().Scan(&catchingUp); err != nil {
			return nil, fmt.Errorf("read the EVM scanner's lag: %w", err)
		}
		if catchingUp {
			return nil, depositrecon.ErrNotRead
		}
		position, hash, err := treasuryreaders.FinalizedBlock(ctx, db, networkID)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", depositrecon.ErrNotRead, err)
		}
		block := common.HexToHash(hash)
		var readings []depositrecon.Reading
		var failed []error
		for _, wallet := range wallets {
			if !common.IsHexAddress(wallet.Address) {
				failed = append(failed, fmt.Errorf("deposit wallet %s: %q is not an address", wallet.DepositWalletID,
					wallet.Address))
				continue
			}
			holder := common.HexToAddress(wallet.Address)
			for _, asset := range wallet.Assets {
				var balance *big.Int
				var err error
				if asset.Native {
					balance, err = node.BalanceAtCanonicalHash(ctx, holder, block)
				} else if contract := asset.Identity["contract_address"]; common.IsHexAddress(contract) {
					balance, err = node.ERC20BalanceAtCanonicalHash(ctx, holder, common.HexToAddress(contract), block)
				} else {
					err = errors.New("the asset has no contract address")
				}
				reading, err := atomicReading(wallet.DepositWalletID, asset, position, position, hash, balance, err)
				if err != nil {
					failed = append(failed, err)
					continue
				}
				readings = append(readings, reading)
			}
		}
		return readings, errors.Join(failed...)
	}
}

func atomicReading(
	wallet uuid.UUID, asset depositrecon.Asset, from, to int64, hash string, atomic *big.Int, readErr error,
) (depositrecon.Reading, error) {
	if readErr == nil && (atomic == nil || atomic.Sign() < 0) {
		readErr = errors.New("the node returned no balance")
	}
	if readErr == nil && asset.Decimals == nil {
		readErr = errors.New("the asset has no decimals")
	}
	if readErr != nil {
		return depositrecon.Reading{}, fmt.Errorf("read deposit wallet %s's asset %s: %w", wallet, asset.ID, readErr)
	}
	balance, err := ledger.ExactAmountFromAtomic(atomic, *asset.Decimals)
	if err != nil {
		return depositrecon.Reading{}, fmt.Errorf("convert deposit wallet %s's asset %s: %w", wallet, asset.ID, err)
	}
	return depositrecon.Reading{
		DepositWalletID: wallet, ChainAssetID: asset.ID, From: from, To: to, BlockHash: hash, Balance: balance,
	}, nil
}

// The solidified state names no block: every read of a cycle answers for the window between the heads around them,
// widened by how far a backend may lag or lead, as the treasury's tokens are.
type TronNode interface {
	SolidifiedHead(context.Context) (scan.Head, error)
	SolidifiedBalance(ctx context.Context, address string) (*big.Int, error)
	TRC20Balance(ctx context.Context, contract, holder string) (*big.Int, error)
}

func Tron(node TronNode) depositrecon.Reader {
	return windowed(func(ctx context.Context) (int64, error) {
		head, err := node.SolidifiedHead(ctx)
		return int64(head.Position), err //nolint:gosec // G115: a Tron block number, a non-negative int64
	}, treasuryreaders.TronBackendLagBlocks, treasuryreaders.TronMaxLead,
		func(ctx context.Context, wallet depositrecon.Wallet, asset depositrecon.Asset) (*big.Int, error) {
			if asset.Native {
				return node.SolidifiedBalance(ctx, wallet.Address)
			}
			return node.TRC20Balance(ctx, asset.Identity["contract_address"], wallet.Address)
		})
}

// Esplora's address stats answer at its own tip; the window allows the index a block either side of the tips read.
type BitcoinNode interface {
	TipHeight(ctx context.Context) (int64, error)
	ConfirmedBalance(ctx context.Context, address string) (int64, error)
}

const bitcoinIndexLagBlocks = 1

// A day of blocks, as treasuryreaders.TronMaxLead.
const bitcoinMaxLead = 144

func Bitcoin(node BitcoinNode) depositrecon.Reader {
	return windowed(node.TipHeight, bitcoinIndexLagBlocks, bitcoinMaxLead,
		func(ctx context.Context, wallet depositrecon.Wallet, _ depositrecon.Asset) (*big.Int, error) {
			sats, err := node.ConfirmedBalance(ctx, wallet.Address)
			return big.NewInt(sats), err
		})
}

// No head counts further than lead past the scanner.
func windowed(
	head func(context.Context) (int64, error), lag, lead int64,
	balance func(context.Context, depositrecon.Wallet, depositrecon.Asset) (*big.Int, error),
) depositrecon.Reader {
	return func(ctx context.Context, wallets []depositrecon.Wallet) ([]depositrecon.Reading, error) {
		before, err := head(ctx)
		if err != nil {
			return nil, fmt.Errorf("%w: read the head before the deposit balances: %w", depositrecon.ErrNotRead, err)
		}
		type answer struct {
			wallet  uuid.UUID
			asset   depositrecon.Asset
			balance *big.Int
			err     error
		}
		var answers []answer
		var unreached []uuid.UUID
		reads, stop := treasuryreaders.BalanceReads(ctx)
		defer stop()
		for _, wallet := range wallets {
			for _, asset := range wallet.Assets {
				if reads.Err() == nil {
					amount, err := balance(reads, wallet, asset)
					if err == nil || reads.Err() == nil {
						answers = append(answers, answer{wallet.DepositWalletID, asset, amount, err})
						continue
					}
				}
				// The stop came first: the wallet stays due, keeping what was read of it.
				unreached = append(unreached, wallet.DepositWalletID)
				break
			}
		}
		if len(answers) == 0 && len(unreached) > 0 {
			return nil, fmt.Errorf("%w: the run ended before a deposit balance was read", depositrecon.ErrNotRead)
		}
		after, err := head(ctx)
		if err != nil {
			return nil, fmt.Errorf("%w: read the head after the deposit balances: %w", depositrecon.ErrNotRead, err)
		}
		if after < before {
			return nil, fmt.Errorf("%w: the head moved back from %d to %d between the reads", depositrecon.ErrNotRead,
				before, after)
		}
		var readings []depositrecon.Reading
		var failed []error
		for _, answer := range answers {
			reading, err := atomicReading(answer.wallet, answer.asset, max(before-lag, 0), after+lag, "",
				answer.balance, answer.err)
			if err != nil {
				failed = append(failed, err)
				continue
			}
			reading.MaxLead = lead + lag
			readings = append(readings, reading)
		}
		if len(unreached) > 0 {
			return readings, &depositrecon.NotReached{Wallets: unreached, Err: errors.Join(failed...)}
		}
		return readings, errors.Join(failed...)
	}
}

// At finalized commitment, each answer at its own rooted slot, as the treasury is read.
func Solana(node treasuryreaders.SolanaNode) depositrecon.Reader {
	return func(ctx context.Context, wallets []depositrecon.Wallet) ([]depositrecon.Reading, error) {
		var readings []depositrecon.Reading
		var failed []error
		for _, wallet := range wallets {
			owner, err := solana.PublicKeyFromBase58(wallet.Address)
			if err != nil {
				failed = append(failed, fmt.Errorf("deposit wallet %s: %w", wallet.DepositWalletID, err))
				continue
			}
			for _, asset := range wallet.Assets {
				slot, balance, err := treasuryreaders.SolanaBalance(ctx, node, owner, asset.Identity["mint"])
				reading, err := atomicReading(wallet.DepositWalletID, asset, slot, slot, "", balance, err)
				if err != nil {
					failed = append(failed, err)
					continue
				}
				reading.MaxLead = treasurycustody.MaxLead
				readings = append(readings, reading)
			}
		}
		return readings, errors.Join(failed...)
	}
}

// The XRPL reserve observer's reads, at the validated ledger; a line the account does not hold is zero. An account
// the ledger never funded holds nothing at a validated ledger between the two read around the cycle. No reading lands
// further past the scanner than a signing may count from (xrploutbound.MaxLedgerLead).
type XRPLNode interface {
	ValidatedLedger(ctx context.Context) (uint32, error)
	AccountState(ctx context.Context, address string) (xrploutbound.AccountState, error)
	TrustLine(ctx context.Context, address, currency, issuer string) (xrploutbound.TrustLine, error)
}

func XRPL(node XRPLNode) depositrecon.Reader {
	return func(ctx context.Context, wallets []depositrecon.Wallet) ([]depositrecon.Reading, error) {
		before, err := node.ValidatedLedger(ctx)
		if err != nil {
			return nil, fmt.Errorf("%w: read the validated ledger before the deposit balances: %w",
				depositrecon.ErrNotRead, err)
		}
		var readings, unfunded []depositrecon.Reading
		var failed []error
		for _, wallet := range wallets {
			for _, asset := range wallet.Assets {
				reading, err := xrplReading(ctx, node, wallet, asset)
				if errors.Is(err, xrploutbound.ErrAccountNotFound) {
					unfunded = append(unfunded, depositrecon.Reading{
						DepositWalletID: wallet.DepositWalletID, ChainAssetID: asset.ID})
					continue
				}
				if err != nil {
					failed = append(failed, fmt.Errorf("read deposit wallet %s's asset %s: %w",
						wallet.DepositWalletID, asset.ID, err))
					continue
				}
				reading.MaxLead = xrploutbound.MaxLedgerLead
				readings = append(readings, reading)
			}
		}
		if len(unfunded) > 0 {
			after, err := node.ValidatedLedger(ctx)
			if err == nil && after < before {
				err = fmt.Errorf("the validated ledger moved back from %d to %d", before, after)
			}
			if err != nil {
				return readings, errors.Join(append(failed,
					fmt.Errorf("read the validated ledger after the deposit balances: %w", err))...)
			}
			for _, reading := range unfunded {
				reading.From, reading.To, reading.MaxLead = int64(before), int64(after), xrploutbound.MaxLedgerLead
				readings = append(readings, reading)
			}
		}
		return readings, errors.Join(failed...)
	}
}

func xrplReading(
	ctx context.Context, node XRPLNode, wallet depositrecon.Wallet, asset depositrecon.Asset,
) (depositrecon.Reading, error) {
	if asset.Native {
		account, err := node.AccountState(ctx, wallet.Address)
		if err != nil {
			return depositrecon.Reading{}, err
		}
		ledgerIndex := int64(account.ValidatedLedger)
		return atomicReading(wallet.DepositWalletID, asset, ledgerIndex, ledgerIndex, "",
			big.NewInt(account.BalanceDrops), nil)
	}
	line, err := node.TrustLine(ctx, wallet.Address, asset.Identity["currency"], asset.Identity["issuer"])
	if err != nil {
		return depositrecon.Reading{}, err
	}
	balance := ledger.ExactAmount{}
	if line.Present {
		if balance, err = ledger.ParseExactAmount(strings.TrimSpace(line.Balance)); err != nil {
			return depositrecon.Reading{}, fmt.Errorf("the trust line's balance %q: %w", line.Balance, err)
		}
		// Negative is owed to the issuer: the wallet holds none of the currency.
		if balance.Coefficient().Sign() < 0 {
			balance = ledger.ExactAmount{}
		}
	}
	ledgerIndex := int64(line.ObservedLedger)
	return depositrecon.Reading{
		DepositWalletID: wallet.DepositWalletID, ChainAssetID: asset.ID, From: ledgerIndex, To: ledgerIndex,
		Balance: balance,
	}, nil
}
