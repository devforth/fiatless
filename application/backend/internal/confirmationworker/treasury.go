package confirmationworker

import (
	"context"
	"fmt"

	"fiatless/internal/dbclock"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Treasury funding: the ledger posts the treasury movements no lane of ours made. It posts through
// materialisation and its own late claim only, never through the webhook amounts, which merchants receive.

// The catch-up's one transaction must fit the confirmation drain's timeout: 5,000 effects took 6.8 s locally.
// ponytail: a backlog over the limit never opens; post it in chunks behind a reservation fence if one does.
var treasuryCatchUpLimit = 5000

// A network whose treasury may post: a family whose history certifies it (EVM cannot), a segwit or taproot
// Bitcoin treasury (a legacy spend's txid can be altered in flight), the payout signer bound to the same
// address, and the treasury's index-0 wallets row.
const treasuryNetworksSQL = `
	SELECT meta.blockchain_id, meta.id AS meta_id, meta.main_wallet AS address,
	       meta.history_sync_status, treasury.id AS wallet_id, runtime.namespace
	  FROM wallet_meta meta
	  JOIN chain_runtime_identities runtime ON runtime.blockchain_id = meta.blockchain_id
	  JOIN wallets treasury
	    ON treasury.meta_id = meta.id AND treasury.address = meta.main_wallet AND treasury."index" = 0
	 WHERE (runtime.namespace IN ('tron', 'xrpl', 'solana')
	        OR (runtime.namespace = 'bip122' AND meta.main_wallet ~ '^(bc|tb|bcrt)1[qp]'))
	   AND NOT EXISTS (
	       SELECT 1 FROM chain_signer_bindings binding
	        WHERE binding.blockchain_id = meta.blockchain_id
	          AND binding.main_address <> meta.main_wallet)`

// Confirmed transactions that move the treasury and that no lane of ours signed, settled or linked. Our
// hashes are recorded before any send; the foreign keys also hold when a hash is spelled differently.
func treasuryTransactionsQuery(scope string) string {
	return fmt.Sprintf(`
		SELECT DISTINCT treasury.blockchain_id, treasury.meta_id, treasury.address,
		       treasury.history_sync_status, treasury.wallet_id,
		       transaction.id AS chain_transaction_id, transaction.inclusion_position,
		       -- A coin one of our lanes reserved: a malleated payout or a stolen key, never an outside credit.
		       (treasury.namespace = 'bip122' AND EXISTS (
		           SELECT 1
		             FROM chain_events spend_event
		             JOIN chain_effects spend
		               ON spend.event_id = spend_event.id AND spend.blockchain_id = spend_event.blockchain_id
		             JOIN bitcoin_utxos coin
		               ON coin.blockchain_id = spend.blockchain_id
		              AND coin.txid = split_part(spend.effect_key, ':', 2)
		              AND coin.vout::text = split_part(spend.effect_key, ':', 3)
		            WHERE spend_event.chain_transaction_id = transaction.id
		              AND left(spend.effect_key, 3) = 'in:'
		              AND (coin.reserved_by_reservation_id IS NOT NULL
		                   OR coin.spent_by_reservation_id IS NOT NULL))) AS reserved_input_spent
		  FROM (%[2]s) treasury
		  JOIN chain_assets asset ON asset.blockchain_id = treasury.blockchain_id
		  JOIN chain_effects anchor
		    ON anchor.chain_asset_id = asset.id AND anchor.blockchain_id = asset.blockchain_id
		   AND anchor.address = treasury.address
		  JOIN chain_events event ON event.id = anchor.event_id AND event.blockchain_id = anchor.blockchain_id
		  JOIN chain_transactions transaction
		    ON transaction.id = event.chain_transaction_id AND transaction.blockchain_id = event.blockchain_id
		 WHERE %[1]s
		   AND event.status = 'canonical'
		   AND event.finality IN ('confirmed', 'finalized')
		   AND anchor.wallet_id IS NULL
		   AND anchor.kind IN ('balance_delta', 'fee')
		   AND NOT EXISTS (
		       SELECT 1 FROM signed_transaction_intents intent
		        WHERE intent.blockchain_id = transaction.blockchain_id AND intent.tx_hash = transaction.tx_hash)
		   AND NOT EXISTS (
		       SELECT 1 FROM evm_sweep_signed_transaction_intents intent
		        WHERE intent.blockchain_id = transaction.blockchain_id AND intent.tx_hash = transaction.tx_hash)
		   AND NOT EXISTS (
		       SELECT 1 FROM bitcoin_sweep_intents intent
		        WHERE intent.blockchain_id = transaction.blockchain_id AND intent.txid = transaction.tx_hash)
		   AND NOT EXISTS (
		       SELECT 1 FROM withdrawals withdrawal WHERE withdrawal.chain_transaction_id = transaction.id)
		   AND NOT EXISTS (
		       SELECT 1 FROM evm_sweep_transaction_links link WHERE link.chain_transaction_id = transaction.id)
		   AND NOT EXISTS (
		       SELECT 1 FROM bitcoin_sweep_transaction_links link WHERE link.chain_transaction_id = transaction.id)`,
		scope, treasuryNetworksSQL)
}

// The branch: each unowned balance change of such a transaction, at the treasury or at another of our
// addresses (so a move between the two nets to its fee). The caller names the asset's gate or the asset being
// opened; either way a completed walk covered it. Disjoint from the owned arms: wallet_id IS NULL, no sweep link.
func treasuryEffectsQuery(scope, extra string) string {
	return fmt.Sprintf(`
		SELECT effect.id AS effect_id,
		       effect.blockchain_id, effect.chain_asset_id,
		       effect.amount::text AS amount,
		       effect.kind,
		       COALESCE(event.event_time, clock_timestamp()) AS effective_at,
		       effect.effect_index, event.chain_transaction_id
		  FROM (%[1]s) movement
		  JOIN chain_events event
		    ON event.chain_transaction_id = movement.chain_transaction_id
		   AND event.blockchain_id = movement.blockchain_id
		  JOIN chain_effects effect ON effect.event_id = event.id AND effect.blockchain_id = event.blockchain_id
		 WHERE NOT movement.reserved_input_spent
		   AND movement.history_sync_status = 'completed'
		   AND event.status = 'canonical'
		   AND event.finality IN ('confirmed', 'finalized')
		   AND effect.wallet_id IS NULL
		   AND effect.kind IN ('balance_delta', 'fee')
		   AND (effect.address = movement.address OR EXISTS (
		       SELECT 1 FROM wallets ours WHERE ours.meta_id = movement.meta_id AND ours.address = effect.address))
		   %[2]s`,
		treasuryTransactionsQuery(scope), extra)
}

const treasuryGateOpen = `AND EXISTS (
		       SELECT 1 FROM treasury_funding_gates gate
		        WHERE gate.blockchain_id = effect.blockchain_id AND gate.chain_asset_id = effect.chain_asset_id)`

// Materialisation and this claim share treasuryEffectsQuery. A claim of its own leaves the owned claim as it was,
// and its uncorrelated gate test runs once: a network with no open gate (every EVM one) reads no history.
func lateTreasuryClaim(blockchainID uuid.UUID) claim {
	return claim{
		sql: fmt.Sprintf(claimSelect, fmt.Sprintf(`
			state = 'confirmed'
			AND EXISTS (SELECT 1 FROM treasury_funding_gates open WHERE open.blockchain_id = ?)
			AND id IN (SELECT outside.chain_transaction_id FROM (%s) AS outside)`,
			treasuryEffectsQuery("event.blockchain_id = ?", treasuryGateOpen+`
			   AND NOT EXISTS (
			       SELECT 1 FROM project_asset_postings posting WHERE posting.chain_effect_id = effect.id)`))),
		args: []any{blockchainID, blockchainID, blockchainID},
	}
}

// Cheap, so a transaction that cannot touch an open treasury never plans the branch (~25 ms per plan).
func treasuryMayPost(tx *gorm.DB, transactionID uuid.UUID) (bool, error) {
	var touched bool
	if err := tx.Raw(`
		SELECT EXISTS (
			SELECT 1
			  FROM chain_events event
			  JOIN chain_effects effect ON effect.event_id = event.id AND effect.blockchain_id = event.blockchain_id
			  JOIN wallet_meta meta ON meta.blockchain_id = effect.blockchain_id AND meta.main_wallet = effect.address
			 WHERE event.chain_transaction_id = ?
			   AND EXISTS (SELECT 1 FROM treasury_funding_gates gate WHERE gate.blockchain_id = meta.blockchain_id))`,
		transactionID).Scan(&touched).Error; err != nil {
		return false, fmt.Errorf("check the treasury gate: %w", err)
	}
	return touched, nil
}

func treasuryEffects(tx *gorm.DB, transactionID uuid.UUID) ([]confirmedEffectRow, error) {
	var effects []confirmedEffectRow
	if err := tx.Raw(fmt.Sprintf(`
		SELECT effect_id, blockchain_id, chain_asset_id, amount, kind, effective_at, effect_index
		  FROM (%s) AS outside
		 ORDER BY effect_index, effect_id`, treasuryEffectsQuery("event.chain_transaction_id = ?", treasuryGateOpen)),
		transactionID).Scan(&effects).Error; err != nil {
		return nil, fmt.Errorf("load the treasury's outside effects: %w", err)
	}
	return effects, nil
}

// After its asset's gate opened, a treasury transaction that debited the treasury or spent a coin one of our
// lanes reserved raises one incident per asset. The catch-up never calls this: the backlog is not an incident.
func raiseTreasuryIncidents(tx *gorm.DB, transactionID uuid.UUID) error {
	query := fmt.Sprintf(`
		INSERT INTO treasury_incidents (
			blockchain_id, chain_transaction_id, wallet_id, chain_asset_id, amount, kind
		)
		SELECT movement.blockchain_id, movement.chain_transaction_id, movement.wallet_id,
		       effect.chain_asset_id, sum(effect.amount),
		       CASE WHEN movement.reserved_input_spent THEN 'reserved_input_spent' ELSE 'outside_outflow' END
		  FROM (%s) movement
		  JOIN chain_events event
		    ON event.chain_transaction_id = movement.chain_transaction_id
		   AND event.blockchain_id = movement.blockchain_id
		  JOIN chain_effects effect ON effect.event_id = event.id AND effect.blockchain_id = event.blockchain_id
		  JOIN treasury_funding_gates gate
		    ON gate.blockchain_id = effect.blockchain_id AND gate.chain_asset_id = effect.chain_asset_id
		 WHERE event.status = 'canonical'
		   AND event.finality IN ('confirmed', 'finalized')
		   AND effect.wallet_id IS NULL
		   AND effect.kind IN ('balance_delta', 'fee')
		   AND effect.address = movement.address
		   AND movement.inclusion_position > gate.opened_position
		 GROUP BY movement.blockchain_id, movement.chain_transaction_id, movement.wallet_id,
		          effect.chain_asset_id, movement.reserved_input_spent
		HAVING movement.reserved_input_spent OR bool_or(effect.amount < 0)
		ON CONFLICT (chain_transaction_id, chain_asset_id, kind) DO NOTHING`,
		treasuryTransactionsQuery("event.chain_transaction_id = ?"))
	if err := tx.Exec(query, transactionID).Error; err != nil {
		return fmt.Errorf("raise treasury incidents: %w", err)
	}
	return nil
}

// Assets the treasury's completed walks cover that have no gate yet: the only way a gate comes to exist.
const treasuryGateCandidatesSQL = `
	SELECT DISTINCT snapshot.chain_asset_id
	  FROM (` + treasuryNetworksSQL + `) treasury
	  JOIN history_backfill_jobs walk
	    ON walk.wallet_id = treasury.wallet_id AND walk.deposit_wallet_id IS NULL
	   AND walk.job_protocol = 1 AND walk.status = 'completed'
	  JOIN history_backfill_job_assets snapshot ON snapshot.history_backfill_job_id = walk.id
	 WHERE treasury.blockchain_id = ?
	   AND treasury.history_sync_status = 'completed'
	   AND NOT EXISTS (
	       SELECT 1 FROM treasury_funding_gates gate
	        WHERE gate.blockchain_id = treasury.blockchain_id AND gate.chain_asset_id = snapshot.chain_asset_id)
	 ORDER BY snapshot.chain_asset_id`

// One statement, so the backlog it counts and the settledness it checks share a snapshot. The gate opens at the
// backlog's highest block, and only when no treasury event at or below it (or from history) is still to confirm:
// such an event would post later, with no incident, outside the atomic backlog.
func openTreasuryGateSQL() string {
	return fmt.Sprintf(`
		WITH backlog AS (
		    SELECT transaction.inclusion_position
		      FROM (%[1]s) AS pending_effect
		      JOIN chain_transactions transaction ON transaction.id = pending_effect.chain_transaction_id
		     WHERE NOT EXISTS (
		         SELECT 1 FROM project_asset_postings posting
		          WHERE posting.chain_effect_id = pending_effect.effect_id)
		     LIMIT %[2]d
		), decision AS (
		    SELECT count(*) AS effects, COALESCE(max(inclusion_position), -1) AS position FROM backlog
		)
		INSERT INTO treasury_funding_gates (blockchain_id, chain_asset_id, opened_position)
		SELECT treasury.blockchain_id, asset.id, decision.position
		  FROM decision
		  CROSS JOIN (%[3]s) treasury
		  JOIN chain_assets asset ON asset.blockchain_id = treasury.blockchain_id
		 WHERE treasury.blockchain_id = ?
		   AND asset.id = ?
		   AND decision.effects <= %[4]d
		   AND NOT EXISTS (
		       SELECT 1
		         FROM chain_assets unsettled_asset
		         JOIN chain_effects unsettled
		           ON unsettled.chain_asset_id = unsettled_asset.id
		          AND unsettled.blockchain_id = unsettled_asset.blockchain_id
		          AND unsettled.address = treasury.address
		         JOIN chain_events event
		           ON event.id = unsettled.event_id AND event.blockchain_id = unsettled.blockchain_id
		         JOIN chain_transactions transaction
		           ON transaction.id = event.chain_transaction_id AND transaction.blockchain_id = event.blockchain_id
		        WHERE unsettled_asset.blockchain_id = treasury.blockchain_id
		          AND event.status = 'observed'
		          AND (event.block_position <= decision.position OR event.source = 'indexer')
		          AND (transaction.state IN ('detected', 'confirming')
		               OR (transaction.state = 'confirmed'
		                   AND event.block_position = transaction.inclusion_position
		                   AND event.block_hash = transaction.inclusion_block_hash)))
		ON CONFLICT (blockchain_id, chain_asset_id) DO NOTHING
		RETURNING opened_position`,
		treasuryEffectsQuery("event.blockchain_id = ?", "AND effect.chain_asset_id = ?"),
		treasuryCatchUpLimit+1, treasuryNetworksSQL, treasuryCatchUpLimit)
}

func treasuryBacklogSQL() string {
	return fmt.Sprintf(`
		SELECT pending_effect.effect_id, pending_effect.blockchain_id, pending_effect.chain_asset_id,
		       pending_effect.amount, pending_effect.kind, pending_effect.effective_at, pending_effect.effect_index
		  FROM (%s) AS pending_effect
		  JOIN chain_transactions transaction ON transaction.id = pending_effect.chain_transaction_id
		 WHERE transaction.inclusion_position <= ?
		   AND NOT EXISTS (
		       SELECT 1 FROM project_asset_postings posting WHERE posting.chain_effect_id = pending_effect.effect_id)
		 ORDER BY transaction.inclusion_position, transaction.tx_hash,
		          pending_effect.effect_index, pending_effect.effect_id`,
		treasuryEffectsQuery("event.blockchain_id = ?", "AND effect.chain_asset_id = ?"))
}

// Opens at most one gate: the asset's whole backlog posts in this one transaction, in chain order, and raises
// no incidents; later effects post as they confirm. A gate that cannot open yet is skipped, never an error.
func (p *Processor) openTreasuryGate(ctx context.Context, blockchainID uuid.UUID) (bool, error) {
	opened := false
	err := p.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var assets []uuid.UUID
		if err := tx.Raw(treasuryGateCandidatesSQL, blockchainID).Scan(&assets).Error; err != nil {
			return fmt.Errorf("load treasury gate candidates: %w", err)
		}
		for _, assetID := range assets {
			var positions []int64
			if err := tx.Raw(openTreasuryGateSQL(), blockchainID, assetID, blockchainID, assetID).
				Scan(&positions).Error; err != nil {
				return fmt.Errorf("open treasury gate: %w", err)
			}
			if len(positions) == 0 {
				continue
			}
			var backlog []confirmedEffectRow
			if err := tx.Raw(treasuryBacklogSQL(), blockchainID, assetID, positions[0]).
				Scan(&backlog).Error; err != nil {
				return fmt.Errorf("load treasury backlog: %w", err)
			}
			now, err := dbclock.Wall(tx)
			if err != nil {
				return err
			}
			for _, effect := range backlog {
				if _, _, err := p.postEffect(tx, effect, now); err != nil {
					return err
				}
			}
			opened = true
			return nil
		}
		return nil
	})
	return opened, err
}
