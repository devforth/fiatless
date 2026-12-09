package sweeps

import (
	"context"
	"fmt"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/quarantine"

	"github.com/google/uuid"
)

// The deposit wallets a pass plans an asset for, the ones that accept it, an all-assets address included.
const requestedWallets = `deposit_wallet_accepted_assets AS requested
	 CROSS JOIN LATERAL (SELECT * FROM deposit_wallets WHERE id = requested.deposit_wallet_id OFFSET 0) AS deposit`

// The fresh gate (FRESH-ONLY), the planner's only one: an address used before Fiatless is never swept by itself.
const freshWallet = `deposit.history_sync_status = 'completed'`

var notSetAside = quarantine.Filter("deposit.id", "requested.chain_asset_id", quarantine.SweepPlanning,
	quarantine.SweepItem)

// A live sweep or gas top-up at the address, or an open reorg case of one: the address waits for it. The top-up arm
// keeps a pass from sending gas again while an earlier top-up is still on its way.
const addressInFlight = `(EXISTS (
	       SELECT 1 FROM withdrawals AS live
	        WHERE live.blockchain_id = deposit.blockchain_id AND live.kind = 'sweep'
	          AND live.source_address = deposit.address AND live.status IN ('queued', 'signing', 'broadcast', 'confirming'))
	    OR EXISTS (
	       SELECT 1 FROM withdrawals AS live
	        WHERE live.blockchain_id = deposit.blockchain_id AND live.kind = 'gas_top_up'
	          AND live.destination_address = deposit.address
	          AND live.status IN ('queued', 'signing', 'broadcast', 'confirming'))
	    OR EXISTS (
	       SELECT 1 FROM outbound_canonical_reorg_cases AS reorg
	         JOIN withdrawals AS moved_by ON moved_by.id = reorg.withdrawal_id
	        WHERE reorg.status <> 'resolved' AND moved_by.blockchain_id = deposit.blockchain_id
	          AND moved_by.kind <> 'payout'
	          AND (moved_by.source_address = deposit.address OR moved_by.destination_address = deposit.address)))`

// The wallet's newest sweep of the asset failed within the quiet period: each stale or failed attempt leaves a row, so
// one is re-planned only after it.
const failedSweepHold = `COALESCE((
	       SELECT newest.status = 'failed' AND newest.completed_at > clock_timestamp() - CAST(@quiet AS interval)
	         FROM withdrawals AS newest
	        WHERE newest.source_wallet_id = deposit.id AND newest.chain_asset_id = requested.chain_asset_id
	          AND newest.kind = 'sweep'
	        ORDER BY newest.created_at DESC
	        LIMIT 1), FALSE)`

// The wallet's effects of the asset with their events and transactions, each read by its key (PG-120): a flat join
// read every confirmed transaction of the network once per wallet.
const walletEffects = `(SELECT effect.amount, effect.kind, effect.address, effect.event_id FROM chain_effects AS effect
	         WHERE effect.wallet_id = %s AND effect.chain_asset_id = %s OFFSET 0) AS effect
	 CROSS JOIN LATERAL (SELECT event.chain_transaction_id, event.status, event.finality, event.block_position
	         FROM chain_events AS event WHERE event.id = effect.event_id OFFSET 0) AS event
	 CROSS JOIN LATERAL (SELECT chain_tx.state, chain_tx.confirmed_at, chain_tx.reverted_at
	         FROM chain_transactions AS chain_tx WHERE chain_tx.id = event.chain_transaction_id OFFSET 0) AS chain_tx`

// The wallet's verdict while it holds (DES-161), else NULL. Only news since the verdict releases it: an effect, a
// confirmation or reorg of one, a credited gap, an accepted arrival, the request or a changed policy. A balance verdict
// holds as long as the wallet had been still, from one quiet period to a week of them; any other one quiet period, but
// fee_payer_short, the treasury's, which every pass asks again.
var verdictHold = `(
	       SELECT verdict.verdict
	         FROM sweep_verdicts AS verdict
	        CROSS JOIN LATERAL (
	              SELECT GREATEST(requested.created_at, policy.updated_at,
	                     (SELECT max(effect.created_at) FROM chain_effects AS effect
	                       WHERE effect.wallet_id = deposit.wallet_id AND effect.chain_asset_id = verdict.chain_asset_id),
	                     (SELECT max(gap.closed_at) FROM deposit_gap_incidents AS gap
	                       WHERE gap.deposit_wallet_id = deposit.id AND gap.chain_asset_id = verdict.chain_asset_id
	                         AND gap.status = 'credited'),
	                     (SELECT max(arrival.closed_at) FROM unrequested_arrival_incidents AS arrival
	                       WHERE arrival.deposit_wallet_id = deposit.id AND arrival.chain_asset_id = verdict.chain_asset_id
	                         AND arrival.status = 'accepted')) AS at) AS last_move
	        WHERE verdict.deposit_wallet_id = deposit.id AND verdict.chain_asset_id = requested.chain_asset_id
	          AND verdict.verdict <> 'fee_payer_short' AND last_move.at <= verdict.decided_at
	          AND NOT EXISTS (SELECT 1 FROM ` + fmt.Sprintf(walletEffects, "deposit.wallet_id", "verdict.chain_asset_id") + `
	                           WHERE chain_tx.confirmed_at > verdict.decided_at OR chain_tx.reverted_at > verdict.decided_at
	                             AND chain_tx.confirmed_at IS NOT NULL)
	          AND verdict.decided_at > clock_timestamp() - CASE WHEN verdict.verdict IN ('zero_balance', 'below_threshold')
	              THEN LEAST(CAST(@longest AS interval), GREATEST(CAST(@quiet AS interval), verdict.decided_at - last_move.at))
	              ELSE CAST(@quiet AS interval) END)`

// A page of the asset's wallets after the cursor; manual keeps the held ones, each with why. A wallet's balance is the
// ledger's, by its address, at the block.
func (p *Planner) enrol(
	ctx context.Context, network plannedNetwork, asset plannedAsset, block plannedBlock, after uuid.UUID, manual bool,
) ([]enrolled, error) {
	query, args := p.enrolQuery(network, asset, block, after, manual)
	var page []enrolled
	if err := p.db.WithContext(ctx).Raw(query, args).Scan(&page).Error; err != nil {
		return nil, fmt.Errorf("enrol the wallets of a sweep pass: %w", err)
	}
	return page, nil
}

func (p *Planner) enrolQuery(
	network plannedNetwork, asset plannedAsset, block plannedBlock, after uuid.UUID, manual bool,
) (string, map[string]any) {
	heldBy := `NULL::text`
	held := ` AND ` + freshWallet + ` AND ` + notSetAside + ` AND NOT ` + addressInFlight + ` AND NOT ` +
		failedSweepHold + ` AND ` + verdictHold + ` IS NULL`
	if manual {
		heldBy = `CASE WHEN NOT ` + freshWallet + ` AND deposit.history_sync_failure_code IS NOT DISTINCT FROM '` +
			usedBeforeCode + `' THEN '` + ReasonUsedBefore + `'
			  WHEN NOT ` + freshWallet + ` THEN '` + ReasonNotCheckedYet + `'
			  WHEN NOT ` + notSetAside + ` THEN '` + ReasonSetAside + `'
			  WHEN ` + addressInFlight + ` THEN '` + ReasonInFlight + `'
			  WHEN ` + failedSweepHold + ` THEN '` + ReasonWaiting + `'
			  ELSE ` + verdictHold + ` END`
		held = ""
	}
	return `
		WITH page AS MATERIALIZED (
		    SELECT deposit.id AS deposit_wallet_id, deposit.wallet_id, deposit.address, ` + heldBy + ` AS held_by
		      FROM ` + requestedWallets + `
		      JOIN chain_sweep_policies AS policy ON policy.chain_asset_id = requested.chain_asset_id
		     WHERE requested.chain_asset_id = @asset AND requested.blockchain_id = @network
		       AND requested.deposit_wallet_id > @after
		       AND deposit.status = 'active' AND deposit.wallet_id IS NOT NULL AND deposit.address IS NOT NULL` + held + `
		     ORDER BY requested.deposit_wallet_id
		     LIMIT @page
		)
		SELECT page.deposit_wallet_id, page.address, page.held_by,
		       CASE WHEN page.held_by IS NULL THEN (
		           SELECT (COALESCE(sum(effect.amount), 0) + COALESCE((
		                      SELECT sum(gap.delta) FROM deposit_gap_incidents AS gap
		                       WHERE gap.deposit_wallet_id = page.deposit_wallet_id AND gap.chain_asset_id = @asset
		                         AND gap.status = 'credited' AND gap.position <= @position), 0))::text
		             FROM ` + fmt.Sprintf(walletEffects, "page.wallet_id", "@asset") + `
		            WHERE ` + network.profile.AddressExpression("effect.address") + ` = ` +
		network.profile.AddressExpression("page.address") + `
		              AND (effect.kind = 'balance_delta' OR @native AND effect.kind = 'fee')
		              AND event.status = 'canonical' AND event.finality IN ('confirmed', 'finalized')
		              AND event.block_position <= @position AND chain_tx.state = 'confirmed') END AS confirmed
		  FROM page
		 ORDER BY page.deposit_wallet_id`, map[string]any{
		"network": network.ID, "asset": asset.ID, "after": after, "position": block.Position, "page": plannerPage,
		"native": asset.Token == "", "quiet": interval(p.quiet), "longest": interval(longestHold * p.quiet),
	}
}

func interval(period time.Duration) string {
	return fmt.Sprintf("%d microseconds", period.Microseconds())
}
