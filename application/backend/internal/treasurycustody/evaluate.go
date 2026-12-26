package treasurycustody

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/outbound"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Why a position is not settled. The first three need an operator; the rest wait on a lane of ours.
const (
	ReasonNotCovered               = "not_covered"
	ReasonReadingOrphaned          = "reading_orphaned"
	ReasonPayoutLandedAfterFailure = "payout_landed_after_failure"
	ReasonPayoutOffChain           = "payout_off_chain"
	ReasonMovementUnconfirmed      = "movement_unconfirmed"
	ReasonPayoutUnsettled          = "payout_unsettled"
	ReasonSweepUnlinked            = "sweep_unlinked"
	ReasonMovementUnposted         = "movement_unposted"
)

// The confirmation worker's posting arms, as SQL with the scope ANDed into each arm's WHERE.
type Paths struct {
	// Rows carry effect_id, chain_asset_id, address and block_position; the arms alias chain_effects effect and
	// chain_events event.
	Owned func(scope string) string
	// Rows carry effect_id, chain_asset_id, inclusion_position and at_treasury; the scope aliases transaction.
	Branch func(scope string) string
}

// Reason is empty when settled; TreasuryCounted is then what the ledger counts for the treasury at the position.
type Evaluation struct {
	Reason          string
	TreasuryCounted ledger.ExactAmount
}

func (e Evaluation) Settled() bool { return e.Reason == "" }

type target struct {
	Treasury string `gorm:"column:treasury"`
	Native   bool   `gorm:"column:native"`
}

// Where a treasury movement can still wait, never the treasury's history: the confirmation worker's late work queue
// holds every transaction still confirming, and every confirmed one with a link, a late event or an
// outside movement nobody posted.
const waitingTransactions = `
	SELECT work.chain_transaction_id AS id FROM late_work_transactions AS work WHERE work.blockchain_id = ?`

// The network's transaction of intent's hash, on chain at or below the position. It is the first at or after its unique
// key: a plain probe on stale statistics tied with an index that leads with the network and read its every row.
const landedByHash = `
	 CROSS JOIN LATERAL (
	       SELECT landed.id, landed.blockchain_id, landed.tx_hash, landed.state, landed.inclusion_position,
	              landed.succeeded
	         FROM chain_transactions AS landed
	        WHERE (landed.blockchain_id, landed.tx_hash) >= (@network, intent.tx_hash)
	        ORDER BY landed.blockchain_id, landed.tx_hash LIMIT 1) AS landed
	 WHERE landed.blockchain_id = @network AND landed.tx_hash = intent.tx_hash
	   AND landed.state <> 'reverted' AND landed.inclusion_position <= @position`

// What the network's open and failed withdrawals signed that landed at or below the position, each arm by an index of
// its own (idx_withdrawals_open, idx_withdrawals_failed): never its confirmed ones.
const openOrFailedLandings = `
	SELECT signed.id AS withdrawal_id, signed.kind, signed.status, signed.chain_asset_id, landed.id AS transaction_id,
	       landed.succeeded
	  FROM (SELECT id, kind, status, chain_asset_id FROM withdrawals
	         WHERE blockchain_id = @network AND status IN ('queued', 'signing', 'broadcast', 'confirming')
	        UNION ALL
	        SELECT id, kind, status, chain_asset_id FROM withdrawals
	         WHERE blockchain_id = @network AND status = 'failed') AS signed
	 CROSS JOIN LATERAL (
	       SELECT intent.tx_hash FROM signed_transaction_intents AS intent WHERE intent.withdrawal_id = signed.id
	       OFFSET 0) AS intent` + landedByHash

// Unconfirmed says the ledger still waits for an event of a transaction (the query's aliases) to confirm: any of one in
// a block but not confirmed, as the scanner ('canonical') or a history walk ('observed') wrote it, and of a confirmed
// one what a walk added since.
const Unconfirmed = `(transaction.state IN ('detected', 'confirming') AND event.status <> 'orphaned'
	        OR transaction.state = 'confirmed' AND event.status = 'observed'
	           AND event.block_position = transaction.inclusion_position
	           AND event.block_hash = transaction.inclusion_block_hash)`

// The network's unconfirmed movements; its one placeholder is the network, and each step is by key alone (OFFSET 0).
const unconfirmedMovements = `
	SELECT effect.chain_asset_id, effect.address, event.block_position
	  FROM (` + waitingTransactions + `) AS waiting
	 CROSS JOIN LATERAL (
	     SELECT transaction.blockchain_id, transaction.state, transaction.inclusion_position,
	            transaction.inclusion_block_hash
	       FROM chain_transactions AS transaction WHERE transaction.id = waiting.id OFFSET 0) AS transaction
	 CROSS JOIN LATERAL (
	     SELECT event.id, event.blockchain_id, event.block_position, event.block_hash, event.status
	       FROM chain_events AS event WHERE event.chain_transaction_id = waiting.id OFFSET 0) AS event
	 CROSS JOIN LATERAL (
	     SELECT effect.blockchain_id, effect.chain_asset_id, effect.address
	       FROM chain_effects AS effect WHERE effect.event_id = event.id OFFSET 0) AS effect
	 WHERE event.blockchain_id = transaction.blockchain_id AND effect.blockchain_id = event.blockchain_id
	   AND ` + Unconfirmed

// Effects store EVM addresses lowercase; the bound treasury is EIP-55.
const treasuryAddress = `CASE WHEN runtime.namespace = 'eip155' THEN lower(signer.main_address)
	                              ELSE signer.main_address END`

func loadTarget(tx *gorm.DB, blockchainID, assetID uuid.UUID) (target, error) {
	var t target
	err := tx.Raw(`
		SELECT `+treasuryAddress+` AS treasury, asset.standard = 'native' AS native
		  FROM chain_signer_bindings AS signer
		  JOIN chain_runtime_identities AS runtime ON runtime.blockchain_id = signer.blockchain_id
		  JOIN chain_assets AS asset ON asset.blockchain_id = signer.blockchain_id AND asset.id = ?
		 WHERE signer.blockchain_id = ?`, assetID, blockchainID).Row().Scan(&t.Treasury, &t.Native)
	if errors.Is(err, sql.ErrNoRows) {
		return target{}, fmt.Errorf("no treasury holds asset %s on network %s", assetID, blockchainID)
	}
	if err != nil {
		return target{}, fmt.Errorf("load the treasury: %w", err)
	}
	return t, nil
}

// Settled when the live scanner covers the position on the reading's own block, and nothing of ours at the
// treasury at or below it is still unconfirmed, unsettled, unlinked or unposted.
func Evaluate(
	tx *gorm.DB, paths Paths, blockchainID, assetID uuid.UUID, position int64, blockHash string,
) (Evaluation, error) {
	if paths.Owned == nil || paths.Branch == nil {
		return Evaluation{}, errors.New("a custody evaluation needs every posting arm")
	}
	t, err := loadTarget(tx, blockchainID, assetID)
	if err != nil {
		return Evaluation{}, err
	}
	reason, err := unsettled(tx, paths, t, blockchainID, assetID, position, blockHash)
	if err != nil || reason != "" {
		return Evaluation{Reason: reason}, err
	}
	counted, err := treasuryCounted(tx, t.Treasury, blockchainID, assetID, position)
	if err != nil {
		return Evaluation{}, err
	}
	return Evaluation{TreasuryCounted: counted}, nil
}

func unsettled(
	tx *gorm.DB, paths Paths, t target, blockchainID, assetID uuid.UUID, position int64, blockHash string,
) (string, error) {
	var coverage struct {
		Uncovered bool `gorm:"column:uncovered"`
		Orphaned  bool `gorm:"column:orphaned"`
	}
	if err := tx.Raw(`
		SELECT NOT EXISTS (
		           SELECT 1 FROM chain_sync_checkpoints AS checkpoint
		            WHERE checkpoint.blockchain_id = ? AND checkpoint.stream ~ '^live:[a-z0-9-]+:canonical:v1$'
		              AND checkpoint.halted_at IS NULL AND checkpoint.next_position - 1 >= ?) AS uncovered,
		       (btrim(?) <> '' AND NOT EXISTS (
		           SELECT 1 FROM chain_blocks AS block
		            WHERE block.blockchain_id = ? AND block.position = ? AND block.status = 'canonical'
		              AND block.block_hash = btrim(?))) AS orphaned`,
		blockchainID, position, blockHash, blockchainID, position, blockHash).Scan(&coverage).Error; err != nil {
		return "", fmt.Errorf("check the reading's coverage: %w", err)
	}
	if coverage.Uncovered {
		return ReasonNotCovered, nil
	}
	if coverage.Orphaned {
		return ReasonReadingOrphaned, nil
	}

	// A payout confirms in the transaction that posts it, so an open one that landed waits. A failed one, however old and
	// whatever it posted, waits while its landing paid: until its failed_payout_landed incident, which reads the same
	// outcome, is acknowledged; a Count then takes the payment in. One a person confirmed another payout on is posted.
	var payouts struct {
		Failed    bool `gorm:"column:failed"`
		Unsettled bool `gorm:"column:unsettled"`
	}
	if err := tx.Raw(`
		SELECT COALESCE(bool_or(payout.status = 'failed'), FALSE) AS failed, count(*) > 0 AS unsettled
		  FROM (`+openOrFailedLandings+`) AS payout
		 WHERE payout.kind = 'payout' AND (payout.chain_asset_id = @asset OR @native)
		   -- Cheapest first: the outcome is asked only of a landing that succeeded and nobody acknowledged.
		   AND (payout.status <> 'failed' OR payout.succeeded IS NOT FALSE
		        AND NOT EXISTS (
		            SELECT 1 FROM (SELECT kind, status FROM withdrawals
		                            WHERE chain_transaction_id = payout.transaction_id OFFSET 0) AS paid
		             WHERE paid.kind = 'payout' AND paid.status = 'confirmed')
		        AND NOT EXISTS (
		            SELECT 1 FROM treasury_incidents AS incident
		             WHERE incident.chain_transaction_id = payout.transaction_id
		               AND incident.kind = 'failed_payout_landed' AND incident.acknowledged_at IS NOT NULL)
		        AND public.withdrawal_transaction_outcome(payout.withdrawal_id, payout.transaction_id) IS DISTINCT FROM FALSE)`,
		map[string]any{"network": blockchainID, "asset": assetID, "native": t.Native, "position": position}).
		Scan(&payouts).Error; err != nil {
		return "", fmt.Errorf("check the payouts landed at the reading: %w", err)
	}
	if payouts.Failed {
		return ReasonPayoutLandedAfterFailure, nil
	}

	// A consolidation that landed is posted only once its lane links it (a Bitcoin run that gave up still links its
	// version once the ingester records the spend), and a sweep or gas top-up once its 'sweep' role names it; each
	// confirms with that link, so only the open and the failed ones are read.
	var sweeps struct {
		Unlinked bool `gorm:"column:unlinked"`
	}
	if err := tx.Raw(`
		SELECT count(*) > 0 AS unlinked
		  FROM (
		      SELECT moved.transaction_id AS id
		        FROM (`+openOrFailedLandings+`) AS moved
		       WHERE moved.kind <> 'payout' AND NOT EXISTS (
		             SELECT 1 FROM ledger_chain_transaction_roles AS visible
		              WHERE visible.chain_transaction_id = moved.transaction_id AND visible.role = 'sweep')
		      UNION ALL
		      SELECT landed.id
		        FROM bitcoin_sweep_runs AS run
		       CROSS JOIN LATERAL (
		             SELECT intent.txid AS tx_hash FROM bitcoin_sweep_intents AS intent WHERE intent.run_id = run.id
		             OFFSET 0) AS intent`+landedByHash+`
		         AND run.blockchain_id = @network AND run.status <> 'confirmed' AND NOT EXISTS (
		             SELECT 1 FROM bitcoin_sweep_transaction_links AS link WHERE link.chain_transaction_id = landed.id)
		  ) AS own
		 WHERE EXISTS (
		     SELECT 1
		       FROM (SELECT event.id, event.blockchain_id FROM chain_events AS event
		              WHERE event.chain_transaction_id = own.id OFFSET 0) AS event
		      CROSS JOIN LATERAL (
		            SELECT effect.blockchain_id, effect.chain_asset_id, effect.address FROM chain_effects AS effect
		             WHERE effect.event_id = event.id
		            OFFSET 0) AS effect
		      WHERE effect.blockchain_id = event.blockchain_id AND effect.chain_asset_id = @asset
		        AND effect.address = @treasury)`,
		map[string]any{"network": blockchainID, "asset": assetID, "treasury": t.Treasury, "position": position}).
		Scan(&sweeps).Error; err != nil {
		return "", fmt.Errorf("check the consolidations landed at the reading: %w", err)
	}

	var offChain bool
	if err := tx.Raw(`SELECT `+outbound.PayoutOffChain("?", "?"), blockchainID, assetID).
		Row().Scan(&offChain); err != nil {
		return "", fmt.Errorf("check the asset's payouts a reorg took: %w", err)
	}
	if offChain {
		return ReasonPayoutOffChain, nil
	}

	var unconfirmed bool
	if err := tx.Raw(`
		SELECT EXISTS (
		    SELECT 1 FROM (`+unconfirmedMovements+`) AS movement
		     WHERE movement.chain_asset_id = ? AND movement.address = ? AND movement.block_position <= ?)`,
		blockchainID, assetID, t.Treasury, position).Row().Scan(&unconfirmed); err != nil {
		return "", fmt.Errorf("check the treasury's unconfirmed movements: %w", err)
	}
	switch {
	case unconfirmed:
		return ReasonMovementUnconfirmed, nil
	case payouts.Unsettled:
		return ReasonPayoutUnsettled, nil
	case sweeps.Unlinked:
		return ReasonSweepUnlinked, nil
	}

	// The owned arms read each waiting transaction alone and the branch all of them at once (an address's tracking
	// once), each fenced so the treasury's filters never pick its history's index instead.
	owned := paths.Owned("event.chain_transaction_id = waiting.id")
	outside := paths.Branch("transaction.id = ANY (ARRAY(SELECT waiting.id FROM waiting))")
	if strings.Contains(owned+outside, "?") {
		return "", errors.New("the posting arms bind something besides their scope")
	}
	var unposted bool
	if err := tx.Raw(fmt.Sprintf(`
		WITH waiting AS MATERIALIZED (`+waitingTransactions+`)
		SELECT EXISTS (
		           SELECT 1
		             FROM waiting
		            CROSS JOIN LATERAL (
		                SELECT owned.effect_id
		                  FROM (SELECT * FROM (%s) AS arms OFFSET 0) AS owned
		                 WHERE owned.chain_asset_id = ? AND owned.address = ? AND owned.block_position <= ?
		            ) AS movement
		            WHERE NOT EXISTS (
		                SELECT 1 FROM ledger_postings AS posting WHERE posting.chain_effect_id = movement.effect_id))
		    OR EXISTS (
		           SELECT 1
		             FROM (SELECT * FROM (%s) AS arms OFFSET 0) AS outside
		            WHERE outside.at_treasury AND outside.chain_asset_id = ? AND outside.inclusion_position <= ?
		              AND NOT EXISTS (
		                  SELECT 1 FROM ledger_postings AS posting WHERE posting.chain_effect_id = outside.effect_id))`,
		owned, outside),
		blockchainID, assetID, t.Treasury, position, assetID, position).Row().Scan(&unposted); err != nil {
		return "", fmt.Errorf("check the treasury's unposted movements: %w", err)
	}
	if unposted {
		return ReasonMovementUnposted, nil
	}
	return "", nil
}

// The treasury's postings whose root sits above position (effect block, payout inclusion, Count), each with its
// reversals, signed. The account's treasury_posted sums every posting marked the treasury's, so it less these is the
// count at the position: only the blocks, payouts and Counts above it are read, never the treasury's history. A root
// with no position (an adjustment no Count made) counts at every position, so it is never above one. Payouts and
// Counts are the treasury's; a credited deposit gap is its deposit wallet's, as its sweep shows. The arguments are SQL
// expressions.
// Each event's effects, each payout's postings by key alone (OFFSET 0): ANDed with the asset or the network, stale
// statistics pick an index of the treasury's history and read it once per row.
func treasuryPostingsAbove(network, asset, treasury, position string) string {
	return fmt.Sprintf(`
		WITH RECURSIVE roots AS (
		    SELECT root.id
		      FROM chain_events AS event
		     CROSS JOIN LATERAL (
		           SELECT effect.id, effect.blockchain_id, effect.chain_asset_id, effect.address FROM chain_effects AS effect
		            WHERE effect.event_id = event.id
		           OFFSET 0) AS effect
		     CROSS JOIN LATERAL (
		           SELECT root.id, root.blockchain_id, root.chain_asset_id, root.source_type, root.reverses_posting_id
		             FROM ledger_postings AS root WHERE root.chain_effect_id = effect.id
		           OFFSET 0) AS root
		     WHERE event.blockchain_id = %[1]s AND event.block_position > %[4]s
		       AND effect.blockchain_id = event.blockchain_id AND effect.chain_asset_id = %[2]s AND effect.address = %[3]s
		       AND root.blockchain_id = %[1]s AND root.chain_asset_id = %[2]s AND root.reverses_posting_id IS NULL
		       AND root.source_type = 'chain_effect'
		       AND NOT EXISTS (SELECT 1 FROM deposit_gap_incidents AS gap WHERE gap.posting_id = root.id)
		    UNION ALL
		    SELECT root.id
		      FROM chain_transactions AS landed
		     CROSS JOIN LATERAL (
		           SELECT withdrawal.id, withdrawal.blockchain_id FROM withdrawals AS withdrawal
		            WHERE withdrawal.chain_transaction_id = landed.id
		           OFFSET 0) AS withdrawal
		     CROSS JOIN LATERAL (
		           SELECT root.id, root.blockchain_id, root.chain_asset_id, root.source_type, root.reverses_posting_id
		             FROM ledger_postings AS root WHERE root.withdrawal_id = withdrawal.id
		           OFFSET 0) AS root
		     -- Every state that has a block, so the state index's range serves (a reverted transaction has none).
		     WHERE landed.blockchain_id = %[1]s AND landed.state IN ('detected', 'confirming', 'confirmed')
		       AND landed.inclusion_position > %[4]s AND withdrawal.blockchain_id = landed.blockchain_id
		       AND root.blockchain_id = %[1]s AND root.chain_asset_id = %[2]s AND root.reverses_posting_id IS NULL
		       AND root.source_type = 'withdrawal_settlement'
		       AND NOT EXISTS (SELECT 1 FROM deposit_gap_incidents AS gap WHERE gap.posting_id = root.id)
		    UNION ALL
		    SELECT root.id
		      FROM treasury_counts AS count
		      JOIN ledger_postings AS root ON root.id = count.posting_id
		     WHERE count.blockchain_id = %[1]s AND count.chain_asset_id = %[2]s AND count.position > %[4]s
		       AND root.blockchain_id = %[1]s AND root.chain_asset_id = %[2]s AND root.reverses_posting_id IS NULL
		       AND root.source_type = 'operator_adjustment'
		       AND NOT EXISTS (SELECT 1 FROM deposit_gap_incidents AS gap WHERE gap.posting_id = root.id)
		), chain AS (
		    SELECT posting.id, posting.direction, posting.amount
		      FROM roots JOIN ledger_postings AS posting ON posting.id = roots.id
		    UNION ALL
		    SELECT reversal.id, reversal.direction, reversal.amount
		      FROM chain
		      JOIN ledger_postings AS reversal ON reversal.reverses_posting_id = chain.id
		)
		SELECT CASE direction WHEN 'credit' THEN amount ELSE -amount END AS amount FROM chain`,
		network, asset, treasury, position)
}

// What an address's custody gained above position: its counted effects in the blocks above it, read by index, each
// event's effects by its key alone. chain_address_balances holds them all, so it less this is the
// address's custody at the position.
func confirmedAbove(network, asset, address, position string) string {
	return `
		SELECT sum(effect.amount)
		  FROM chain_events AS event
		 CROSS JOIN LATERAL (
		       SELECT effect.amount, effect.blockchain_id, effect.chain_asset_id, effect.address, effect.kind
		         FROM chain_effects AS effect WHERE effect.event_id = event.id
		       OFFSET 0) AS effect
		 WHERE event.blockchain_id = ` + network + ` AND event.block_position > ` + position + `
		   AND event.status = 'canonical' AND event.finality IN ('confirmed', 'finalized')
		   AND effect.blockchain_id = event.blockchain_id AND effect.chain_asset_id = ` + asset + `
		   AND effect.address = ` + address + ` AND effect.kind IN ('balance_delta', 'fee')`
}

func treasuryCounted(
	tx *gorm.DB, treasury string, blockchainID, assetID uuid.UUID, position int64,
) (ledger.ExactAmount, error) {
	var counted string
	if err := tx.Raw(`
		SELECT trim_scale(COALESCE((
		           SELECT balance.treasury_posted FROM ledger_accounts AS account
		             JOIN ledger_account_balances AS balance ON balance.ledger_account_id = account.id
		            WHERE account.blockchain_id = target.network AND account.chain_asset_id = target.asset), 0)
		       - COALESCE((
		           SELECT sum(above.amount)
		             FROM (`+treasuryPostingsAbove("target.network", "target.asset", "target.treasury", "target.position")+`)
		                  AS above), 0))::text
		  FROM (SELECT ?::uuid AS network, ?::uuid AS asset, ?::text AS treasury, ?::bigint AS position) AS target`,
		blockchainID, assetID, treasury, position).Row().Scan(&counted); err != nil {
		return ledger.ExactAmount{}, fmt.Errorf("count the ledger's treasury at the reading: %w", err)
	}
	amount, err := ledger.ParseExactAmount(counted)
	if err != nil {
		return ledger.ExactAmount{}, fmt.Errorf("count the ledger's treasury at the reading: %w", err)
	}
	return amount, nil
}

type pendingReading struct {
	ChainAssetID uuid.UUID `gorm:"column:chain_asset_id"`
	Position     int64     `gorm:"column:position"`
	BlockHash    *string   `gorm:"column:block_hash"`
	Balance      string    `gorm:"column:treasury_balance"`
}

// Each network's custody task: Bitcoin's reading from its recorded effects, then every reading not evaluated in the
// last half minute. An evaluation lands only on the reading it read. reorgDepth is the deepest reorg the network's
// scanner follows.
func EvaluateDue(ctx context.Context, db *gorm.DB, blockchainID uuid.UUID, paths Paths, reorgDepth uint64) error {
	if err := recordBitcoinCustody(ctx, db, blockchainID, reorgDepth); err != nil {
		return err
	}
	var readings []pendingReading
	if err := db.WithContext(ctx).Raw(`
		SELECT chain_asset_id, position, block_hash, treasury_balance::text AS treasury_balance
		  FROM treasury_custody
		 WHERE blockchain_id = ?
		   AND (evaluated_at IS NULL OR evaluated_at < clock_timestamp() - interval '30 seconds')
		 ORDER BY chain_asset_id`, blockchainID).Scan(&readings).Error; err != nil {
		return fmt.Errorf("list the custody readings to evaluate: %w", err)
	}
	for _, reading := range readings {
		hash := ""
		if reading.BlockHash != nil {
			hash = *reading.BlockHash
		}
		err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			evaluation, err := Evaluate(tx, paths, blockchainID, reading.ChainAssetID, reading.Position, hash)
			if err != nil {
				return err
			}
			var reason, counted any
			if evaluation.Settled() {
				counted = evaluation.TreasuryCounted.String()
			} else {
				reason = evaluation.Reason
			}
			return tx.Exec(`
				UPDATE treasury_custody
				   SET evaluated_at = clock_timestamp(), unsettled_reason = ?, treasury_counted = ?::numeric
				 WHERE blockchain_id = ? AND chain_asset_id = ? AND position = ?
				   AND block_hash IS NOT DISTINCT FROM ? AND treasury_balance = ?::numeric`,
				reason, counted, blockchainID, reading.ChainAssetID, reading.Position,
				reading.BlockHash, reading.Balance).Error
		})
		if err != nil {
			return fmt.Errorf("evaluate the custody of asset %s: %w", reading.ChainAssetID, err)
		}
	}
	return nil
}

// A Bitcoin treasury's walk is complete and every input and output is decoded, so its confirmed effects are its
// balance: read at the newest block the policy calls confirmed and no reorg the scanner follows can replace, and
// below any treasury movement still unconfirmed.
func recordBitcoinCustody(ctx context.Context, db *gorm.DB, blockchainID uuid.UUID, reorgDepth uint64) error {
	var rows []struct {
		AssetID   uuid.UUID `gorm:"column:chain_asset_id"`
		Position  int64     `gorm:"column:position"`
		BlockHash string    `gorm:"column:block_hash"`
		Balance   string    `gorm:"column:balance"`
		Treasury  string    `gorm:"column:treasury"`
	}
	if err := db.WithContext(ctx).Raw(`
		WITH treasury AS (
		    SELECT meta.blockchain_id, signer.main_address AS address, native.id AS asset_id,
		           checkpoint.next_position - GREATEST(policy.required_confirmation_count, ?) AS covered
		      FROM wallet_meta AS meta
		      JOIN chain_signer_bindings AS signer ON signer.blockchain_id = meta.blockchain_id
		      JOIN chain_runtime_identities AS runtime
		        ON runtime.blockchain_id = meta.blockchain_id AND runtime.namespace = 'bip122'
		      JOIN chain_assets AS native ON native.blockchain_id = meta.blockchain_id AND native.standard = 'native'
		      JOIN chain_sync_checkpoints AS checkpoint
		        ON checkpoint.blockchain_id = meta.blockchain_id
		       AND checkpoint.stream ~ '^live:[a-z0-9-]+:canonical:v1$' AND checkpoint.halted_at IS NULL
		      JOIN confirmation_policy_heads AS head ON head.blockchain_id = meta.blockchain_id
		      JOIN confirmation_policies AS policy
		        ON policy.id = head.policy_id AND policy.version = head.policy_version
		       AND policy.blockchain_id = head.blockchain_id
		     WHERE meta.blockchain_id = ? AND meta.history_sync_status = 'completed'
		       AND NOT EXISTS (
		           SELECT 1 FROM treasury_custody AS fresh
		            WHERE fresh.blockchain_id = meta.blockchain_id AND fresh.chain_asset_id = native.id
		              AND fresh.read_at > clock_timestamp() - interval '30 seconds')
		), settled AS (
		    -- Below the waiting movements, as the evaluation reads them: not the treasury's every effect.
		    SELECT treasury.*, LEAST(treasury.covered, COALESCE((
		               SELECT min(movement.block_position) - 1 FROM (`+unconfirmedMovements+`) AS movement
		                WHERE movement.chain_asset_id = treasury.asset_id AND movement.address = treasury.address),
		               treasury.covered)) AS position
		      FROM treasury
		)
		SELECT settled.asset_id AS chain_asset_id, settled.position, block.block_hash, settled.address AS treasury,
		       trim_scale(COALESCE((
		           SELECT balance.confirmed_amount FROM chain_address_balances AS balance
		            WHERE balance.blockchain_id = settled.blockchain_id AND balance.chain_asset_id = settled.asset_id
		              AND balance.address = settled.address), 0)
		       - COALESCE((`+confirmedAbove("settled.blockchain_id", "settled.asset_id", "settled.address",
		"settled.position")+`), 0))::text AS balance
		  FROM settled
		  JOIN chain_blocks AS block
		    ON block.blockchain_id = settled.blockchain_id AND block.position = settled.position
		   AND block.status = 'canonical'
		 WHERE settled.position >= 0`, int64(reorgDepth)+1, blockchainID, blockchainID).Scan(&rows).Error; err != nil { //nolint:gosec // G115: a runtime's validated depth, at most 100000
		return fmt.Errorf("read the Bitcoin treasury's recorded custody: %w", err)
	}
	for _, row := range rows {
		err := Record(ctx, db, Reading{
			BlockchainID: blockchainID, ChainAssetID: row.AssetID, Position: row.Position,
			BlockHash: row.BlockHash, Source: SourceRecorded, TreasuryBalance: row.Balance, Treasury: row.Treasury,
		})
		// An incomplete history can sum below zero: no reading beats a wrong one.
		if errors.Is(err, ErrInvalidReading) {
			continue
		}
		if err != nil {
			return err
		}
	}
	return nil
}
