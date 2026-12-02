package treasurycustody

import (
	"context"
	"fmt"
	"time"

	"fiatless/internal/bitcoinutxo"
	"fiatless/internal/repositories"
	"fiatless/internal/sqlfrag"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

// What the Count can do with an asset's treasury gap.
const (
	GapNotRead    = "not_read"
	GapNotSettled = "not_settled"
	GapNone       = "none"
	GapCountable  = "countable"
	GapNegative   = "negative"
)

// Not settled because nothing has evaluated this reading yet, or because a Count already pinned it.
const (
	ReasonEvaluating         = "evaluating"
	ReasonAwaitingNewReading = "awaiting_new_reading"
)

type Custody struct {
	// The treasury and our deposit addresses, at the reading's position.
	Amount   string `json:"amount"`
	Treasury string `json:"treasury"`
	Deposits string `json:"deposits"`
	// Staked at the treasury: not in Amount, never in the gap; nil when not read.
	Staked *string `json:"staked"`
	// False while a deposit address's history is still being walked: its share may be short.
	DepositsComplete bool      `json:"deposits_complete"`
	Position         int64     `json:"position"`
	BlockHash        *string   `json:"block_hash"`
	ReadAt           time.Time `json:"read_at"`
	Source           string    `json:"source"`
	// Amount moved by our addresses' confirmed movements above the reading: what the chain holds now, to show as
	// verifying until a reading at or after them lands. Nil when nothing moved; no gate, gap or Count reads it.
	Verifying *string `json:"verifying"`
}

type Ledger struct {
	Confirmed string `json:"confirmed"`
	Held      string `json:"held"`
	Available string `json:"available"`
}

type LastCount struct {
	Position int64     `json:"position"`
	At       time.Time `json:"at"`
	By       string    `json:"by"`
	Amount   string    `json:"amount"`
}

type Funding struct {
	// The ledger counts the treasury's outside movements by itself; the asset's counted is an amount.
	Automatic    bool       `json:"automatic"`
	Reason       *string    `json:"reason"`
	CountedSince *time.Time `json:"counted_since"`
	LastCount    *LastCount `json:"last_count"`
}

// Why the asset pays nothing while its treasury_transfer_refusals row stands, and since when: TokenRefusesTreasury
// also holds a token's sweeps, NodeRefusesTransfer is the node's dry run of a payout.
type TransferRefusal struct {
	Code  string    `json:"code"`
	Since time.Time `json:"since"`
}

type AssetOverview struct {
	AssetID          uuid.UUID        `json:"asset_id"`
	Symbol           string           `json:"symbol"`
	Decimals         *int             `json:"decimals"`
	Custody          *Custody         `json:"custody"`
	Counted          *string          `json:"counted"`
	Gap              *string          `json:"gap"`
	GapState         string           `json:"gap_state"`
	NotSettledReason *string          `json:"not_settled_reason"`
	Ledger           Ledger           `json:"ledger"`
	Payable          string           `json:"payable"`
	TransferRefusal  *TransferRefusal `json:"transfer_refusal"`
	Funding          Funding          `json:"funding"`
}

type NetworkOverview struct {
	NetworkID uuid.UUID `json:"network_id"`
	Name      string    `json:"name"`
	// Nil before the network's runtime identity exists.
	Namespace *string         `json:"namespace"`
	Assets    []AssetOverview `json:"assets"`
}

type overviewRow struct {
	NetworkID        uuid.UUID  `gorm:"column:network_id"`
	Name             string     `gorm:"column:name"`
	Namespace        string     `gorm:"column:namespace"`
	AssetID          uuid.UUID  `gorm:"column:asset_id"`
	Symbol           string     `gorm:"column:symbol"`
	Decimals         *int       `gorm:"column:decimals"`
	Payable          bool       `gorm:"column:payable"`
	Native           bool       `gorm:"column:native"`
	NativeAssetID    *uuid.UUID `gorm:"column:native_asset_id"`
	NativeDecimals   *int32     `gorm:"column:native_decimals"`
	Position         *int64     `gorm:"column:position"`
	BlockHash        *string    `gorm:"column:block_hash"`
	ReadAt           *time.Time `gorm:"column:read_at"`
	Source           *string    `gorm:"column:source"`
	TreasuryBalance  *string    `gorm:"column:treasury_balance"`
	StakedBalance    *string    `gorm:"column:staked_balance"`
	UnsettledReason  *string    `gorm:"column:unsettled_reason"`
	TreasuryCounted  *string    `gorm:"column:treasury_counted"`
	Deposits         string     `gorm:"column:deposits"`
	MovedAbove       string     `gorm:"column:moved_above"`
	DepositsComplete bool       `gorm:"column:deposits_complete"`
	Pin              *int64     `gorm:"column:pin"`
	FundingCounted   bool       `gorm:"column:funding_counted"`
	FundingReason    *string    `gorm:"column:funding_reason"`
	CountedSince     *time.Time `gorm:"column:counted_since"`
	LastPosition     *int64     `gorm:"column:last_position"`
	LastAt           *time.Time `gorm:"column:last_at"`
	LastBy           *string    `gorm:"column:last_by"`
	LastAmount       *string    `gorm:"column:last_amount"`
	// The payout gates' inputs.
	LedgerAvailable string     `gorm:"column:ledger_available"`
	Held            string     `gorm:"column:held"`
	GateTreasury    *string    `gorm:"column:gate_treasury"`
	RefusedAt       *time.Time `gorm:"column:refused_at"`
	Token           bool       `gorm:"column:token"`
	Unlimited       bool       `gorm:"column:unlimited"`
	// The payout reservation guard's scanner rule, as the balances read it.
	ScannerAdmits bool `gorm:"column:scanner_admits"`
	// A restore's recovery the operator has not accepted: the claim's hold refuses every payout.
	RecoveryHeld bool `gorm:"column:recovery_held"`
}

// An asset is listed once it is active, read, or on the ledger. Deposits are our other addresses' kept custody less
// what they gained above the reading, and credited deposit gaps at its position; the gate inputs are each payout
// gate's own sources.
var overviewSQL = `
	SELECT meta.blockchain_id AS network_id, chain.name, COALESCE(runtime.namespace, '') AS namespace,
	       asset.id AS asset_id, coin.symbol, asset.decimals,
	       asset.standard IN ('native', 'evm_erc20', 'tron_trc20', 'solana_spl', 'xrpl_issued') AS payable,
	       asset.standard = 'native' AS native, native.id AS native_asset_id, native.decimals AS native_decimals,
	       custody.position, custody.block_hash, custody.read_at, custody.source,
	       custody.treasury_balance::text AS treasury_balance, custody.staked_balance::text AS staked_balance,
	       custody.unsettled_reason,
	       custody.treasury_counted::text AS treasury_counted,
	       trim_scale(COALESCE((
	           WITH ours AS MATERIALIZED (
	               SELECT DISTINCT CASE WHEN fold.lowered THEN lower(ours.address) ELSE ours.address END AS address
	                 FROM wallets AS ours WHERE ours.meta_id = meta.id AND ours."index" <> 0)
	           -- Each address's kept custody by key alone (OFFSET 0): joined, stale statistics hash every address of the
	           -- network. Less what they gained above the reading: each event's effects by its key alone, summed per
	           -- address, each address found in ours by its index (joined, stale statistics scan ours once per effect).
	           SELECT COALESCE(sum(balance.confirmed), 0) - ` + movedAbove(`mine."index" <> 0`) + `
	             FROM ours
	            CROSS JOIN LATERAL (
	                  SELECT balance.confirmed FROM chain_address_balances AS balance
	                   WHERE balance.blockchain_id = meta.blockchain_id AND balance.chain_asset_id = asset.id
	                     AND balance.address = ours.address
	                  OFFSET 0) AS balance), 0)
	        + COALESCE((
	           SELECT sum(gap.delta) FROM deposit_gap_incidents AS gap
	            WHERE gap.blockchain_id = meta.blockchain_id AND gap.chain_asset_id = asset.id
	              AND gap.status = 'credited' AND gap.position <= custody.position), 0))::text AS deposits,
	       trim_scale(` + movedAbove(`TRUE`) + `)::text AS moved_above,
	       NOT EXISTS (
	           SELECT 1 FROM deposit_wallets AS deposit
	            WHERE deposit.blockchain_id = meta.blockchain_id AND deposit.status = 'active'
	              AND deposit.history_sync_status <> 'completed') AS deposits_complete,
	       (SELECT max(pin.position) FROM treasury_counts AS pin
	         WHERE pin.blockchain_id = asset.blockchain_id AND pin.chain_asset_id = asset.id) AS pin,
	       COALESCE(status.counted, FALSE) AS funding_counted, status.reason AS funding_reason, status.counted_since,
	       latest.position AS last_position, latest.created_at AS last_at, latest.created_by AS last_by,
	       latest.gap::text AS last_amount,
	       (COALESCE((
	           SELECT sum(balance.posted)
	             FROM project_asset_accounts AS account
	             JOIN project_asset_account_balances AS balance ON balance.project_asset_account_id = account.id
	            WHERE account.chain_asset_id = asset.id AND account.status = 'active'), 0)
	        - COALESCE((
	           SELECT sum(hold.amount)
	             FROM project_asset_accounts AS account
	             JOIN active_project_asset_holds AS hold ON hold.project_asset_account_id = account.id
	            WHERE account.chain_asset_id = asset.id), 0))::text AS ledger_available,
	       COALESCE((
	           SELECT sum(hold.amount) FROM withdrawal_reservations AS hold
	             JOIN withdrawals AS holder ON holder.id = hold.withdrawal_id
	            WHERE hold.chain_asset_id = asset.id AND hold.status = 'active'
	              AND ` + treasuryPaysHold("holder", "runtime.namespace") + `), 0)::text AS held,
	       (CASE
	            -- The gates read the chain now: the reading, less what the ledger took from the treasury above it.
	            WHEN runtime.namespace = 'xrpl' AND asset.standard = 'native' THEN (
	                SELECT xrpl_account_spendable_drops(reserve.blockchain_id, reserve.account_address)::numeric
	                       / power(10::numeric, asset.decimals) + ` + takenAbove("reserve.observed_ledger") + `
	                  FROM xrpl_account_reserves AS reserve
	                 WHERE reserve.blockchain_id = asset.blockchain_id AND reserve.account_address = signer.main_address)
	            -- A line refused for anything but its balance, such as the issuer's freeze, sends nothing.
	            WHEN runtime.namespace = 'xrpl' THEN (
	                SELECT CASE WHEN xrpl_trust_line_refusal(line.blockchain_id, line.account_address,
	                                     line.chain_asset_id, 1, 'send') <> 'trust_line_balance_is_insufficient'
	                            THEN 0
	                            ELSE line.balance + ` + takenAbove("line.observed_ledger") + ` END
	                  FROM xrpl_trust_lines AS line
	                 WHERE line.blockchain_id = asset.blockchain_id AND line.account_address = signer.main_address
	                   AND line.chain_asset_id = asset.id)
	            -- Solana's pays a token from its associated account alone, which no reading records.
	            WHEN runtime.namespace IN ('tron', 'solana', 'eip155') AND asset.standard <> 'solana_spl' THEN
	                custody.treasury_balance + ` + takenAbove("custody.position") + `
	        END)::text AS gate_treasury,
	       -- The node refused this asset's last payout, or a token the treasury's own transfer: it sends nothing.
	       (SELECT refusal.refused_at FROM treasury_transfer_refusals AS refusal
	         WHERE refusal.blockchain_id = asset.blockchain_id AND refusal.chain_asset_id = asset.id) AS refused_at,
	       asset.standard IN ('evm_erc20', 'tron_trc20') AS token,
	       (asset.standard = 'xrpl_issued' AND asset.identity ->> 'issuer' = signer.main_address) AS unlimited,
	       public.canonical_checkpoint_admits_spend(meta.blockchain_id,
	           ` + sqlfrag.LatestActivatedAllowlistRevision("meta.blockchain_id") + `) AS scanner_admits,
	       (SELECT public.recovery_hold_open()) AS recovery_held
	  FROM wallet_meta AS meta
	  JOIN blockchains AS chain ON chain.id = meta.blockchain_id
	  LEFT JOIN chain_runtime_identities AS runtime ON runtime.blockchain_id = meta.blockchain_id
	  -- EVM effects store addresses lowercase; the wallets keep their EIP-55 spelling.
	  CROSS JOIN LATERAL (SELECT COALESCE(runtime.namespace = 'eip155', false) AS lowered) AS fold
	  LEFT JOIN chain_signer_bindings AS signer ON signer.blockchain_id = meta.blockchain_id
	  JOIN chain_assets AS asset ON asset.blockchain_id = meta.blockchain_id
	  JOIN coins AS coin ON coin.id = asset.coin_id
	  LEFT JOIN chain_asset_states AS state
	    ON state.chain_asset_id = asset.id AND state.blockchain_id = asset.blockchain_id
	  LEFT JOIN chain_assets AS native ON native.blockchain_id = meta.blockchain_id AND native.standard = 'native'
	  LEFT JOIN treasury_custody AS custody
	    ON custody.blockchain_id = asset.blockchain_id AND custody.chain_asset_id = asset.id
	  LEFT JOIN treasury_funding_status AS status
	    ON status.blockchain_id = asset.blockchain_id AND status.chain_asset_id = asset.id
	  LEFT JOIN LATERAL (
	      SELECT count.position, count.created_at, count.created_by, count.gap
	        FROM treasury_counts AS count
	       WHERE count.blockchain_id = asset.blockchain_id AND count.chain_asset_id = asset.id
	       ORDER BY count.position DESC
	       LIMIT 1) AS latest ON TRUE
	 WHERE state.state = 'active' OR custody.chain_asset_id IS NOT NULL
	    OR EXISTS (SELECT 1 FROM project_asset_accounts AS account WHERE account.chain_asset_id = asset.id)
	 ORDER BY chain.name, meta.blockchain_id, asset.standard <> 'native', coin.symbol, asset.asset_key`

// The family dispatch point (R6) for whose money a hold is, as each payout lane's gate counts it: a sweep's holds are
// its deposit address's to pay, except on Solana, where the treasury signs every sweep as fee payer.
func treasuryPaysHold(holder, namespace string) string {
	return `(` + holder + `.source_address IS NULL OR ` + namespace + ` = 'solana')`
}

// What our addresses that mine names gained by confirmed movements above the reading: each event's effects by its key
// alone, summed per address, each address found in ours by its index (joined, stale statistics scan ours once per
// effect).
func movedAbove(mine string) string {
	return `COALESCE((
	                      SELECT sum(moved.amount)
	                        FROM (SELECT effect.address, sum(effect.amount) AS amount
	                                FROM chain_events AS event
	                               CROSS JOIN LATERAL (
	                                     SELECT effect.amount, effect.address, effect.blockchain_id, effect.chain_asset_id,
	                                            effect.kind
	                                       FROM chain_effects AS effect WHERE effect.event_id = event.id
	                                     OFFSET 0) AS effect
	                               WHERE event.blockchain_id = meta.blockchain_id AND event.block_position > custody.position
	                                 AND event.status = 'canonical' AND event.finality IN ('confirmed', 'finalized')
	                                 AND effect.blockchain_id = event.blockchain_id AND effect.chain_asset_id = asset.id
	                                 AND effect.kind IN ('balance_delta', 'fee')
	                               GROUP BY effect.address) AS moved
	                       WHERE EXISTS (
	                                 SELECT 1
	                                   FROM (SELECT mine."index" FROM wallets AS mine
	                                          WHERE mine.meta_id = meta.id AND mine.address = moved.address
	                                         OFFSET 0) AS mine
	                                  WHERE ` + mine + ` AND NOT fold.lowered)
	                          OR EXISTS (
	                                 SELECT 1
	                                   FROM (SELECT mine."index", mine.meta_id FROM wallets AS mine
	                                          WHERE lower(mine.address) = moved.address
	                                         OFFSET 0) AS mine
	                                  WHERE mine.meta_id = meta.id AND ` + mine + ` AND fold.lowered)), 0)`
}

// What the ledger took from the asset's treasury above a reading at position: the reading cannot show it yet.
func takenAbove(position string) string {
	return `LEAST(0, COALESCE((
	                    SELECT sum(posted.amount)
	                      FROM (` + treasuryPostingsAbove("asset.blockchain_id", "asset.id", treasuryAddress, position) +
		`) AS posted), 0))`
}

// The coins the Bitcoin gate would select, largest first. Each creator by key alone (OFFSET 0), as the selection reads
// it: a young network's statistics read every transaction of the network once per coin. The treasury's address first,
// so the coins come in idx_bitcoin_utxos_address's order: joined after, every coin of the network was read and sorted.
const bitcoinCoinsSQL = `
	SELECT coin.amount_sat
	  FROM (SELECT custody.blockchain_id, custody.main_address FROM chain_signer_bindings AS custody
	         WHERE custody.blockchain_id = ?) AS custody
	 CROSS JOIN LATERAL (
	       SELECT coin.amount_sat, coin.id
	         FROM bitcoin_utxos AS coin
	        CROSS JOIN LATERAL (
	              SELECT creator.blockchain_id, creator.state FROM chain_transactions AS creator
	               WHERE creator.id = coin.chain_transaction_id
	              OFFSET 0) AS creator
	        WHERE coin.blockchain_id = custody.blockchain_id AND coin.address = custody.main_address
	          AND coin.status = 'available'
	          AND creator.blockchain_id = coin.blockchain_id AND creator.state <> 'reverted' AND ` + bitcoinutxo.MatureCoin + `
	        ORDER BY coin.amount_sat DESC, coin.id
	        LIMIT ?) AS coin
	 ORDER BY coin.amount_sat DESC, coin.id`

// Every treasury's custody against the ledger. A network without a ceiling pays nothing.
func Overview(
	ctx context.Context, db *gorm.DB, ceilings map[uuid.UUID]PayoutCeiling,
) ([]NetworkOverview, error) {
	var rows []overviewRow
	// JIT off: young statistics price this plan past the JIT thresholds, and compiling it took 3.2 s of a 30 ms read.
	if err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`SET LOCAL jit = off`).Error; err != nil {
			return err
		}
		return tx.Raw(overviewSQL).Scan(&rows).Error
	}); err != nil {
		return nil, fmt.Errorf("read the treasuries: %w", err)
	}
	networks := make([]NetworkOverview, 0)
	ledgers := map[uuid.UUID]map[uuid.UUID]repositories.ExternalProjectBalanceRecord{}
	coins := map[uuid.UUID][]int64{}
	natives := map[uuid.UUID]overviewRow{}
	for _, row := range rows {
		if row.Native {
			natives[row.NetworkID] = row
		}
	}
	for _, row := range rows {
		if len(networks) == 0 || networks[len(networks)-1].NetworkID != row.NetworkID {
			networks = append(networks, NetworkOverview{NetworkID: row.NetworkID, Name: row.Name, Assets: []AssetOverview{}})
			if row.Namespace != "" {
				networks[len(networks)-1].Namespace = &row.Namespace
			}
			records, err := repositories.ProjectBalances(ctx, db, row.NetworkID)
			if err != nil {
				return nil, err
			}
			ledgers[row.NetworkID] = map[uuid.UUID]repositories.ExternalProjectBalanceRecord{}
			for _, record := range records {
				ledgers[row.NetworkID][record.ChainAssetID] = record
			}
			if ceiling, ok := ceilings[row.NetworkID]; ok && row.Namespace == "bip122" {
				var sats []int64
				if err := db.WithContext(ctx).Raw(bitcoinCoinsSQL, row.NetworkID, ceiling.MaxInputs).
					Scan(&sats).Error; err != nil {
					return nil, fmt.Errorf("read the Bitcoin treasury's coins: %w", err)
				}
				coins[row.NetworkID] = sats
			}
		}
		asset, err := assetOverview(row)
		if err != nil {
			return nil, err
		}
		record := ledgers[row.NetworkID][row.AssetID]
		asset.Ledger = Ledger{
			Confirmed: record.Confirmed.String(), Held: record.Held.String(), Available: record.Available.String(),
		}
		if ceiling, ok := ceilings[row.NetworkID]; ok {
			payable, err := payableFor(row, natives[row.NetworkID], ceiling, coins[row.NetworkID])
			if err != nil {
				return nil, err
			}
			asset.Payable = payable.String()
		}
		networks[len(networks)-1].Assets = append(networks[len(networks)-1].Assets, asset)
	}
	return networks, nil
}

func assetOverview(row overviewRow) (AssetOverview, error) {
	asset := AssetOverview{
		AssetID: row.AssetID, Symbol: row.Symbol, Decimals: row.Decimals, GapState: GapNotRead, Payable: "0",
		Funding: Funding{Automatic: row.FundingCounted, Reason: row.FundingReason, CountedSince: row.CountedSince},
	}
	if row.LastPosition != nil && row.LastAt != nil && row.LastBy != nil && row.LastAmount != nil {
		asset.Funding.LastCount = &LastCount{
			Position: *row.LastPosition, At: *row.LastAt, By: *row.LastBy, Amount: trimmed(*row.LastAmount),
		}
	}
	// An ERC-20's or TRC-20's row is its refusal of the treasury; any other asset's is its node's dry run.
	if row.RefusedAt != nil {
		asset.TransferRefusal = &TransferRefusal{Code: NodeRefusesTransfer, Since: *row.RefusedAt}
		if row.Token {
			asset.TransferRefusal.Code = TokenRefusesTreasury
		}
	}
	if row.Position == nil || row.TreasuryBalance == nil || row.ReadAt == nil || row.Source == nil {
		return asset, nil
	}
	treasury, err := decimal.NewFromString(*row.TreasuryBalance)
	if err != nil {
		return asset, fmt.Errorf("read the treasury's %s: %w", row.Symbol, err)
	}
	deposits, err := decimal.NewFromString(row.Deposits)
	if err != nil {
		return asset, fmt.Errorf("read the deposits of %s: %w", row.Symbol, err)
	}
	moved, err := decimal.NewFromString(row.MovedAbove)
	if err != nil {
		return asset, fmt.Errorf("read what moved above the reading of %s: %w", row.Symbol, err)
	}
	asset.Custody = &Custody{
		Amount: treasury.Add(deposits).String(), Treasury: treasury.String(), Deposits: deposits.String(),
		DepositsComplete: row.DepositsComplete, Position: *row.Position, BlockHash: row.BlockHash,
		ReadAt: *row.ReadAt, Source: *row.Source,
	}
	if !moved.IsZero() {
		verifying := treasury.Add(deposits).Add(moved).String()
		asset.Custody.Verifying = &verifying
	}
	if row.StakedBalance != nil {
		staked := trimmed(*row.StakedBalance)
		asset.Custody.Staked = &staked
	}
	// The schema keeps both NULL until the worker evaluates the reading.
	reason := ""
	switch {
	case row.UnsettledReason != nil:
		reason = *row.UnsettledReason
	case row.TreasuryCounted == nil:
		reason = ReasonEvaluating
	}
	if reason == "" {
		counted, err := decimal.NewFromString(*row.TreasuryCounted)
		if err != nil {
			return asset, fmt.Errorf("read the ledger's %s: %w", row.Symbol, err)
		}
		gap := treasury.Sub(counted)
		// A Count already pinned this reading; a ledger above the chain stays an alarm.
		if row.Pin != nil && *row.Pin >= *row.Position && gap.IsPositive() {
			reason = ReasonAwaitingNewReading
		} else {
			countedText, gapText := counted.String(), gap.String()
			asset.Counted, asset.Gap = &countedText, &gapText
			switch {
			case gap.IsNegative():
				asset.GapState = GapNegative
			case gap.IsZero():
				asset.GapState = GapNone
			default:
				asset.GapState = GapCountable
			}
			return asset, nil
		}
	}
	asset.GapState, asset.NotSettledReason = GapNotSettled, &reason
	return asset, nil
}

func payableFor(row, native overviewRow, ceiling PayoutCeiling, coins []int64) (decimal.Decimal, error) {
	in := PayableInputs{
		Namespace: row.Namespace, Payable: row.Payable, Native: row.Native, Ceiling: &ceiling,
		Unlimited: row.Unlimited, Coins: coins,
	}
	if native.NativeDecimals == nil || row.RefusedAt != nil || !row.ScannerAdmits || row.RecoveryHeld {
		return decimal.Zero, nil
	}
	in.NativeDecimals = *native.NativeDecimals
	var err error
	if in.Ledger, err = decimal.NewFromString(row.LedgerAvailable); err != nil {
		return decimal.Zero, fmt.Errorf("read the ledger's available %s: %w", row.Symbol, err)
	}
	if in.Held, err = decimal.NewFromString(row.Held); err != nil {
		return decimal.Zero, fmt.Errorf("read the holds on %s: %w", row.Symbol, err)
	}
	if in.NativeLedger, err = decimal.NewFromString(native.LedgerAvailable); err != nil {
		return decimal.Zero, fmt.Errorf("read the ledger's available native asset: %w", err)
	}
	if in.NativeHeld, err = decimal.NewFromString(native.Held); err != nil {
		return decimal.Zero, fmt.Errorf("read the holds on the native asset: %w", err)
	}
	if row.GateTreasury != nil {
		value, err := decimal.NewFromString(*row.GateTreasury)
		if err != nil {
			return decimal.Zero, fmt.Errorf("read the treasury's %s: %w", row.Symbol, err)
		}
		in.Treasury = &value
	}
	if native.GateTreasury != nil {
		value, err := decimal.NewFromString(*native.GateTreasury)
		if err != nil {
			return decimal.Zero, fmt.Errorf("read the treasury's native asset: %w", err)
		}
		in.NativeTreasury = &value
	}
	return Payable(in), nil
}

func trimmed(value string) string {
	amount, err := decimal.NewFromString(value)
	if err != nil {
		return value
	}
	return amount.String()
}
