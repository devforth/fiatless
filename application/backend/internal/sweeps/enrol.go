package sweeps

import (
	"context"
	"fmt"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/quarantine"
	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"

	"github.com/google/uuid"
)

// The deposit wallets a pass plans an asset for, the ones that accept it.
const requestedWallets = `deposit_wallet_accepted_assets AS requested
	 CROSS JOIN LATERAL (SELECT * FROM deposit_wallets WHERE id = requested.deposit_wallet_id OFFSET 0) AS deposit`

// The fresh gate, the planner's only one: an address used before Fiatless is never swept by itself.
const freshWallet = `deposit.history_sync_status = 'completed'`

var notSetAside = quarantine.Filter("deposit.id", "requested.chain_asset_id", quarantine.SweepPlanning,
	quarantine.SweepItem)

// A live sweep or gas top-up at the address, or a settled one a reorg took until it confirms again or can land no more:
// the address waits for it. The top-up arm keeps a pass from sending gas again while an earlier top-up is still on its
// way. The last arm is read once for the network, from its few unconfirmed transactions.
var addressInFlight = `(EXISTS (
	       SELECT 1 FROM withdrawals AS live
	        WHERE live.blockchain_id = deposit.blockchain_id AND live.kind = 'sweep'
	          AND live.source_address = deposit.address AND live.status IN ('queued', 'signing', 'broadcast', 'confirming'))
	    OR EXISTS (
	       SELECT 1 FROM withdrawals AS live
	        WHERE live.blockchain_id = deposit.blockchain_id AND live.kind = 'gas_top_up'
	          AND live.destination_address = deposit.address
	          AND live.status IN ('queued', 'signing', 'broadcast', 'confirming'))
	    OR deposit.address IN (
	       SELECT CASE moved.kind WHEN 'sweep' THEN moved.source_address ELSE moved.destination_address END
	         FROM ` + outbound.UnconfirmedByReorg("@network", "moved") + `
	        WHERE moved.kind <> 'payout'
	          AND (unconfirmed.state <> 'reverted' OR ` + outbound.MayLandAgain("moved") + `)))`

// The wallet's newest sweep of the asset failed within the quiet period: each stale or failed attempt leaves a row, so
// one is re-planned only after it.
const failedSweepHold = `COALESCE((
	       SELECT newest.status = 'failed' AND newest.completed_at > clock_timestamp() - CAST(@quiet AS interval)
	         FROM withdrawals AS newest
	        WHERE newest.source_wallet_id = deposit.id AND newest.chain_asset_id = requested.chain_asset_id
	          AND newest.kind = 'sweep'
	        ORDER BY newest.created_at DESC
	        LIMIT 1), FALSE)`

// A payment at the address waits for the shop's answer, so nothing at the address moves, in any asset.
var paymentWaits = `EXISTS (SELECT 1 FROM ` + sqlfrag.OpenHolds("deposit.id") + `)`

// The wallet's verdict while it holds, else NULL. Only news since the verdict releases it: an effect, a
// confirmation or reorg of one, a credited gap or a changed policy. A balance verdict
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
	                         AND gap.status = 'credited')) AS at) AS last_move
	        WHERE verdict.deposit_wallet_id = deposit.id AND verdict.chain_asset_id = requested.chain_asset_id
	          AND verdict.verdict <> 'fee_payer_short' AND last_move.at <= verdict.decided_at
	          AND NOT EXISTS (SELECT 1 FROM ` + sqlfrag.WalletEffects("deposit.wallet_id", "verdict.chain_asset_id") + `
	                           WHERE chain_tx.confirmed_at > verdict.decided_at OR chain_tx.reverted_at > verdict.decided_at
	                             AND chain_tx.confirmed_at IS NOT NULL)
	          AND verdict.decided_at > clock_timestamp() - CASE WHEN verdict.verdict IN ('zero_balance', 'below_threshold')
	              THEN LEAST(CAST(@longest AS interval), GREATEST(CAST(@quiet AS interval), verdict.decided_at - last_move.at))
	              ELSE CAST(@quiet AS interval) END)`

// A page of the asset's wallets after the cursor; manual keeps the held ones, each with why and no balance. A wallet's
// balance is the ledger's, by its address, at the block.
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
	held := ` AND ` + freshWallet + ` AND NOT ` + paymentWaits + ` AND ` + notSetAside + ` AND NOT ` + addressInFlight +
		` AND NOT ` + failedSweepHold + ` AND ` + verdictHold + ` IS NULL`
	if manual {
		heldBy = `CASE WHEN NOT ` + freshWallet + ` AND deposit.history_sync_failure_code IS NOT DISTINCT FROM '` +
			usedBeforeCode + `' THEN '` + ReasonUsedBefore + `'
			  WHEN NOT ` + freshWallet + ` THEN '` + ReasonNotCheckedYet + `'
			  WHEN ` + paymentWaits + ` THEN '` + ReasonPaymentWaits + `'
			  WHEN NOT ` + notSetAside + ` THEN '` + ReasonSetAside + `'
			  WHEN ` + addressInFlight + ` THEN '` + ReasonInFlight + `'
			  WHEN ` + failedSweepHold + ` THEN '` + ReasonWaiting + `'
			  -- Priced again: the operator may have raised the limit, or the fee fell.
			  ELSE NULLIF(` + verdictHold + `, '` + string(VerdictFeeAboveCap) + `') END`
		held = ""
	}
	coin := ""
	if asset.Token != "" {
		coin = network.confirmedCoin("page", "page.held_by IS NULL")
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
		SELECT page.deposit_wallet_id, page.address, page.held_by, money.confirmed::text AS confirmed, money.late` + coin + `
		  FROM page
		  LEFT JOIN LATERAL (SELECT * FROM (` + sqlfrag.ConfirmedMoney("page", "@asset", "@native", "@position",
		network.profile.AddressExpression) + `) AS money WHERE page.held_by IS NULL OFFSET 0) AS money ON true
		 ORDER BY page.deposit_wallet_id`, map[string]any{
		"network": network.ID, "asset": asset.ID, "after": after, "position": block.Position, "page": plannerPage,
		"native": asset.Token == "", "quiet": interval(p.quiet), "longest": interval(longestHold * p.quiet),
	}
}

// The column coin: what the ledger confirmed of the network's coin at alias wallet, never below zero, for the rows where
// asked. No column with HOLD_PAYMENTS off, or where no token's transfer burns the source's coin.
func (network plannedNetwork) confirmedCoin(wallet, asked string) string {
	if !outbound.HoldPayments.Load() || !network.profile.SourcePaysTokenFee {
		return ""
	}
	return `,
		       CASE WHEN ` + asked + ` THEN (SELECT GREATEST(coin.confirmed, 0) FROM (` + sqlfrag.ConfirmedMoney(wallet,
		`'`+network.NativeID.String()+`'::uuid`, "TRUE", sqlfrag.AnyPosition, network.profile.AddressExpression) + `) AS coin)
		       END::text AS coin`
}

func interval(period time.Duration) string {
	return fmt.Sprintf("%d microseconds", period.Microseconds())
}
