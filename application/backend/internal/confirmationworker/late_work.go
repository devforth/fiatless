package confirmationworker

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"fiatless/internal/dbclock"
	"fiatless/internal/models"
	"fiatless/internal/treasurycustody"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Late work: a link, a naming, a late event or a gate can give a confirmed transaction something to post, and a payout's
// settling or link something to announce; nothing else revisits it. Each writing transaction queues what it touched
// (migrations 120 and 141), so the late claims read the queue, oldest first, never the network's history.

const (
	// A chunk is sized to finish in about this long, whatever its transactions hold.
	lateWorkTarget = 500 * time.Millisecond
	// A chunk of several read for longer is halved and read again; one transaction alone may use the write lease.
	lateWorkCut = 4 * lateWorkTarget
	// No chunk starts with less of the run left; one started finishes under the write lease.
	lateWorkReserve = time.Second
	lateWorkMaximum = 512
	// Queued rows a chunk examines at most, after where the walk stopped: a backlog of pending transactions costs one
	// window per chunk, never a walk of the queue.
	lateWorkWindow = 4 * lateWorkMaximum
	// Addresses whose tracking changed, read per statement: one payment to thousands of customers queues each.
	trackedAddressChunk = 1024
)

// The rest of the queue waits for the next run, which clears by itself: the run is nearly over, or a Count or a
// catch-up holds the count lock.
var errLateWorkDeferred = errors.New("late work deferred to the next run")

// A chunk read past lateWorkCut: halved, and read again in the same run.
var errLateWorkCut = errors.New("late work chunk cut")

type lateWorkRow struct {
	ID       uuid.UUID `gorm:"column:id"`
	Link     bool      `gorm:"column:link"`
	Event    bool      `gorm:"column:event"`
	Treasury bool      `gorm:"column:treasury"`
	Hold     bool      `gorm:"column:hold"`
	Announce bool      `gorm:"column:announce"`
}

// A queued row and its transaction, looked up by key alone: joined on the network too, statistics from a young network
// planned a scan of the network's transactions per queued row.
const lateWorkByKeySQL = `
	  FROM late_work_transactions AS work
	 CROSS JOIN LATERAL (
	     SELECT late.blockchain_id, late.state FROM chain_transactions AS late
	      WHERE late.id = work.chain_transaction_id OFFSET 0) AS late
	 WHERE late.blockchain_id = work.blockchain_id AND late.state IN ('confirmed', 'reverted')`

// A place in a network's queue, in its order; the zero value is before its first row.
type lateWorkPosition struct {
	QueuedAt time.Time `gorm:"column:queued_at"`
	ID       uuid.UUID `gorm:"column:id"`
}

// The window after a place: its last row and how many it holds (none past the queue's end).
const lateWorkWindowSQL = `
	SELECT windowed.queued_at, windowed.id, count(*) OVER () AS rows
	  FROM (SELECT work.queued_at, work.chain_transaction_id AS id FROM late_work_transactions AS work
	         WHERE work.blockchain_id = ? AND (work.queued_at, work.chain_transaction_id) > (?, ?)
	         ORDER BY work.queued_at, work.chain_transaction_id
	         LIMIT ?) AS windowed
	 ORDER BY windowed.queued_at DESC, windowed.id DESC
	 LIMIT 1`

// The chunk, from the window after a place up to its last row, locked before any of its late work is read. A writer's
// queueing only locks a row it finds, so a read in this statement, whose snapshot predates its locks, would drop a
// change committed before its row was locked.
const lateWorkLockSQL = `
	SELECT work.chain_transaction_id AS id, work.queued_at` + lateWorkByKeySQL + `
	   AND work.blockchain_id = ? AND (work.queued_at, work.chain_transaction_id) > (?, ?)
	   AND (work.queued_at, work.chain_transaction_id) <= (?, ?)
	   AND NOT (work.chain_transaction_id = ANY (?::uuid[]))
	   AND (NOT work.held OR NOT (SELECT public.recovery_hold_open()))
	 ORDER BY work.queued_at, work.chain_transaction_id
	 LIMIT ?
	   FOR UPDATE OF work SKIP LOCKED`

// Each locked transaction's late work, by the claims' own predicates: an owned effect nobody posted (the owned arms
// materialisation shares), an observed event at its inclusion block, an outside treasury movement nobody posted (the
// branch materialisation shares), a payout's announcement. The others read each transaction alone, stopping at the
// first hit; the branch reads the chunk at once, transaction first, so an address's tracking is looked up once, not
// once per transaction.
// The branch's posting check is a probe by key: OFFSET 0 keeps it one where fresh statistics hashed every posting.
// The treasury's is read whatever a recovery says, so held work stays queued; hold says whether one is open now.
// A transaction no longer confirmed or reverted is not read, so it stays queued. The locked rows come in the queue's
// order and are not read again: on statistics older than its rows, a lookup of each by key walked the queue's whole
// (network, time, id) index.
var lateWorkSQL = fmt.Sprintf(`
	WITH picked AS MATERIALIZED (
	    SELECT locked.id, locked.place, late.state = 'confirmed' AS confirmed
	      FROM (SELECT ?::uuid AS blockchain_id) AS network
	     CROSS JOIN unnest(?::uuid[]) WITH ORDINALITY AS locked (id, place)
	     CROSS JOIN LATERAL (
	         SELECT late.blockchain_id, late.state FROM chain_transactions AS late
	          WHERE late.id = locked.id OFFSET 0) AS late
	     WHERE late.blockchain_id = network.blockchain_id AND late.state IN ('confirmed', 'reverted')),
	outside AS MATERIALIZED (
	    -- Gated above the branch: with no gate open, no plan reads any of it.
	    SELECT DISTINCT outside.chain_transaction_id AS id FROM (%[2]s) AS outside
	     WHERE EXISTS (SELECT 1 FROM treasury_funding_gates AS open WHERE open.blockchain_id = ?))
	SELECT picked.id, link.found IS NOT NULL AS link, late_event.found IS NOT NULL AS event,
	       picked.id IN (SELECT outside.id FROM outside) AS treasury,
	       (SELECT public.recovery_hold_open()) AS hold, announce.found IS NOT NULL AS announce
	  FROM picked
	  LEFT JOIN LATERAL (
	      SELECT true AS found
	        FROM (%[1]s) AS owned
	       WHERE picked.confirmed
	         AND NOT EXISTS (
	             SELECT 1 FROM project_asset_postings AS posting WHERE posting.chain_effect_id = owned.effect_id)
	       LIMIT 1) AS link ON true
	  LEFT JOIN LATERAL (
	      SELECT true AS found
	        FROM chain_transactions AS late
	        JOIN chain_events AS event
	          ON event.chain_transaction_id = late.id
	         AND event.block_position = late.inclusion_position AND event.block_hash = late.inclusion_block_hash
	       WHERE picked.confirmed AND late.id = picked.id AND event.status = 'observed'
	       LIMIT 1) AS late_event ON true
	  LEFT JOIN LATERAL (%[3]s) AS announce ON true
	 ORDER BY picked.place`,
	ownedConfirmedEffectsQuery("event.chain_transaction_id = picked.id"),
	// An array, not IN: an index lookup per transaction, never a join against the chunk.
	treasuryEffectsOfTransactions(`transaction.id = ANY (ARRAY(SELECT picked.id FROM picked WHERE picked.confirmed))`,
		treasuryGateOpen+`
	   AND NOT EXISTS (SELECT 1 FROM project_asset_postings posting WHERE posting.chain_effect_id = effect.id OFFSET 0)`),
	latePayoutAnnouncement)

// Claims the oldest queued transaction with late work past where the walk stopped, dropping those before it with none
// and setting aside treasury work a recovery holds. ErrNoTransaction once the walk reaches the queue's end, and starts
// again; errLateWorkDeferred with the run nearly over, the next run resuming the walk. A chunk started inside the run
// finishes under the write lease, as a claimed transaction's write does.
func (p *Processor) lateWork(
	ctx, write context.Context, blockchainID uuid.UUID, skip []uuid.UUID,
) (uuid.UUID, error) {
	nearlyOver := func() bool {
		deadline, ok := ctx.Deadline()
		return ok && time.Until(deadline) < lateWorkReserve
	}
	// First, so the transactions they queue are read in this pass.
	for {
		if nearlyOver() {
			return uuid.Nil, errLateWorkDeferred
		}
		read, err := p.queueTrackedAddresses(write, blockchainID)
		if err != nil {
			return uuid.Nil, err
		}
		if read < trackedAddressChunk {
			break
		}
	}
	passed := slices.Clone(skip)
	for {
		if nearlyOver() {
			return uuid.Nil, errLateWorkDeferred
		}
		claimed, end, err := p.lateWorkChunk(write, blockchainID, &passed)
		if errors.Is(err, errLateWorkCut) {
			continue
		}
		if err != nil || claimed != uuid.Nil {
			return claimed, err
		}
		if end {
			return uuid.Nil, ErrNoTransaction
		}
	}
}

// One chunk of the window after where the walk stopped. The walk moves past the chunk unless it claimed a transaction,
// and to the queue's start once the window reaches its end.
func (p *Processor) lateWorkChunk(
	write context.Context, blockchainID uuid.UUID, passed *[]uuid.UUID,
) (claimed uuid.UUID, end bool, err error) {
	size, from := p.lateChunk.Load(), p.lateWorkFrom(blockchainID)
	var to lateWorkPosition
	err = p.transaction(write, func(tx *gorm.DB) error {
		// Shared, as materialisation takes it, so a Count's pin or a catch-up's gate is never read half-written; while
		// one holds it the queue waits for the next run instead of this one.
		locked, err := treasurycustody.TryLockShared(tx, blockchainID)
		if err != nil {
			return err
		}
		if !locked {
			return errLateWorkDeferred
		}
		read, cancel := write, context.CancelFunc(func() {})
		if size > 1 {
			read, cancel = context.WithTimeout(write, lateWorkCut)
		}
		defer cancel()
		started := time.Now()
		var rows []lateWorkRow
		chunk, window, err := lockLateWork(tx.WithContext(read), blockchainID, from, *passed, size)
		if err == nil && len(chunk) > 0 {
			err = tx.WithContext(read).Raw(lateWorkSQL, blockchainID, skipArray(chunk), blockchainID, p.everyPayout).
				Scan(&rows).Error
		}
		if err != nil {
			// Never a failure, or a chunk too big for the lease would fail every run at the same size.
			if read.Err() != nil && write.Err() == nil {
				p.lateChunk.Store(max(size/2, 1))
				return errLateWorkCut
			}
			return fmt.Errorf("read the late work queue: %w", err)
		}
		p.adaptLateChunk(size, len(chunk), time.Since(started))
		switch {
		case int64(len(chunk)) == size:
			// The window may hold more past the chunk.
			to = window.locked
		case window.Rows == lateWorkWindow:
			to = window.last()
		default:
			end = true
		}
		var done, held, work []uuid.UUID
		for _, row := range rows {
			switch {
			case row.Link || row.Event || row.Announce || (row.Treasury && !row.Hold):
				work = append(work, row.ID)
			case row.Treasury:
				held = append(held, row.ID)
			default:
				done = append(done, row.ID)
			}
		}
		if err := tx.Exec(`DELETE FROM late_work_transactions WHERE chain_transaction_id = ANY (?::uuid[])`,
			skipArray(done)).Error; err != nil {
			return fmt.Errorf("drop the transactions with no late work: %w", err)
		}
		if err := tx.Exec(`UPDATE late_work_transactions SET held = true WHERE chain_transaction_id = ANY (?::uuid[])`,
			skipArray(held)).Error; err != nil {
			return fmt.Errorf("set aside the treasury work a recovery holds: %w", err)
		}
		for _, id := range work {
			var transaction models.ChainTransaction
			result := tx.Raw(`
				SELECT * FROM chain_transactions WHERE id = ? AND state = 'confirmed' FOR UPDATE SKIP LOCKED`, id).
				Scan(&transaction)
			if result.Error != nil {
				return fmt.Errorf("claim chain transaction confirmation: %w", result.Error)
			}
			// Another worker holds it, or it is no longer confirmed: it stays queued for the next pass.
			if result.RowsAffected != 1 {
				*passed = append(*passed, id)
				continue
			}
			claimed = id
			if budget, ok := write.(*writeBudget); ok {
				if err := budget.fit(tx, id, p.writeCuts(id)); err != nil {
					return err
				}
			}
			now, err := dbclock.Wall(tx)
			if err != nil {
				return err
			}
			if err := promoteLateEvents(tx, &transaction, now); err != nil {
				return err
			}
			return p.materializeConfirmedEffects(write, tx, &transaction, now)
		}
		return nil
	})
	// A claim reads its window again: the rows after it still wait.
	if err == nil && claimed == uuid.Nil {
		p.moveLateWork(blockchainID, to)
	}
	return claimed, end && err == nil && claimed == uuid.Nil, err
}

// A window's last row and how many it holds (none past the queue's end), and the last row its chunk locked.
type lateWorkWindowRead struct {
	QueuedAt time.Time `gorm:"column:queued_at"`
	ID       uuid.UUID `gorm:"column:id"`
	Rows     int       `gorm:"column:rows"`
	locked   lateWorkPosition
}

func (w lateWorkWindowRead) last() lateWorkPosition {
	return lateWorkPosition{QueuedAt: w.QueuedAt, ID: w.ID}
}

// Locks up to size claimable rows of the window after from, in the queue's order.
func lockLateWork(
	tx *gorm.DB, blockchainID uuid.UUID, from lateWorkPosition, skip []uuid.UUID, size int64,
) (chunk []uuid.UUID, window lateWorkWindowRead, err error) {
	err = tx.Raw(lateWorkWindowSQL, blockchainID, from.QueuedAt, from.ID, lateWorkWindow).Scan(&window).Error
	if err != nil || window.Rows == 0 {
		return nil, window, err
	}
	var locked []lateWorkPosition
	if err := tx.Raw(lateWorkLockSQL, blockchainID, from.QueuedAt, from.ID, window.QueuedAt, window.ID, skipArray(skip),
		size).Scan(&locked).Error; err != nil {
		return nil, window, err
	}
	for _, row := range locked {
		chunk, window.locked = append(chunk, row.ID), row
	}
	return chunk, window, nil
}

func (p *Processor) lateWorkFrom(blockchainID uuid.UUID) lateWorkPosition {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.lateAfter[blockchainID]
}

func (p *Processor) moveLateWork(blockchainID uuid.UUID, to lateWorkPosition) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.lateAfter == nil {
		p.lateAfter = map[uuid.UUID]lateWorkPosition{}
	}
	p.lateAfter[blockchainID] = to
}

// Halves a chunk that took over the target, doubles a full one that took under a quarter of it.
func (p *Processor) adaptLateChunk(size int64, rows int, took time.Duration) {
	switch {
	case took > lateWorkTarget && size > 1:
		p.lateChunk.Store(max(size/2, 1))
	case took < lateWorkTarget/4 && int64(rows) == size && size < lateWorkMaximum:
		p.lateChunk.Store(min(size*2, lateWorkMaximum))
	}
}

// A posting at an address of ours can track its asset there from an earlier block, so the treasury branch now posts
// that address's debits in transactions it confirmed before: each such transaction is queued again. Returns the
// addresses read.
func (p *Processor) queueTrackedAddresses(ctx context.Context, blockchainID uuid.UUID) (int, error) {
	var tracked []struct {
		ChainAssetID uuid.UUID `gorm:"column:chain_asset_id"`
		Address      string    `gorm:"column:address"`
		Generation   uuid.UUID `gorm:"column:generation"`
	}
	db := p.db.WithContext(ctx)
	if err := db.Raw(`
		SELECT chain_asset_id, address, generation FROM late_work_addresses WHERE blockchain_id = ? LIMIT ?`,
		blockchainID, trackedAddressChunk).Scan(&tracked).Error; err != nil {
		return 0, fmt.Errorf("read the addresses whose tracking changed: %w", err)
	}
	if len(tracked) == 0 {
		return 0, nil
	}
	assets, addresses, generations := make([]string, 0, len(tracked)), make([]string, 0, len(tracked)),
		make([]string, 0, len(tracked))
	for _, row := range tracked {
		assets = append(assets, row.ChainAssetID.String())
		addresses = append(addresses, row.Address)
		generations = append(generations, row.Generation.String())
	}
	assetArray, addressArray := "{"+strings.Join(assets, ",")+"}", textArray(addresses)
	// Committed before the drop: a posting holds its address row while it waits for a queued transaction's. Each debit's
	// event and transaction by key alone, as the idle tail reads its own.
	if err := db.Exec(`
		INSERT INTO late_work_transactions AS work (chain_transaction_id, blockchain_id)
		SELECT DISTINCT event.chain_transaction_id, event.blockchain_id
		  FROM unnest(?::uuid[], ?::text[]) AS tracked(chain_asset_id, address)
		 CROSS JOIN LATERAL (
		     SELECT debit.id, debit.event_id
		       FROM chain_effects AS debit
		      WHERE debit.chain_asset_id = tracked.chain_asset_id AND debit.address = tracked.address
		        AND debit.blockchain_id = ? AND debit.wallet_id IS NULL AND debit.amount < 0
		     OFFSET 0) AS debit
		 CROSS JOIN LATERAL (
		     SELECT event.chain_transaction_id, event.blockchain_id FROM chain_events AS event
		      WHERE event.id = debit.event_id OFFSET 0) AS event
		 CROSS JOIN LATERAL (
		     SELECT moved.blockchain_id, moved.state FROM chain_transactions AS moved
		      WHERE moved.id = event.chain_transaction_id OFFSET 0) AS moved
		 WHERE event.blockchain_id = ? AND moved.blockchain_id = event.blockchain_id AND moved.state = 'confirmed'
		   AND NOT EXISTS (SELECT 1 FROM project_asset_postings AS posting WHERE posting.chain_effect_id = debit.id)
		 ORDER BY 1
		ON CONFLICT (chain_transaction_id) DO UPDATE SET held = false WHERE work.held`,
		assetArray, addressArray, blockchainID, blockchainID).Error; err != nil {
		return 0, fmt.Errorf("queue the debits at addresses whose tracking changed: %w", err)
	}
	// Only the rows read: one changed since names a newer posting, which the next cycle reads.
	if err := db.Exec(`
		WITH seen AS (
		    SELECT tracked.chain_asset_id, tracked.address
		      FROM late_work_addresses AS tracked
		      JOIN unnest(?::uuid[], ?::text[], ?::uuid[]) AS read(chain_asset_id, address, generation)
		        ON read.chain_asset_id = tracked.chain_asset_id AND read.address = tracked.address
		       AND read.generation = tracked.generation
		     WHERE tracked.blockchain_id = ?
		     ORDER BY tracked.chain_asset_id, tracked.address
		       FOR UPDATE OF tracked)
		DELETE FROM late_work_addresses AS tracked
		 USING seen
		 WHERE tracked.blockchain_id = ? AND tracked.chain_asset_id = seen.chain_asset_id
		   AND tracked.address = seen.address`,
		assetArray, addressArray, "{"+strings.Join(generations, ",")+"}", blockchainID, blockchainID).Error; err != nil {
		return 0, fmt.Errorf("drop the addresses read: %w", err)
	}
	return len(tracked), nil
}

// A text[] literal: every element quoted, so an address with a comma or a quote stays one element.
func textArray(values []string) string {
	quoted := make([]string, 0, len(values))
	for _, value := range values {
		quoted = append(quoted, `"`+strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(value)+`"`)
	}
	return "{" + strings.Join(quoted, ",") + "}"
}
