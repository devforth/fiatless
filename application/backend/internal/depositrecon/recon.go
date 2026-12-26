// Package depositrecon reads every active deposit wallet on chain and compares it with the ledger, so a deposit no
// decoder understood ends as a visible incident with an operator door, never as lost money. It credits nothing.
package depositrecon

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/httpclient"
	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"
	"github.com/devforth/fiatless/application/backend/internal/tasks"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const (
	interval = time.Minute
	// A first reading's partner is read the next cycle.
	partnerDelay = interval
	// A wallet that moved since its reading is read again this soon; every wallet at least daily.
	activityDelay = 15 * time.Minute
	dailyDelay    = 24 * time.Hour
	// Reads a cycle beyond twice the daily share, for partners and moved wallets.
	minimumBudget = 10
)

const (
	KindDepositGap       = "deposit_gap"
	KindLedgerAboveChain = "ledger_above_chain"
)

type Asset struct {
	ID     uuid.UUID
	Native bool
	// Nil for an asset without a fixed scale.
	Decimals *uint32
	// contract_address or mint.
	Identity map[string]string
}

type Wallet struct {
	DepositWalletID uuid.UUID
	Address         string
	Assets          []Asset
}

// The balance answers for one position in [From, To]; From == To when the read named it. BlockHash, in the family's
// stored spelling, only when the read named a block.
type Reading struct {
	DepositWalletID, ChainAssetID uuid.UUID
	From, To                      int64
	BlockHash                     string
	Balance                       ledger.ExactAmount
	// How far past the scanner's last position its reader may answer; 0 bounds nothing. A reading only moves forward,
	// so one a node placed past this would hold the wallet's comparison there; one already stored there gives way.
	MaxLead int64
}

// A reading further past the scanner's last position than its reader's MaxLead: dropped, and its wallet counts unread.
var ErrReadingAheadOfScanner = errors.New("the node answered for a position further past the scanner than its reader allows")

// Reads every asset of every wallet; one it could not read is left out and named in the error.
type Reader func(ctx context.Context, wallets []Wallet) ([]Reading, error)

// A reader that read no wallet this cycle returns it: alone it is a wait, wrapped it names why. No wallet is charged
// with a failed read.
var ErrNotRead = errors.New("no deposit wallet was read")

// A reader whose run ran out before some wallets returns them here, its other failures in Err: they stay due and are
// not charged with a failed read.
type NotReached struct {
	Wallets []uuid.UUID
	Err     error
}

func (n *NotReached) Error() string {
	text := fmt.Sprintf("the run ended before %d deposit wallets were read", len(n.Wallets))
	if n.Err != nil {
		text += ": " + n.Err.Error()
	}
	return text
}

func (n *NotReached) Unwrap() error { return n.Err }

func TaskName(networkID uuid.UUID) string { return "deposit-reconciliation-" + networkID.String() }

// Optional: a missed cycle moves no money.
func Task(db *gorm.DB, networkID uuid.UUID, read Reader) tasks.Task {
	delay := interval
	return tasks.Task{
		Name: TaskName(networkID), Timeout: interval, CycleDelay: &delay, Optional: true,
		Do: func(ctx context.Context) error { return Run(ctx, db, networkID, read) },
	}
}

// Reads the wallets due, records each reading against the one before it, and compares every pair the scanner covers.
func Run(ctx context.Context, db *gorm.DB, networkID uuid.UUID, read Reader) error {
	if db == nil || networkID == uuid.Nil || read == nil {
		return errors.New("deposit reconciliation needs a database, a network and a reader")
	}
	wallets, err := due(ctx, db, networkID)
	if err != nil {
		return err
	}
	var readErr error
	if len(wallets) > 0 {
		var readings []Reading
		// The scanner's requests wait behind at most one of these.
		readings, readErr = read(httpclient.WithBackgroundPriority(ctx), wallets)
		if cut := (*NotReached)(nil); errors.As(readErr, &cut) {
			readErr = cut.Err
			wallets = slices.DeleteFunc(wallets, func(wallet Wallet) bool {
				return slices.Contains(cut.Wallets, wallet.DepositWalletID)
			})
		}
		scanned, err := scannedThrough(ctx, db, networkID)
		if err != nil {
			return errors.Join(readErr, err)
		}
		// Not a balance, or past what the scanner can have read: its wallet counts as unread.
		readings = slices.DeleteFunc(readings, func(reading Reading) bool {
			if reading.MaxLead > 0 && reading.To > scanned+reading.MaxLead {
				readErr = errors.Join(readErr, fmt.Errorf("%w: wallet %s read at %d, the scanner's last is %d and "+
					"its reader allows %d past it", ErrReadingAheadOfScanner, reading.DepositWalletID, reading.To,
					scanned, reading.MaxLead))
				return true
			}
			if reading.From >= 0 && reading.To >= reading.From && reading.Balance.Coefficient().Sign() >= 0 {
				return false
			}
			readErr = errors.Join(readErr, fmt.Errorf("an invalid reading of wallet %s: [%d, %d] %s",
				reading.DepositWalletID, reading.From, reading.To, reading.Balance))
			return true
		})
		if err := record(ctx, db, networkID, readings, scanned); err != nil {
			return errors.Join(readErr, err)
		}
		if errors.Is(readErr, ErrNotRead) {
			if readErr == ErrNotRead {
				readErr = nil
			}
		} else if err := noteFailures(ctx, db, wallets, readings); err != nil {
			return errors.Join(readErr, err)
		}
	}
	return errors.Join(readErr, compare(ctx, db, networkID))
}

// The network's wallets and when each falls due: an asset never read at neverRead, a first reading's partner a cycle
// after it, a reading the chain moved at since (a later block, or an effect recorded since, as a history walk adds)
// after 15 minutes, any other after a day. A wallet whose last read failed is due 15 minutes after the failure.
// Reads the network, then partnerDelay, activityDelay, dailyDelay and activityDelay.
func scheduledSQL(neverRead string) string {
	return `
	WITH assets AS (
	    SELECT deposit.id AS deposit_wallet_id, deposit.address, asset.id AS chain_asset_id,
	           asset.standard = 'native' AS native, asset.decimals, asset.identity::text AS identity,
	           CASE WHEN runtime.namespace = 'eip155' THEN lower(deposit.address) ELSE deposit.address END AS stored,
	           greatest(deposit.history_sync_completed_at, asset.updated_at) AS readable_at
	      FROM deposit_wallets AS deposit
	      JOIN chain_runtime_identities AS runtime ON runtime.blockchain_id = deposit.blockchain_id
	      JOIN chain_assets AS asset ON asset.blockchain_id = deposit.blockchain_id AND asset.state = 'active'
	     WHERE deposit.blockchain_id = ? AND deposit.status = 'active' AND deposit.history_sync_status = 'completed'
	), wallets AS (
	    SELECT assets.deposit_wallet_id, min(CASE
	           WHEN reading.deposit_wallet_id IS NULL THEN ` + neverRead + `
	           WHEN reading.compared_at IS NULL AND reading.earlier_balance IS NULL
	               THEN reading.read_at + ?::interval
	           WHEN reading.compared_at IS NOT NULL AND EXISTS (
	               SELECT 1
	                 FROM chain_effects AS effect
	                 JOIN chain_events AS event ON event.id = effect.event_id AND event.blockchain_id = effect.blockchain_id
	                WHERE effect.chain_asset_id = assets.chain_asset_id AND effect.address = assets.stored
	                  AND (event.block_position > reading.to_position OR effect.created_at > reading.read_at))
	               THEN reading.read_at + ?::interval
	           ELSE reading.read_at + ?::interval
	           END) AS due_at
	      FROM assets
	      LEFT JOIN deposit_balance_readings AS reading
	        ON reading.deposit_wallet_id = assets.deposit_wallet_id AND reading.chain_asset_id = assets.chain_asset_id
	     GROUP BY assets.deposit_wallet_id
	), scheduled AS (
	    SELECT wallets.deposit_wallet_id, failure.failed_at IS NOT NULL AS failing,
	           greatest(wallets.due_at, failure.failed_at + ?::interval) AS due_at, count(*) OVER () AS total
	      FROM wallets
	      LEFT JOIN deposit_balance_read_failures AS failure ON failure.deposit_wallet_id = wallets.deposit_wallet_id
	)`
}

// Earliest due first, within twice the daily share; a wallet whose last read failed only behind every other wallet
// due, so no wallet holds the others back. In that order, each wallet's assets read longest ago first: a run cut
// short keeps the wallets waiting longest, and the next resumes inside a wallet wider than one run.
var dueSQL = scheduledSQL(`'-infinity'::timestamptz`) + `, ranked AS (
	    -- Cut to the budget before the join: joined first, every wallet due at once cost minutes.
	    SELECT deposit_wallet_id, rank FROM (
	        SELECT deposit_wallet_id, total, row_number() OVER (ORDER BY failing, due_at, deposit_wallet_id) AS rank
	          FROM scheduled
	         WHERE due_at <= clock_timestamp()) AS due
	     WHERE rank <= ceil(total * ?::numeric / ?) * 2 + ?
	)
	SELECT assets.deposit_wallet_id, assets.address, assets.chain_asset_id, assets.native, assets.decimals,
	       assets.identity
	  FROM assets
	  JOIN ranked ON ranked.deposit_wallet_id = assets.deposit_wallet_id
	  LEFT JOIN deposit_balance_readings AS reading
	    ON reading.deposit_wallet_id = assets.deposit_wallet_id AND reading.chain_asset_id = assets.chain_asset_id
	 ORDER BY ranked.rank, reading.read_at NULLS FIRST, assets.native DESC, assets.chain_asset_id`

// Seconds the check due longest has waited, an asset never read due since the wallet's history and the asset's enable
// allowed a read; 0 when none is due.
var oldestDueSQL = scheduledSQL(`assets.readable_at`) + `
	SELECT COALESCE(extract(epoch FROM clock_timestamp() - min(due_at)), 0) FROM scheduled
	 WHERE due_at <= clock_timestamp()`

// OldestDue is, by network, how long its balance check due longest has waited, in seconds: every network with an
// active wallet whose history is complete, 0 where none is due.
func OldestDue(ctx context.Context, db *gorm.DB) (map[uuid.UUID]float64, error) {
	var networks []uuid.UUID
	if err := db.WithContext(ctx).Raw(`
		SELECT DISTINCT blockchain_id FROM deposit_wallets
		 WHERE status = 'active' AND history_sync_status = 'completed'`).Scan(&networks).Error; err != nil {
		return nil, fmt.Errorf("list the networks with deposit wallets to check: %w", err)
	}
	waited := make(map[uuid.UUID]float64, len(networks))
	for _, network := range networks {
		var seconds float64
		if err := db.WithContext(ctx).Raw(oldestDueSQL, network, partnerDelay.String(), activityDelay.String(),
			dailyDelay.String(), activityDelay.String()).Row().Scan(&seconds); err != nil {
			return nil, fmt.Errorf("age network %s's oldest due balance check: %w", network, err)
		}
		waited[network] = seconds
	}
	return waited, nil
}

func due(ctx context.Context, db *gorm.DB, networkID uuid.UUID) ([]Wallet, error) {
	var rows []struct {
		DepositWalletID uuid.UUID `gorm:"column:deposit_wallet_id"`
		Address         string    `gorm:"column:address"`
		ChainAssetID    uuid.UUID `gorm:"column:chain_asset_id"`
		Native          bool      `gorm:"column:native"`
		Decimals        *uint32   `gorm:"column:decimals"`
		Identity        string    `gorm:"column:identity"`
	}
	if err := db.WithContext(ctx).Raw(dueSQL, networkID, partnerDelay.String(), activityDelay.String(),
		dailyDelay.String(), activityDelay.String(), interval.Seconds(), dailyDelay.Seconds(),
		minimumBudget).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("list the deposit wallets due a reading: %w", err)
	}
	var wallets []Wallet
	for _, row := range rows {
		identity := map[string]string{}
		if err := json.Unmarshal([]byte(row.Identity), &identity); err != nil {
			return nil, fmt.Errorf("read asset %s's identity: %w", row.ChainAssetID, err)
		}
		if len(wallets) == 0 || wallets[len(wallets)-1].DepositWalletID != row.DepositWalletID {
			wallets = append(wallets, Wallet{DepositWalletID: row.DepositWalletID, Address: row.Address})
		}
		last := &wallets[len(wallets)-1]
		last.Assets = append(last.Assets, Asset{
			ID: row.ChainAssetID, Native: row.Native, Decimals: row.Decimals, Identity: identity,
		})
	}
	return wallets, nil
}

// The live scanner's last position; -1 before it read any.
func scannedThrough(ctx context.Context, db *gorm.DB, networkID uuid.UUID) (int64, error) {
	var scanned int64
	if err := db.WithContext(ctx).Raw(`
		SELECT COALESCE(max(next_position) - 1, -1) FROM chain_sync_checkpoints
		 WHERE blockchain_id = ? AND stream ~ '^live:[a-z0-9-]+:canonical:v1$'`, networkID).Row().Scan(&scanned); err != nil {
		return 0, fmt.Errorf("read the scanner's last position: %w", err)
	}
	return scanned, nil
}

// The reading before becomes the pair's earlier half; one at an older position than the last is dropped, unless the
// last stands past the reader's bound: it is replaced, and the pair starts anew.
func record(ctx context.Context, db *gorm.DB, networkID uuid.UUID, readings []Reading, scanned int64) error {
	for _, reading := range readings {
		furthest := int64(math.MaxInt64)
		if reading.MaxLead > 0 {
			furthest = scanned + reading.MaxLead
		}
		if err := db.WithContext(ctx).Exec(`
			INSERT INTO deposit_balance_readings (
				deposit_wallet_id, chain_asset_id, blockchain_id, from_position, to_position, block_hash, balance
			) VALUES (?, ?, ?, ?, ?, NULLIF(?, ''), ?::numeric)
			ON CONFLICT (deposit_wallet_id, chain_asset_id) DO UPDATE
			   SET (earlier_from_position, earlier_to_position, earlier_block_hash, earlier_balance) = (
			           SELECT deposit_balance_readings.from_position, deposit_balance_readings.to_position,
			                  deposit_balance_readings.block_hash, deposit_balance_readings.balance
			            WHERE EXCLUDED.to_position >= deposit_balance_readings.to_position),
			       from_position = EXCLUDED.from_position, to_position = EXCLUDED.to_position,
			       block_hash = EXCLUDED.block_hash, balance = EXCLUDED.balance,
			       read_at = clock_timestamp(), compared_at = NULL
			 WHERE EXCLUDED.to_position >= deposit_balance_readings.to_position
			    OR deposit_balance_readings.to_position > ?`,
			reading.DepositWalletID, reading.ChainAssetID, networkID, reading.From, reading.To, reading.BlockHash,
			reading.Balance.String(), furthest).Error; err != nil {
			return fmt.Errorf("record the reading of wallet %s: %w", reading.DepositWalletID, err)
		}
	}
	return nil
}

// A wallet with any asset left unread waits before its next read; one read in full is due again by its readings.
func noteFailures(ctx context.Context, db *gorm.DB, wallets []Wallet, readings []Reading) error {
	read := map[[2]uuid.UUID]bool{}
	for _, reading := range readings {
		read[[2]uuid.UUID{reading.DepositWalletID, reading.ChainAssetID}] = true
	}
	for _, wallet := range wallets {
		failed := false
		for _, asset := range wallet.Assets {
			failed = failed || !read[[2]uuid.UUID{wallet.DepositWalletID, asset.ID}]
		}
		statement := `UPDATE deposit_balance_read_failures SET failed_at = NULL
		               WHERE deposit_wallet_id = ? AND failed_at IS NOT NULL`
		if failed {
			statement = `INSERT INTO deposit_balance_read_failures (deposit_wallet_id, failed_at)
			             VALUES (?, clock_timestamp())
			             ON CONFLICT (deposit_wallet_id) DO UPDATE SET failed_at = EXCLUDED.failed_at`
		}
		if err := db.WithContext(ctx).Exec(statement, wallet.DepositWalletID).Error; err != nil {
			return fmt.Errorf("note the read of wallet %s: %w", wallet.DepositWalletID, err)
		}
	}
	return nil
}

// LockWallet serialises a comparison with the credit door, so neither reads a ledger the other is changing.
func LockWallet(tx *gorm.DB, depositWalletID uuid.UUID) error {
	if err := tx.Exec(`SELECT pg_advisory_xact_lock(hashtextextended('fiatless:deposit_gap:' || ?::text, 0))`,
		depositWalletID).Error; err != nil {
		return fmt.Errorf("take the deposit wallet's reconciliation lock: %w", err)
	}
	return nil
}

// A deposit wallet and an asset.
type Pair struct {
	DepositWalletID uuid.UUID `gorm:"column:deposit_wallet_id"`
	ChainAssetID    uuid.UUID `gorm:"column:chain_asset_id"`
}

// One pair failing compares every other. A pair the scanner has not reached costs nothing while it waits.
func compare(ctx context.Context, db *gorm.DB, networkID uuid.UUID) error {
	var pairs []Pair
	if err := db.WithContext(ctx).Raw(`
		SELECT deposit_wallet_id, chain_asset_id FROM deposit_balance_readings
		 WHERE blockchain_id = ? AND compared_at IS NULL AND earlier_balance IS NOT NULL
		   AND to_position < (
		       SELECT max(checkpoint.next_position) FROM chain_sync_checkpoints AS checkpoint
		        WHERE checkpoint.blockchain_id = ? AND checkpoint.stream ~ '^live:[a-z0-9-]+:canonical:v1$'
		          AND checkpoint.halted_at IS NULL)
		 ORDER BY deposit_wallet_id, chain_asset_id`, networkID, networkID).Scan(&pairs).Error; err != nil {
		return fmt.Errorf("list the deposit readings to compare: %w", err)
	}
	var failed []error
	for _, p := range pairs {
		if err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			return comparePair(tx, p)
		}); err != nil {
			failed = append(failed, fmt.Errorf("compare wallet %s asset %s: %w", p.DepositWalletID, p.ChainAssetID, err))
		}
	}
	return errors.Join(failed...)
}

// What the ledger itself counts of a movement at a deposit address: named to the wallet, already posted (as the
// treasury branch posts), or a visible internal move's. Reads id, wallet_id, address, chain_transaction_id and
// blockchain_id of a row named movement.
var LedgerCounts = `(movement.wallet_id IS NOT NULL
	OR EXISTS (SELECT 1 FROM ledger_postings AS posting WHERE posting.chain_effect_id = movement.id)
	OR EXISTS (SELECT 1 FROM (` + sqlfrag.InternalMoveLeg("movement.chain_transaction_id") + `) AS leg
	            WHERE btrim(movement.address) IN (leg.source, leg.destination)
	              AND EXISTS (SELECT 1 FROM ledger_chain_transaction_roles AS visibility
	                           WHERE visibility.chain_transaction_id = movement.chain_transaction_id
	                             AND visibility.blockchain_id = movement.blockchain_id)))`

// The confirmed effects at the wallet's address up to a position. Reads the wallet, asset and position from a row named
// reading.
const confirmedMovementsAt = `
	SELECT effect.id, effect.amount, effect.wallet_id, effect.address, transaction.id AS chain_transaction_id,
	       transaction.blockchain_id, event.block_position < holder.history_floor_position AS before_floor
	  FROM deposit_wallets AS holder
	  JOIN chain_runtime_identities AS runtime ON runtime.blockchain_id = holder.blockchain_id
	  JOIN chain_effects AS effect
	    ON effect.blockchain_id = holder.blockchain_id AND effect.chain_asset_id = reading.chain_asset_id
	   AND effect.address = CASE WHEN runtime.namespace = 'eip155' THEN lower(holder.address) ELSE holder.address END
	  JOIN chain_events AS event ON event.id = effect.event_id AND event.blockchain_id = effect.blockchain_id
	  JOIN chain_transactions AS transaction
	    ON transaction.id = event.chain_transaction_id AND transaction.blockchain_id = event.blockchain_id
	 WHERE holder.id = reading.deposit_wallet_id AND effect.kind IN ('balance_delta', 'fee')
	   AND event.status = 'canonical' AND event.finality IN ('confirmed', 'finalized')
	   AND transaction.state = 'confirmed' AND event.block_position <= reading.to_position`

const creditedAt = `COALESCE((
	SELECT sum(credited.delta) FROM deposit_gap_incidents AS credited
	 WHERE credited.deposit_wallet_id = reading.deposit_wallet_id
	   AND credited.chain_asset_id = reading.chain_asset_id AND credited.status = 'credited'), 0)`

// What the ledger counts at a position: its confirmed effects at the wallet's address and every gap credited to it. An
// effect that names no wallet is not in it. Reads the wallet, asset and position from a row named reading.
var countedAt = `(COALESCE((SELECT sum(movement.amount) FROM (` + confirmedMovementsAt + `) AS movement
	                WHERE ` + LedgerCounts + `), 0)
	+ ` + creditedAt + `)`

// The address the wallet's effects carry, while its history is complete: no row while a walk may still add movements
// below a position.
const ownerOf = `
	SELECT CASE WHEN runtime.namespace = 'eip155' THEN lower(deposit.address) ELSE deposit.address END AS stored
	  FROM deposit_wallets AS deposit
	  JOIN chain_runtime_identities AS runtime ON runtime.blockchain_id = deposit.blockchain_id
	 WHERE deposit.id = reading.deposit_wallet_id AND deposit.history_sync_status = 'completed'`

// Nothing at or below the position that the ledger will still count, live or walked. Reads reading and owner.
const settledAt = `NOT EXISTS (
	   SELECT 1
	     FROM chain_effects AS effect
	     JOIN chain_events AS event ON event.id = effect.event_id AND event.blockchain_id = effect.blockchain_id
	     JOIN chain_transactions AS transaction
	       ON transaction.id = event.chain_transaction_id AND transaction.blockchain_id = event.blockchain_id
	    WHERE effect.blockchain_id = reading.blockchain_id AND effect.chain_asset_id = reading.chain_asset_id
	      AND effect.address = owner.stored
	      AND event.status <> 'orphaned' AND event.block_position <= reading.to_position
	      AND (transaction.state IN ('detected', 'confirming')
	           OR (transaction.state = 'confirmed' AND event.status = 'observed'
	               AND event.block_position = transaction.inclusion_position
	               AND event.block_hash = transaction.inclusion_block_hash)))`

// The ledger at a gap's position as a comparison would read it now, and whether one could compare there now. The
// credit door refuses a gap the ledger moved under or is about to, and one the ledger does not debit a spend of: one
// since the address's history floor, or below it what the ledger does not count netting below zero.
var LedgerAtGapSQL = `
	SELECT ` + countedAt + `::text AS ledger,
	       (SELECT min(spend.tx_hash) FROM chain_transactions AS spend WHERE spend.id IN (
	            SELECT movement.chain_transaction_id FROM (` + confirmedMovementsAt + `) AS movement
	             WHERE movement.amount < 0 AND movement.before_floor IS NOT TRUE AND NOT ` + LedgerCounts + `))
	           AS uncounted_spend,
	       COALESCE((SELECT sum(movement.amount) FROM (` + confirmedMovementsAt + `) AS movement
	                  WHERE movement.before_floor AND NOT ` + LedgerCounts + `), 0)::text AS uncounted_before_floor,
	       owner.stored IS NOT NULL AND ` + settledAt + ` AS settled
	  FROM (SELECT gap.deposit_wallet_id, gap.chain_asset_id, gap.blockchain_id, gap.position AS to_position
	          FROM deposit_gap_incidents AS gap WHERE gap.id = ?) AS reading
	  LEFT JOIN LATERAL (` + ownerOf + `) AS owner ON true`

// What the ledger took in since the newest credit of an address and asset, whatever became of that credit, from
// transactions at or below its block, less every credit taken back since. That credit made the chain and the ledger
// equal, so an excess above this is money that left the address. What a reorg took and gave back nets to nothing.
var SinceCreditSQL = `
	SELECT (COALESCE((
	           WITH RECURSIVE posted AS (
	               SELECT posting.id, posting.direction, posting.amount, posting.created_at
	                 FROM chain_effects AS effect
	                 JOIN chain_events AS event ON event.id = effect.event_id AND event.blockchain_id = effect.blockchain_id
	                 JOIN chain_transactions AS transaction
	                   ON transaction.id = event.chain_transaction_id AND transaction.inclusion_position <= reading.position
	                 JOIN ledger_postings AS posting ON posting.chain_effect_id = effect.id
	                WHERE effect.blockchain_id = reading.blockchain_id AND effect.chain_asset_id = reading.chain_asset_id
	                  AND effect.address = owner.stored
	               UNION ALL
	               SELECT reversal.id, reversal.direction, reversal.amount, reversal.created_at
	                 FROM posted JOIN ledger_postings AS reversal ON reversal.reverses_posting_id = posted.id)
	           SELECT sum(CASE direction WHEN 'credit' THEN amount ELSE -amount END)
	             FROM posted WHERE created_at > reading.credited_at), 0)
	       - COALESCE((
	           SELECT sum(other.delta)
	             FROM deposit_gap_incidents AS other
	             JOIN ledger_postings AS reversal ON reversal.id = other.reversal_posting_id
	            WHERE other.deposit_wallet_id = reading.deposit_wallet_id AND other.chain_asset_id = reading.chain_asset_id
	              AND reversal.created_at > reading.credited_at), 0))::text
	  FROM (SELECT gap.deposit_wallet_id, gap.chain_asset_id, gap.blockchain_id, gap.position,
	               posting.created_at AS credited_at
	          FROM deposit_gap_incidents AS gap JOIN ledger_postings AS posting ON posting.id = gap.posting_id
	         WHERE gap.deposit_wallet_id = ? AND gap.chain_asset_id = ?
	         ORDER BY posting.created_at DESC LIMIT 1) AS reading
	  LEFT JOIN LATERAL (` + ownerOf + `) AS owner ON true`

// A pair is comparable once the wallet's history is complete, the scanner holds its block as deep as the network's
// policy confirms a deposit, both reads agree, nothing moved at the address in their window, and nothing at or below
// the position still waits on a confirmation, live or walked.
var pairSQL = `
	SELECT EXISTS (
	           SELECT 1 FROM chain_sync_checkpoints AS checkpoint
	            WHERE checkpoint.blockchain_id = reading.blockchain_id
	              AND checkpoint.stream ~ '^live:[a-z0-9-]+:canonical:v1$' AND checkpoint.halted_at IS NULL
	              AND checkpoint.next_position - 1 >= reading.to_position + depth.blocks) AS covered,
	       (reading.block_hash IS NULL OR EXISTS (
	           SELECT 1 FROM chain_blocks AS block
	            WHERE block.blockchain_id = reading.blockchain_id AND block.position = reading.to_position
	              AND block.status = 'canonical' AND block.block_hash = reading.block_hash))
	       AND (reading.earlier_block_hash IS NULL OR EXISTS (
	           SELECT 1 FROM chain_blocks AS block
	            WHERE block.blockchain_id = reading.blockchain_id AND block.position = reading.earlier_to_position
	              AND block.status = 'canonical' AND block.block_hash = reading.earlier_block_hash)) AS canonical,
	       reading.balance = reading.earlier_balance AS agree,
	       NOT EXISTS (
	           SELECT 1
	             FROM chain_effects AS effect
	             JOIN chain_events AS event ON event.id = effect.event_id AND event.blockchain_id = effect.blockchain_id
	            WHERE effect.blockchain_id = reading.blockchain_id AND effect.chain_asset_id = reading.chain_asset_id
	              AND effect.address = owner.stored
	              AND event.block_position > reading.earlier_from_position
	              AND event.block_position <= reading.to_position) AS quiet,
	       ` + settledAt + ` AS settled,
	       reading.to_position AS position, reading.block_hash, reading.balance::text AS chain,
	       ` + countedAt + `::text AS ledger
	  FROM deposit_balance_readings AS reading
	  -- The pair waits while the wallet's history is walked.
	  CROSS JOIN LATERAL (` + ownerOf + `) AS owner
	  -- Blocks past the reading's own before its policy's count confirms it.
	  CROSS JOIN LATERAL (
	      SELECT COALESCE(max(policy.required_confirmation_count - 1), 0) AS blocks
	        FROM confirmation_policy_heads AS head
	        JOIN confirmation_policies AS policy
	          ON policy.id = head.policy_id AND policy.version = head.policy_version
	         AND policy.blockchain_id = head.blockchain_id
	       WHERE head.blockchain_id = reading.blockchain_id) AS depth
	 WHERE reading.deposit_wallet_id = ? AND reading.chain_asset_id = ?
	   AND reading.compared_at IS NULL AND reading.earlier_balance IS NOT NULL
	   FOR UPDATE OF reading`

type pairState struct {
	Covered   bool    `gorm:"column:covered"`
	Canonical bool    `gorm:"column:canonical"`
	Agree     bool    `gorm:"column:agree"`
	Quiet     bool    `gorm:"column:quiet"`
	Settled   bool    `gorm:"column:settled"`
	Position  int64   `gorm:"column:position"`
	BlockHash *string `gorm:"column:block_hash"`
	Chain     string  `gorm:"column:chain"`
	Ledger    string  `gorm:"column:ledger"`
}

func comparePair(tx *gorm.DB, p Pair) error {
	if err := LockWallet(tx, p.DepositWalletID); err != nil {
		return err
	}
	var states []pairState
	if err := tx.Raw(pairSQL, p.DepositWalletID, p.ChainAssetID).Scan(&states).Error; err != nil {
		return fmt.Errorf("read the pair: %w", err)
	}
	if len(states) != 1 {
		return nil
	}
	state := states[0]
	switch {
	case !state.Covered:
		return nil
	case !state.Canonical || !state.Agree || !state.Quiet:
		// The later reading waits for a new partner.
		return tx.Exec(`
			UPDATE deposit_balance_readings
			   SET earlier_from_position = NULL, earlier_to_position = NULL, earlier_block_hash = NULL,
			       earlier_balance = NULL
			 WHERE deposit_wallet_id = ? AND chain_asset_id = ?`, p.DepositWalletID, p.ChainAssetID).Error
	case !state.Settled:
		return nil
	}
	chain, err := ledger.ParseExactAmount(state.Chain)
	if err != nil {
		return fmt.Errorf("read the chain balance: %w", err)
	}
	counted, err := ledger.ParseExactAmount(state.Ledger)
	if err != nil {
		return fmt.Errorf("read the ledger balance: %w", err)
	}
	if err := raise(tx, p, state.Position, state.BlockHash, chain, counted); err != nil {
		return err
	}
	return tx.Exec(`
		UPDATE deposit_balance_readings SET compared_at = clock_timestamp()
		 WHERE deposit_wallet_id = ? AND chain_asset_id = ?`, p.DepositWalletID, p.ChainAssetID).Error
}

// Agreement resolves the open incident; a difference opens one of its kind or follows it, and a change of side
// resolves the other kind first.
func raise(tx *gorm.DB, p Pair, position int64, blockHash *string, chain, counted ledger.ExactAmount) error {
	delta, err := chain.Sub(counted)
	if err != nil {
		return err
	}
	kind := KindDepositGap
	if delta.Coefficient().Sign() < 0 {
		kind = KindLedgerAboveChain
	}
	if err := tx.Exec(`
		UPDATE deposit_gap_incidents SET status = 'resolved', closed_at = clock_timestamp()
		 WHERE deposit_wallet_id = ? AND chain_asset_id = ? AND status = 'open' AND (? OR kind <> ?)`,
		p.DepositWalletID, p.ChainAssetID, delta.IsZero(), kind).Error; err != nil {
		return fmt.Errorf("resolve the wallet's incident: %w", err)
	}
	if delta.IsZero() {
		return nil
	}
	if err := tx.Exec(`
		INSERT INTO deposit_gap_incidents (
			blockchain_id, deposit_wallet_id, chain_asset_id, kind, position, block_hash, chain_balance,
			ledger_balance, delta
		)
		SELECT blockchain_id, deposit_wallet_id, chain_asset_id, ?, ?, ?, ?::numeric, ?::numeric, ?::numeric
		  FROM deposit_balance_readings WHERE deposit_wallet_id = ? AND chain_asset_id = ?
		ON CONFLICT (deposit_wallet_id, chain_asset_id) WHERE status = 'open' DO UPDATE
		   SET position = EXCLUDED.position, block_hash = EXCLUDED.block_hash,
		       chain_balance = EXCLUDED.chain_balance, ledger_balance = EXCLUDED.ledger_balance,
		       delta = EXCLUDED.delta, last_seen_at = clock_timestamp()`,
		kind, position, blockHash, chain.String(), counted.String(), delta.String(),
		p.DepositWalletID, p.ChainAssetID).Error; err != nil {
		return fmt.Errorf("record the wallet's %s: %w", kind, err)
	}
	return nil
}

// A gap credit's merchant events, each with the credit's one body: credited once, and reversed once if it is.
const (
	CreditedEvent       = "wallet.deposit_credited"
	CreditReversedEvent = "wallet.deposit_credit_reversed"
	// Why a credit was reversed: a chain effect later posted for the same money, or the reverse-gap-credit door.
	ReversedByChainEffect = "superseded_by_chain_effect"
	ReversedByOperator    = "operator_reversal"
)

// The reversal adds reason and transaction_id, the chain transaction that repeated the credit or null. The
// deduplication key admits one event of a type per credit.
const creditEventSQL = `
	INSERT INTO outbox_events (
		id, deduplication_key, event_type, aggregate_type, aggregate_id, payload, occurred_at, created_at
	)
	SELECT gen_random_uuid(), 'deposit_gap:' || gap.id::text || ':' || CAST(@type AS text), @type, 'deposit_wallet',
	       gap.deposit_wallet_id::text,
	       jsonb_build_object('wallet_id', gap.deposit_wallet_id, 'network_id', gap.blockchain_id,
	           'network', chain.code, 'external_id', deposit.external_id, 'credit_id', gap.id,
	           'asset_id', gap.chain_asset_id, 'asset', coin.code, 'amount', trim_scale(gap.delta)::text,
	           'tx_hash', gap.credit_tx_hash)
	       || CASE WHEN @type = '` + CreditReversedEvent + `'
	               THEN jsonb_build_object('reason', CAST(@reason AS text), 'transaction_id', CAST(@transaction AS uuid))
	               ELSE '{}'::jsonb END,
	       moment.at, clock_timestamp()
	  FROM deposit_gap_incidents AS gap
	  JOIN deposit_wallets AS deposit ON deposit.id = gap.deposit_wallet_id
	  JOIN blockchains AS blockchain ON blockchain.id = gap.blockchain_id
	  JOIN chains AS chain ON chain.id = blockchain.chain_id
	  JOIN chain_assets AS asset ON asset.id = gap.chain_asset_id
	  JOIN coins AS coin ON coin.id = asset.coin_id
	 CROSS JOIN LATERAL (SELECT CASE WHEN @type = '` + CreditedEvent + `' THEN gap.closed_at
	                                 ELSE clock_timestamp() END AS at) AS moment
	 WHERE gap.id = @credit`

// Writes the credit's event of eventType in tx; a reversal names its reason and, for a chain effect, the transaction.
func WriteCreditEvent(tx *gorm.DB, creditID uuid.UUID, eventType, reason string, transactionID *uuid.UUID) error {
	reversal := reason == ReversedByChainEffect || reason == ReversedByOperator
	if eventType == CreditReversedEvent != reversal || eventType != CreditReversedEvent && eventType != CreditedEvent {
		return fmt.Errorf("a deposit credit event %q with reason %q", eventType, reason)
	}
	written := tx.Exec(creditEventSQL, sql.Named("type", eventType), sql.Named("reason", reason),
		sql.Named("transaction", transactionID), sql.Named("credit", creditID))
	if written.Error != nil {
		return fmt.Errorf("record the %s event: %w", eventType, written.Error)
	}
	if written.RowsAffected != 1 {
		return fmt.Errorf("record the %s event: deposit gap %s is not a customer's", eventType, creditID)
	}
	return nil
}
