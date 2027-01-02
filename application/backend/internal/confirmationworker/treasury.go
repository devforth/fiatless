package confirmationworker

import (
	"context"
	"fmt"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/applog"
	"github.com/devforth/fiatless/application/backend/internal/dbclock"
	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"
	"github.com/devforth/fiatless/application/backend/internal/treasurycustody"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Treasury funding: the ledger posts the treasury movements no lane of ours made. It posts through
// materialisation and the late work only; merchants' amounts carry only a move out of a customer address
// (sqlfrag.OutsideTransferIntoTheTreasury).

// The catch-up's one transaction must fit the confirmation drain's timeout: 5,000 effects took 6.8 s locally.
// shortcut: a backlog over the limit never opens; post it in chunks behind a reservation fence if one does.
var treasuryCatchUpLimit = 5000

// The branch: confirmed transactions that move the treasury and that no lane of ours signed, settled or linked
// (hashes are recorded before any send; the foreign keys hold whatever the spelling). It posts their unowned effects
// at the treasury, and the debits at another address of ours where the ledger already tracked the asset by that block
// (an untracked balance was never credited; a credit there can leave in a transaction that skips the treasury, which
// is never read); a posted effect stays selected, so a reorg re-applies it. A spent coin our lanes reserved changes
// only the incident's kind. scope filters transaction; extra filters effect. This shape reads a scope over the network
// (the catch-up) from the treasury's movements.
func treasuryEffectsQuery(scope, extra string) string {
	return treasuryBranch(fmt.Sprintf(`
		          SELECT DISTINCT transaction.id, transaction.blockchain_id, transaction.inclusion_position,
		                 transaction.created_at AS stored_at,
		                 treasury.meta_id, treasury.address AS treasury_address,
		                 treasury.wallet_id AS treasury_wallet_id, treasury.namespace
		            FROM treasury_funding_networks treasury
		            JOIN chain_assets asset ON asset.blockchain_id = treasury.blockchain_id
		            JOIN chain_effects mover
		              ON mover.chain_asset_id = asset.id AND mover.blockchain_id = asset.blockchain_id
		             AND mover.address = treasury.address
		            JOIN chain_events mover_event
		              ON mover_event.id = mover.event_id AND mover_event.blockchain_id = mover.blockchain_id
		            JOIN chain_transactions transaction
		              ON transaction.id = mover_event.chain_transaction_id
		             AND transaction.blockchain_id = mover_event.blockchain_id
		           WHERE %s
		             AND mover_event.status = 'canonical'
		             AND mover_event.finality IN ('confirmed', 'finalized')
		             AND mover.wallet_id IS NULL
		             AND mover.kind IN ('balance_delta', 'fee')
		             AND %s`, scope, treasuryNotOurs), extra)
}

// The branch over the transactions a scope names (a confirmation, the late work, the custody check): each is read
// first, then its own events and effects, so stale statistics never drive the treasury's history instead (a late work
// chunk of one transaction once read every movement at the treasury).
func treasuryEffectsOfTransactions(scope, extra string) string {
	return treasuryBranch(fmt.Sprintf(`
		          SELECT transaction.id, transaction.blockchain_id, transaction.inclusion_position,
		                 transaction.created_at AS stored_at,
		                 treasury.meta_id, treasury.address AS treasury_address,
		                 treasury.wallet_id AS treasury_wallet_id, treasury.namespace
		            FROM (SELECT transaction.* FROM chain_transactions transaction WHERE %s OFFSET 0) transaction
		            JOIN treasury_funding_networks treasury ON treasury.blockchain_id = transaction.blockchain_id
		           WHERE EXISTS (
		                 SELECT 1
		                   FROM (SELECT mover_event.id FROM chain_events mover_event
		                          WHERE mover_event.chain_transaction_id = transaction.id
		                            AND mover_event.status = 'canonical'
		                            AND mover_event.finality IN ('confirmed', 'finalized')
		                         OFFSET 0) mover_event
		                  CROSS JOIN LATERAL (
		                         SELECT mover.address, mover.wallet_id, mover.kind FROM chain_effects mover
		                          WHERE mover.event_id = mover_event.id
		                         OFFSET 0) mover
		                  WHERE mover.address = treasury.address AND mover.wallet_id IS NULL
		                    AND mover.kind IN ('balance_delta', 'fee'))
		             AND %s
		          OFFSET 0`, scope, treasuryNotOurs), extra)
}

// No lane of ours signed, settled or linked the transaction.
const treasuryNotOurs = sqlfrag.NoLaneOfOursMade

// The branch's effects of the moved transactions; moved selects them with the treasury's columns.
func treasuryBranch(moved, extra string) string {
	return fmt.Sprintf(`
		WITH candidate AS (
		    SELECT effect.id AS effect_id, effect.blockchain_id, effect.chain_asset_id, effect.address,
		           effect.amount::text AS amount, effect.kind,
		           COALESCE(event.event_time, clock_timestamp()) AS effective_at,
		           effect.effect_index, moved.id AS chain_transaction_id,
		           moved.inclusion_position, moved.stored_at, moved.treasury_wallet_id,
		           effect.address = moved.treasury_address AS at_treasury,
		           EXISTS (SELECT 1 FROM ledger_postings posted WHERE posted.chain_effect_id = effect.id) AS posted
		      FROM (%[1]s
		      ) moved
		      -- Each moved transaction's events, then their effects, by key and fenced: no filter below (the gate's asset,
		      -- an address) can drive the network's history instead, as stale statistics once did.
		     CROSS JOIN LATERAL (
		            SELECT event.id, event.event_time FROM chain_events event
		             WHERE event.chain_transaction_id = moved.id
		               AND event.status = 'canonical' AND event.finality IN ('confirmed', 'finalized')
		            OFFSET 0) event
		     CROSS JOIN LATERAL (
		            SELECT effect.* FROM chain_effects effect WHERE effect.event_id = event.id OFFSET 0) effect
		     WHERE effect.wallet_id IS NULL
		       AND effect.kind IN ('balance_delta', 'fee')
		       -- One indexed probe per effect: a CASE around ours.address scanned every wallet once per effect.
		       AND (effect.address = moved.treasury_address
		            OR EXISTS (
		                SELECT 1 FROM wallets ours
		                 WHERE moved.namespace IS DISTINCT FROM 'eip155'
		                   AND ours.meta_id = moved.meta_id AND ours.address = effect.address)
		            OR EXISTS (
		                SELECT 1 FROM wallets ours
		                 WHERE moved.namespace = 'eip155'
		                   AND lower(ours.address) = effect.address AND ours.meta_id = moved.meta_id))
		       -- The pin: a Count credited the treasury's side at or below its position, never our other address's.
		       AND (EXISTS (SELECT 1 FROM ledger_postings posted WHERE posted.chain_effect_id = effect.id)
		            OR effect.address <> moved.treasury_address
		            OR moved.inclusion_position > %[3]s)
		       %[2]s
		), tracking AS MATERIALIZED (
		    -- Once per address and asset, not per effect: the block of its first live posting (reversals even in number).
		    SELECT pair.chain_asset_id, pair.address,
		           (SELECT min(tracked_event.block_position)
		              FROM chain_effects tracked
		              JOIN ledger_postings root ON root.chain_effect_id = tracked.id
		              JOIN chain_events tracked_event
		                ON tracked_event.id = tracked.event_id AND tracked_event.blockchain_id = tracked.blockchain_id
		             WHERE tracked.chain_asset_id = pair.chain_asset_id AND tracked.address = pair.address
		               AND (WITH RECURSIVE chain AS (
		                        SELECT root.id, 0 AS depth
		                        UNION ALL
		                        SELECT reversal.id, chain.depth + 1
		                          FROM chain
		                          JOIN ledger_postings reversal ON reversal.reverses_posting_id = chain.id)
		                    SELECT max(depth) %% 2 = 0 FROM chain)) AS since
		      FROM (SELECT DISTINCT chain_asset_id, address FROM candidate WHERE NOT at_treasury AND NOT posted) pair
		)
		SELECT candidate.effect_id, candidate.blockchain_id, candidate.chain_asset_id, candidate.amount,
		       candidate.kind, candidate.effective_at, candidate.effect_index, candidate.chain_transaction_id,
		       candidate.inclusion_position, candidate.stored_at, candidate.treasury_wallet_id, candidate.at_treasury
		  FROM candidate
		  LEFT JOIN tracking
		    ON tracking.chain_asset_id = candidate.chain_asset_id AND tracking.address = candidate.address
		 WHERE candidate.at_treasury OR candidate.posted
		    OR (candidate.amount::numeric < 0 AND tracking.since <= candidate.inclusion_position)`,
		moved, extra, sqlfrag.CountedThrough("effect.blockchain_id", "effect.chain_asset_id", "moved.inclusion_position",
			"moved.stored_at"))
}

// An open gate is the asset's coverage certificate: its effects post whatever the treasury's walk does next.
const treasuryGateOpen = `AND EXISTS (
		       SELECT 1 FROM treasury_funding_gates gate
		        WHERE gate.blockchain_id = effect.blockchain_id AND gate.chain_asset_id = effect.chain_asset_id)`

// Cheap, so a transaction that cannot touch an open treasury never plans the branch (~25 ms per plan). The fences read
// the one transaction by its keys on any statistics, and keep a plan made for each confirmation short.
// A recovery holds the branch: a person may still end a payout on a transfer the restored database never signed; the
// late claim posts the rest once the recovery is accepted.
func treasuryMayPost(tx *gorm.DB, transactionID uuid.UUID) (bool, error) {
	var touched bool
	if err := tx.Raw(`
		SELECT `+sqlfrag.NoRecoveryHold+` AND EXISTS (
			SELECT 1
			  FROM chain_events event
			 CROSS JOIN LATERAL (
			       SELECT blockchain_id, address FROM chain_effects WHERE event_id = event.id OFFSET 0) AS effect
			 WHERE event.chain_transaction_id = ? AND effect.blockchain_id = event.blockchain_id
			   AND EXISTS (SELECT 1 FROM treasury_funding_gates gate WHERE gate.blockchain_id = effect.blockchain_id)
			   AND EXISTS (SELECT 1 FROM treasury_funding_networks treasury
			                WHERE treasury.blockchain_id = effect.blockchain_id AND treasury.address = effect.address
			                OFFSET 0))`,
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
		 ORDER BY effect_index, effect_id`, treasuryEffectsOfTransactions("transaction.id = ?", treasuryGateOpen)),
		transactionID).Scan(&effects).Error; err != nil {
		return nil, fmt.Errorf("load the treasury's outside effects: %w", err)
	}
	return effects, nil
}

// One incident per asset for a posted debit, or a spend of a coin our lanes reserved, above the gate's block or brought
// by a reorg since it opened. Built on the branch's posted rows, so it never names money the ledger kept; the catch-up
// never raises one. It states the treasury's own movement: our other address's side of the move is left out.
func raiseTreasuryIncidents(tx *gorm.DB, transactionID uuid.UUID) error {
	query := fmt.Sprintf(`
		INSERT INTO treasury_incidents (
			blockchain_id, chain_transaction_id, wallet_id, chain_asset_id, amount, kind
		)
		SELECT outside.blockchain_id, outside.chain_transaction_id, outside.treasury_wallet_id,
		       outside.chain_asset_id, sum(outside.amount::numeric),
		       CASE WHEN reserved.spent THEN 'reserved_input_spent' ELSE 'outside_outflow' END
		  FROM (%s) outside
		  JOIN ledger_postings posting ON posting.chain_effect_id = outside.effect_id
		  JOIN treasury_funding_gates gate
		    ON gate.blockchain_id = outside.blockchain_id AND gate.chain_asset_id = outside.chain_asset_id
		 CROSS JOIN (
		     SELECT EXISTS (
		         SELECT 1
		           FROM chain_events spend_event
		           JOIN chain_effects spend
		             ON spend.event_id = spend_event.id AND spend.blockchain_id = spend_event.blockchain_id
		           JOIN bitcoin_utxos coin
		             ON coin.blockchain_id = spend.blockchain_id
		            AND coin.txid = split_part(spend.effect_key, ':', 2)
		            AND coin.vout::text = split_part(spend.effect_key, ':', 3)
		          WHERE spend_event.chain_transaction_id = ?
		            AND left(spend.effect_key, 3) = 'in:'
		            AND (coin.reserved_by_reservation_id IS NOT NULL
		                 OR coin.spent_by_reservation_id IS NOT NULL)) AS spent
		 ) reserved
		 WHERE outside.at_treasury
		   AND (outside.inclusion_position > gate.opened_position OR %s)
		 GROUP BY outside.blockchain_id, outside.chain_transaction_id, outside.treasury_wallet_id,
		          outside.chain_asset_id, reserved.spent
		HAVING reserved.spent OR bool_or(outside.amount::numeric < 0)
		ON CONFLICT (chain_transaction_id, chain_asset_id, kind) DO NOTHING`,
		treasuryEffectsOfTransactions("transaction.id = ?", treasuryGateOpen), sqlfrag.ReorgBroughtSince("gate.opened_at",
			"outside.blockchain_id", "outside.inclusion_position", "outside.stored_at"))
	if err := tx.Exec(query, transactionID, transactionID).Error; err != nil {
		return fmt.Errorf("raise treasury incidents: %w", err)
	}
	return nil
}

// A transaction confirmed against what the payout settled as, on any network: a failed payout's, or the own one of a
// payout another transaction had paid, paid after all what the ledger had given back; or the one a payout is confirmed on
// came back from a reorg and failed, unless the payout's own paid it meanwhile. Each may be a payment by hand. The branch
// above skips our signed hashes and a payout's payment, so without this nothing would name it. An internal move's landing
// posts from its effects, so it names nothing.
func raisePayoutLandedOtherwise(tx *gorm.DB, transactionID uuid.UUID) error {
	var landed []struct {
		WithdrawalID uuid.UUID `gorm:"column:withdrawal_id"`
		Kind         string    `gorm:"column:kind"`
		Named        bool      `gorm:"column:named"`
	}
	if err := tx.Raw(`
		WITH otherwise AS (
		    SELECT landed.blockchain_id, landed.id AS transaction_id, withdrawal.id AS withdrawal_id,
		           withdrawal.chain_asset_id,
		           CASE WHEN given_back THEN -withdrawal.amount ELSE withdrawal.amount END AS amount,
		           CASE WHEN given_back THEN 'failed_payout_landed' ELSE 'confirmed_payout_failed' END AS kind
		      FROM chain_transactions AS landed
		     CROSS JOIN LATERAL (
		           (`+intentsByHash("landed")+`)
		           UNION
		           -- The payment by hand a person confirmed a payout on.
		           SELECT id, blockchain_id FROM withdrawals
		            WHERE chain_transaction_id = landed.id AND status IN ('confirmed', 'failed') OFFSET 0) AS intent
		      JOIN withdrawals AS withdrawal
		        ON withdrawal.id = intent.withdrawal_id AND withdrawal.kind = 'payout'
		     CROSS JOIN LATERAL (
		           SELECT withdrawal.status = 'failed' OR withdrawal.status = 'confirmed'
		              AND withdrawal.chain_transaction_id <> landed.id AND NOT EXISTS (
		               SELECT 1 FROM signed_transaction_intents AS own
		                WHERE own.withdrawal_id = withdrawal.id AND own.tx_hash = withdrawal.tx_hash) AS given_back) AS books
		     WHERE landed.id = ? AND landed.state = 'confirmed' AND intent.blockchain_id = landed.blockchain_id
		       AND CASE
		           WHEN given_back THEN public.withdrawal_transaction_outcome(withdrawal.id, landed.id) IS DISTINCT FROM FALSE
		           WHEN withdrawal.status = 'confirmed' THEN withdrawal.chain_transaction_id = landed.id
		                AND NOT public.withdrawal_transaction_outcome(withdrawal.id, landed.id)
		                AND NOT EXISTS (
		                    SELECT 1 FROM signed_transaction_intents AS own
		                      JOIN chain_transactions AS paid
		                        ON paid.blockchain_id = own.blockchain_id AND paid.tx_hash = own.tx_hash
		                     WHERE own.withdrawal_id = withdrawal.id AND paid.state = 'confirmed'
		                       AND public.withdrawal_transaction_outcome(withdrawal.id, paid.id))
		           END
		), named AS (
		    INSERT INTO treasury_incidents (blockchain_id, chain_transaction_id, wallet_id, chain_asset_id, amount, kind)
		    -- One for each coin: a repeated payout waits for an incident in its own.
		    SELECT DISTINCT ON (otherwise.chain_asset_id, otherwise.kind)
		           otherwise.blockchain_id, otherwise.transaction_id, treasury.id, otherwise.chain_asset_id,
		           otherwise.amount, otherwise.kind
		      FROM otherwise
		      JOIN chain_signer_bindings AS signer ON signer.blockchain_id = otherwise.blockchain_id
		      JOIN wallet_meta AS meta ON meta.blockchain_id = otherwise.blockchain_id
		      JOIN wallets AS treasury
		        ON treasury.meta_id = meta.id AND lower(treasury.address) = lower(signer.main_address)
		     ORDER BY otherwise.chain_asset_id, otherwise.kind, treasury.derivation_index, treasury.id
		    ON CONFLICT (chain_transaction_id, chain_asset_id, kind) DO NOTHING
		    RETURNING chain_asset_id, kind
		)
		SELECT otherwise.withdrawal_id, otherwise.kind,
		       (otherwise.chain_asset_id, otherwise.kind) IN (
		           SELECT chain_asset_id, kind FROM named
		           UNION ALL
		           SELECT chain_asset_id, kind FROM treasury_incidents
		            WHERE chain_transaction_id = otherwise.transaction_id) AS named
		  FROM otherwise`, transactionID).Scan(&landed).Error; err != nil {
		return fmt.Errorf("raise the payout that landed otherwise than it settled: %w", err)
	}
	for _, payout := range landed {
		if !payout.Named {
			applog.L().Error("a payout's own transaction confirmed otherwise than the payout settled and no treasury "+
				"wallet row names its incident", "withdrawal_id", payout.WithdrawalID, "kind", payout.Kind,
				"chain_transaction_id", transactionID)
		}
	}
	return nil
}

// Assets whose treasury history may open a gate (treasury_funding_status); a refused catch-up is
// counted again only once its refusal is an hour old, since its backlog only grows while the gate is shut.
const treasuryGateCandidatesSQL = `
	SELECT status.chain_asset_id
	  FROM treasury_funding_status status
	  LEFT JOIN treasury_funding_refusals refusal
	    ON refusal.blockchain_id = status.blockchain_id AND refusal.chain_asset_id = status.chain_asset_id
	 WHERE status.blockchain_id = ?
	   AND ` + sqlfrag.NoRecoveryHold + `
	   AND (status.reason = 'catching_up'
	        OR (status.reason = 'over_the_cap' AND refusal.refused_at <= clock_timestamp() - interval '1 hour'))
	 ORDER BY status.chain_asset_id`

// One statement, so the backlog, the status it re-reads (a re-walk may have begun since the candidates) and the
// settledness share a snapshot. Opens at the backlog's top block, only with no treasury event at or below it (or from
// history) left to confirm, read by key from the treasury's own effects: anyone may fill the network's waiting ones. A
// backlog over the limit records its refusal instead.
func openTreasuryGateSQL() string {
	return fmt.Sprintf(`
		WITH backlog AS (
		    SELECT pending_effect.inclusion_position
		      FROM (%[1]s) AS pending_effect
		     WHERE NOT EXISTS (
		         SELECT 1 FROM ledger_postings posting
		          WHERE posting.chain_effect_id = pending_effect.effect_id)
		     LIMIT %[2]d
		), decision AS (
		    SELECT treasury.blockchain_id, status.chain_asset_id, treasury.address,
		           (SELECT count(*) FROM backlog) AS effects,
		           (SELECT COALESCE(max(inclusion_position), -1) FROM backlog) AS position
		      FROM treasury_funding_status status
		      JOIN treasury_funding_networks treasury ON treasury.blockchain_id = status.blockchain_id
		     WHERE status.blockchain_id = ?
		       AND status.chain_asset_id = ?
		       AND status.reason IN ('catching_up', 'over_the_cap')
		), refused AS (
		    INSERT INTO treasury_funding_refusals (blockchain_id, chain_asset_id)
		    SELECT blockchain_id, chain_asset_id FROM decision WHERE effects > %[3]d
		    ON CONFLICT (blockchain_id, chain_asset_id) DO UPDATE SET refused_at = clock_timestamp()
		)
		INSERT INTO treasury_funding_gates (blockchain_id, chain_asset_id, opened_position)
		SELECT decision.blockchain_id, decision.chain_asset_id, decision.position
		  FROM decision
		 WHERE decision.effects <= %[3]d
		   AND NOT EXISTS (
		       SELECT 1
		         FROM (SELECT id FROM chain_assets WHERE blockchain_id = decision.blockchain_id OFFSET 0) AS asset
		        CROSS JOIN LATERAL (
		              SELECT event_id FROM chain_effects
		               WHERE chain_asset_id = asset.id AND address = decision.address OFFSET 0) AS effect
		        CROSS JOIN LATERAL (SELECT * FROM chain_events WHERE id = effect.event_id OFFSET 0) AS event
		        CROSS JOIN LATERAL (
		              SELECT * FROM chain_transactions WHERE id = event.chain_transaction_id OFFSET 0) AS transaction
		        WHERE (event.block_position <= decision.position OR event.source = 'indexer')
		          AND %[4]s)
		ON CONFLICT (blockchain_id, chain_asset_id) DO NOTHING
		RETURNING opened_position`,
		treasuryEffectsQuery("transaction.blockchain_id = ?", "AND effect.chain_asset_id = ?"),
		treasuryCatchUpLimit+1, treasuryCatchUpLimit, treasurycustody.Unconfirmed)
}

func treasuryBacklogSQL() string {
	return fmt.Sprintf(`
		SELECT pending_effect.effect_id, pending_effect.blockchain_id, pending_effect.chain_asset_id,
		       pending_effect.amount, pending_effect.kind, pending_effect.effective_at, pending_effect.effect_index
		  FROM (%s) AS pending_effect
		  JOIN chain_transactions transaction ON transaction.id = pending_effect.chain_transaction_id
		 WHERE transaction.inclusion_position <= ?
		   AND NOT EXISTS (
		       SELECT 1 FROM ledger_postings posting WHERE posting.chain_effect_id = pending_effect.effect_id)
		 ORDER BY transaction.inclusion_position, transaction.tx_hash,
		          pending_effect.effect_index, pending_effect.effect_id`,
		treasuryEffectsQuery("transaction.blockchain_id = ?", "AND effect.chain_asset_id = ?"))
}

// Opens at most one gate: the asset's whole backlog posts in this one transaction, in chain order, and raises
// no incidents; later effects post as they confirm. A gate that cannot open yet is skipped, never an error.
func (p *Processor) openTreasuryGate(ctx context.Context, blockchainID uuid.UUID) (opened bool, err error) {
	err = p.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		opened, err = p.openTreasuryGateIn(tx, blockchainID)
		return err
	})
	return opened, err
}

func (p *Processor) openTreasuryGateIn(tx *gorm.DB, blockchainID uuid.UUID) (bool, error) {
	var assets []uuid.UUID
	if err := tx.Raw(treasuryGateCandidatesSQL, blockchainID).Scan(&assets).Error; err != nil {
		return false, fmt.Errorf("load treasury gate candidates: %w", err)
	}
	if len(assets) == 0 {
		return false, nil
	}
	if locked, err := p.lockGate(tx, blockchainID); err != nil || !locked {
		return false, err
	}
	for _, assetID := range assets {
		var positions []int64
		if err := tx.Raw(openTreasuryGateSQL(), blockchainID, assetID, blockchainID, assetID).
			Scan(&positions).Error; err != nil {
			return false, fmt.Errorf("open treasury gate: %w", err)
		}
		if len(positions) == 0 {
			continue
		}
		var backlog []confirmedEffectRow
		if err := tx.Raw(treasuryBacklogSQL(), blockchainID, assetID, positions[0]).
			Scan(&backlog).Error; err != nil {
			return false, fmt.Errorf("load treasury backlog: %w", err)
		}
		now, err := dbclock.Wall(tx)
		if err != nil {
			return false, err
		}
		if _, err := p.postEffects(tx, backlog, now); err != nil {
			return false, err
		}
		return true, nil
	}
	return false, nil
}

// Late turns that leave a due gate to the next while the count key is held, before one waits gateWait for it.
const (
	gateTries = 3
	gateWait  = 500 * time.Millisecond
)

// Exclusive, as a Count takes it: a Count never reads a backlog this posts but has not committed. A held key leaves the
// gate to a later turn, as lateWorkChunk does, instead of holding the lane's run; every gateTries+1st turn waits for
// it, queued ahead of later holders, so steady shared holders cannot keep it out and a long Count costs one short wait.
func (p *Processor) lockGate(tx *gorm.DB, blockchainID uuid.UUID) (bool, error) {
	p.mu.Lock()
	busy := p.gateBusy[blockchainID]
	p.mu.Unlock()
	var locked bool
	var err error
	if busy < gateTries {
		locked, err = treasurycustody.TryLockExclusive(tx, blockchainID)
	} else {
		locked, err = treasurycustody.LockExclusiveWithin(tx, blockchainID, gateWait)
	}
	if err != nil {
		return false, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if locked || busy >= gateTries {
		delete(p.gateBusy, blockchainID)
	} else {
		if p.gateBusy == nil {
			p.gateBusy = map[uuid.UUID]int{}
		}
		p.gateBusy[blockchainID] = busy + 1
	}
	return locked, nil
}

// What a custody evaluation waits for: an effect at the treasury that an arm of ours will post.
func PostingPaths() treasurycustody.Paths {
	return treasurycustody.Paths{
		Owned:  ownedConfirmedEffectsQuery,
		Branch: func(scope string) string { return treasuryEffectsOfTransactions(scope, treasuryGateOpen) },
	}
}
