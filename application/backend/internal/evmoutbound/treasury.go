package evmoutbound

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/applog"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"
	"github.com/devforth/fiatless/application/backend/internal/treasurycustody"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Signing past the treasury's balance is refused by the node or reverts on chain and burns the fee.
const treasuryHeldBackCode = "treasury_funds_insufficient"

type treasuryBalance struct {
	blockchainID uuid.UUID
	atomic       *big.Int
	// The network's fee ceiling: no estimate the lane signs can hold more.
	maximumFee *big.Int
}

// The worker's pre-claim read of every due network's treasury, by chain asset.
type treasuryReading map[uuid.UUID]treasuryBalance

// Any fee the reservation holds is at least one wei; the real one is priced after the claim.
var ledgerFee = big.NewInt(1)

// The ledger may cover it but the treasury cannot with the fee ceiling. Unread cannot fund; no other payout is in
// flight to subtract.
func treasuryHeldBack(reading treasuryReading) string {
	return fmt.Sprintf(`EXISTS (
	SELECT 1
	  FROM chain_assets AS asset
	  JOIN chain_assets AS native
	    ON native.blockchain_id = candidate.blockchain_id AND native.standard = 'native'
	  LEFT JOIN (VALUES %[1]s) AS funds(chain_asset_id, atomic, fee) ON funds.chain_asset_id = asset.id
	  LEFT JOIN (VALUES %[1]s) AS gas(chain_asset_id, atomic, fee) ON gas.chain_asset_id = native.id
	 WHERE asset.id = candidate.chain_asset_id
	   AND %[2]s
	   AND NOT COALESCE(
	       gas.atomic >= gas.fee + CASE WHEN asset.id = native.id
	                                   THEN candidate.amount * power(10::numeric, asset.decimals)
	                                   ELSE 0 END
	       AND (asset.id = native.id OR
	            funds.atomic >= candidate.amount * power(10::numeric, asset.decimals)),
	       FALSE))`,
		treasuryValues(reading), outbound.LedgerCovers(ledgerFee))
}

// Before the node: it cannot estimate what the treasury cannot fund, and the ledger's refusal names itself.
func (s *Store) checkLedger(ctx context.Context, lease Lease) error {
	return outbound.CheckLedger(s.db.WithContext(ctx), lease.WithdrawalID, ledgerFee)
}

// Node-read numbers and database ids only, never input; sorted so one reading is one statement.
func treasuryValues(reading treasuryReading) string {
	rows := make([]string, 0, len(reading)+1)
	for assetID, balance := range reading {
		rows = append(rows, fmt.Sprintf("('%s'::uuid, %s::numeric, %s::numeric)",
			assetID, balance.atomic, balance.maximumFee))
	}
	sort.Strings(rows)
	return strings.Join(append([]string{"(NULL::uuid, NULL::numeric, NULL::numeric)"}, rows...), ", ")
}

func (reading treasuryReading) drop(networkID uuid.UUID) {
	for assetID, balance := range reading {
		if balance.blockchainID == networkID {
			delete(reading, assetID)
		}
	}
}

func (reading treasuryReading) ids() (networkIDs, assetIDs []uuid.UUID) {
	seen := make(map[uuid.UUID]bool)
	for assetID, balance := range reading {
		assetIDs = append(assetIDs, assetID)
		if !seen[balance.blockchainID] {
			seen[balance.blockchainID] = true
			networkIDs = append(networkIDs, balance.blockchainID)
		}
	}
	return networkIDs, assetIDs
}

// A gate, not a spend: the claim spends an attempt, so a payout the treasury cannot fund waits unclaimed.
func (s *Store) claimFundable(
	ctx context.Context, owner string, leaseDuration time.Duration,
	networkIDs []uuid.UUID, reading treasuryReading,
) (*Execution, error) {
	return s.claim(ctx, owner, leaseDuration, networkIDs, false, `
				   AND NOT EXISTS (
					SELECT 1 FROM withdrawals AS candidate
					 WHERE candidate.id = withdrawal.id AND `+treasuryHeldBack(reading)+`)`)
}

// A due payout the claim left: an operator's hold on payout sends, or an outflow that already paid it, is named at
// INFO, as the other lanes name them.
func (s *Store) namePayoutSendHold(ctx context.Context) {
	var repeated []uuid.UUID
	if err := s.db.WithContext(ctx).Raw(`
		SELECT DISTINCT withdrawal.blockchain_id FROM withdrawals AS withdrawal
		  JOIN chain_runtime_identities AS runtime
		    ON runtime.blockchain_id = withdrawal.blockchain_id AND runtime.namespace = 'eip155'
		 WHERE withdrawal.status = 'queued' AND withdrawal.next_attempt_at <= clock_timestamp()
		   AND withdrawal.attempt_count < withdrawal.max_attempts
		   AND NOT ` + outbound.NoRepeatHold("withdrawal")).Scan(&repeated).Error; err != nil {
		applog.L().Warn("could not read what holds a payout back", "lane", "evm", "error", err)
	}
	for _, network := range repeated {
		applog.L().Info(outbound.RepeatHoldWaiting, "lane", "evm", "network_id", network)
	}
	var held bool
	if err := s.db.WithContext(ctx).Raw(`SELECT NOT ` + sqlfrag.NoPayoutSendHold).Scan(&held).Error; err != nil || !held {
		return
	}
	applog.L().Info("a payout waits for an operator's hold on payout sends; switching Hold sends off on the "+
		"console's Payouts page ends it (https://devforth.github.io/fiatless/operate/run/backups-and-recovery#holding-payout-sends-for-a-planned-backup)",
		"lane", "evm")
}

// Names why a payout waits: an unclaimed row records nothing on its own. Only assets this reading saw.
func (s *Store) markTreasuryHeldBack(ctx context.Context, reading treasuryReading) error {
	networkIDs, assetIDs := reading.ids()
	if err := s.db.WithContext(ctx).Exec(`
		UPDATE withdrawals AS candidate
		   SET last_error = ?, last_error_at = clock_timestamp(), updated_at = clock_timestamp()
		 WHERE candidate.blockchain_id IN ?
		   AND candidate.chain_asset_id IN ?
		   AND candidate.status = 'queued' AND candidate.kind <> 'sweep'
		   AND candidate.last_error IS DISTINCT FROM ?
		   AND `+treasuryHeldBack(reading),
		treasuryHeldBackCode, networkIDs, assetIDs, treasuryHeldBackCode).Error; err != nil {
		return fmt.Errorf("record the EVM payouts waiting on the treasury: %w", err)
	}
	return nil
}

type treasuryAsset struct {
	BlockchainID uuid.UUID `gorm:"column:blockchain_id"`
	ID           uuid.UUID `gorm:"column:id"`
	Contract     *string   `gorm:"column:contract"`
	Treasury     string    `gorm:"column:treasury"`
	// The scanner's newest canonical block: every settled payout is already in its state.
	BlockHash string `gorm:"column:block_hash"`
}

// The assets a due payout needs read, native first and always, on networks the claim could serve.
func (s *Store) dueTreasuryAssets(ctx context.Context, networkIDs []uuid.UUID) ([]treasuryAsset, error) {
	var assets []treasuryAsset
	if err := s.db.WithContext(ctx).Raw(`
		SELECT DISTINCT withdrawal.blockchain_id, asset.id,
		       asset.identity ->> 'contract_address' AS contract, asset.standard <> 'native' AS token,
		       lower(signer.main_address) AS treasury, checkpoint.last_block_hash AS block_hash
		  FROM withdrawals AS withdrawal
		  JOIN chain_assets AS asset
		    ON asset.blockchain_id = withdrawal.blockchain_id
		   AND (asset.id = withdrawal.chain_asset_id OR asset.standard = 'native')
		  JOIN chain_signer_bindings AS signer ON signer.blockchain_id = withdrawal.blockchain_id
		  JOIN chain_sync_checkpoints AS checkpoint
		    ON checkpoint.blockchain_id = withdrawal.blockchain_id
		   AND checkpoint.stream = 'live:evm:canonical:v1'
		   AND `+sqlfrag.HealthyCheckpoint+`
		 WHERE withdrawal.blockchain_id IN ?
		   AND withdrawal.status = 'queued' AND withdrawal.kind <> 'sweep'
		   AND withdrawal.next_attempt_at <= clock_timestamp()
		   -- A recovery reads behind a spent one too: its last attempt may be the transaction still coming.
		   AND (withdrawal.attempt_count < withdrawal.max_attempts OR (SELECT public.recovery_hold_open()))
		   AND asset.standard IN ('native', 'evm_erc20')
		 ORDER BY withdrawal.blockchain_id, token, asset.id
	`, networkIDs).Scan(&assets).Error; err != nil {
		return nil, fmt.Errorf("look for a due EVM withdrawal: %w", err)
	}
	return assets, nil
}

// A due payout's network whose scanner fails its gate now: the claim's checkpoint join held the payout back.
func (s *Store) dueBehindTheScanner(ctx context.Context, networkIDs []uuid.UUID) (uuid.UUID, bool) {
	var due struct {
		BlockchainID uuid.UUID `gorm:"column:blockchain_id"`
	}
	err := s.db.WithContext(ctx).Raw(`
		SELECT withdrawal.blockchain_id
		  FROM withdrawals AS withdrawal
		  JOIN chain_sync_checkpoints AS checkpoint
		    ON checkpoint.blockchain_id = withdrawal.blockchain_id
		   AND checkpoint.stream = 'live:evm:canonical:v1'
		 WHERE withdrawal.blockchain_id IN ?
		   AND withdrawal.status = 'queued' AND withdrawal.kind <> 'sweep'
		   AND withdrawal.next_attempt_at <= clock_timestamp()
		   AND withdrawal.attempt_count < withdrawal.max_attempts
		   AND NOT COALESCE((`+sqlfrag.HealthyCheckpoint+`), false)
		 LIMIT 1
	`, networkIDs).Scan(&due).Error
	return due.BlockchainID, err == nil && due.BlockchainID != uuid.Nil
}

const (
	// A scanner drain opens past the count for about a second on the lanes' own grid: a lane waits that long, no more.
	MaxScannerWait       = 5 * time.Second
	scannerRetryInterval = 250 * time.Millisecond
)

// Retries a step the scanner refused until deadline; the gate is named at INFO when the wait starts and if it fails.
func (w *Worker) waitOutScanner(
	ctx context.Context, deadline time.Time, refused func() (uuid.UUID, bool), retry func(), attrs ...any,
) {
	networkID, held := refused()
	if !held {
		return
	}
	began := time.Now()
	LogScannerGate(ctx, w.store.db, []uuid.UUID{networkID}, "an EVM payout waits for the scanner inside its tick",
		attrs...)
	for held && time.Until(deadline) >= scannerRetryInterval && pause(ctx, scannerRetryInterval) {
		retry()
		networkID, held = refused()
	}
	if held {
		LogScannerGate(ctx, w.store.db, []uuid.UUID{networkID},
			"an EVM payout gave up waiting for the scanner this tick", append(attrs,
				"waited", time.Since(began).Round(time.Millisecond))...)
	}
}

func pause(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// The first sqlfrag.HealthyCheckpoint clause that fails now; none when every clause holds.
const scannerGateSQL = `CASE
	WHEN COALESCE((` + sqlfrag.HealthyCheckpoint + `), false) THEN 'none'
	WHEN checkpoint.halted_at IS NOT NULL OR checkpoint.halt_reason IS NOT NULL THEN 'halted'
	WHEN checkpoint.scanner_stale IS NOT FALSE THEN 'scanner_stale'
	WHEN NOT COALESCE(public.scanner_lag_within_confirmations(checkpoint.blockchain_id, checkpoint.scanner_lag), false)
	THEN 'scanner_lag'
	WHEN checkpoint.last_error IS NOT NULL THEN 'scanner_error'
	ELSE 'unprovisioned' END`

type scannerGate struct {
	BlockchainID uuid.UUID     `gorm:"column:blockchain_id"`
	Gate         string        `gorm:"column:gate"`
	Lag          sql.NullInt64 `gorm:"column:scanner_lag"`
	Required     int64         `gorm:"column:required"`
	LastError    string        `gorm:"column:last_error"`
}

// Names at INFO what holds the EVM lanes back on each network: the gate, the stored lag and the bound it must stay
// under (the network's count, 1 without one). Held networks log a line each; else one line says none holds.
func LogScannerGate(ctx context.Context, db *gorm.DB, networkIDs []uuid.UUID, message string, attrs ...any) {
	// Detached: a wait the task's deadline ended is still named.
	readContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), outboundPersistenceTimeout)
	defer cancel()
	var gates []scannerGate
	err := db.WithContext(readContext).Raw(`
		SELECT checkpoint.blockchain_id, `+scannerGateSQL+` AS gate, checkpoint.scanner_lag,
		       COALESCE((
		           SELECT policy.required_confirmation_count
		             FROM confirmation_policy_heads AS head
		             JOIN confirmation_policies AS policy
		               ON policy.id = head.policy_id AND policy.version = head.policy_version
		              AND policy.blockchain_id = head.blockchain_id
		            WHERE head.blockchain_id = checkpoint.blockchain_id
		       ), 1) AS required,
		       COALESCE(checkpoint.last_error, '') AS last_error
		  FROM chain_sync_checkpoints AS checkpoint
		 WHERE checkpoint.blockchain_id IN ? AND checkpoint.stream = 'live:evm:canonical:v1'
		 ORDER BY checkpoint.blockchain_id
	`, networkIDs).Scan(&gates).Error
	held := slices.DeleteFunc(slices.Clone(gates), func(gate scannerGate) bool { return gate.Gate == "none" })
	// Every line names its networks: a reader, a test's included, tells each network's lines apart.
	switch {
	case err != nil:
		applog.L().Info(message, append([]any{"network_ids", networkIDs, "gate", "unread", "gate_error", err},
			attrs...)...)
	case len(gates) == 0:
		applog.L().Info(message, append([]any{"network_ids", networkIDs, "gate", "unprovisioned"}, attrs...)...)
	case len(held) == 0 && len(gates) > 1:
		applog.L().Info(message, append([]any{"network_ids", networkIDs, "gate", "none"}, attrs...)...)
	case len(held) == 0:
		held = gates
	}
	for _, gate := range held {
		fields := []any{"network_id", gate.BlockchainID, "gate", gate.Gate, "required", gate.Required}
		if gate.Lag.Valid {
			fields = append(fields, "scanner_lag", gate.Lag.Int64)
		}
		if gate.LastError != "" {
			fields = append(fields, "last_error", gate.LastError)
		}
		applog.L().Info(message, append(fields, attrs...)...)
	}
}

// A network whose native balance cannot be read claims nothing; a token that cannot be read holds back
// only its own payouts.
func (w *Worker) readTreasuries(ctx context.Context) (treasuryReading, error) {
	assets, err := w.store.dueTreasuryAssets(ctx, w.networkIDs)
	if err != nil {
		return nil, err
	}
	reading := make(treasuryReading, len(assets))
	unread := make(map[uuid.UUID]bool)
	var failed []error
	for _, asset := range assets {
		if unread[asset.BlockchainID] {
			continue
		}
		network := w.networks[asset.BlockchainID]
		balance, err := readTreasuryBalance(ctx, network, asset, w.observationTimeout)
		if err != nil {
			// Native sorts first: without it nothing on the network can pay a fee.
			unread[asset.BlockchainID] = asset.Contract == nil
			failed = append(failed, fmt.Errorf("read the EVM treasury of %s: %w", asset.BlockchainID, err))
			continue
		}
		reading[asset.ID] = treasuryBalance{
			blockchainID: asset.BlockchainID, atomic: balance,
			maximumFee: new(big.Int).Set(network.Policy.MaximumTotalFeeAtomic),
		}
	}
	return reading, errors.Join(failed...)
}

func readTreasuryBalance(
	ctx context.Context, network Network, asset treasuryAsset, timeout time.Duration,
) (*big.Int, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	treasury, block := common.HexToAddress(asset.Treasury), common.HexToHash(asset.BlockHash)
	var (
		balance *big.Int
		err     error
	)
	if asset.Contract == nil {
		balance, err = network.Node.BalanceAtCanonicalHash(ctx, treasury, block)
	} else {
		balance, err = network.Node.ERC20BalanceAtCanonicalHash(
			ctx, treasury, common.HexToAddress(*asset.Contract), block)
	}
	if err != nil {
		return nil, err
	}
	if balance == nil || balance.Sign() < 0 {
		return nil, errors.New("the EVM node returned no usable treasury balance")
	}
	return new(big.Int).Set(balance), nil
}

// Each network's fee ceiling: no priced fee preparation holds, on the treasury or the ledger, is above it.
func (w *Worker) PayoutCeilings() map[uuid.UUID]treasurycustody.PayoutCeiling {
	if w == nil {
		return nil
	}
	ceilings := make(map[uuid.UUID]treasurycustody.PayoutCeiling, len(w.networks))
	for networkID, network := range w.networks {
		if network.Policy.MaximumTotalFeeAtomic == nil {
			continue
		}
		fee := new(big.Int).Set(network.Policy.MaximumTotalFeeAtomic)
		ceilings[networkID] = treasurycustody.PayoutCeiling{Fee: fee, TokenFee: fee, LedgerFee: fee}
	}
	return ceilings
}
