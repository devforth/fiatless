package ops

import (
	"context"
	"fmt"
	"math/big"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A sweep, a gas top-up, a Bitcoin consolidation or a held payment on its way to the address its shop named (kind), in
// its asset's units; the fee in the network's coin.
type Sweep struct {
	ID                 uuid.UUID  `gorm:"column:id" json:"id"`
	NetworkID          uuid.UUID  `gorm:"column:blockchain_id" json:"network_id"`
	Kind               string     `gorm:"column:kind" json:"kind"`
	ChainAssetID       uuid.UUID  `gorm:"column:chain_asset_id" json:"asset_id"`
	AssetKey           string     `gorm:"column:asset_key" json:"asset_key"`
	Symbol             string     `gorm:"column:symbol" json:"symbol"`
	SourceAddress      *string    `gorm:"column:source_address" json:"source_address"`
	DestinationAddress string     `gorm:"column:destination_address" json:"destination_address"`
	Amount             *string    `gorm:"column:amount" json:"amount"`
	Fee                *string    `gorm:"column:fee" json:"fee"`
	Status             string     `gorm:"column:status" json:"status"`
	TxHash             *string    `gorm:"column:tx_hash" json:"tx_hash"`
	FailureCode        *string    `gorm:"column:failure_code" json:"failure_code"`
	WaitingCode        *string    `gorm:"column:waiting_code" json:"waiting_code"`
	AfterWithdrawalID  *uuid.UUID `gorm:"column:after_withdrawal_id" json:"after_withdrawal_id"`
	CreatedAt          time.Time  `gorm:"column:created_at" json:"created_at"`
	CompletedAt        *time.Time `gorm:"column:completed_at" json:"completed_at"`
}

// heldPaymentKind names a move that takes a held payment to an address: it is no sweep, though a sweep's lane sends it.
const heldPaymentKind = "held_payment"

type SweepAsset struct {
	ID                 uuid.UUID `gorm:"column:id" json:"id"`
	AssetKey           string    `gorm:"column:asset_key" json:"asset_key"`
	Standard           string    `gorm:"column:standard" json:"standard"`
	Symbol             string    `gorm:"column:symbol" json:"symbol"`
	Name               string    `gorm:"column:name" json:"name"`
	State              string    `gorm:"column:state" json:"state"`
	SweepEnabled       bool      `gorm:"column:sweep_enabled" json:"sweep_enabled"`
	MinimumSweepAmount *string   `gorm:"column:minimum_sweep_amount" json:"minimum_sweep_amount"`
	RetainAmount       *string   `gorm:"column:retain_amount" json:"retain_amount"`
	// "set" by a person, "default" by the network, null with no minimum.
	Source *string `gorm:"column:source" json:"source"`
	// A person stopped its sweeping: the network's default leaves it alone.
	Declined  bool      `gorm:"column:declined" json:"declined"`
	UpdatedAt time.Time `gorm:"column:updated_at" json:"updated_at"`
}

// A network's Auto sweep, its pace, and its newest confirmed sweep or consolidation run.
type SweepState struct {
	AutoSweep       bool       `gorm:"column:auto_sweep"`
	IntervalMinutes *int64     `gorm:"column:interval_minutes"`
	LastSweepAt     *time.Time `gorm:"column:last_sweep_at"`
}

func NetworkExists(ctx context.Context, db *gorm.DB, networkID uuid.UUID) (bool, error) {
	var count int64
	if err := db.WithContext(ctx).Raw(`SELECT count(*) FROM blockchains WHERE id = ?`, networkID).
		Scan(&count).Error; err != nil {
		return false, err
	}
	return count == 1, nil
}

// The network's Bitcoin consolidation run still open after Sweep now.
func OpenConsolidations(ctx context.Context, db *gorm.DB, networkID uuid.UUID) ([]uuid.UUID, error) {
	var open []uuid.UUID
	err := db.WithContext(ctx).Raw(`
		SELECT id FROM bitcoin_sweep_runs
		 WHERE blockchain_id = ? AND status IN ('queued', 'signing', 'broadcast') AND payment_hold_id IS NULL`,
		networkID).Scan(&open).Error
	return open, err
}

// The network's newest sweeps and gas top-ups, newest first.
func ReadSweeps(ctx context.Context, db *gorm.DB, networkID uuid.UUID, limit int) ([]Sweep, error) {
	sweeps := make([]Sweep, 0)
	// A queued sweep waits on its gas top-up while its lane's claim does (outbound.ToppedUp), a Tron or EVM top-up on
	// the treasury's funds as its lane last read them, else on its last recorded wait, a code. The page's rows only,
	// each landed transaction and top-up read by its key.
	err := db.WithContext(ctx).Raw(`
		SELECT move.id, move.blockchain_id,
		       CASE WHEN move.payment_hold_id IS NULL THEN move.kind ELSE '`+heldPaymentKind+`' END AS kind,
		       move.chain_asset_id, asset.asset_key,
		       COALESCE(coin.symbol, '') AS symbol, move.source_address, move.destination_address,
		       move.amount::text AS amount,
		       (SELECT landed.fee::text FROM chain_transactions AS landed WHERE landed.id = move.chain_transaction_id)
		           AS fee,
		       move.status, move.tx_hash, move.failure_code,
		       CASE WHEN move.status = 'queued' THEN
		            CASE WHEN NOT `+outbound.ToppedUp("move")+` THEN 'gas_top_up'
		                 WHEN `+sqlfrag.TreasuryShort("move")+` THEN '`+models.WithdrawalHeldBackFunds+`'
		                 ELSE move.last_error END
		       END AS waiting_code,
		       move.after_withdrawal_id, move.created_at, move.completed_at
		  FROM (SELECT * FROM withdrawals
		         WHERE blockchain_id = ? AND kind <> 'payout'
		         ORDER BY created_at DESC, id DESC
		         LIMIT ?) AS move
		  JOIN chain_assets AS asset ON asset.id = move.chain_asset_id
		  LEFT JOIN coins AS coin ON coin.id = asset.coin_id
		 ORDER BY move.created_at DESC, move.id DESC`, networkID, limit).Scan(&sweeps).Error
	return sweeps, err
}

// Bitcoin's runs, each with its newest signed version's amount, fee and transaction once it has one.
// shortcut: no listing index, as a run opens per open interval and per held payment sent away; add one if those are many.
func ReadConsolidations(ctx context.Context, db *gorm.DB, networkID uuid.UUID, limit int) ([]Sweep, error) {
	var runs []struct {
		Sweep
		TreasurySat *int64 `gorm:"column:treasury_sat"`
		FeeSat      *int64 `gorm:"column:fee_sat"`
	}
	if err := db.WithContext(ctx).Raw(`
		SELECT run.id, run.blockchain_id,
		       CASE WHEN run.payment_hold_id IS NULL THEN 'consolidation' ELSE '`+heldPaymentKind+`' END AS kind,
		       run.chain_asset_id, asset.asset_key,
		       COALESCE(coin.symbol, '') AS symbol, run.treasury_address AS destination_address,
		       signed.treasury_sat, signed.fee_sat, run.status, signed.txid AS tx_hash, run.failure_code,
		       run.created_at, CASE WHEN run.status IN ('confirmed', 'failed') THEN run.updated_at END AS completed_at
		  FROM bitcoin_sweep_runs AS run
		  JOIN chain_assets AS asset ON asset.id = run.chain_asset_id
		  LEFT JOIN coins AS coin ON coin.id = asset.coin_id
		  LEFT JOIN LATERAL (
		        SELECT intent.treasury_sat, intent.fee_sat, intent.txid FROM bitcoin_sweep_intents AS intent
		         WHERE intent.run_id = run.id ORDER BY intent.created_at DESC LIMIT 1) AS signed ON TRUE
		 WHERE run.blockchain_id = ?
		 ORDER BY run.created_at DESC, run.id DESC
		 LIMIT ?`, networkID, limit).Scan(&runs).Error; err != nil {
		return nil, err
	}
	sweeps := make([]Sweep, 0, len(runs))
	for _, run := range runs {
		run.Amount, run.Fee = satoshis(run.TreasurySat), satoshis(run.FeeSat)
		sweeps = append(sweeps, run.Sweep)
	}
	return sweeps, nil
}

func satoshis(sat *int64) *string {
	if sat == nil {
		return nil
	}
	amount, err := ledger.ExactAmountFromAtomic(big.NewInt(*sat), 8)
	if err != nil {
		return nil
	}
	text := amount.String()
	return &text
}

// The network's assets with their sweep policies, natives first.
func ReadSweepAssets(ctx context.Context, db *gorm.DB, networkID uuid.UUID) ([]SweepAsset, error) {
	assets := make([]SweepAsset, 0)
	err := db.WithContext(ctx).Raw(`
		SELECT asset.id, asset.asset_key, asset.standard, coin.symbol, coin.name,
		       asset.state, COALESCE(policy.enabled AND asset.state = 'active', false) AS sweep_enabled,
		       asset.updated_at,
		       policy.minimum_sweep_amount::text AS minimum_sweep_amount,
		       policy.retain_amount::text AS retain_amount,
		       CASE WHEN policy.changed_by = ? THEN 'default' WHEN policy.changed_by IS NOT NULL THEN 'set' END
		           AS source,
		       COALESCE(NOT policy.enabled, false) AS declined
		  FROM chain_assets AS asset
		  JOIN coins AS coin ON coin.id = asset.coin_id
		  LEFT JOIN chain_sweep_policies AS policy ON policy.chain_asset_id = asset.id
		 WHERE asset.blockchain_id = ?
		 ORDER BY (asset.standard <> 'native'), coin.symbol, asset.asset_key
	`, AutoSweepOperator, networkID).Scan(&assets).Error
	return assets, err
}

// The newest confirmed sweep into the treasury, by idx_withdrawals_last_sweep, or confirmed run: a network runs one into
// it at a time.
func ReadSweepState(ctx context.Context, db *gorm.DB, networkID uuid.UUID) (SweepState, error) {
	var state SweepState
	err := db.WithContext(ctx).Raw(`
		SELECT NOT EXISTS (
		           SELECT 1 FROM chain_sweep_switches WHERE blockchain_id = ? AND NOT enabled) AS auto_sweep,
		       (SELECT interval_minutes FROM chain_sweep_switches WHERE blockchain_id = ?) AS interval_minutes,
		       GREATEST(
		           (SELECT sweep.completed_at FROM withdrawals AS sweep
		             WHERE sweep.blockchain_id = ? AND sweep.kind = 'sweep' AND sweep.status = 'confirmed'
		               AND sweep.payment_hold_id IS NULL
		             ORDER BY sweep.completed_at DESC LIMIT 1),
		           (SELECT run.updated_at FROM bitcoin_sweep_runs AS run
		             WHERE run.blockchain_id = ? AND run.status = 'confirmed' AND run.payment_hold_id IS NULL
		             ORDER BY run.updated_at DESC LIMIT 1)) AS last_sweep_at
	`, networkID, networkID, networkID, networkID).Scan(&state).Error
	return state, err
}

// Nil is the lane's own tick.
func ReadSweepInterval(ctx context.Context, db *gorm.DB, networkID uuid.UUID) (*int64, error) {
	var rows []struct {
		IntervalMinutes *int64 `gorm:"column:interval_minutes"`
	}
	if err := db.WithContext(ctx).Raw(`SELECT interval_minutes FROM chain_sweep_switches WHERE blockchain_id = ?`,
		networkID).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("read the network's auto sweep interval: %w", err)
	}
	if len(rows) == 0 {
		return nil, nil
	}
	return rows[0].IntervalMinutes, nil
}
