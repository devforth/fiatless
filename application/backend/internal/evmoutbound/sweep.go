package evmoutbound

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/applog"
	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/quarantine"
	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"
	"github.com/devforth/fiatless/application/backend/internal/treasurycustody"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

const (
	// The due sweeps one tick reads before it claims: each costs the node three or four reads.
	sweepReadBatch = 8
	// The source no longer holds the amount and fee the planner fixed: it ends unsigned and uncharged, planned again.
	sweepStaleCode = "sweep_stale"
	// A deposit address whose pending nonce is unproven waits under this code, unclaimed.
	sweepNonceHeldCode = "deposit_nonce_unproven"
	// The deposit's own transfer of the token reverts: the token refuses the deposit (a freeze or a pause).
	sweepTokenRefusedCode = "token_refused"
	// The recorded path derives another address: nothing about the key can be trusted.
	depositKeyMismatchCode = outbound.DepositKeyMismatchCode
)

// The ledger's native account can still hold the sweep's fee ceiling: else it waits unclaimed.
var sweepFeeHoldable = ` AND ` + sqlfrag.NativeHoldableOf("withdrawal.blockchain_id") + ` >= withdrawal.max_fee_atomic`

// A due sweep, with what its source is read at: the canonical confirmed block, and the source's nonce state.
type dueSweep struct {
	WithdrawalID  uuid.UUID  `gorm:"column:withdrawal_id"`
	BlockchainID  uuid.UUID  `gorm:"column:blockchain_id"`
	Source        string     `gorm:"column:source"`
	Contract      *string    `gorm:"column:contract"`
	Amount        string     `gorm:"column:amount"`
	Decimals      int        `gorm:"column:decimals"`
	MaxFee        string     `gorm:"column:max_fee_atomic"`
	Cursor        string     `gorm:"column:cursor"`
	BlockID       *uuid.UUID `gorm:"column:block_id"`
	BlockPosition *int64     `gorm:"column:block_position"`
	BlockHash     *string    `gorm:"column:block_hash"`
	SunkID        *uuid.UUID `gorm:"column:sunk_id"`
	SunkPosition  *int64     `gorm:"column:sunk_position"`
	SunkHash      *string    `gorm:"column:sunk_hash"`
	// Its asset's policy stands, it pays the bound treasury and takes no held payment's money, or it is a held payment
	// whose answer stands; else it never signs (outbound.SweepNotAdmittedCode).
	Admitted bool `gorm:"column:admitted"`
}

func foldedAddress(address string) string { return "lower(" + address + ")" }

// The source's nonce state, read as the treasury's is but fail-closed.
func (sweep dueSweep) nonceState() treasuryNonceState {
	return treasuryNonceState{
		BlockchainID: sweep.BlockchainID, Treasury: sweep.Source, Cursor: sweep.Cursor,
		BlockID: sweep.BlockID, BlockPosition: sweep.BlockPosition, BlockHash: sweep.BlockHash,
		SunkID: sweep.SunkID, SunkPosition: sweep.SunkPosition, SunkHash: sweep.SunkHash, Deposit: true,
	}
}

// The due sweeps the claim could take now, in its order: their sources are read before it, as the treasury is.
func (s *Store) dueSweeps(ctx context.Context, networkIDs []uuid.UUID, reorgDepth uint64) ([]dueSweep, error) {
	var due []dueSweep
	if err := s.db.WithContext(ctx).Raw(`
		SELECT withdrawal.id AS withdrawal_id, withdrawal.blockchain_id,
		       lower(withdrawal.source_address) AS source,
		       lower(asset.identity ->> 'contract_address') AS contract,
		       withdrawal.amount::text AS amount, asset.decimals, withdrawal.max_fee_atomic::text AS max_fee_atomic,
		       COALESCE(state.next_nonce, 0)::text AS cursor,
		       confirmed.id AS block_id, confirmed.position AS block_position, confirmed.block_hash,
		       sunk.id AS sunk_id, sunk.position AS sunk_position, sunk.block_hash AS sunk_hash,
		       -- Its asset's policy row is enabled; the treasury is the one still bound.
		       (withdrawal.payment_hold_id IS NOT NULL
		        OR EXISTS (SELECT 1 FROM chain_sweep_policies AS policy
		                    WHERE policy.chain_asset_id = withdrawal.chain_asset_id
		                      AND policy.blockchain_id = withdrawal.blockchain_id AND policy.enabled)
		       AND EXISTS (SELECT 1 FROM chain_signer_bindings AS signer
		                    WHERE signer.blockchain_id = withdrawal.blockchain_id
		                      AND signer.main_address = withdrawal.destination_address))
		       AND `+outbound.TakesNoHeldMoney(foldedAddress)+` AS admitted
		  FROM withdrawals AS withdrawal
		  JOIN chain_assets AS asset ON asset.id = withdrawal.chain_asset_id AND asset.decimals IS NOT NULL
		  LEFT JOIN evm_account_nonce_states AS state
		    ON state.blockchain_id = withdrawal.blockchain_id AND state.address = lower(withdrawal.source_address)
		  LEFT JOIN chain_blocks AS confirmed
		    ON confirmed.blockchain_id = withdrawal.blockchain_id AND confirmed.status = 'canonical'
		   AND confirmed.position = evm_confirmed_position(withdrawal.blockchain_id)
		  LEFT JOIN chain_blocks AS sunk
		    ON sunk.blockchain_id = withdrawal.blockchain_id AND sunk.status = 'canonical'
		   AND sunk.position = evm_nonce_proof_position(withdrawal.blockchain_id, ?::bigint)
		 WHERE withdrawal.blockchain_id IN ?
		   AND `+outbound.Due("withdrawal")+`
		   AND `+quarantine.Filter("withdrawal.id", "", quarantine.Payout)+`
		   AND NOT EXISTS (
		       SELECT 1 FROM active_address_lanes AS lane
		        WHERE lane.blockchain_id = withdrawal.blockchain_id
		          AND lane.address = lower(withdrawal.source_address))`+
		outbound.ClaimedKinds("withdrawal", true, false)+toppedUp+sweepFeeHoldable+`
		 ORDER BY withdrawal.next_attempt_at, withdrawal.created_at, withdrawal.id
		 LIMIT ?`, int64(reorgDepth), networkIDs, sweepReadBatch).Scan(&due).Error; err != nil { //nolint:gosec // G115: NewWorkerWithConfig held it to MaxInt64
		return nil, fmt.Errorf("look for a due EVM sweep: %w", err)
	}
	return due, nil
}

// A queued sweep that cannot be signed ends unsigned and uncharged; the planner plans the address again.
func (s *Store) endUnsignedSweep(ctx context.Context, withdrawalID uuid.UUID, code, message string) error {
	return s.db.WithContext(ctx).Exec(`
		UPDATE withdrawals
		   SET status = 'failed', failure_code = ?, failure_message = ?,
		       next_attempt_at = NULL, last_error = ?, last_error_at = clock_timestamp(),
		       completed_at = clock_timestamp(), updated_at = clock_timestamp()
		 WHERE id = ? AND kind = 'sweep' AND status = 'queued'`, code, message, code, withdrawalID).Error
}

// Back-pressure on a queued sweep: named, and read again after delay, so the sweeps behind it are read meanwhile.
func (s *Store) holdQueuedSweep(ctx context.Context, withdrawalID uuid.UUID, delay time.Duration, code string) error {
	return s.db.WithContext(ctx).Exec(`
		UPDATE withdrawals
		   SET next_attempt_at = clock_timestamp() + (? * INTERVAL '1 microsecond'), last_error = ?,
		       last_error_at = clock_timestamp(), updated_at = clock_timestamp()
		 WHERE id = ? AND kind = 'sweep' AND status = 'queued'`, delay.Microseconds(), code, withdrawalID).Error
}

// The sweep instance's tick. Before the claim, each due sweep's source is read at the confirmed block: one whose
// nonce is unproven waits, one that no longer holds its amount and fee ends stale, and the claim takes only the rest.
func (w *Worker) processSweep(ctx context.Context) error {
	due, err := w.store.dueSweeps(ctx, w.networkIDs, w.reorgDepth)
	if err != nil || len(due) == 0 {
		return err
	}
	nonces := make(map[uuid.UUID]treasuryNonce, len(due))
	var failed []error
	for _, sweep := range due {
		// Ended unread: left queued it would take a read of the sweeps behind it every tick.
		if !sweep.Admitted {
			applog.L().Info("an EVM sweep that can no longer be signed as planned ended unsigned and uncharged",
				"withdrawal_id", sweep.WithdrawalID, "blockchain_id", sweep.BlockchainID,
				"failure_code", outbound.SweepNotAdmittedCode)
			if err := w.store.endUnsignedSweep(ctx, sweep.WithdrawalID, outbound.SweepNotAdmittedCode,
				outbound.SweepNotAdmittedMessage); err != nil {
				failed = append(failed, err)
			}
			continue
		}
		nonce, ready, err := w.readSweepSource(ctx, sweep)
		if err != nil {
			failed = append(failed, err)
			continue
		}
		if ready {
			nonces[sweep.WithdrawalID] = nonce
		}
	}
	if len(nonces) == 0 {
		return errors.Join(failed...)
	}
	readable := make([]string, 0, len(nonces))
	for id := range nonces {
		readable = append(readable, id.String())
	}
	execution, err := w.store.claim(ctx, w.owner, w.leaseDuration, w.networkIDs, true,
		` AND withdrawal.id = ANY(?::uuid[])`, sqlfrag.TextArray(readable))
	if errors.Is(err, ErrNoWithdrawal) {
		return errors.Join(failed...)
	}
	if err != nil {
		return errors.Join(append(failed, err)...)
	}
	return errors.Join(append(failed, w.sendSweep(ctx, execution, nonces[execution.Lease.WithdrawalID]))...)
}

// Whether the sweep's source can be claimed now. Its nonce is proven as the treasury's is, but fail-closed; its
// balances, at the confirmed block, must hold the amount and the fee ceiling the planner fixed.
func (w *Worker) readSweepSource(ctx context.Context, sweep dueSweep) (treasuryNonce, bool, error) {
	network, ok := w.networks[sweep.BlockchainID]
	amount, maxFee, valid := sweep.atomic()
	if !ok || !valid || sweep.BlockHash == nil || !common.IsHexHash(*sweep.BlockHash) {
		return treasuryNonce{}, false, nil
	}
	nonce, held, err := w.readTreasuryNonce(ctx, sweep.nonceState())
	if err != nil {
		return treasuryNonce{}, false, fmt.Errorf("read the EVM sweep source nonce of %s: %w", sweep.WithdrawalID, err)
	}
	if held {
		applog.L().Warn("an EVM deposit address's sweep waits until its pending nonce is the one its confirmed block "+
			"shows", "blockchain_id", sweep.BlockchainID, "address", sweep.Source, "pending_nonce", nonce.pending,
			"next_nonce", sweep.Cursor,
			"cause", "a transaction from the address the gateway did not sign, or a node that answered a wrong count "+
				"or none at the confirmed block",
			"next_step", "none if it clears; if it persists, look the address up on an explorer: a transaction you did "+
				"not send is an incident, since the deposit key signed it "+
				"(https://fiatless.devforth.io/operate/alerts/sweeps#depositsnotswept)")
		return treasuryNonce{}, false, w.store.holdQueuedSweep(ctx, sweep.WithdrawalID, w.retryDelay, sweepNonceHeldCode)
	}
	native, token, err := w.readSweepBalances(ctx, network, sweep)
	if err != nil {
		return treasuryNonce{}, false, fmt.Errorf("read the EVM sweep source balance of %s: %w", sweep.WithdrawalID, err)
	}
	if !sweepFits(amount, maxFee, native, token) {
		applog.L().Info("an EVM sweep's source no longer holds its amount and fee: it ends and the planner plans the "+
			"address again", "withdrawal_id", sweep.WithdrawalID, "blockchain_id", sweep.BlockchainID)
		return treasuryNonce{}, false, w.store.endUnsignedSweep(ctx, sweep.WithdrawalID, sweepStaleCode,
			"the deposit address no longer holds the sweep's amount and fee")
	}
	return nonce, true, nil
}

// A native sweep pays its amount and fee from one balance; a token sweep its amount in the token, its fee in native.
func sweepFits(amount, maxFee, native, token *big.Int) bool {
	if token == nil {
		return native.Cmp(new(big.Int).Add(amount, maxFee)) >= 0
	}
	return token.Cmp(amount) >= 0 && native.Cmp(maxFee) >= 0
}

func (sweep dueSweep) atomic() (amount, maxFee *big.Int, ok bool) {
	exact, err := ledger.ParseExactAmount(sweep.Amount)
	if err != nil || sweep.Decimals < 0 || sweep.Decimals > 255 {
		return nil, nil, false
	}
	amount, err = exact.AtomicUnits(uint32(sweep.Decimals))
	maxFee, parsed := new(big.Int).SetString(sweep.MaxFee, 10)
	return amount, maxFee, err == nil && parsed && amount.Sign() > 0 && maxFee.Sign() > 0
}

// The source's native and, for a token sweep, its token, at the confirmed block.
func (w *Worker) readSweepBalances(
	ctx context.Context, network Network, sweep dueSweep,
) (native, token *big.Int, err error) {
	readContext, cancel := context.WithTimeout(ctx, w.observationTimeout)
	defer cancel()
	source, block := common.HexToAddress(sweep.Source), common.HexToHash(*sweep.BlockHash)
	native, err = network.Node.BalanceAtCanonicalHash(readContext, source, block)
	if err == nil && sweep.Contract != nil {
		token, err = network.Node.ERC20BalanceAtCanonicalHash(readContext, source, common.HexToAddress(*sweep.Contract),
			block)
		if err == nil && (token == nil || token.Sign() < 0) {
			err = errors.New("the EVM node returned no usable token balance")
		}
	}
	if err == nil && (native == nil || native.Sign() < 0) {
		err = errors.New("the EVM node returned no usable balance")
	}
	return native, token, err
}

// A claimed sweep: priced from its source at the head under its fee ceiling, signed by its deposit key, sent.
func (w *Worker) sendSweep(ctx context.Context, execution *Execution, nonce treasuryNonce) error {
	network := w.networks[execution.BlockchainID]
	cleanupContext, cancel := w.persistenceContext(ctx)
	defer cancel()
	if err := w.store.checkLedger(ctx, execution.Lease); err != nil {
		return w.handlePrepareError(cleanupContext, execution.Lease, err)
	}
	signer, err := network.DepositKeys.Signer(ctx, outbound.DepositKey{
		WalletID: execution.SourceWalletID, DerivationPath: execution.SourceDerivationPath,
		Address: execution.SourceAddress,
	})
	if errors.Is(err, outbound.ErrDepositKeyMismatch) {
		return w.refuseDepositKey(cleanupContext, execution, execution.SourceWalletID, execution.ChainAssetID)
	}
	if err != nil {
		return w.store.DeferPreBroadcast(cleanupContext, execution.Lease, w.retryDelay, outbound.SigningInterruptedCode)
	}
	var rollup *big.Int
	observationContext, cancelObservation := context.WithTimeout(ctx, w.observationTimeout)
	if network.OPStack {
		rollup, err = RollupFeeCeiling(observationContext, LatestOracle(network.Node), network.Policy)
	}
	var estimate SignedAttemptEstimate
	if err == nil {
		estimate, err = w.estimate(observationContext, network, execution, rollup, nonce)
	}
	cancelObservation()
	if err != nil {
		if IsTokenRefusal(err) && execution.AssetStandard == models.AssetStandardEVMERC20 {
			return w.refusedAtTheDeposit(ctx, cleanupContext, network, execution)
		}
		// A coin leaves a customer address for a contract only where the shop named one, and this one takes none.
		if IsTokenRefusal(err) && execution.HeldPayment {
			return w.store.FailPreBroadcast(cleanupContext, execution.Lease, treasurycustody.NodeRefusesTransfer,
				"the address refuses the coin, so it was not signed and paid no fee")
		}
		// Back-pressure: an unanswered read, a refused estimate at the head or a price over a fee limit spends no attempt.
		return w.store.DeferPreBroadcast(cleanupContext, execution.Lease, w.retryDelay, estimateWait(err))
	}
	fee := new(big.Int).Mul(new(big.Int).SetUint64(estimate.GasLimit), maxFeePerGas(estimate))
	if rollup != nil {
		fee.Add(fee, rollup)
	}
	if fee.Cmp(execution.MaxFeeAtomic) > 0 {
		return w.sweepFeeAboveCeiling(cleanupContext, execution)
	}
	deadline := time.Now().Add(min(w.retryDelay/3, MaxScannerWait))
	return w.signAndSend(ctx, deadline, network, execution, signer, estimate)
}

func maxFeePerGas(estimate SignedAttemptEstimate) *big.Int {
	if estimate.LegacyGasPrice != nil {
		return estimate.LegacyGasPrice
	}
	return estimate.MaxFeePerGas
}

// A token sweep waits a fee spike out, refunded: its gas is already at the address. A native sweep's amount was fixed
// under the old fee, so it ends and the planner prices it again.
func (w *Worker) sweepFeeAboveCeiling(ctx context.Context, execution *Execution) error {
	if execution.AssetStandard == models.AssetStandardEVMERC20 {
		return w.store.DeferPreBroadcast(ctx, execution.Lease, w.retryDelay, outbound.FeeAboveLimitCode)
	}
	return w.store.FailPreBroadcast(ctx, execution.Lease, sweepStaleCode,
		"the network fee rose past the ceiling the sweep's amount was fixed under")
}

// The deposit's own transfer reverts at one canonical head: the token refuses the deposit, and the sweep ends in a
// verdict of its own. Never a treasury refusal: what the deposit cannot send says nothing of the treasury. A held
// payment leaves no verdict: the token may refuse the shop's address, which says nothing of the deposit's sweeps.
func (w *Worker) refusedAtTheDeposit(ctx, cleanupContext context.Context, network Network, execution *Execution) error {
	call, err := outboundCall(execution, common.HexToAddress(execution.Sender()))
	if err != nil {
		return w.store.DeferPreBroadcast(cleanupContext, execution.Lease, w.retryDelay, "rpc_estimate_failed")
	}
	probeContext, cancel := context.WithTimeout(ctx, w.observationTimeout)
	defer cancel()
	if wait, _ := refusalAtHead(probeContext, network.Node, call, execution.AmountAtomic); wait != "" {
		return w.store.DeferPreBroadcast(cleanupContext, execution.Lease, w.retryDelay, wait)
	}
	const message = "the token refuses the deposit address's transfer"
	if execution.HeldPayment {
		return w.store.FailPreBroadcast(cleanupContext, execution.Lease, sweepTokenRefusedCode, message)
	}
	return w.store.db.WithContext(cleanupContext).Transaction(func(tx *gorm.DB) error {
		if err := outbound.RecordSweepVerdict(tx, execution.SourceWalletID, execution.ChainAssetID,
			"token_refused"); err != nil {
			return fmt.Errorf("record the refused EVM sweep's verdict: %w", err)
		}
		return (&Store{db: tx}).FailPreBroadcast(cleanupContext, execution.Lease, sweepTokenRefusedCode, message)
	})
}

// The recorded path derives another address on every retry: the sweep, or its gas top-up, ends unsigned, the swept asset
// set aside at once.
func (w *Worker) refuseDepositKey(ctx context.Context, execution *Execution, walletID, sweptAssetID uuid.UUID) error {
	applog.L().Error("an EVM deposit key derives another address than its wallet's: its withdrawal ends unsigned",
		"withdrawal_id", execution.Lease.WithdrawalID, "kind", execution.Kind, "deposit_wallet_id", walletID,
		"next_step", "compare the wallet's derivation path and address with the network's seed")
	return errors.Join(w.store.FailPreBroadcast(ctx, execution.Lease, depositKeyMismatchCode,
		"the deposit key does not derive the deposit address"),
		quarantine.SetAside(w.store.db.WithContext(ctx), quarantine.Item{
			Lane: quarantine.SweepItem, ID: walletID, BlockchainID: execution.BlockchainID, ChainAssetID: &sweptAssetID,
		}, depositKeyMismatchCode))
}
