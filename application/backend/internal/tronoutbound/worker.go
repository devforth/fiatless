package tronoutbound

import (
	"context"
	"errors"
	"fiatless/internal/applog"
	"fiatless/internal/outbound"
	"fiatless/internal/treasurycustody"
	"fmt"
	"math/big"
	"strings"
	"time"

	api "fiatless/pkg/proto/tron/api"

	"github.com/google/uuid"
)

type Node interface {
	NowBlock(context.Context) (*api.BlockExtention, error)
	// An unknown outcome is an error, never a rejection.
	BroadcastRaw(ctx context.Context, wire []byte) (accepted bool, reference string, err error)
	// Spendable sun, frozen excluded; a missing account is zero.
	AccountBalanceAtHead(ctx context.Context, address string) (*big.Int, error)
	TRC20BalanceAtHead(ctx context.Context, contract, holder string) (*big.Int, error)
	// A revert, or a return but true with no Transfer logged, is ErrTransferRefused; any other error is no answer.
	SimulateTRC20Transfer(ctx context.Context, owner, contract string, data []byte) error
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
}

type Worker struct {
	store  *Store
	node   Node
	signer Signer
	config WorkerConfig
}

var ErrInvalidWorker = errors.New("invalid Tron outbound worker")

const (
	// Burned beside a TRC-20 call's fee limit, at Tron's 1000 sun a byte.
	trc20BandwidthCeilingSun = TRC20TransferBandwidthBytes * 1000
	// A TRX payout that activates its recipient: 1 TRX, plus 0.1 TRX in place of its bandwidth.
	accountActivatingPayoutSun = 1_100_000
)

func NewWorker(store *Store, node Node, signer Signer, config WorkerConfig) (*Worker, error) {
	if store == nil || node == nil || signer == nil {
		return nil, ErrInvalidWorker
	}
	config.Owner = strings.TrimSpace(config.Owner)
	config.ProviderID = strings.TrimSpace(config.ProviderID)
	if config.Owner == "" || len(config.Owner) > 255 || config.ProviderID == "" ||
		len(config.NetworkIDs) == 0 || config.LeaseDuration <= 0 ||
		config.RetryDelay < 0 || config.FeeLimitSun < 0 ||
		config.MaximumFeeSun == nil || config.MaximumFeeSun.Sign() <= 0 {
		return nil, ErrInvalidWorker
	}
	if config.ExpirationWindow <= 0 || config.ExpirationWindow > maxExpirationWindow {
		return nil, fmt.Errorf(
			"%w: expiration window must be positive and at most %s",
			ErrInvalidWorker, maxExpirationWindow)
	}
	// A transaction outliving its lease could be re-signed elsewhere while still includable.
	if config.ExpirationWindow >= config.LeaseDuration {
		return nil, fmt.Errorf(
			"%w: expiration window must be shorter than the lease duration",
			ErrInvalidWorker)
	}
	// The hold is the most either kind of payout burns at today's prices; a charge past it settles beside an incident.
	bound := new(big.Int).Add(big.NewInt(config.FeeLimitSun), big.NewInt(trc20BandwidthCeilingSun))
	if bound.Cmp(big.NewInt(accountActivatingPayoutSun)) < 0 {
		bound.SetInt64(accountActivatingPayoutSun)
	}
	if config.MaximumFeeSun.Cmp(bound) < 0 {
		return nil, fmt.Errorf(
			"%w: TRON_OUTBOUND_MAX_FEE_SUN is below what a payout can burn: TRON_OUTBOUND_FEE_LIMIT_SUN plus %d sun "+
				"of bandwidth for a TRC-20 call, %d sun for a TRX payout that activates its recipient: raise it, or "+
				"lower TRON_OUTBOUND_FEE_LIMIT_SUN, and recreate the api with the new environment",
			ErrInvalidWorker, trc20BandwidthCeilingSun, accountActivatingPayoutSun)
	}
	return &Worker{store: store, node: node, signer: signer, config: config}, nil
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
	return errors.Join(err, w.processFundable(ctx, treasury))
}

func (w *Worker) processFundable(ctx context.Context, treasury TreasuryReading) error {
	execution, err := w.store.claimFundable(ctx, w.config.Owner, w.config.NetworkIDs,
		w.config.LeaseDuration, treasury, w.config.MaximumFeeSun)
	if errors.Is(err, ErrNoWork) {
		return w.store.markTreasuryHeldBack(ctx, w.config.NetworkIDs, treasury, w.config.MaximumFeeSun)
	}
	if err != nil {
		return err
	}
	if passed, err := w.simulateTokenTransfer(ctx, *execution); !passed {
		return err
	}

	// Until the intent exists every failure must release the claim: recovery can only find intents.
	block, err := w.node.NowBlock(ctx)
	if err != nil {
		return errors.Join(
			fmt.Errorf("read Tron reference block: %w", err),
			w.deferClaim(ctx, execution.Lease, "reference_block_unavailable"))
	}
	reference, err := ReferenceBlockOf(block)
	if err != nil {
		return errors.Join(err,
			w.deferClaim(ctx, execution.Lease, "reference_block_unavailable"))
	}

	request := SigningRequest{
		Reference: reference, ExpirationAfter: w.config.ExpirationWindow,
		MaximumFeeSun: new(big.Int).Set(w.config.MaximumFeeSun),
		FeeLimitSun:   w.config.FeeLimitSun, ProviderID: w.config.ProviderID,
		Treasury: &treasury,
	}
	prepared, err := w.store.PrepareSignedTransaction(
		ctx, execution.Lease, w.signer, request)
	if err != nil {
		if outbound.IsInsufficientBalance(err) {
			// A precondition, not a delivery: fail now rather than retry to the same answer.
			return w.store.FailUnsignedClaim(ctx, execution.Lease,
				"insufficient_balance", "insufficient confirmed balance for withdrawal")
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

	_, err = w.store.Broadcast(ctx, prepared,
		func(sendCtx context.Context, wire []byte) (SendOutcome, string, error) {
			accepted, providerReference, sendErr := w.node.BroadcastRaw(sendCtx, wire)
			if sendErr != nil {
				// Unknown, not failed: a rejection here would admit a second signing.
				return SendAmbiguous, providerReference, sendErr
			}
			if accepted {
				return SendAccepted, providerReference, nil
			}
			return SendRejected, providerReference, nil
		})
	return err
}

// A refused token transfer would burn its fee and pay nothing, so it fails unsigned; false means the claim is done.
func (w *Worker) simulateTokenTransfer(ctx context.Context, execution Execution) (bool, error) {
	if execution.ContractAddress == nil {
		return true, nil
	}
	amount, ok := new(big.Int).SetString(execution.AmountAtomic, 10)
	data, err := TRC20TransferData(execution.DestinationAddress, amount)
	if !ok || err != nil {
		return false, errors.Join(err, w.release(ctx, execution.Lease, "signing_failed"))
	}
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
	refused := w.node.SimulateTRC20Transfer(ctx, execution.SourceAddress, *execution.ContractAddress, data)
	if errors.Is(refused, ErrTransferRefused) {
		if waits, err := short(); waits {
			return false, err
		}
		// Asked again past the whole balance: a refill since the first answer pays, a second refusal is the token's.
		refused = w.node.SimulateTRC20Transfer(ctx, execution.SourceAddress, *execution.ContractAddress, data)
	}
	if refused == nil {
		if err := treasurycustody.RecordTransferRefusal(ctx, w.store.db, execution.Lease.BlockchainID,
			execution.Lease.ChainAssetID, false); err != nil {
			applog.L().Warn("the Tron token's cleared refusal was not recorded; payouts continue", "error", err)
		}
		return true, nil
	}
	if !errors.Is(refused, ErrTransferRefused) {
		return false, errors.Join(refused, w.deferClaim(ctx, execution.Lease, "rpc_estimate_failed"))
	}
	// The treasury's transfer to itself tells its own refusal (a freeze, a pause) from the destination's or the amount's.
	self, err := TRC20TransferData(execution.SourceAddress, big.NewInt(1))
	if err != nil {
		return false, errors.Join(err, w.release(ctx, execution.Lease, "signing_failed"))
	}
	probe := w.node.SimulateTRC20Transfer(ctx, execution.SourceAddress, *execution.ContractAddress, self)
	if probe != nil && !errors.Is(probe, ErrTransferRefused) {
		return false, errors.Join(probe, w.deferClaim(ctx, execution.Lease, "rpc_estimate_failed"))
	}
	// A spend since the balance was read refuses the treasury's own transfer too: blamed only on a whole balance.
	if probe != nil {
		if waits, err := short(); waits {
			return false, err
		}
	}
	code, message, err := treasurycustody.TokenRefusal(ctx, w.store.db, execution.Lease.BlockchainID,
		execution.Lease.ChainAssetID, probe != nil)
	return false, errors.Join(err, w.store.FailUnsignedClaim(ctx, execution.Lease, code, message))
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
	return errors.Join(w.store.lane.RequeueStrandedClaims(ctx, w.config.NetworkIDs), w.recoverSigned(ctx))
}

// Adoption first: frozen money is the worse mistake. ErrStillLive means nothing is provable yet.
func (w *Worker) recoverSigned(ctx context.Context) error {
	if _, err := w.store.AdoptLandedTransaction(ctx, w.config.NetworkIDs); err != nil &&
		!errors.Is(err, ErrNothingLanded) {
		return err
	}
	_, err := w.store.RecoverNext(
		ctx, w.config.Owner, w.config.NetworkIDs, w.config.RetryDelay)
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
