package provisioning

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/evm/runtimeconfig"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/evmoutbound"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/wallet"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

var (
	ErrDynamicConflict     = errors.New("dynamic EVM configuration conflicts with the existing immutable resource")
	ErrDynamicLimitReached = errors.New("dynamic EVM network limit reached")
)

const dynamicStagingLock = "fiatless:dynamic-evm-staging"

// A console-added network: its coin, chain and blockchain rows, its first fee policy and its configuration's digest.
type DynamicNetwork struct {
	Coin       models.Coin
	Chain      models.Chain
	Blockchain models.Blockchain
	Fees       evmoutbound.NetworkPolicy
	Digest     string
}

// The signer profile derives a key on the network's coin type; the key never leaves this frame.
func CheckDynamicSigner(signer runtimeconfig.ResolvedDynamicSignerProfile, slip44 uint32) error {
	_, err := wallet.NewBIP44KeyGenerator(signer.Mnemonic, signer.Passphrase).CreatePrivateKey(slip44, 0, 0, 0)
	return err
}

// Staging the same network again is no change; anything else already there under its ids is ErrDynamicConflict.
func StageDynamic(ctx context.Context, db *gorm.DB, network DynamicNetwork, operator string) error {
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// One staging at a time, or two could each see room under the cap.
		if err := tx.Exec(
			"SELECT pg_advisory_xact_lock(hashtextextended(?, 0))", dynamicStagingLock,
		).Error; err != nil {
			return fmt.Errorf("lock dynamic EVM staging: %w", err)
		}
		if err := tx.Exec(
			"SELECT pg_advisory_xact_lock(hashtextextended(?, 0))",
			network.Chain.Code,
		).Error; err != nil {
			return fmt.Errorf("lock dynamic EVM chain identity: %w", err)
		}
		// A restart admits no dynamic network past the cap, so one more would leave them all out.
		var staged int64
		if err := tx.Raw(`
			SELECT count(*) FROM blockchains
			  JOIN chains ON chains.id = blockchains.chain_id
			 WHERE blockchains.network = 'EVM' AND chains.is_active AND blockchains.id <> ?
		`, network.Blockchain.ID).Scan(&staged).Error; err != nil {
			return fmt.Errorf("count staged dynamic EVM networks: %w", err)
		}
		if staged >= config.DynamicEVMMaxNetworks {
			return fmt.Errorf("%w: %d are staged", ErrDynamicLimitReached, staged)
		}
		repos := repositories.NewRepositories(tx)
		if err := ensureExactCoin(ctx, repos, network.Coin); err != nil {
			return err
		}
		if err := ensureExactChain(ctx, repos, network.Chain); err != nil {
			return err
		}
		if err := ensureExactBlockchain(ctx, repos, network.Blockchain); err != nil {
			return err
		}
		if err := ensureFirstFeePolicy(tx, network.Blockchain.ID, network.Fees, operator); err != nil {
			return err
		}
		return repositories.RecordOperatorAudit(tx, operator, "blockchain.stage", "blockchain",
			network.Blockchain.ID.String(), nil, map[string]any{
				"code": network.Chain.Code, "name": network.Blockchain.Name, "symbol": network.Blockchain.Symbol,
				"config_digest": network.Digest, "fee_policy": evmoutbound.PolicyAudit(1, network.Fees),
			})
	})
}

func ensureExactCoin(ctx context.Context, repos *repositories.Repositories, want models.Coin) error {
	got, err := repos.Coin.GetCoin(ctx, &models.Coin{ID: want.ID})
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return repos.Coin.AddCoin(ctx, &want)
	}
	if err != nil {
		return err
	}
	if got.Code != want.Code || got.Name != want.Name || got.Symbol != want.Symbol {
		return fmt.Errorf("%w: native coin", ErrDynamicConflict)
	}
	return nil
}

func ensureExactChain(ctx context.Context, repos *repositories.Repositories, want models.Chain) error {
	got, err := repos.Chain.GetChain(ctx, &models.Chain{ID: want.ID})
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return repos.Chain.AddChain(ctx, &want)
	}
	if err != nil {
		return err
	}
	if got.Code != want.Code || got.Name != want.Name || got.Symbol != want.Symbol ||
		!got.IsActive || got.NativeCoinID == nil || *got.NativeCoinID != *want.NativeCoinID {
		return fmt.Errorf("%w: logical chain", ErrDynamicConflict)
	}
	return nil
}

func ensureExactBlockchain(ctx context.Context, repos *repositories.Repositories, want models.Blockchain) error {
	got, err := repos.Blockchain.GetBlockchainByID(ctx, want.ID)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return repos.Blockchain.AddBlockchain(ctx, &want)
	}
	if err != nil {
		return err
	}
	if got.ChainID != want.ChainID || got.Name != want.Name || got.Symbol != want.Symbol ||
		got.Network != want.Network || got.ExplorerURL != want.ExplorerURL ||
		got.Meta == nil || !equalJSON([]byte(*got.Meta), []byte(*want.Meta)) {
		return fmt.Errorf("%w: concrete blockchain", ErrDynamicConflict)
	}
	return nil
}

func equalJSON(left, right []byte) bool {
	var leftValue, rightValue any
	if json.Unmarshal(left, &leftValue) != nil || json.Unmarshal(right, &rightValue) != nil {
		return false
	}
	return reflect.DeepEqual(leftValue, rightValue)
}

// Staging again keeps the network's newest limits only when they are these: its page changes them.
func ensureFirstFeePolicy(tx *gorm.DB, networkID uuid.UUID, policy evmoutbound.NetworkPolicy, operator string) error {
	newest, invalid, err := evmoutbound.NewestPolicies(tx.Statement.Context, tx, []uuid.UUID{networkID})
	if err != nil {
		return err
	}
	if current, ok := newest[networkID]; ok && evmoutbound.SamePolicy(current.Policy, policy) {
		return nil
	} else if ok || invalid[networkID] != nil {
		return fmt.Errorf("%w: fee policy", ErrDynamicConflict)
	}
	_, err = evmoutbound.WritePolicyRevision(tx, networkID, 0, policy, operator, "staged with the network")
	if errors.Is(err, evmoutbound.ErrPolicyRevisionTaken) {
		return fmt.Errorf("%w: fee policy", ErrDynamicConflict)
	}
	return err
}
