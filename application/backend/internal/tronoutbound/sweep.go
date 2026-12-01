package tronoutbound

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"sync"
	"time"

	"fiatless/internal/applog"
	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/outbound"
	"fiatless/internal/quarantine"
	"fiatless/internal/sqlfrag"
	"fiatless/internal/treasurycustody"

	"gorm.io/gorm"
)

// A sweep that no longer fits its row fails unsigned and uncharged as this; the planner plans its wallet again.
const SweepStaleCode = "sweep_stale"

// A deposit key that derives another address signs nothing; its wallet's asset is set aside at once.
const DepositKeyMismatchCode = "deposit_key_mismatch"

// The sweep instance: a deposit wallet's own key signs each sweep, which holds only its fee, its row's cap. It never
// records or lifts a treasury refusal or a payout fee-limit hold: a deposit's simulation tells neither.
type SweepWorker struct {
	store  *Store
	node   Node
	keys   *DepositKeys
	config WorkerConfig
	// Tokens whose sweeps behind a top-up wait on today's energy price: logged once per wait.
	feeLimitWaits sync.Map
}

func NewSweepWorker(store *Store, node Node, keys *DepositKeys, config WorkerConfig) (*SweepWorker, error) {
	if store == nil || store.lane == nil || node == nil || keys == nil {
		return nil, ErrInvalidWorker
	}
	if err := validConfig(&config); err != nil {
		return nil, err
	}
	sweeps := *store
	sweeps.sweeps = true
	return &SweepWorker{store: &sweeps, node: node, keys: keys, config: config}, nil
}

// A token sweep behind its gas top-up waits until the top-up confirmed with no reorg case open on it, and every sweep
// until the project's native account can hold its fee: unclaimed, so neither wait spends an attempt.
var sweepClaimable = `
	AND (candidate.after_withdrawal_id IS NULL OR EXISTS (
	     SELECT 1 FROM withdrawals AS top_up
	      WHERE top_up.id = candidate.after_withdrawal_id AND top_up.status = 'confirmed'
	        AND NOT EXISTS (SELECT 1 FROM outbound_canonical_reorg_cases AS reorg
	                         WHERE reorg.withdrawal_id = top_up.id AND reorg.status <> 'resolved')))
	AND candidate.max_fee_atomic <= COALESCE((
	     SELECT sum(holdable.atomic) FROM (` +
	sqlfrag.NativeHoldable("account.blockchain_id = candidate.blockchain_id") + `) AS holdable), 0)`

func (w *SweepWorker) ProcessNext(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidWorker
	}
	execution, err := w.store.claim(ctx, w.config.Owner, w.config.NetworkIDs, w.config.LeaseDuration,
		outbound.ClaimOptions{CandidateFilter: sweepClaimable})
	if errors.Is(err, ErrNoWork) {
		return nil
	}
	if err != nil {
		return err
	}
	lease := execution.Lease
	request, passed, err := w.fits(ctx, *execution)
	if !passed {
		return err
	}
	reference, ok, err := signingReference(ctx, w.store.db, w.node, lease)
	if !ok {
		return errors.Join(err, w.deferClaim(ctx, lease, "reference_block_unavailable"))
	}
	request.Reference = reference
	// Resolved before the signing transaction, so a derivation holds no lock.
	signer, err := w.signer(ctx, *execution)
	switch {
	case errors.Is(err, outbound.ErrDepositKeyMismatch):
		return w.keyMismatch(ctx, *execution)
	case err != nil && ctx.Err() != nil:
		return errors.Join(err, w.deferClaim(ctx, lease, outbound.SigningInterruptedCode))
	case err != nil:
		return errors.Join(err, w.release(ctx, lease, "signing_failed"))
	}
	prepared, err := w.store.PrepareSignedSweep(ctx, lease, signer, request)
	switch {
	case err == nil:
	case outbound.IsCheckpointUnavailable(err):
		return errors.Join(err, w.deferClaim(ctx, lease, outbound.CheckpointUnavailableCode))
	case errors.Is(err, outbound.ErrAccountFrozen):
		return w.deferClaim(ctx, lease, outbound.AccountFrozenCode)
	case outbound.IsInsufficientBalance(err):
		// A payout took the native the claim's gate saw: this attempt is spent, the gate holds the next claim.
		return w.release(ctx, lease, "insufficient_balance")
	default:
		return errors.Join(err, w.release(ctx, lease, "signing_failed"))
	}
	_, err = w.store.Broadcast(ctx, prepared, sendThrough(w.node))
	return err
}

// Read again at the head (Tron serves no other state): the deposit must still hold the row's amount and its fee cap
// must still cover today's price. false means the claim is done.
func (w *SweepWorker) fits(ctx context.Context, execution Execution) (SigningRequest, bool, error) {
	lease := execution.Lease
	unanswered := func(err error) (SigningRequest, bool, error) {
		return SigningRequest{}, false, errors.Join(err, w.deferClaim(ctx, lease, "rpc_estimate_failed"))
	}
	amount, ok := new(big.Int).SetString(execution.AmountAtomic, 10)
	if !ok || amount.Sign() <= 0 {
		return SigningRequest{}, false, errors.Join(ErrNotAdmitted, w.release(ctx, lease, "signing_failed"))
	}
	maxFee := execution.MaxFeeSun
	trx, err := w.node.AccountBalanceAtHead(ctx, execution.SourceAddress)
	if err == nil && (trx == nil || trx.Sign() < 0) {
		err = errors.New("the Tron node returned no usable balance of the sweep's deposit")
	}
	if err != nil {
		return unanswered(err)
	}
	request := SigningRequest{
		ExpirationAfter: w.config.ExpirationWindow, MaximumFeeSun: new(big.Int).Set(maxFee),
		ProviderID: w.config.ProviderID,
	}
	if execution.ContractAddress == nil {
		prices, err := w.node.FeePricesAtHead(ctx)
		if err == nil && prices.BandwidthPerByte <= 0 {
			err = errUnusablePrices
		}
		if err != nil {
			return unanswered(err)
		}
		request.BandwidthPerByte = prices.BandwidthPerByte
		// The source burns its own bandwidth beside the amount, and no more than the row's cap.
		if bandwidth(NativeTransferBandwidthBytes, prices).Cmp(maxFee) > 0 {
			return SigningRequest{}, false, w.stale(ctx, lease, "the network fee at today's price passes the sweep's cap")
		}
		if trx.Cmp(new(big.Int).Add(amount, maxFee)) < 0 {
			return SigningRequest{}, false, w.stale(ctx, lease, "the deposit no longer holds the sweep and its fee")
		}
		return request, true, nil
	}
	tokens, err := w.node.TRC20BalanceAtHead(ctx, *execution.ContractAddress, execution.SourceAddress)
	if err == nil && (tokens == nil || tokens.Sign() < 0) {
		err = errors.New("the Tron node returned no usable token balance of the sweep's deposit")
	}
	if err != nil {
		return unanswered(err)
	}
	if tokens.Cmp(amount) < 0 || trx.Cmp(maxFee) < 0 {
		return SigningRequest{}, false, w.stale(ctx, lease, "the deposit no longer holds the sweep or its fee")
	}
	feeLimit, prices, passed, err := w.tokenFeeLimit(ctx, execution, amount)
	if !passed {
		return SigningRequest{}, false, err
	}
	request.FeeLimitSun, request.BandwidthPerByte = feeLimit, prices.BandwidthPerByte
	return request, true, nil
}

// What bytes of bandwidth burn at today's price, in sun.
func bandwidth(bytes int64, prices FeePrices) *big.Int {
	return new(big.Int).Mul(big.NewInt(bytes), big.NewInt(prices.BandwidthPerByte))
}

// The fee limit a token sweep signs at today's price, from the deposit's own simulations, capped by its row less the
// bandwidth burned beside it (TRON-03) and by the deployment's limit. false means the claim is done.
func (w *SweepWorker) tokenFeeLimit(ctx context.Context, execution Execution, amount *big.Int) (
	int64, FeePrices, bool, error,
) {
	lease, contract, treasury := execution.Lease, *execution.ContractAddress, execution.DestinationAddress
	unanswered := func(err error) (int64, FeePrices, bool, error) {
		return 0, FeePrices{}, false, errors.Join(err, w.deferClaim(ctx, lease, "rpc_estimate_failed"))
	}
	// The treasury's own transfer first: refused, it is the treasury's freeze or the token's pause, and a sweep would
	// strand its tokens there (TRON-19); then a refusal of the deposit's transfer is the deposit's.
	refused, err := w.treasuryRefuses(ctx, contract, treasury)
	if err != nil {
		return unanswered(err)
	}
	if refused {
		return 0, FeePrices{}, false, w.endRefused(ctx, execution, treasurycustody.TokenRefusesTreasury,
			"the token refuses the treasury's own transfer, as under its issuer's freeze or pause",
			"treasury_refuses")
	}
	data, err := TRC20TransferData(treasury, amount)
	if err != nil {
		return 0, FeePrices{}, false, errors.Join(err, w.release(ctx, lease, "signing_failed"))
	}
	own, err := w.node.SimulateTRC20Transfer(ctx, execution.SourceAddress, contract, data)
	if errors.Is(err, ErrTransferRefused) {
		return 0, FeePrices{}, false, w.endRefused(ctx, execution, treasurycustody.TokenRefusesTransfer,
			"the token refuses the deposit's transfer, though the treasury may send", "token_refused")
	}
	if err != nil {
		return unanswered(err)
	}
	feeLimit, _, prices, err := priceTokenTransfer(ctx, w.node, execution, own, data)
	if err == nil && prices.BandwidthPerByte <= 0 {
		err = errUnusablePrices
	}
	if err != nil {
		return unanswered(err)
	}
	limit := new(big.Int).Sub(execution.MaxFeeSun, bandwidth(TRC20TransferBandwidthBytes, prices))
	if w.config.FeeLimitSun > 0 {
		limit = slices.MinFunc([]*big.Int{limit, big.NewInt(w.config.FeeLimitSun)}, (*big.Int).Cmp)
	}
	// Signed short, it would run out of energy and burn its whole limit.
	if feeLimit.Cmp(limit) > 0 {
		if !execution.AfterTopUp {
			return 0, FeePrices{}, false, w.stale(ctx, lease, "the token's fee at today's price passes the sweep's cap")
		}
		// Its top-up already paid for this fee: it waits for the price, spending no attempt (DES-01).
		if _, waiting := w.feeLimitWaits.LoadOrStore(lease.ChainAssetID, struct{}{}); !waiting {
			applog.L().Warn("a Tron token sweep behind its gas top-up needs a fee limit above its cap at today's "+
				"energy price: it waits, unsigned and uncharged, until the price falls", "network_id", lease.BlockchainID,
				"asset_id", lease.ChainAssetID, "fee_limit_sun", feeLimit, "limit_sun", limit)
		}
		return 0, FeePrices{}, false, w.deferClaim(ctx, lease, outbound.FeeAboveLimitCode)
	}
	w.feeLimitWaits.Delete(lease.ChainAssetID)
	return feeLimit.Int64(), prices, true, nil
}

// The treasury's transfer to itself of nothing, then of one unit if nothing is refused, as the planner's probe asks:
// a freeze of the treasury or a pause refuses both. Never recorded here.
func (w *SweepWorker) treasuryRefuses(ctx context.Context, contract, treasury string) (bool, error) {
	one, err := TRC20TransferData(treasury, big.NewInt(1))
	if err != nil {
		return false, err
	}
	nothing := slices.Clone(one)
	nothing[len(nothing)-1] = 0
	for _, data := range [][]byte{nothing, one} {
		if _, err := w.node.SimulateTRC20Transfer(ctx, treasury, contract, data); !errors.Is(err, ErrTransferRefused) {
			return false, err
		}
	}
	return true, nil
}

// Unsigned and uncharged, the refusal ends in its wallet's sweep verdict alone, never a treasury refusal.
func (w *SweepWorker) endRefused(ctx context.Context, execution Execution, code, message, verdict string) error {
	if err := w.store.FailUnsignedClaim(ctx, execution.Lease, code, message); err != nil {
		return err
	}
	ctx, cancel := outbound.RecordContext(ctx)
	defer cancel()
	if err := w.store.db.WithContext(ctx).Exec(`
		INSERT INTO sweep_verdicts AS verdict (deposit_wallet_id, chain_asset_id, verdict, decided_at, withdrawal_id)
		SELECT sweep.source_wallet_id, sweep.chain_asset_id, ?, clock_timestamp(), sweep.id
		  FROM withdrawals AS sweep WHERE sweep.id = ? AND sweep.kind = 'sweep'
		ON CONFLICT (deposit_wallet_id, chain_asset_id) DO UPDATE
		   SET verdict = EXCLUDED.verdict, decided_at = EXCLUDED.decided_at, withdrawal_id = EXCLUDED.withdrawal_id`,
		verdict, execution.Lease.WithdrawalID).Error; err != nil {
		return fmt.Errorf("record the refused sweep's verdict: %w", err)
	}
	return nil
}

func (w *SweepWorker) stale(ctx context.Context, lease Lease, message string) error {
	return w.store.FailUnsignedClaim(ctx, lease, SweepStaleCode, message)
}

// The key at its wallet's recorded path, which must derive the row's source address again.
func (w *SweepWorker) signer(ctx context.Context, execution Execution) (DepositSigner, error) {
	var path []string
	if err := w.store.db.WithContext(ctx).Raw(`
		SELECT wallet.derivation_path
		  FROM deposit_wallets AS deposit
		  JOIN wallets AS wallet ON wallet.id = deposit.wallet_id
		 WHERE deposit.id = ? AND deposit.blockchain_id = ?`,
		*execution.SourceWalletID, execution.Lease.BlockchainID).Scan(&path).Error; err != nil {
		return DepositSigner{}, fmt.Errorf("read the sweep's deposit key path: %w", err)
	}
	if len(path) != 1 {
		return DepositSigner{}, outbound.ErrDepositKeyMismatch
	}
	return w.keys.Signer(ctx, outbound.DepositKey{
		WalletID: *execution.SourceWalletID, DerivationPath: path[0], Address: execution.SourceAddress,
	})
}

// Signs nothing (owner, 11-26): the sweep ends unsigned and its asset is set aside at once; other wallets go on.
func (w *SweepWorker) keyMismatch(ctx context.Context, execution Execution) error {
	lease := execution.Lease
	applog.L().Error("a deposit wallet's key derives another address than the one recorded: its sweep is not signed "+
		"and its asset is set aside for an operator", "network_id", lease.BlockchainID,
		"deposit_wallet_id", *execution.SourceWalletID, "asset_id", lease.ChainAssetID)
	if err := w.store.FailUnsignedClaim(ctx, lease, DepositKeyMismatchCode,
		"the deposit wallet's key does not derive its recorded address"); err != nil {
		return err
	}
	ctx, cancel := outbound.RecordContext(ctx)
	defer cancel()
	return quarantine.SetAside(w.store.db.WithContext(ctx), quarantine.Item{
		Lane: quarantine.SweepItem, ID: *execution.SourceWalletID, BlockchainID: lease.BlockchainID,
		ChainAssetID: &lease.ChainAssetID,
	}, DepositKeyMismatchCode)
}

// At once: recovery requeues an unsigned claim only once its lease has expired.
func (w *SweepWorker) release(ctx context.Context, lease Lease, code string) error {
	if err := w.store.ReleaseClaim(ctx, lease, w.config.RetryDelay, code); err != nil {
		return fmt.Errorf("release the sweep claim after %s: %w", code, err)
	}
	return nil
}

// Back-pressure: nothing was sent, so the claim goes back with its attempt refunded.
func (w *SweepWorker) deferClaim(ctx context.Context, lease Lease, code string) error {
	if err := w.store.lane.DeferUnsignedClaim(ctx, lease, w.config.RetryDelay, code); err != nil {
		return fmt.Errorf("defer the sweep claim after %s: %w", code, err)
	}
	return nil
}

// A sweep's sends live as a payout's (60 s) and are proven absent alike, the Tronscan witness included.
func (w *SweepWorker) RecoverExpired(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidWorker
	}
	return recoverExpired(ctx, w.store, w.config)
}

func (w *SweepWorker) SettleNext(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidWorker
	}
	err := w.store.SettleNext(ctx, w.config.Owner)
	if errors.Is(err, ErrNothingToSettle) {
		return nil
	}
	return err
}

// A sweep signs its row's amount from its deposit address to the treasury and holds only its fee: the row's cap,
// which must cover the fee limit and the bandwidth burned beside it.
func (s *Store) PrepareSignedSweep(
	ctx context.Context, lease Lease, signer DepositSigner, request SigningRequest,
) (PreparedTransaction, error) {
	if s == nil || s.lane == nil || ctx == nil || signer.KeySigner == nil {
		return PreparedTransaction{}, ErrInvalidStore
	}
	if request.ExpirationAfter <= 0 || request.ExpirationAfter > maxExpirationWindow {
		return PreparedTransaction{}, fmt.Errorf(
			"%w: expiration window must be positive and at most %s", ErrInvalidRequest, maxExpirationWindow)
	}
	if request.MaximumFeeSun == nil || request.MaximumFeeSun.Sign() <= 0 || request.BandwidthPerByte <= 0 ||
		request.FeeLimitSun < 0 {
		return PreparedTransaction{}, fmt.Errorf("%w: a sweep needs its cap and today's bandwidth price", ErrInvalidRequest)
	}
	var signed SignedTransaction
	prepared, err := s.lane.Prepare(ctx, lease,
		outbound.PrepareOptions{ProviderID: request.ProviderID, LedgerFee: request.MaximumFeeSun},
		func(tx *gorm.DB, now time.Time) (outbound.Signed, error) {
			execution, err := loadExecution(tx, lease)
			if err != nil {
				return outbound.Signed{}, err
			}
			if execution.Kind != models.WithdrawalKindSweep || execution.MaxFeeSun.Cmp(request.MaximumFeeSun) != 0 {
				return outbound.Signed{}, ErrNotAdmitted
			}
			bytes, contract := int64(NativeTransferBandwidthBytes), execution.ContractAddress
			if contract != nil {
				bytes = TRC20TransferBandwidthBytes
			}
			burned := bandwidth(bytes, FeePrices{BandwidthPerByte: request.BandwidthPerByte})
			if burned.Add(burned, big.NewInt(request.FeeLimitSun)).Cmp(execution.MaxFeeSun) > 0 {
				return outbound.Signed{}, fmt.Errorf(
					"%w: the sweep's cap does not cover the fee limit and its bandwidth", ErrInvalidRequest)
			}
			fee, err := ledger.ExactAmountFromAtomic(execution.MaxFeeSun, execution.NativeDecimals)
			if err != nil || fee.IsZero() {
				return outbound.Signed{}, errors.New("invalid durable Tron sweep fee cap")
			}
			accounts, err := outbound.LockAccounts(tx, lease, execution.NativeChainAssetID)
			if err != nil {
				return outbound.Signed{}, err
			}
			feeAccount, ok := accounts[execution.NativeChainAssetID]
			if !ok {
				return outbound.Signed{}, fmt.Errorf(
					"%w: active project native fee account is unavailable", outbound.ErrInsufficientBalance)
			}
			amount, ok := new(big.Int).SetString(execution.AmountAtomic, 10)
			if !ok {
				return outbound.Signed{}, errors.New("invalid durable Tron atomic amount")
			}
			signingRequest := Request{
				RefBlockNumber: request.Reference.Number, RefBlockID: request.Reference.ID,
				Timestamp: now, Expiration: now.Add(request.ExpirationAfter),
				From: execution.SourceAddress, To: execution.DestinationAddress, AmountSun: amount,
			}
			if contract != nil {
				signingRequest.Contract, signingRequest.FeeLimitSun = contract, request.FeeLimitSun
			}
			signed, err = BuildSignedTransaction(signer, signingRequest)
			if err != nil {
				return outbound.Signed{}, fmt.Errorf("%w: %v", ErrSigningFailed, err)
			}
			return outbound.Signed{
				Wire: signed.WireBytes(), TxHash: signed.TxHash(), Identity: signed.ProtocolIdentity(),
				Fee: outbound.Hold{
					Purpose: "network_fee", AccountID: feeAccount, AssetID: execution.NativeChainAssetID, Amount: fee,
				},
				KeyReference: signer.KeyReference(),
				Sidecar: func(tx *gorm.DB, prepared outbound.Prepared) error {
					return insertTronIntent(tx, prepared, execution, signed)
				},
			}, nil
		})
	if err != nil {
		return PreparedTransaction{}, err
	}
	return PreparedTransaction{Prepared: prepared, Expiration: signed.Parameters().Expiration}, nil
}
