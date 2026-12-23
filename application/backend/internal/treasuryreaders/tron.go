package treasuryreaders

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"sync"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/depositrecon"
	"github.com/devforth/fiatless/application/backend/internal/tasks"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The solidified state: no transaction still in a pool and no block that can still fork is in it.
type TronNode interface {
	SolidifiedHead(context.Context) (scan.Head, error)
	// Spendable TRX at block at, or unbound where the node cannot give it there.
	Account(ctx context.Context, address string, at scan.Head) (TronAccount, error)
	TRC20Balance(ctx context.Context, contract, holder string) (*big.Int, error)
}

// In sun. Since is the block the node names for Spendable: the one asked for, or the last before it the balance
// changed in. Unbound says why the node named none; Spendable is then the solidified account's.
type TronAccount struct {
	Spendable, Staked *big.Int
	Since             scan.Head
	Unbound           error
}

// A token balance names no block: the backend that answered may lag or lead the heads by this much.
const TronBackendLagBlocks = 100

// A day of blocks: how far past the scanner's last position a node's head is believed. An honest one is further only
// while the scanner is a day behind, and nothing read there could be compared yet.
const TronMaxLead = 28_800

var errNoBalance = errors.New("the Tron node returned no balance")

// Returned once per start, so the task's health names the fallback.
var ErrTRXCustodyFallback = errors.New("tron_trx_custody_fallback: the Tron node gives no TRX balance at a block, " +
	"so TRX custody is kept on the tokens' bounded-lag window")

type Tron struct {
	db        *gorm.DB
	networkID uuid.UUID
	node      TronNode

	mu sync.Mutex
	// A read waiting for the next tick's; with it, the agreeing pair waiting for the scanner.
	first, second *tronReading
	// The fallback was named since the start.
	noted bool
	// Each asset's last pair, numbered by pairs: a read starts with the assets paired longest ago, so a pair the run cut
	// short is resumed where it stopped.
	paired map[uuid.UUID]int
	pairs  int
}

type tronReading struct {
	treasury string
	// The solidified head before and after the balance reads.
	from, to scan.Head
	assets   []treasuryAsset
	balances map[uuid.UUID]*big.Int
	staked   *big.Int
	// The block the TRX balance was answered at.
	since uint64
	// Why the TRX balance is bound to no block; nil when it is.
	unbound error
}

func NewTron(db *gorm.DB, networkID uuid.UUID, node TronNode) (*Tron, error) {
	if db == nil || networkID == uuid.Nil || node == nil {
		return nil, errors.New("a Tron custody reader needs a database, a network and a node")
	}
	return &Tron{db: db, networkID: networkID, node: node, paired: map[uuid.UUID]int{}}, nil
}

func TronTaskName(networkID uuid.UUID) string {
	return "canonical-tron-treasury-custody-" + networkID.String()
}

func (r *Tron) Task() tasks.Task { return task(TronTaskName(r.networkID), r.Run) }

// TRX the node answers at a block is kept on that read once the scanner holds the block, as EVM's balance is; a
// token read counts only when the next tick's read agrees, and the pair waits until the scanner holds its
// window, no new read taken meanwhile.
func (r *Tron) Run(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	var readErr error
	if r.second == nil {
		var current *tronReading
		if current, readErr = r.read(ctx); current == nil {
			return readErr
		}
		if current.unbound != nil && !r.noted {
			r.noted = true
			readErr = errors.Join(readErr, fmt.Errorf("%w: %w", ErrTRXCustodyFallback, current.unbound))
		}
		if current.unbound == nil {
			readErr = errors.Join(readErr, r.keepBoundTRX(ctx, current))
		}
		if r.first == nil {
			r.first = current
			return readErr
		}
		r.pairs++
		for id := range current.balances {
			if _, both := r.first.balances[id]; both {
				r.paired[id] = r.pairs
			}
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
	// Waiting for a head the scanner cannot reach would read nothing more; a halted scanner names no position.
	if head := int64(r.second.to.Position); covered >= 0 && head > covered+TronMaxLead { //nolint:gosec // G115: a Tron block number, a non-negative int64
		r.first, r.second = nil, nil
		return errors.Join(readErr, fmt.Errorf("%w: the Tron solidified head is %d, the scanner's last is %d",
			depositrecon.ErrReadingAheadOfScanner, head, covered))
	}
	if covered < int64(r.second.to.Position)+TronBackendLagBlocks { //nolint:gosec // G115: a Tron block number, a non-negative int64
		return readErr
	}
	first, second := r.first, r.second
	r.first, r.second = nil, nil
	return errors.Join(readErr, r.keep(ctx, first, second, false))
}

// A balance at a block needs no second read: nothing hides it but a movement since the block the node named, which the
// scanner holds once it holds the read's later head.
func (r *Tron) keepBoundTRX(ctx context.Context, read *tronReading) error {
	covered, err := coveredThrough(ctx, r.db, r.networkID)
	if err != nil || covered < int64(read.to.Position) { //nolint:gosec // G115: a Tron block number, a non-negative int64
		return err
	}
	return r.keep(ctx, read, read, true)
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

// BalanceReads bounds a run's balance reads: they stop with a quarter of the run left, so the head read after them
// still fits and what they read is kept.
func BalanceReads(ctx context.Context) (context.Context, context.CancelFunc) {
	if deadline, ok := ctx.Deadline(); ok {
		return context.WithDeadline(ctx, deadline.Add(-time.Until(deadline)/4))
	}
	return context.WithCancel(ctx)
}

func (r *Tron) read(ctx context.Context) (*tronReading, error) {
	treasury, assets, err := loadTreasury(ctx, r.db, r.networkID, "tron_trc20", "contract_address")
	if err != nil || len(assets) == 0 {
		return nil, err
	}
	slices.SortStableFunc(assets, func(a, b treasuryAsset) int { return cmp.Compare(r.paired[a.ID], r.paired[b.ID]) })
	before, err := r.node.SolidifiedHead(ctx)
	if err != nil {
		return nil, fmt.Errorf("read the Tron solidified head: %w", err)
	}
	reading := &tronReading{
		treasury: treasury, from: before, assets: assets, balances: make(map[uuid.UUID]*big.Int, len(assets)),
	}
	reads, stop := BalanceReads(ctx)
	defer stop()
	var failed []error
	for _, asset := range assets {
		if reads.Err() != nil {
			break
		}
		var balance *big.Int
		if asset.Native {
			var account TronAccount
			if account, err = r.node.Account(reads, treasury, before); err == nil {
				err = answeredAt(account.Since, before)
			}
			balance, reading.staked, reading.since = account.Spendable, account.Staked, account.Since.Position
			reading.unbound = account.Unbound
		} else {
			balance, err = r.node.TRC20Balance(reads, *asset.Token, treasury)
		}
		if err != nil && reads.Err() != nil {
			// The stop came first: the asset is left for the next read.
			break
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
	if len(reading.balances) == 0 && len(failed) == 0 {
		return nil, errors.New("the run ended before the Tron treasury's balances were read")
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

// A balance answered at a later block, or at the block's height on another chain, is not the one asked for.
func answeredAt(named, asked scan.Head) error {
	if named.Position < asked.Position || named == asked {
		return nil
	}
	return fmt.Errorf("the Tron node answered the balance at block %d (%s), not at block %d (%s)",
		named.Position, named.Hash, asked.Position, asked.Hash)
}

// Kept at the second read's head when no treasury movement of the asset lies in its window; trxOnly keeps TRX alone. A
// solidified block the scanner does not hold as canonical is an error: the solidity node serves another chain.
func (r *Tron) keep(ctx context.Context, first, second *tronReading, trxOnly bool) error {
	for _, head := range []scan.Head{first.from, first.to, second.from, second.to} {
		var canonical bool
		if err := r.db.WithContext(ctx).Raw(`
			SELECT EXISTS (
			       SELECT 1 FROM chain_blocks
			        WHERE blockchain_id = ? AND position = ? AND status = 'canonical' AND block_hash = ?)`,
			r.networkID, int64(head.Position), head.Hash).Row().Scan(&canonical); err != nil { //nolint:gosec // G115: a Tron block number, a non-negative int64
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
		if _, confirmed := first.balances[asset.ID]; !read || !confirmed || trxOnly && !asset.Native {
			continue
		}
		after, through := int64(first.from.Position)-TronBackendLagBlocks, int64(second.to.Position)+TronBackendLagBlocks //nolint:gosec // G115: Tron block numbers, non-negative int64s
		// TRX either read left unbound takes the tokens' window.
		if asset.Native && first.unbound == nil && second.unbound == nil {
			// Unchanged since the block the node answered at, through the reading's.
			after, through = int64(min(first.since, second.since)), int64(second.to.Position) //nolint:gosec // G115: Tron block numbers, non-negative int64s
			if err := r.movedWhereNamed(ctx, asset.ID, second.treasury, balance, first, second); err != nil {
				failed = append(failed, err)
				continue
			}
		}
		var quiet bool
		if err := r.db.WithContext(ctx).Raw(`
			SELECT NOT EXISTS (
			       SELECT 1
			         FROM chain_effects AS effect
			         JOIN chain_events AS event ON event.id = effect.event_id AND event.blockchain_id = effect.blockchain_id
			        WHERE effect.blockchain_id = ? AND effect.chain_asset_id = ? AND effect.address = ?
			          AND event.block_position > ? AND event.block_position <= ?)`,
			r.networkID, asset.ID, second.treasury, after, through,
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
		if err := record(ctx, r.db, r.networkID, second.treasury, asset, int64(second.to.Position), second.to.Hash, //nolint:gosec // G115: a Tron block number, a non-negative int64
			balance, staked); err != nil {
			failed = append(failed, fmt.Errorf("record the Tron treasury's asset %s: %w", asset.ID, err))
		}
	}
	return errors.Join(failed...)
}

// java-tron names the block asked for only when the balance changed in it, or at 0 with no record of the account; the
// treasury not moving there means a node answered without the block.
func (r *Tron) movedWhereNamed(
	ctx context.Context, asset uuid.UUID, treasury string, balance *big.Int, reads ...*tronReading,
) error {
	for _, read := range reads {
		if balance.Sign() == 0 || read.since != read.from.Position {
			continue
		}
		var moved bool
		if err := r.db.WithContext(ctx).Raw(`
			SELECT EXISTS (
			       SELECT 1
			         FROM chain_effects AS effect
			         JOIN chain_events AS event ON event.id = effect.event_id AND event.blockchain_id = effect.blockchain_id
			        WHERE effect.blockchain_id = ? AND effect.chain_asset_id = ? AND effect.address = ?
			          AND event.block_position = ?)`,
			r.networkID, asset, treasury, int64(read.from.Position)).Row().Scan(&moved); err != nil { //nolint:gosec // G115: a Tron block number, a non-negative int64
			return fmt.Errorf("check the Tron treasury's movements: %w", err)
		}
		if !moved {
			return fmt.Errorf("the Tron node answered the balance at block %d as changed in it, where the treasury "+
				"did not move", read.from.Position)
		}
	}
	return nil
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
