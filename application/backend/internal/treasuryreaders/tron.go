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

// Tron serves balances at its head only.
type TronNode interface {
	Heads(context.Context) (scan.Heads, error)
	AccountBalanceAtHead(ctx context.Context, address string) (*big.Int, error)
	TRC20BalanceAtHead(ctx context.Context, contract, holder string) (*big.Int, error)
}

// A head balance also counts transactions still in the node's pool; one lands within these blocks or never.
const tronSettleBlocks = 20

var errNoBalance = errors.New("the Tron node returned no balance")

type Tron struct {
	db        *gorm.DB
	networkID uuid.UUID
	node      TronNode

	mu      sync.Mutex
	pending *tronReading
}

type tronReading struct {
	treasury string
	// The head before and after the balance reads.
	from, to scan.Head
	assets   []treasuryAsset
	balances map[uuid.UUID]*big.Int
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

// A reading is kept a tick later: once the scanner holds the settle blocks past it, and a new read agrees.
func (r *Tron) Run(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.pending != nil {
		covered, err := coveredThrough(ctx, r.db, r.networkID)
		if err != nil {
			return err
		}
		if covered < int64(r.pending.to.Position)+tronSettleBlocks {
			return nil
		}
	}
	current, readErr := r.read(ctx)
	if current == nil {
		return readErr
	}
	previous := r.pending
	r.pending = current
	if previous == nil {
		return readErr
	}
	return errors.Join(readErr, r.keep(ctx, previous, current))
}

func (r *Tron) read(ctx context.Context) (*tronReading, error) {
	treasury, assets, err := loadTreasury(ctx, r.db, r.networkID, "tron_trc20", "contract_address")
	if err != nil || len(assets) == 0 {
		return nil, err
	}
	before, err := r.node.Heads(ctx)
	if err != nil {
		return nil, fmt.Errorf("read the Tron head: %w", err)
	}
	reading := &tronReading{
		treasury: treasury, from: before.Observed, assets: assets,
		balances: make(map[uuid.UUID]*big.Int, len(assets)),
	}
	var failed []error
	for _, asset := range assets {
		var balance *big.Int
		if asset.Native {
			balance, err = r.node.AccountBalanceAtHead(ctx, treasury)
		} else {
			balance, err = r.node.TRC20BalanceAtHead(ctx, *asset.Token, treasury)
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
	after, err := r.node.Heads(ctx)
	if err != nil {
		return nil, errors.Join(append(failed, fmt.Errorf("read the Tron head: %w", err))...)
	}
	if after.Observed.Position < before.Observed.Position {
		return nil, errors.Join(append(failed, fmt.Errorf(
			"the Tron head moved from %d to %d between reads", before.Observed.Position, after.Observed.Position))...)
	}
	reading.to = after.Observed
	return reading, errors.Join(failed...)
}

// Kept at the later head when both heads are canonical, no treasury movement of the asset lies after the first
// head through the settle blocks, and the next read, taken past them, holds the same balance.
func (r *Tron) keep(ctx context.Context, previous, current *tronReading) error {
	settled := int64(previous.to.Position) + tronSettleBlocks
	if int64(current.from.Position) < settled {
		return nil
	}
	var failed []error
	for _, asset := range previous.assets {
		balance, read := previous.balances[asset.ID]
		again, reread := current.balances[asset.ID]
		if !read || !reread || again.Cmp(balance) != 0 {
			continue
		}
		var quiet bool
		if err := r.db.WithContext(ctx).Raw(`
			SELECT EXISTS (
			           SELECT 1 FROM chain_blocks
			            WHERE blockchain_id = ? AND position = ? AND status = 'canonical' AND block_hash = ?)
			   AND EXISTS (
			           SELECT 1 FROM chain_blocks
			            WHERE blockchain_id = ? AND position = ? AND status = 'canonical' AND block_hash = ?)
			   AND NOT EXISTS (
			           SELECT 1
			             FROM chain_effects AS effect
			             JOIN chain_events AS event
			               ON event.id = effect.event_id AND event.blockchain_id = effect.blockchain_id
			            WHERE effect.blockchain_id = ? AND effect.chain_asset_id = ? AND effect.address = ?
			              AND event.block_position > ? AND event.block_position <= ?)`,
			r.networkID, int64(previous.from.Position), previous.from.Hash,
			r.networkID, int64(previous.to.Position), previous.to.Hash,
			r.networkID, asset.ID, previous.treasury, int64(previous.from.Position), settled,
		).Row().Scan(&quiet); err != nil {
			failed = append(failed, fmt.Errorf("check the Tron treasury's movements: %w", err))
			continue
		}
		if !quiet {
			continue
		}
		if err := record(ctx, r.db, r.networkID, asset, int64(previous.to.Position), previous.to.Hash,
			balance); err != nil {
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
