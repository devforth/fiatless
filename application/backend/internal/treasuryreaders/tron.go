package treasuryreaders

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"sync"

	"fiatless/internal/chainsync/scan"
	"fiatless/internal/tasks"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The solidified state: no transaction still in a pool and no block that can still fork is in it.
type TronNode interface {
	SolidifiedHead(context.Context) (scan.Head, error)
	Account(ctx context.Context, address string) (TronAccount, error)
	TRC20Balance(ctx context.Context, contract, holder string) (*big.Int, error)
}

// In sun.
type TronAccount struct{ Spendable, Staked *big.Int }

// The nodes behind one endpoint can stand a block apart; a reading's window allows two either side.
const tronSkewBlocks = 2

var errNoBalance = errors.New("the Tron node returned no balance")

type Tron struct {
	db        *gorm.DB
	networkID uuid.UUID
	node      TronNode

	mu sync.Mutex
	// A read waiting for the next tick's; with it, the agreeing pair waiting for the scanner.
	first, second *tronReading
}

type tronReading struct {
	treasury string
	// The solidified head before and after the balance reads.
	from, to scan.Head
	assets   []treasuryAsset
	balances map[uuid.UUID]*big.Int
	staked   *big.Int
}

func NewTron(db *gorm.DB, networkID uuid.UUID, node TronNode) (*Tron, error) {
	if db == nil || networkID == uuid.Nil || node == nil {
		return nil, errors.New("a Tron custody reader needs a database, a network and a node")
	}
	return &Tron{db: db, networkID: networkID, node: node}, nil
}

func TronTaskName(networkID uuid.UUID) string {
	return "canonical-tron-treasury-custody-" + networkID.String()
}

func (r *Tron) Task() tasks.Task { return task(TronTaskName(r.networkID), r.Run) }

// A read counts only when the next tick's read agrees; the pair waits until the scanner holds its window, and no new
// read is taken meanwhile.
func (r *Tron) Run(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	var readErr error
	if r.second == nil {
		var current *tronReading
		if current, readErr = r.read(ctx); current == nil {
			return readErr
		}
		if r.first == nil {
			r.first = current
			return readErr
		}
		if !agree(r.first, current) {
			// One of them came from a backend behind the rest, or the balance moved: neither is kept.
			r.first = nil
			return readErr
		}
		r.second = current
	}
	covered, err := coveredThrough(ctx, r.db, r.networkID)
	if err != nil {
		return errors.Join(readErr, err)
	}
	if covered < int64(r.second.to.Position)+tronSkewBlocks {
		return readErr
	}
	first, second := r.first, r.second
	r.first, r.second = nil, nil
	return errors.Join(readErr, r.keep(ctx, first, second))
}

// The second read follows the first and returns the same balance for every asset both read.
func agree(first, second *tronReading) bool {
	if second.from.Position < first.to.Position {
		return false
	}
	for id, balance := range second.balances {
		if earlier, read := first.balances[id]; read && earlier.Cmp(balance) != 0 {
			return false
		}
	}
	return true
}

func (r *Tron) read(ctx context.Context) (*tronReading, error) {
	treasury, assets, err := loadTreasury(ctx, r.db, r.networkID, "tron_trc20", "contract_address")
	if err != nil || len(assets) == 0 {
		return nil, err
	}
	before, err := r.node.SolidifiedHead(ctx)
	if err != nil {
		return nil, fmt.Errorf("read the Tron solidified head: %w", err)
	}
	reading := &tronReading{
		treasury: treasury, from: before, assets: assets, balances: make(map[uuid.UUID]*big.Int, len(assets)),
	}
	var failed []error
	for _, asset := range assets {
		var balance *big.Int
		if asset.Native {
			var account TronAccount
			account, err = r.node.Account(ctx, treasury)
			balance, reading.staked = account.Spendable, account.Staked
		} else {
			balance, err = r.node.TRC20Balance(ctx, *asset.Token, treasury)
		}
		if err == nil && balance == nil {
			err = errNoBalance
		}
		if err != nil {
			failed = append(failed, fmt.Errorf("read the Tron treasury's asset %s: %w", asset.ID, err))
			continue
		}
		reading.balances[asset.ID] = new(big.Int).Set(balance)
	}
	after, err := r.node.SolidifiedHead(ctx)
	if err != nil {
		return nil, errors.Join(append(failed, fmt.Errorf("read the Tron solidified head: %w", err))...)
	}
	if after.Position < before.Position {
		return nil, errors.Join(append(failed, fmt.Errorf(
			"the Tron solidified head moved from %d to %d between reads", before.Position, after.Position))...)
	}
	reading.to = after
	return reading, errors.Join(failed...)
}

// Kept at the second read's head when no treasury movement of the asset lies in the pair's window. A solidified block
// the scanner does not hold as canonical is an error: the solidity node serves another chain.
func (r *Tron) keep(ctx context.Context, first, second *tronReading) error {
	for _, head := range []scan.Head{first.from, first.to, second.from, second.to} {
		var canonical bool
		if err := r.db.WithContext(ctx).Raw(`
			SELECT EXISTS (
			       SELECT 1 FROM chain_blocks
			        WHERE blockchain_id = ? AND position = ? AND status = 'canonical' AND block_hash = ?)`,
			r.networkID, int64(head.Position), head.Hash).Row().Scan(&canonical); err != nil {
			return fmt.Errorf("check the Tron solidified block: %w", err)
		}
		if !canonical {
			return fmt.Errorf("the Tron solidified block %d (%s) is not the scanner's canonical block",
				head.Position, head.Hash)
		}
	}
	var failed []error
	for _, asset := range second.assets {
		balance, read := second.balances[asset.ID]
		if _, confirmed := first.balances[asset.ID]; !read || !confirmed {
			continue
		}
		var quiet bool
		if err := r.db.WithContext(ctx).Raw(`
			SELECT NOT EXISTS (
			       SELECT 1
			         FROM chain_effects AS effect
			         JOIN chain_events AS event ON event.id = effect.event_id AND event.blockchain_id = effect.blockchain_id
			        WHERE effect.blockchain_id = ? AND effect.chain_asset_id = ? AND effect.address = ?
			          AND event.block_position > ? AND event.block_position <= ?)`,
			r.networkID, asset.ID, second.treasury,
			int64(first.from.Position)-tronSkewBlocks, int64(second.to.Position)+tronSkewBlocks,
		).Row().Scan(&quiet); err != nil {
			failed = append(failed, fmt.Errorf("check the Tron treasury's movements: %w", err))
			continue
		}
		if !quiet {
			continue
		}
		var staked *big.Int
		if asset.Native {
			staked = second.staked
		}
		if err := record(ctx, r.db, r.networkID, asset, int64(second.to.Position), second.to.Hash,
			balance, staked); err != nil {
			failed = append(failed, fmt.Errorf("record the Tron treasury's asset %s: %w", asset.ID, err))
		}
	}
	return errors.Join(failed...)
}

// The newest position the scanner holds, or -1 while it holds none or is halted.
func coveredThrough(ctx context.Context, db *gorm.DB, networkID uuid.UUID) (int64, error) {
	var covered int64
	if err := db.WithContext(ctx).Raw(`
		SELECT COALESCE(max(checkpoint.next_position) - 1, -1)
		  FROM chain_sync_checkpoints AS checkpoint
		 WHERE checkpoint.blockchain_id = ? AND checkpoint.halted_at IS NULL AND `+liveStream,
		networkID).Row().Scan(&covered); err != nil {
		return 0, fmt.Errorf("read the scanner's position: %w", err)
	}
	return covered, nil
}
