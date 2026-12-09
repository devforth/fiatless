package treasuryreaders

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/big"

	"github.com/devforth/fiatless/application/backend/internal/tasks"

	"github.com/gagliardetto/solana-go"
	"github.com/gagliardetto/solana-go/rpc"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

type SolanaNode interface {
	GetBalance(ctx context.Context, account solana.PublicKey, commitment rpc.CommitmentType) (*rpc.GetBalanceResult, error)
	GetTokenAccountsByOwner(
		ctx context.Context, owner solana.PublicKey, conf *rpc.GetTokenAccountsConfig, opts *rpc.GetTokenAccountsOpts,
	) (*rpc.GetTokenAccountsResult, error)
}

var (
	errNoSlot              = errors.New("the Solana node named no rooted slot")
	errForeignTokenAccount = errors.New("the Solana node listed a token account that is not the treasury's of the mint")
)

func SolanaTaskName(networkID uuid.UUID) string {
	return "canonical-solana-treasury-custody-" + networkID.String()
}

func Solana(db *gorm.DB, networkID uuid.UUID, node SolanaNode) tasks.Task {
	return task(SolanaTaskName(networkID), func(ctx context.Context) error {
		return readSolana(ctx, db, networkID, node)
	})
}

// At finalized commitment: the answer's slot is rooted, so the reading needs no block hash.
func readSolana(ctx context.Context, db *gorm.DB, networkID uuid.UUID, node SolanaNode) error {
	treasury, assets, err := loadTreasury(ctx, db, networkID, "solana_spl", "mint")
	if err != nil || len(assets) == 0 {
		return err
	}
	owner, err := solana.PublicKeyFromBase58(treasury)
	if err != nil {
		return fmt.Errorf("the Solana treasury %q is not an address: %w", treasury, err)
	}
	var failed []error
	for _, asset := range assets {
		slot, balance, err := solanaBalance(ctx, node, owner, asset)
		if err == nil {
			err = record(ctx, db, networkID, treasury, asset, slot, "", balance, nil)
		}
		if err != nil {
			failed = append(failed, fmt.Errorf("read the Solana treasury's asset %s: %w", asset.ID, err))
		}
	}
	return errors.Join(failed...)
}

func solanaBalance(
	ctx context.Context, node SolanaNode, owner solana.PublicKey, asset treasuryAsset,
) (int64, *big.Int, error) {
	mint := ""
	if !asset.Native {
		mint = *asset.Token
	}
	return SolanaBalance(ctx, node, owner, mint)
}

// The owner's lamports without a mint, else every token account it owns for the mint: the ledger credits a token
// account's owner. At finalized commitment, so the answer's slot is rooted.
func SolanaBalance(ctx context.Context, node SolanaNode, owner solana.PublicKey, token string) (int64, *big.Int, error) {
	if token == "" {
		out, err := node.GetBalance(ctx, owner, rpc.CommitmentFinalized)
		if err != nil {
			return 0, nil, err
		}
		if out == nil {
			return 0, nil, errors.New("the node returned no balance")
		}
		slot, err := solanaSlot(out.Context.Slot)
		return slot, new(big.Int).SetUint64(out.Value), err
	}
	mint, err := solana.PublicKeyFromBase58(token)
	if err != nil {
		return 0, nil, fmt.Errorf("the mint %q is not an address: %w", token, err)
	}
	out, err := node.GetTokenAccountsByOwner(ctx, owner, &rpc.GetTokenAccountsConfig{Mint: &mint},
		&rpc.GetTokenAccountsOpts{Commitment: rpc.CommitmentFinalized, Encoding: solana.EncodingBase64})
	if err != nil {
		return 0, nil, err
	}
	if out == nil {
		return 0, nil, errors.New("the node returned no token accounts")
	}
	total, counted := new(big.Int), map[solana.PublicKey]bool{}
	for _, account := range out.Value {
		if account == nil {
			return 0, nil, errors.New("the node returned an empty token account")
		}
		// A token account starts with its mint, its owner and its amount, a little-endian u64; a token program holds it.
		data := account.Account.Data.GetBinary()
		if len(data) < 165 || !bytes.Equal(data[:32], mint[:]) || !bytes.Equal(data[32:64], owner[:]) ||
			account.Account.Owner != solana.TokenProgramID && account.Account.Owner != solana.Token2022ProgramID {
			return 0, nil, fmt.Errorf("%w: %s", errForeignTokenAccount, account.Pubkey)
		}
		// Listed twice, it holds its amount once.
		if counted[account.Pubkey] {
			continue
		}
		counted[account.Pubkey] = true
		total.Add(total, new(big.Int).SetUint64(binary.LittleEndian.Uint64(data[64:72])))
	}
	slot, err := solanaSlot(out.Context.Slot)
	return slot, total, err
}

func solanaSlot(slot uint64) (int64, error) {
	if slot == 0 || slot > math.MaxInt64 {
		return 0, fmt.Errorf("%w: %d", errNoSlot, slot)
	}
	return int64(slot), nil
}
