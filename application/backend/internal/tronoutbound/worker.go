package tronoutbound

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"github.com/devforth/fiatless/application/backend/internal/applog"
	"github.com/devforth/fiatless/application/backend/internal/dbclock"
	"github.com/devforth/fiatless/application/backend/internal/evmoutbound"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/treasurycustody"
	"math/big"
	"slices"
	"strings"
	"sync"
	"time"

	api "github.com/devforth/fiatless/application/backend/internal/proto/tron/api"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

type Node interface {
	// Only its height is read: the reference block is the scanner's (ScannedReference).
	NowBlock(context.Context) (*api.BlockExtention, error)
	// An unknown outcome is an error, never a rejection.
	BroadcastRaw(ctx context.Context, wire []byte) (accepted bool, reference string, err error)
	// Spendable sun, frozen excluded; a missing account is zero.
	AccountBalanceAtHead(ctx context.Context, address string) (*big.Int, error)
	TRC20BalanceAtHead(ctx context.Context, contract, holder string) (*big.Int, error)
	// A revert, or a return but true with no Transfer logged, is ErrTransferRefused; any other error is no answer.
	SimulateTRC20Transfer(ctx context.Context, owner, contract string, data []byte) (Energy, error)
	FeePricesAtHead(context.Context) (FeePrices, error)
	// The token's dynamic energy factor this maintenance period.
	EnergyFactor(ctx context.Context, contract string) (int64, error)
}

type WorkerConfig struct {
	Owner            string
	NetworkIDs       []uuid.UUID
	LeaseDuration    time.Duration
	ExpirationWindow time.Duration
	MaximumFeeSun    *big.Int
	FeeLimitSun      int64
	RetryDelay       time.Duration
	ProviderID       string
	// Asked before an expired payout is signed again or failed: the node alone may hide a landing.
	Absence AbsenceWitness
	// The treasury instance only checks a gas top-up's destination with them, and without them sends none.
	DepositKeys *DepositKeys
}

type Worker struct {
	store  *Store
	node   Node
	signer Signer
	config WorkerConfig
	// Assets whose payouts wait on the fee limit: logged once per wait, not once per cycle.
	feeLimitWaits sync.Map
}

var ErrInvalidWorker = errors.New("invalid Tron outbound worker")

const (
	// Burned beside a TRC-20 call's fee limit, at Tron's 1000 sun a byte.
	trc20BandwidthCeilingSun = TRC20TransferBandwidthBytes * 1000
	// A TRX payout that activates its recipient: 1 TRX, plus 0.1 TRX in place of its bandwidth.
	accountActivatingPayoutSun = 1_100_000
)

// The most either kind of payout burns at today's prices; a charge past it settles beside an incident.
func feeHoldSun(feeLimitSun int64) *big.Int {
	hold := new(big.Int).Add(big.NewInt(feeLimitSun), big.NewInt(trc20BandwidthCeilingSun))
	if hold.Cmp(big.NewInt(accountActivatingPayoutSun)) < 0 {
		hold.SetInt64(accountActivatingPayoutSun)
	}
	return hold
}

func NewWorker(store *Store, node Node, signer Signer, config WorkerConfig) (*Worker, error) {
	if store == nil || node == nil || signer == nil {
		return nil, ErrInvalidWorker
	}
	if err := validConfig(&config); err != nil {
		return nil, err
	}
	if config.MaximumFeeSun == nil || config.MaximumFeeSun.Sign() <= 0 {
		return nil, ErrInvalidWorker
	}
	if config.MaximumFeeSun.Cmp(feeHoldSun(config.FeeLimitSun)) < 0 {
		return nil, fmt.Errorf(
			"%w: the held fee is below what a payout can burn: the fee limit plus %d sun of bandwidth for a "+
				"TRC-20 call, %d sun for a TRX payout that activates its recipient",
			ErrInvalidWorker, trc20BandwidthCeilingSun, accountActivatingPayoutSun)
	}
	return &Worker{store: store, node: node, signer: signer, config: config}, nil
}

// Either instance's configuration but its held fee, which only the treasury's reads.
func validConfig(config *WorkerConfig) error {
	config.Owner = strings.TrimSpace(config.Owner)
	config.ProviderID = strings.TrimSpace(config.ProviderID)
	if config.Owner == "" || len(config.Owner) > 255 || config.ProviderID == "" || config.Absence == nil ||
		len(config.NetworkIDs) == 0 || config.LeaseDuration <= 0 ||
		config.RetryDelay < 0 || config.FeeLimitSun < 0 {
		return ErrInvalidWorker
	}
	if config.ExpirationWindow <= 0 || config.ExpirationWindow > maxExpirationWindow {
		return fmt.Errorf(
			"%w: expiration window must be positive and at most %s",
			ErrInvalidWorker, maxExpirationWindow)
	}
	// A transaction outliving its lease could be re-signed elsewhere while still includable.
	if config.ExpirationWindow >= config.LeaseDuration {
		return fmt.Errorf(
			"%w: expiration window must be shorter than the lease duration",
			ErrInvalidWorker)
	}
	return nil
}

func (w *Worker) ProcessNext(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidWorker
	}
	due, err := w.store.dueTreasuryAssets(ctx, w.config.NetworkIDs)
	if err != nil || len(due) == 0 {
		return err
	}
	// Before the claim, so the gate holds back what this reading cannot fund; the fence reuses it.
	// Unclaimed on a failed read: a claim spends an attempt, and an unanswered read is not a delivery.
	treasury, err := w.readTreasury(ctx, due)
	if len(treasury.Balances) == 0 {
		return fmt.Errorf("read the Tron treasury: %w", err)
	}
	// Every cycle, a busy one too, so a wait is named while smaller payouts go out and ends after a refill.
	return errors.Join(err, w.store.recordTreasuryHeadroom(ctx, treasury, w.config.MaximumFeeSun),
		w.processFundable(ctx, treasury))
}

func (w *Worker) processFundable(ctx context.Context, treasury TreasuryReading) error {
	execution, err := w.store.claimFundable(ctx, w.config.Owner, w.config.NetworkIDs,
		w.config.LeaseDuration, treasury, w.config.MaximumFeeSun)
	if errors.Is(err, ErrNoWork) {
		return nil
	}
	if err != nil {
		return err
	}
	if execution.Kind == models.WithdrawalKindGasTopUp {
		if ended, err := w.refuseUnderivedTopUp(ctx, *execution); ended {
			return err
		}
		there, err := w.gasAlreadyThere(ctx, *execution)
		if err != nil {
			return errors.Join(err, w.deferClaim(ctx, execution.Lease, "rpc_estimate_failed"))
		}
		if there {
			return w.store.FailUnsignedClaim(ctx, execution.Lease, outbound.GasAlreadyThereCode,
				"the deposit already holds its sweep's fee, so this gas top-up was not sent")
		}
	}
	feeLimit, passed, err := w.tokenFeeLimit(ctx, *execution)
	if !passed {
		return err
	}

	// Until the intent exists every failure must release the claim: recovery can only find intents.
	reference, ok, err := signingReference(ctx, w.store.db, w.node, execution.Lease)
	if !ok {
		return errors.Join(err, w.deferClaim(ctx, execution.Lease, "reference_block_unavailable"))
	}

	request := SigningRequest{
		Reference: reference, ExpirationAfter: w.config.ExpirationWindow,
		MaximumFeeSun: new(big.Int).Set(w.config.MaximumFeeSun),
		FeeLimitSun:   feeLimit, ProviderID: w.config.ProviderID,
		Treasury: &treasury,
	}
	prepared, err := w.store.PrepareSignedTransaction(
		ctx, execution.Lease, w.signer, request)
	if err != nil {
		if outbound.IsInsufficientBalance(err) {
			// A precondition, not a delivery: fail now rather than retry to the same answer.
			return w.store.FailUnsignedClaim(ctx, execution.Lease,
				"insufficient_balance", "insufficient confirmed balance for the payout")
		}
		if outbound.IsCheckpointUnavailable(err) {
			return errors.Join(err, w.deferClaim(ctx, execution.Lease, outbound.CheckpointUnavailableCode))
		}
		// Contention, not a delivery: the next gate sees what took the funds or froze the account.
		switch {
		case errors.Is(err, ErrTreasuryUnderfunded):
			return w.deferClaim(ctx, execution.Lease, treasuryHeldBackCode)
		case errors.Is(err, outbound.ErrAccountFrozen):
			return w.deferClaim(ctx, execution.Lease, outbound.AccountFrozenCode)
		}
		return errors.Join(err, w.release(ctx, execution.Lease, "signing_failed"))
	}

	_, err = w.store.Broadcast(ctx, prepared, sendThrough(w.node))
	return err
}

// A gas top-up needs no approval, so the deposit key itself vouches for its destination: a row alone, which the api's
// database password can write, does not. True once the claim is ended or deferred.
func (w *Worker) refuseUnderivedTopUp(ctx context.Context, execution Execution) (bool, error) {
	deposit, sweptAssetID, err := outbound.ToppedUpDeposit(ctx, w.store.db, execution.Lease.WithdrawalID)
	if err == nil {
		deposit.Address = execution.DestinationAddress
		_, err = w.config.DepositKeys.Signer(ctx, deposit)
	}
	switch {
	case err == nil:
		return false, nil
	case errors.Is(err, outbound.ErrDepositKeyMismatch):
		return true, w.store.refuseDepositKey(ctx, execution, deposit.WalletID, sweptAssetID)
	}
	return true, errors.Join(err, w.deferClaim(ctx, execution.Lease, outbound.SigningInterruptedCode))
}

// The deposit a gas top-up pays already holds its waiting sweep's fee cap at the head (Tron serves no other state): a
// twin that landed before a restore, or TRX sent there by someone else. A top-up no sweep waits on is sent as planned.
func (w *Worker) gasAlreadyThere(ctx context.Context, execution Execution) (bool, error) {
	cap, waiting, err := outbound.WaitingSweepCap(ctx, w.store.db, execution.Lease.WithdrawalID)
	if err != nil || !waiting {
		return false, err
	}
	trx, err := w.node.AccountBalanceAtHead(ctx, execution.DestinationAddress)
	if err == nil && trx == nil {
		err = errors.New("the Tron node returned no balance of a gas top-up's deposit")
	}
	return err == nil && trx.Cmp(cap) >= 0, err
}

// The scanner's newest block to sign under (ScannedReference); false defers the claim, with no error when the scanner
// has yet to store one: back-pressure, named here.
func signingReference(ctx context.Context, db *gorm.DB, node Node, lease Lease) (ReferenceBlock, bool, error) {
	block, err := node.NowBlock(ctx)
	if err != nil {
		return ReferenceBlock{}, false, fmt.Errorf("read Tron reference block: %w", err)
	}
	head, err := ReferenceBlockOf(block)
	if err != nil {
		return ReferenceBlock{}, false, err
	}
	reference, err := ScannedReference(ctx, db, lease.BlockchainID, head.Number)
	if errors.Is(err, ErrReferenceUnscanned) {
		applog.L().Info("a withdrawal waits for the scanner's next block to sign under", "lane", "tron",
			"network_id", lease.BlockchainID, "withdrawal_id", lease.WithdrawalID, "node_head", head.Number,
			"reason", err)
		return ReferenceBlock{}, false, nil
	}
	return reference, err == nil, err
}

// The node's answer as a send outcome.
func sendThrough(node Node) func(context.Context, []byte) (SendOutcome, string, error) {
	return func(sendCtx context.Context, wire []byte) (SendOutcome, string, error) {
		accepted, providerReference, sendErr := node.BroadcastRaw(sendCtx, wire)
		if sendErr != nil {
			// Unknown, not failed: a rejection here would admit a second signing.
			return SendAmbiguous, providerReference, sendErr
		}
		if accepted {
			return SendAccepted, providerReference, nil
		}
		return SendRejected, providerReference, nil
	}
}

// A TRC-20 payout signs the energy its simulations need at today's price; false means the claim is done.
func (w *Worker) tokenFeeLimit(ctx context.Context, execution Execution) (int64, bool, error) {
	if execution.ContractAddress == nil {
		return 0, true, nil
	}
	amount, ok := new(big.Int).SetString(execution.AmountAtomic, 10)
	data, err := TRC20TransferData(execution.DestinationAddress, amount)
	if !ok || err != nil {
		return 0, false, errors.Join(err, w.release(ctx, execution.Lease, "signing_failed"))
	}
	own, passed, err := w.simulateTokenTransfer(ctx, execution, amount, data)
	if !passed {
		return 0, false, err
	}
	feeLimit, anyPayout, prices, err := priceTokenTransfer(ctx, w.node, execution, own, data)
	if err != nil {
		return 0, false, errors.Join(err, w.deferClaim(ctx, execution.Lease, "rpc_estimate_failed"))
	}
	// The hold covers what is signed: the fee limit and today's bandwidth beside it.
	limit := new(big.Int).Sub(w.config.MaximumFeeSun,
		new(big.Int).Mul(big.NewInt(TRC20TransferBandwidthBytes), big.NewInt(prices.BandwidthPerByte)))
	limit = slices.MinFunc([]*big.Int{limit, big.NewInt(w.config.FeeLimitSun)}, (*big.Int).Cmp)
	asset := execution.Lease.ChainAssetID
	// Signed short, it would run out of energy and burn its whole limit.
	if feeLimit.Cmp(limit) > 0 {
		if _, waiting := w.feeLimitWaits.LoadOrStore(asset, struct{}{}); !waiting {
			applog.L().Warn("a Tron token payout needs a fee limit above what this deployment may sign at today's "+
				"energy price: its payouts wait, unsigned and uncharged", "network_id", execution.Lease.BlockchainID,
				"asset_id", asset, "fee_limit_sun", feeLimit, "limit_sun", limit,
				"energy_price_sun", prices.EnergyPerUnit, "next_step", "they go out once the price falls; to send "+
					"meanwhile, raise TRON_OUTBOUND_FEE_LIMIT_SUN to at least fee_limit_sun, then recreate the api "+
					"with the new environment (https://fiatless.devforth.io/operate/alerts/payouts#payoutsoverthefeelimit)")
		}
		err := w.deferClaim(ctx, execution.Lease, outbound.FeeAboveLimitCode)
		// The token's other due payouts need as much: they wait, so the payouts behind them go first.
		if anyPayout != nil && anyPayout.Cmp(limit) > 0 {
			return 0, false, errors.Join(err, w.store.holdBackOverTheFeeLimit(ctx, execution.Lease))
		}
		// Only this transfer costs more than a new holder's: the token's other payouts may fit.
		w.liftFeeLimitHold(ctx, execution.Lease)
		return 0, false, err
	}
	if _, waited := w.feeLimitWaits.LoadAndDelete(asset); waited {
		applog.L().Info("a Tron token payout fits its fee limit again: its payouts go out",
			"network_id", execution.Lease.BlockchainID, "asset_id", asset)
	}
	w.liftFeeLimitHold(ctx, execution.Lease)
	return feeLimit.Int64(), true, nil
}

// A hold left in place lapses by itself, so a failed delete only warns.
func (w *Worker) liftFeeLimitHold(ctx context.Context, lease Lease) {
	if err := w.store.endFeeLimitHold(ctx, lease); err != nil {
		applog.L().Warn("the Tron token's hold over the fee limit was not lifted: its payouts are claimed again when "+
			"it ends", "network_id", lease.BlockchainID, "asset_id", lease.ChainAssetID, "error", err)
	}
}

// A destination that empties its balance before the payout lands is written as a new holder; anyPayout is what every
// payout of the token needs, nil when the token refused a new holder.
func priceTokenTransfer(
	ctx context.Context, node Node, execution Execution, own Energy, data []byte,
) (feeLimit, anyPayout *big.Int, prices FeePrices, err error) {
	newHolder, err := node.SimulateTRC20Transfer(ctx, execution.SourceAddress, *execution.ContractAddress,
		evmoutbound.NewHolderTransferData(data))
	held := &newHolder
	if errors.Is(err, ErrTransferRefused) {
		held, err = nil, nil
	}
	if err != nil {
		return nil, nil, FeePrices{}, err
	}
	if prices, err = node.FeePricesAtHead(ctx); err != nil {
		return nil, nil, FeePrices{}, err
	}
	factor, err := node.EnergyFactor(ctx, *execution.ContractAddress)
	if err != nil {
		return nil, nil, FeePrices{}, err
	}
	if feeLimit, err = TRC20FeeLimitSun(prices, factor, own, held); err != nil || held == nil {
		return feeLimit, nil, prices, err
	}
	anyPayout, err = TRC20FeeLimitSun(prices, factor, newHolder, held)
	return feeLimit, anyPayout, prices, err
}

// A refused token transfer would burn its fee and pay nothing, so it fails unsigned; false means the claim is done.
func (w *Worker) simulateTokenTransfer(
	ctx context.Context, execution Execution, amount *big.Int, data []byte,
) (Energy, bool, error) {
	// The gate's reading can predate a spend: a treasury short of the amount at the head waits as the gate would.
	short := func() (bool, error) {
		held, err := w.node.TRC20BalanceAtHead(ctx, *execution.ContractAddress, execution.SourceAddress)
		if err != nil || held == nil {
			return true, errors.Join(err, w.deferClaim(ctx, execution.Lease, "rpc_estimate_failed"))
		}
		if held.Cmp(amount) < 0 {
			return true, w.deferClaim(ctx, execution.Lease, treasuryHeldBackCode)
		}
		return false, nil
	}
	seen, clockErr := dbclock.Wall(w.store.db.WithContext(ctx))
	energy, refused := w.node.SimulateTRC20Transfer(ctx, execution.SourceAddress, *execution.ContractAddress, data)
	if errors.Is(refused, ErrTransferRefused) {
		if waits, err := short(); waits {
			return Energy{}, false, err
		}
		// Asked again past the whole balance: a refill since the first answer pays, a second refusal is the token's.
		energy, refused = w.node.SimulateTRC20Transfer(ctx, execution.SourceAddress, *execution.ContractAddress, data)
	}
	if refused == nil {
		_, err := treasurycustody.LiftTransferRefusal(ctx, w.store.db, execution.Lease.BlockchainID,
			execution.Lease.ChainAssetID, seen)
		if err := cmp.Or(clockErr, err); err != nil {
			applog.L().Warn("the Tron token's cleared refusal was not recorded; payouts continue", "error", err)
		}
		return energy, true, nil
	}
	if !errors.Is(refused, ErrTransferRefused) {
		return Energy{}, false, errors.Join(refused, w.deferClaim(ctx, execution.Lease, "rpc_estimate_failed"))
	}
	// The treasury's transfer to itself tells its own refusal (a freeze, a pause) from the destination's or the amount's.
	self, err := TRC20TransferData(execution.SourceAddress, big.NewInt(1))
	if err != nil {
		return Energy{}, false, errors.Join(err, w.release(ctx, execution.Lease, "signing_failed"))
	}
	_, probe := w.node.SimulateTRC20Transfer(ctx, execution.SourceAddress, *execution.ContractAddress, self)
	if probe != nil && !errors.Is(probe, ErrTransferRefused) {
		return Energy{}, false, errors.Join(probe, w.deferClaim(ctx, execution.Lease, "rpc_estimate_failed"))
	}
	// A spend since the balance was read refuses the treasury's own transfer too: blamed only on a whole balance.
	if probe != nil {
		if waits, err := short(); waits {
			return Energy{}, false, err
		}
	}
	code, message, err := treasurycustody.TokenRefusal(ctx, w.store.db, execution.Lease.BlockchainID,
		execution.Lease.ChainAssetID, probe != nil, seen)
	return Energy{}, false, errors.Join(clockErr, err, w.store.FailUnsignedClaim(ctx, execution.Lease, code, message))
}

// At once: recovery requeues an unsigned claim only once its lease has expired.
func (w *Worker) release(ctx context.Context, lease Lease, code string) error {
	if err := w.store.ReleaseClaim(ctx, lease, w.config.RetryDelay, code); err != nil {
		return fmt.Errorf("release the claim after %s: %w", code, err)
	}
	return nil
}

// Back-pressure: the node did not answer, so the claim goes back with its attempt refunded.
func (w *Worker) deferClaim(ctx context.Context, lease Lease, code string) error {
	if err := w.store.lane.DeferUnsignedClaim(ctx, lease, w.config.RetryDelay, code); err != nil {
		return fmt.Errorf("defer the claim after %s: %w", code, err)
	}
	return nil
}

// A claim whose worker died before signing has no intent, so nothing below would find it.
func (w *Worker) RecoverExpired(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidWorker
	}
	return recoverExpired(ctx, w.store, w.config)
}

func recoverExpired(ctx context.Context, store *Store, config WorkerConfig) error {
	return errors.Join(store.lane.RequeueStrandedClaims(ctx, config.NetworkIDs), recoverSigned(ctx, store, config))
}

// Adoption first: frozen money is the worse mistake. ErrStillLive means nothing is provable yet.
func recoverSigned(ctx context.Context, store *Store, config WorkerConfig) error {
	if _, err := store.AdoptLandedTransaction(ctx, config.NetworkIDs); err != nil &&
		!errors.Is(err, ErrNothingLanded) {
		return err
	}
	_, err := store.RecoverNext(ctx, config.Owner, config.NetworkIDs, config.RetryDelay, config.Absence)
	if errors.Is(err, ErrStillLive) {
		return nil
	}
	return err
}

func ReferenceBlockOf(block *api.BlockExtention) (ReferenceBlock, error) {
	if block == nil || block.BlockHeader == nil ||
		block.BlockHeader.RawData == nil || len(block.Blockid) != 32 {
		return ReferenceBlock{}, errors.New("Tron reference block is incomplete")
	}
	if block.BlockHeader.RawData.Number < 0 {
		return ReferenceBlock{}, errors.New("Tron reference block number is negative")
	}
	return ReferenceBlock{
		Number: block.BlockHeader.RawData.Number,
		ID:     append([]byte(nil), block.Blockid...),
	}, nil
}
