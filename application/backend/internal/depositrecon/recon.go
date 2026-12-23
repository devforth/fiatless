// Package depositrecon reads every active deposit wallet on chain and compares it with the ledger, so a deposit no
// decoder understood ends as a visible incident with an operator door, never as lost money. It credits nothing.
package depositrecon

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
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
	// contract_address, mint, or currency and issuer.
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
	delay, walk := interval, &raiseWalk{}
	return tasks.Task{
		Name: TaskName(networkID), Timeout: interval, CycleDelay: &delay, Optional: true,
		Do: func(ctx context.Context) error { return run(ctx, db, networkID, read, walk) },
	}
}

// The docs section a cut pass names.
const raiseCutDoc = "https://fiatless.devforth.io/operate/alerts/deposits#unrequestedarrivalsopen"

// Raises every unrequested arrival left without an incident, then reads the wallets due, records each reading against
// the one before it, and compares every pair the scanner covers.
func Run(ctx context.Context, db *gorm.DB, networkID uuid.UUID, read Reader) error {
	return run(ctx, db, networkID, read, &raiseWalk{})
}

// Run, its raise pass resuming walk.
func run(ctx context.Context, db *gorm.DB, networkID uuid.UUID, read Reader, walk *raiseWalk) error {
	if db == nil || networkID == uuid.Nil || read == nil {
		return errors.New("deposit reconciliation needs a database, a network and a reader")
	}
	// First, so a failing read never holds it back; within half the cycle, so a slow pass never stops the readings.
	raising, stop := ctx, context.CancelFunc(func() {})
	if deadline, ok := ctx.Deadline(); ok {
		raising, stop = context.WithDeadline(ctx, deadline.Add(-time.Until(deadline)/2))
	}
	raised := raiseArrivals(raising, db, networkID, walk)
	if errors.Is(raised, errRaiseCut) && ctx.Err() == nil {
		raised = fmt.Errorf("the unrequested-arrival pass did not finish inside half the cycle and the balance reads "+
			"ran without it (see %s): %w", raiseCutDoc, raised)
	}
	stop()
	if err := reconcile(ctx, db, networkID, read); err != nil || raised != nil {
		return errors.Join(raised, err)
	}
	return nil
}

func reconcile(ctx context.Context, db *gorm.DB, networkID uuid.UUID, read Reader) error {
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
	       AND (asset.standard = 'native' OR EXISTS (
	           SELECT 1 FROM deposit_wallet_accepted_assets AS requested
	            WHERE requested.deposit_wallet_id = deposit.id AND requested.chain_asset_id = asset.id))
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

// Seconds the check due longest has waited, an asset never read due since the wallet's history and the asset (its
// listing, its request) allowed a read; 0 when none is due.
var oldestDueSQL = scheduledSQL(`greatest(assets.readable_at, (
	           SELECT requested.created_at FROM deposit_wallet_requested_assets AS requested
	            WHERE requested.deposit_wallet_id = assets.deposit_wallet_id
	              AND requested.chain_asset_id = assets.chain_asset_id))`) + `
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

// LockArrivals serialises wallets' unrequested-arrival incidents between the worker, the pass and the doors.
func LockArrivals(tx *gorm.DB, depositWalletIDs ...uuid.UUID) error {
	ids := make([]string, len(depositWalletIDs))
	for index, id := range depositWalletIDs {
		ids[index] = id.String()
	}
	return lockArrivals(tx, "{"+strings.Join(ids, ",")+"}")
}

// Each wallet's LockArrivals, in one order for every caller. Past raiseChunk advisory locks in one transaction, the
// incidents table instead: every follow writes it and every decision locks its incident before it counts, so the
// table excludes them as the wallets' keys do.
func lockArrivals(tx *gorm.DB, depositWalletIDs string) error {
	var whole bool
	if err := tx.Raw(`
		SELECT COALESCE(bool_or(locktype = 'relation'), false)
		       OR cardinality(?::uuid[]) + count(*) FILTER (WHERE locktype = 'advisory') > ?
		  FROM pg_locks
		 WHERE pid = pg_backend_pid() AND (locktype = 'advisory'
		       OR relation = 'unrequested_arrival_incidents'::regclass AND mode = 'ExclusiveLock')`,
		depositWalletIDs, raiseChunk).Row().Scan(&whole); err != nil {
		return fmt.Errorf("count the transaction's locks: %w", err)
	}
	if whole {
		if err := tx.Exec(`LOCK TABLE unrequested_arrival_incidents IN EXCLUSIVE MODE`).Error; err != nil {
			return fmt.Errorf("lock the unrequested arrival incidents: %w", err)
		}
		return nil
	}
	if err := tx.Exec(`
		SELECT pg_advisory_xact_lock(hashtextextended('fiatless:unrequested_arrival:' || wallet.id::text, 0))
		  FROM (SELECT DISTINCT unnest(?::uuid[]) AS id ORDER BY 1) AS wallet`, depositWalletIDs).Error; err != nil {
		return fmt.Errorf("take the deposit wallets' unrequested arrival locks: %w", err)
	}
	return nil
}

// What arrived unrequested at a wallet's address in an asset, and what of it a dismissal covers. Reads a row named
// incident.
const ArrivalCounts = `
	SELECT COALESCE(sum(arrival.amount), 0) AS arrived,
	       COALESCE(sum(arrival.amount) FILTER (WHERE EXISTS (
	           SELECT 1 FROM unrequested_arrival_dismissals AS dismissal
	            WHERE dismissal.chain_effect_id = arrival.chain_effect_id)), 0) AS dismissed
	  FROM unrequested_arrivals AS arrival
	 WHERE arrival.deposit_wallet_id = incident.deposit_wallet_id AND arrival.chain_asset_id = incident.chain_asset_id`

// An active deposit wallet as unrequested_arrivals matches it: its id, network and address as effects store it.
const ArrivalHolder = `deposit.id AS deposit_wallet_id, deposit.blockchain_id,
	           CASE WHEN runtime.namespace = 'eip155' THEN lower(deposit.address) ELSE deposit.address END AS stored
	      FROM deposit_wallets AS deposit
	      JOIN chain_runtime_identities AS runtime ON runtime.blockchain_id = deposit.blockchain_id`

// unrequested_arrivals' rows at CTE holder (credit, arrival, unsent), each read by key and never joined back, the
// own-spend verdict once per payment and asset; sameAsset reads each holder's credits by index, else they are joined.
func ArrivalsAtHolders(sameAsset string) string {
	credit := `holder
	      JOIN chain_effects AS effect
	        ON effect.blockchain_id = holder.blockchain_id AND effect.address = holder.stored
	     WHERE effect.wallet_id IS NULL AND effect.kind = 'balance_delta' AND effect.amount > 0`
	if sameAsset != "" {
		credit = `holder
	     CROSS JOIN LATERAL (
	            SELECT effect.id, effect.event_id, effect.blockchain_id, effect.chain_asset_id, effect.amount
	              FROM chain_effects AS effect
	             WHERE effect.blockchain_id = holder.blockchain_id AND effect.address = holder.stored` + sameAsset + `
	               AND effect.wallet_id IS NULL AND effect.kind = 'balance_delta' AND effect.amount > 0
	            OFFSET 0) AS effect`
	}
	return arrivalsFrom(credit)
}

// ArrivalsAtHolders' CTEs over credit, a FROM naming each credit's holder and effect.
func arrivalsFrom(credit string) string {
	return `credit AS MATERIALIZED (
	    SELECT holder.deposit_wallet_id, holder.incident_id, effect.id, effect.event_id, effect.blockchain_id,
	           effect.chain_asset_id, effect.amount
	      FROM ` + credit + `
	), arrival AS MATERIALIZED (
	    SELECT credit.deposit_wallet_id, credit.incident_id, credit.blockchain_id, credit.chain_asset_id,
	           payment.id AS chain_transaction_id, credit.id AS chain_effect_id, credit.amount
	      FROM credit
	     CROSS JOIN LATERAL (
	            SELECT event.chain_transaction_id, event.blockchain_id, event.status, event.finality
	              FROM chain_events AS event WHERE event.id = credit.event_id
	            OFFSET 0) AS event
	     CROSS JOIN LATERAL (
	            SELECT payment.id, payment.blockchain_id, payment.state
	              FROM chain_transactions AS payment WHERE payment.id = event.chain_transaction_id
	            OFFSET 0) AS payment
	     WHERE event.blockchain_id = credit.blockchain_id AND event.status = 'canonical'
	       AND event.finality IN ('confirmed', 'finalized')
	       AND payment.blockchain_id = event.blockchain_id AND payment.state = 'confirmed'
	), unsent AS MATERIALIZED (
	    SELECT tested.deposit_wallet_id, tested.incident_id, tested.blockchain_id, tested.chain_asset_id,
	           tested.chain_transaction_id, tested.chain_effect_id, tested.amount
	      FROM (SELECT ordered.*, bool_or(ordered.sent) OVER (
	                   PARTITION BY ordered.chain_asset_id, ordered.chain_transaction_id) AS ours
	              FROM (SELECT numbered.*, CASE WHEN numbered.first THEN (
	                           WITH spent_event AS MATERIALIZED (
	                                SELECT event.id, event.blockchain_id, event.chain_transaction_id, event.status
	                                  FROM chain_events AS event
	                                 WHERE event.chain_transaction_id = numbered.chain_transaction_id)
	                           SELECT ` + sqlfrag.OwnSpendAmong("payment", "numbered.chain_asset_id", "spent_event") + `
	                             FROM chain_transactions AS payment WHERE payment.id = numbered.chain_transaction_id)
	                           END AS sent
	                      FROM (SELECT arrival.*, row_number() OVER (
	                                   PARTITION BY arrival.chain_asset_id, arrival.chain_transaction_id) = 1 AS first
	                              FROM arrival) AS numbered) AS ordered) AS tested
	     WHERE NOT tested.ours
	)`
}

// Each pair's open incident holds what is undecided there, with each payment's share, and resolves once nothing is;
// sums and shares are grouped by each arrival's incident id, never joined. Binds the wallets and the assets.
var followArrivalsSQL = `
	WITH target AS MATERIALIZED (
	    SELECT pair.deposit_wallet_id, pair.chain_asset_id, pair.blockchain_id, incident.id IS NOT NULL AS open,
	           COALESCE(incident.id, gen_random_uuid()) AS incident_id
	      FROM (SELECT DISTINCT deposit.id AS deposit_wallet_id, wanted.chain_asset_id, deposit.blockchain_id
	              FROM unnest(?::uuid[], ?::uuid[]) AS wanted (deposit_wallet_id, chain_asset_id)
	              JOIN deposit_wallets AS deposit ON deposit.id = wanted.deposit_wallet_id) AS pair
	      LEFT JOIN LATERAL (
	            SELECT incident.id FROM unrequested_arrival_incidents AS incident
	             WHERE incident.deposit_wallet_id = pair.deposit_wallet_id
	               AND incident.chain_asset_id = pair.chain_asset_id AND incident.status = 'open'
	            OFFSET 0) AS incident ON true
	), holder AS MATERIALIZED (
	    SELECT target.chain_asset_id, target.incident_id, ` + ArrivalHolder + `
	      JOIN target ON target.deposit_wallet_id = deposit.id
	     WHERE deposit.status = 'active'
	), ` + ArrivalsAtHolders(" AND effect.chain_asset_id = holder.chain_asset_id") + `, paid AS MATERIALIZED (
	    SELECT unsent.incident_id, unsent.deposit_wallet_id, unsent.chain_asset_id, unsent.blockchain_id,
	           unsent.chain_transaction_id, sum(unsent.amount) AS amount
	      FROM unsent
	     WHERE NOT EXISTS (SELECT 1 FROM unrequested_arrival_dismissals AS dismissal
	                        WHERE dismissal.chain_effect_id = unsent.chain_effect_id)
	     GROUP BY unsent.incident_id, unsent.deposit_wallet_id, unsent.chain_asset_id, unsent.blockchain_id,
	              unsent.chain_transaction_id
	), counted AS MATERIALIZED (
	    SELECT each.incident_id, each.deposit_wallet_id, each.chain_asset_id, each.blockchain_id,
	           bool_or(each.open) AS open, sum(each.amount) AS undecided
	      FROM (SELECT incident_id, deposit_wallet_id, chain_asset_id, blockchain_id, open, 0::numeric AS amount
	              FROM target
	            UNION ALL
	            SELECT incident_id, deposit_wallet_id, chain_asset_id, blockchain_id, NULL, amount FROM paid) AS each
	     GROUP BY each.incident_id, each.deposit_wallet_id, each.chain_asset_id, each.blockchain_id
	), resolved AS (
	    UPDATE unrequested_arrival_incidents AS incident SET status = 'resolved', closed_at = clock_timestamp()
	      FROM counted WHERE incident.id = counted.incident_id AND counted.open AND counted.undecided <= 0
	), followed AS (
	    UPDATE unrequested_arrival_incidents AS incident
	       SET amount = counted.undecided, last_seen_at = clock_timestamp()
	      FROM counted WHERE incident.id = counted.incident_id AND counted.open AND counted.undecided > 0
	), opened AS (
	    INSERT INTO unrequested_arrival_incidents (id, blockchain_id, deposit_wallet_id, chain_asset_id, amount)
	    SELECT incident_id, blockchain_id, deposit_wallet_id, chain_asset_id, undecided FROM counted
	     WHERE NOT open AND undecided > 0
	), share AS MATERIALIZED (
	    SELECT each.incident_id, each.chain_transaction_id, sum(each.now) AS now, sum(each.was) AS was
	      FROM (SELECT incident_id, chain_transaction_id, amount AS now, 0::numeric AS was FROM paid
	            UNION ALL
	            SELECT counted.incident_id, recorded.chain_transaction_id, 0, recorded.amount
	              FROM counted
	             CROSS JOIN LATERAL (
	                    SELECT recorded.chain_transaction_id, recorded.amount FROM unrequested_arrival_payments AS recorded
	                     WHERE recorded.incident_id = counted.incident_id
	                    OFFSET 0) AS recorded
	             WHERE counted.open) AS each
	     GROUP BY each.incident_id, each.chain_transaction_id
	), forgotten AS (
	    DELETE FROM unrequested_arrival_payments AS recorded USING share
	     WHERE recorded.incident_id = share.incident_id AND recorded.chain_transaction_id = share.chain_transaction_id
	       AND share.now = 0
	)
	INSERT INTO unrequested_arrival_payments (incident_id, chain_transaction_id, amount)
	SELECT incident_id, chain_transaction_id, now FROM share WHERE now > 0 AND now <> was
	ON CONFLICT (incident_id, chain_transaction_id) DO UPDATE SET amount = EXCLUDED.amount`

// FollowArrivals raises, follows or resolves each pair's incident, counted in full under its wallet's lock as
// unrequested_arrivals and ArrivalCounts count it, with what each payment adds there.
func FollowArrivals(tx *gorm.DB, pairs ...Pair) error {
	if len(pairs) == 0 {
		return nil
	}
	wallets, _ := pairArrays(pairs)
	if err := lockArrivals(tx, wallets); err != nil {
		return err
	}
	return followArrivals(tx, pairs)
}

func followArrivals(tx *gorm.DB, pairs []Pair) error {
	wallets, assets := pairArrays(pairs)
	if err := tx.Exec(followArrivalsSQL, wallets, assets).Error; err != nil {
		return fmt.Errorf("follow the unrequested arrivals of %d wallets and assets (wallet %s first): %w",
			len(pairs), pairs[0].DepositWalletID, err)
	}
	return nil
}

func pairArrays(pairs []Pair) (string, string) {
	wallets, assets := make([]string, len(pairs)), make([]string, len(pairs))
	for index, pair := range pairs {
		wallets[index], assets[index] = pair.DepositWalletID.String(), pair.ChainAssetID.String()
	}
	return "{" + strings.Join(wallets, ",") + "}", "{" + strings.Join(assets, ",") + "}"
}

// One payment's undecided share at each customer address and asset, from its own events and effects alone. Binds the
// payment three times.
var paymentSharesSQL = `
	WITH event AS MATERIALIZED (
	    SELECT event.id, event.blockchain_id, event.chain_transaction_id, event.status, event.finality
	      FROM chain_events AS event WHERE event.chain_transaction_id = ?
	), paid AS MATERIALIZED (
	    SELECT effect.blockchain_id, effect.address, effect.chain_asset_id, sum(effect.amount) AS amount
	      FROM chain_transactions AS payment
	      JOIN event ON event.chain_transaction_id = payment.id
	     CROSS JOIN LATERAL (
	            SELECT effect.id, effect.blockchain_id, effect.address, effect.chain_asset_id, effect.amount,
	                   effect.wallet_id, effect.kind
	              FROM chain_effects AS effect WHERE effect.event_id = event.id
	            OFFSET 0) AS effect
	     WHERE payment.id = ? AND payment.state = 'confirmed'
	       AND event.blockchain_id = payment.blockchain_id AND event.status = 'canonical'
	       AND event.finality IN ('confirmed', 'finalized') AND effect.blockchain_id = event.blockchain_id
	       AND effect.wallet_id IS NULL AND effect.kind = 'balance_delta' AND effect.amount > 0
	       AND NOT EXISTS (SELECT 1 FROM unrequested_arrival_dismissals AS dismissal
	                        WHERE dismissal.chain_effect_id = effect.id)
	     GROUP BY effect.blockchain_id, effect.address, effect.chain_asset_id
	), sent AS MATERIALIZED (
	    SELECT asset.chain_asset_id
	      FROM (SELECT DISTINCT chain_asset_id FROM paid) AS asset
	      JOIN chain_transactions AS payment ON payment.id = ?
	     WHERE ` + sqlfrag.OwnSpendAmong("payment", "asset.chain_asset_id", "event") + `
	)
	SELECT deposit.id AS deposit_wallet_id, paid.chain_asset_id, sum(paid.amount)::text AS amount
	  FROM paid
	 CROSS JOIN LATERAL (` + activeDepositAt("paid") + `) AS deposit
	 WHERE NOT EXISTS (SELECT 1 FROM sent WHERE sent.chain_asset_id = paid.chain_asset_id)
	 GROUP BY deposit.id, paid.chain_asset_id`

// The active deposit wallet at a stored credit address (EVM's stored lower-case), as id; credit names the row holding
// address and blockchain_id.
func activeDepositAt(credit string) string {
	return fmt.Sprintf(`
	        SELECT deposit.id FROM deposit_wallets AS deposit
	         WHERE deposit.address = %[1]s.address AND deposit.blockchain_id = %[1]s.blockchain_id
	           AND deposit.status = 'active'
	           AND EXISTS (SELECT 1 FROM chain_runtime_identities AS runtime
	                        WHERE runtime.blockchain_id = %[1]s.blockchain_id AND runtime.namespace <> 'eip155')
	        UNION ALL
	        SELECT deposit.id FROM deposit_wallets AS deposit
	         WHERE lower(deposit.address) = %[1]s.address AND deposit.blockchain_id = %[1]s.blockchain_id
	           AND deposit.status = 'active'
	           AND EXISTS (SELECT 1 FROM chain_runtime_identities AS runtime
	                        WHERE runtime.blockchain_id = %[1]s.blockchain_id AND runtime.namespace = 'eip155')`, credit)
}

// Moves each pair's open incident by its payments' shares now less their recorded shares: resolves at zero, opens on a
// first arrival. Binds the payments, the wallets, the assets and the shares, one distinct payment and pair per element.
const followPaymentsSQL = `
	WITH share AS MATERIALIZED (
	    SELECT wanted.chain_transaction_id, wanted.deposit_wallet_id, wanted.chain_asset_id, wanted.amount AS now,
	           deposit.blockchain_id
	      FROM unnest(?::uuid[], ?::uuid[], ?::uuid[], ?::numeric[])
	           AS wanted (chain_transaction_id, deposit_wallet_id, chain_asset_id, amount)
	      JOIN deposit_wallets AS deposit ON deposit.id = wanted.deposit_wallet_id
	), pair AS MATERIALIZED (
	    SELECT pair.deposit_wallet_id, pair.chain_asset_id, pair.blockchain_id, incident.id IS NOT NULL AS open,
	           COALESCE(incident.id, gen_random_uuid()) AS incident_id, COALESCE(incident.amount, 0) AS amount
	      FROM (SELECT DISTINCT deposit_wallet_id, chain_asset_id, blockchain_id FROM share) AS pair
	      LEFT JOIN LATERAL (
	            SELECT incident.id, incident.amount FROM unrequested_arrival_incidents AS incident
	             WHERE incident.deposit_wallet_id = pair.deposit_wallet_id
	               AND incident.chain_asset_id = pair.chain_asset_id AND incident.status = 'open'
	            OFFSET 0) AS incident ON true
	), change AS MATERIALIZED (
	    SELECT share.chain_transaction_id, share.now, pair.incident_id, pair.open, COALESCE(counted.amount, 0) AS was
	      FROM share
	      JOIN pair ON pair.deposit_wallet_id = share.deposit_wallet_id AND pair.chain_asset_id = share.chain_asset_id
	      LEFT JOIN LATERAL (
	            SELECT counted.amount FROM unrequested_arrival_payments AS counted
	             WHERE counted.incident_id = pair.incident_id AND counted.chain_transaction_id = share.chain_transaction_id
	            OFFSET 0) AS counted ON pair.open
	), total AS MATERIALIZED (
	    SELECT pair.incident_id, pair.deposit_wallet_id, pair.chain_asset_id, pair.blockchain_id, pair.open,
	           pair.amount + sum(change.now - change.was) AS after, bool_or(change.now <> change.was) AS moved
	      FROM pair JOIN change ON change.incident_id = pair.incident_id
	     GROUP BY pair.incident_id, pair.deposit_wallet_id, pair.chain_asset_id, pair.blockchain_id, pair.open,
	              pair.amount
	), resolved AS (
	    UPDATE unrequested_arrival_incidents AS incident SET status = 'resolved', closed_at = clock_timestamp()
	      FROM total WHERE incident.id = total.incident_id AND total.open AND total.after <= 0
	), followed AS (
	    UPDATE unrequested_arrival_incidents AS incident SET amount = total.after, last_seen_at = clock_timestamp()
	      FROM total WHERE incident.id = total.incident_id AND total.open AND total.after > 0 AND total.moved
	), opened AS (
	    INSERT INTO unrequested_arrival_incidents (id, blockchain_id, deposit_wallet_id, chain_asset_id, amount)
	    SELECT incident_id, blockchain_id, deposit_wallet_id, chain_asset_id, after FROM total
	     WHERE NOT open AND after > 0
	), forgotten AS (
	    DELETE FROM unrequested_arrival_payments AS counted USING change, total
	     WHERE counted.incident_id = change.incident_id AND counted.chain_transaction_id = change.chain_transaction_id
	       AND total.incident_id = change.incident_id AND change.open AND (change.now = 0 OR total.after <= 0)
	)
	INSERT INTO unrequested_arrival_payments (incident_id, chain_transaction_id, amount)
	SELECT change.incident_id, change.chain_transaction_id, change.now
	  FROM change JOIN total ON total.incident_id = change.incident_id
	 WHERE change.now > 0 AND (NOT change.open OR total.after > 0 AND change.now <> change.was)
	ON CONFLICT (incident_id, chain_transaction_id) DO UPDATE SET amount = EXCLUDED.amount`

// A payment's undecided amount at a deposit wallet and asset.
type paymentShare struct {
	ChainTransactionID uuid.UUID `gorm:"column:chain_transaction_id"`
	DepositWalletID    uuid.UUID `gorm:"column:deposit_wallet_id"`
	ChainAssetID       uuid.UUID `gorm:"column:chain_asset_id"`
	Amount             string    `gorm:"column:amount"`
}

func followPayments(tx *gorm.DB, shares []paymentShare) error {
	var payments, wallets, assets, amounts []string
	for _, share := range shares {
		payments, wallets = append(payments, share.ChainTransactionID.String()), append(wallets, share.DepositWalletID.String())
		assets, amounts = append(assets, share.ChainAssetID.String()), append(amounts, share.Amount)
	}
	array := func(values []string) string { return "{" + strings.Join(values, ",") + "}" }
	// Planned for these arrays each time: after five follows on a connection the plan cache's generic plan reads every earlier payment's rows, so each follow took longer than the one before.
	if err := tx.Exec(`SET LOCAL plan_cache_mode = force_custom_plan`).Error; err != nil {
		return fmt.Errorf("plan payment %s's follow for its own arrays: %w", shares[0].ChainTransactionID, err)
	}
	if err := tx.Exec(followPaymentsSQL, array(payments), array(wallets), array(assets), array(amounts)).Error; err != nil {
		return fmt.Errorf("follow payment %s at %d wallets and assets (wallet %s first): %w",
			shares[0].ChainTransactionID, len(shares), shares[0].DepositWalletID, err)
	}
	return tx.Exec(`SET LOCAL plan_cache_mode = DEFAULT`).Error
}

// FollowPayment moves each pair's incident by the payment's own share, never recounting the address.
func FollowPayment(tx *gorm.DB, transactionID uuid.UUID, pairs ...Pair) error {
	pairs = slices.Compact(slices.SortedFunc(slices.Values(pairs), comparePairs))
	if len(pairs) == 0 {
		return nil
	}
	wallets, _ := pairArrays(pairs)
	if err := lockArrivals(tx, wallets); err != nil {
		return err
	}
	var shares []paymentShare
	// Read under the locks: a dismissal committed before them is not counted.
	if err := tx.Raw(paymentSharesSQL, transactionID, transactionID, transactionID).Scan(&shares).Error; err != nil {
		return fmt.Errorf("read what payment %s adds at its addresses: %w", transactionID, err)
	}
	now := make(map[Pair]string, len(shares))
	for _, share := range shares {
		now[Pair{DepositWalletID: share.DepositWalletID, ChainAssetID: share.ChainAssetID}] = share.Amount
	}
	moves := make([]paymentShare, len(pairs))
	for index, pair := range pairs {
		moves[index] = paymentShare{ChainTransactionID: transactionID, DepositWalletID: pair.DepositWalletID,
			ChainAssetID: pair.ChainAssetID, Amount: cmp.Or(now[pair], "0")}
	}
	return followPayments(tx, moves)
}

func comparePairs(a, b Pair) int {
	return cmp.Or(strings.Compare(a.DepositWalletID.String(), b.DepositWalletID.String()),
		strings.Compare(a.ChainAssetID.String(), b.ChainAssetID.String()))
}

// Of the payments, each one's undecided share at an active deposit wallet and asset that its open incident records
// otherwise, or that no incident records where the asset is active: what following the payment moves. Each payment's
// credits by key, counted as unrequested_arrivals counts them. Binds the payments.
var driftedSharesSQL = `
	WITH paying AS MATERIALIZED (
	    SELECT payment.id, payment.blockchain_id
	      FROM (SELECT DISTINCT unnest(?::uuid[]) AS id) AS wanted
	     CROSS JOIN LATERAL (
	            SELECT payment.id, payment.blockchain_id FROM chain_transactions AS payment WHERE payment.id = wanted.id
	            OFFSET 0) AS payment
	), credited AS MATERIALIZED (
	    SELECT paying.id AS chain_transaction_id, holder.id AS deposit_wallet_id, effect.id, effect.event_id,
	           effect.blockchain_id, effect.chain_asset_id, effect.amount
	      FROM paying
	     CROSS JOIN LATERAL (
	            SELECT event.id FROM chain_events AS event WHERE event.chain_transaction_id = paying.id
	            OFFSET 0) AS event
	     CROSS JOIN LATERAL (
	            SELECT effect.id, effect.event_id, effect.blockchain_id, effect.chain_asset_id, effect.amount,
	                   effect.address, effect.wallet_id, effect.kind
	              FROM chain_effects AS effect WHERE effect.event_id = event.id
	            OFFSET 0) AS effect
	     CROSS JOIN LATERAL (` + activeDepositAt("effect") + `) AS holder
	     WHERE effect.blockchain_id = paying.blockchain_id AND effect.wallet_id IS NULL
	       AND effect.kind = 'balance_delta' AND effect.amount > 0
	), ` + arrivalsFrom(`credited AS effect
	     CROSS JOIN LATERAL (SELECT effect.deposit_wallet_id, NULL::uuid AS incident_id) AS holder`) + `, now AS (
	    SELECT unsent.chain_transaction_id, unsent.deposit_wallet_id, unsent.chain_asset_id, sum(unsent.amount) AS amount
	      FROM unsent
	     WHERE NOT EXISTS (SELECT 1 FROM unrequested_arrival_dismissals AS dismissal
	                        WHERE dismissal.chain_effect_id = unsent.chain_effect_id)
	     GROUP BY unsent.chain_transaction_id, unsent.deposit_wallet_id, unsent.chain_asset_id
	)
	SELECT touched.chain_transaction_id, touched.deposit_wallet_id, touched.chain_asset_id,
	       COALESCE(now.amount, 0)::text AS amount
	  FROM (SELECT DISTINCT chain_transaction_id, deposit_wallet_id, chain_asset_id FROM credited) AS touched
	  LEFT JOIN now
	    ON now.chain_transaction_id = touched.chain_transaction_id
	   AND now.deposit_wallet_id = touched.deposit_wallet_id AND now.chain_asset_id = touched.chain_asset_id
	  LEFT JOIN LATERAL (
	        SELECT incident.id FROM unrequested_arrival_incidents AS incident
	         WHERE incident.deposit_wallet_id = touched.deposit_wallet_id
	           AND incident.chain_asset_id = touched.chain_asset_id AND incident.status = 'open'
	        OFFSET 0) AS incident ON true
	  LEFT JOIN LATERAL (
	        SELECT recorded.amount FROM unrequested_arrival_payments AS recorded
	         WHERE recorded.incident_id = incident.id AND recorded.chain_transaction_id = touched.chain_transaction_id
	        OFFSET 0) AS recorded ON true
	 WHERE COALESCE(now.amount, 0) <> COALESCE(recorded.amount, 0)
	   AND (incident.id IS NOT NULL OR EXISTS (
	        SELECT 1 FROM chain_assets AS asset
	         WHERE asset.id = touched.chain_asset_id AND asset.state = 'active'))`

// Open incidents whose shares do not add up to them, which a payment's follow keeps apart.
// Binds the network.
const brokenIncidentsSQL = `
	SELECT incident.deposit_wallet_id, incident.chain_asset_id
	  FROM unrequested_arrival_incidents AS incident
	 WHERE incident.blockchain_id = ? AND incident.status = 'open'
	   AND incident.amount IS DISTINCT FROM (
	       SELECT sum(counted.amount) FROM unrequested_arrival_payments AS counted
	        WHERE counted.incident_id = incident.id)
	 ORDER BY incident.deposit_wallet_id, incident.chain_asset_id`

const (
	// Pairs a raise follows in one transaction, and the wallet keys any transaction takes before it locks the table.
	raiseChunk = 1000
	// Transactions the walk reads at once at most; a chunk its cycle cut halves it.
	raiseWalkChunk = 1000
)

// Where a network's raise pass stopped: the next cycle resumes after that hash.
type raiseWalk struct {
	after string
	size  int
}

// A pass its cycle cut before it read one chunk of transactions.
var errRaiseCut = errors.New("no chunk of the network's transactions was read")

// RaiseArrivals opens every missing incident on the network and follows every stale one, whatever changed them: it
// walks every transaction of the network once, in hash order, and follows each payment whose share drifted.
func RaiseArrivals(ctx context.Context, db *gorm.DB, networkID uuid.UUID) error {
	return raiseArrivals(ctx, db, networkID, &raiseWalk{})
}

// One cycle of the walk, from where the last one stopped, back to the first hash at the end. Cut by ctx after a
// chunk, the next cycle resumes there.
func raiseArrivals(ctx context.Context, db *gorm.DB, networkID uuid.UUID, walk *raiseWalk) error {
	broken := map[Pair]bool{}
	fixing, stop := ctx, context.CancelFunc(func() {})
	// At most half the pass, so the walk always moves on.
	if deadline, ok := ctx.Deadline(); ok {
		fixing, stop = context.WithDeadline(ctx, deadline.Add(-time.Until(deadline)/2))
	}
	fixed := followBroken(fixing, db, networkID, broken)
	if fixed != nil && errors.Is(fixing.Err(), context.DeadlineExceeded) {
		fixed = fmt.Errorf("an incident counted in full did not finish inside half the pass (see %s): %w",
			raiseCutDoc, fixed)
	}
	stop()
	failed := []error{fixed}
	walk.size = cmp.Or(walk.size, raiseWalkChunk)
	walked := false
	for ctx.Err() == nil {
		var chunk []struct {
			ID     uuid.UUID `gorm:"column:id"`
			TxHash string    `gorm:"column:tx_hash"`
		}
		if err := db.WithContext(ctx).Raw(`
			SELECT id, tx_hash FROM chain_transactions WHERE blockchain_id = ? AND tx_hash > ?
			 ORDER BY tx_hash LIMIT ?`, networkID, walk.after, walk.size).Scan(&chunk).Error; err != nil {
			if ctx.Err() == nil {
				failed = append(failed, fmt.Errorf("list the transactions after %q: %w", walk.after, err))
			}
			break
		}
		payments := make([]uuid.UUID, len(chunk))
		for index, row := range chunk {
			payments[index] = row.ID
		}
		started := time.Now()
		err := followDrifted(ctx, db, payments, broken)
		if ctx.Err() != nil {
			// Read again next cycle, in a smaller chunk.
			walk.size = max(1, walk.size/2)
			break
		}
		failed, walked = append(failed, err), true
		if len(chunk) < walk.size {
			walk.after = ""
			break
		}
		walk.after = chunk[len(chunk)-1].TxHash
		if time.Since(started) < time.Second {
			walk.size = min(raiseWalkChunk, walk.size*2)
		}
	}
	if !walked && ctx.Err() != nil {
		failed = append(failed, fmt.Errorf("%w after %q: %w", errRaiseCut, walk.after, ctx.Err()))
	}
	return errors.Join(failed...)
}

// Follows each incident brokenIncidentsSQL finds in full, and marks those left broken.
func followBroken(ctx context.Context, db *gorm.DB, networkID uuid.UUID, broken map[Pair]bool) error {
	var pairs []Pair
	if err := db.WithContext(ctx).Raw(brokenIncidentsSQL, networkID).Scan(&pairs).Error; err != nil {
		return fmt.Errorf("list the unrequested arrival incidents to count in full: %w", err)
	}
	var failed []error
	for chunk := range slices.Chunk(pairs, raiseChunk) {
		if err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			// JIT would compile this plan for longer than it runs.
			if err := tx.Exec(`SET LOCAL jit = off`).Error; err != nil {
				return err
			}
			return FollowArrivals(tx, chunk...)
		}); err != nil {
			failed = append(failed, err)
			// A payment's follow there would keep what does not add up.
			for _, pair := range chunk {
				broken[pair] = true
			}
		}
	}
	return errors.Join(failed...)
}

// Follows the payments' drifted shares under their wallets' locks, read again there; never at a broken incident.
func followDrifted(ctx context.Context, db *gorm.DB, payments []uuid.UUID, broken map[Pair]bool) error {
	if len(payments) == 0 {
		return nil
	}
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`SET LOCAL jit = off`).Error; err != nil {
			return err
		}
		drifted, err := driftedShares(tx, payments, func(share paymentShare) bool {
			return !broken[Pair{DepositWalletID: share.DepositWalletID, ChainAssetID: share.ChainAssetID}]
		})
		if err != nil || len(drifted) == 0 {
			return err
		}
		locked := map[uuid.UUID]bool{}
		var pairs []Pair
		var again []uuid.UUID
		for _, share := range drifted {
			locked[share.DepositWalletID] = true
			pairs = append(pairs, Pair{DepositWalletID: share.DepositWalletID, ChainAssetID: share.ChainAssetID})
			again = append(again, share.ChainTransactionID)
		}
		wallets, _ := pairArrays(pairs)
		if err := lockArrivals(tx, wallets); err != nil {
			return err
		}
		// Read again under the locks: a dismissal committed before them is not counted.
		moves, err := driftedShares(tx, again, func(share paymentShare) bool {
			return locked[share.DepositWalletID] &&
				!broken[Pair{DepositWalletID: share.DepositWalletID, ChainAssetID: share.ChainAssetID}]
		})
		if err != nil || len(moves) == 0 {
			return err
		}
		return followPayments(tx, moves)
	})
}

// driftedSharesSQL's rows for the payments that keep accepts.
func driftedShares(tx *gorm.DB, payments []uuid.UUID, keep func(paymentShare) bool) ([]paymentShare, error) {
	ids := make([]string, len(payments))
	for index, payment := range payments {
		ids[index] = payment.String()
	}
	var shares []paymentShare
	if err := tx.Raw(driftedSharesSQL, "{"+strings.Join(ids, ",")+"}").Scan(&shares).Error; err != nil {
		return nil, fmt.Errorf("read the drifted shares of %d payments (%s first): %w", len(payments), payments[0], err)
	}
	return slices.DeleteFunc(shares, func(share paymentShare) bool { return !keep(share) }), nil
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

// wallet_asset_balances' confirmed sum at a position: the confirmed effects at the wallet's address and every gap
// credited to it. Reads the wallet, asset and position from a row named reading.
const ledgerAt = `(COALESCE((SELECT sum(movement.amount) FROM (` + confirmedMovementsAt + `) AS movement), 0)
	+ ` + creditedAt + `)`

// Of that, what the ledger itself counts: an effect that names no wallet is in the sum above but not in the ledger.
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
	SELECT ` + ledgerAt + `::text AS ledger,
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
	       ` + ledgerAt + `::text AS ledger, ` + countedAt + `::text AS counted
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
	Counted   string  `gorm:"column:counted"`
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
	// The sum of effects agrees with the chain whoever they name; what the ledger counts must not exceed it either.
	attributed, err := ledger.ParseExactAmount(state.Counted)
	if err != nil {
		return fmt.Errorf("read what the ledger counts: %w", err)
	}
	if attributed.Cmp(chain) > 0 && attributed.Cmp(counted) > 0 {
		counted = attributed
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
