package solanaoutbound

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/applog"
	chainsolana "github.com/devforth/fiatless/application/backend/internal/chainsync/solana"
	"github.com/devforth/fiatless/application/backend/internal/dbclock"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/treasurycustody"

	"github.com/gagliardetto/solana-go"
	"github.com/google/uuid"
)

type Node interface {
	Treasury(ctx context.Context, address string) (TreasuryBalance, error)
	TokenBalance(ctx context.Context, owner, mint string) (uint64, error)
	Send(ctx context.Context, encoded string) (SendOutcome, string, error)
	DestinationAccountRent(ctx context.Context, owner, mint string) (rent int64, missing bool, err error)
	// Nil when owner is a wallet a token account can be derived for.
	DestinationOwner(ctx context.Context, owner string) error
	// The dry run of an unsigned transaction: nil if it would succeed, else Solana's TransactionError.
	Simulate(ctx context.Context, transaction []byte) (any, error)
}

type WorkerConfig struct {
	Owner         string
	NetworkIDs    []uuid.UUID
	LeaseDuration time.Duration
	FeeLamports   int64
	RetryDelay    time.Duration
	ProviderID    string
}

type Worker struct {
	store  *Store
	node   Node
	signer Signer
	config WorkerConfig
	// The payable figure's rent minimums, as the node last answered them.
	rent atomic.Pointer[rentMinimums]
	// An idle lane asks for them once, so the treasury figure has them before any payout is due.
	rentAsked atomic.Bool
}

// Once a process: a due payout reads them again with the treasury, and the cluster changes them only by a feature.
func (w *Worker) readRentOnce(ctx context.Context) {
	if !w.rentAsked.CompareAndSwap(false, true) {
		return
	}
	treasury, err := w.node.Treasury(ctx, w.signer.Address())
	if err != nil {
		applog.L().Warn("the Solana rent minimums were not read; the treasury figure holds mainnet's until a payout's "+
			"cycle reads them", "error", err)
		return
	}
	w.storeRent(treasury)
}

func (w *Worker) storeRent(treasury TreasuryBalance) {
	if treasury.RentExemptLamports > 0 && treasury.TokenAccountRentLamports > 0 {
		w.rent.Store(&rentMinimums{account: treasury.RentExemptLamports, tokenAccount: treasury.TokenAccountRentLamports})
	}
}

var ErrInvalidWorker = errors.New("invalid Solana outbound worker")

func NewWorker(store *Store, node Node, signer Signer, config WorkerConfig) (*Worker, error) {
	config, err := config.checked()
	if store == nil || node == nil || signer == nil || err != nil {
		return nil, ErrInvalidWorker
	}
	return &Worker{store: store, node: node, signer: signer, config: config}, nil
}

func (config WorkerConfig) checked() (WorkerConfig, error) {
	config.Owner = strings.TrimSpace(config.Owner)
	config.ProviderID = strings.TrimSpace(config.ProviderID)
	if config.Owner == "" || len(config.Owner) > 255 || config.ProviderID == "" ||
		len(config.NetworkIDs) == 0 || config.LeaseDuration <= 0 ||
		config.RetryDelay < 0 || config.FeeLamports <= 0 {
		return WorkerConfig{}, ErrInvalidWorker
	}
	return config, nil
}

func (w *Worker) ProcessNext(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidWorker
	}
	due, err := w.store.hasDueWithdrawal(ctx, w.config.NetworkIDs, false)
	if err != nil {
		return err
	}
	if !due {
		w.readRentOnce(ctx)
		return nil
	}
	// Before the claim, so the gate holds back what these balances cannot fund.
	treasury, err := w.node.Treasury(ctx, w.signer.Address())
	if err != nil {
		// Unclaimed: a claim spends an attempt, and an unanswered read is not a delivery.
		return err
	}
	w.storeRent(treasury)
	if treasury.Tokens, treasury.Unread, err = w.treasuryTokens(ctx); err != nil {
		return err
	}
	execution, err := w.store.claimFundable(ctx, w.config.Owner, w.config.NetworkIDs,
		w.config.LeaseDuration, treasury, w.config.FeeLamports)
	if errors.Is(err, ErrNoWork) {
		return w.store.markHeldBack(ctx, w.config.NetworkIDs, treasury, w.config.FeeLamports)
	}
	if err != nil {
		return err
	}

	request := SigningRequest{FeeLamports: w.config.FeeLamports, ProviderID: w.config.ProviderID, Treasury: &treasury}
	// Asked before the blockhash: the lookup is slow and the blockhash is perishable.
	request.DestinationAccountRentLamports, err = openingRent(ctx, w.node, *execution, treasury)
	switch {
	// Unusable is an answer and spends the attempt; unknown is back-pressure and does not.
	case errors.Is(err, ErrDestinationAccountUnusable):
		return errors.Join(err, w.release(ctx, execution.Lease, destinationUnusableCode))
	case err != nil:
		return errors.Join(err, w.deferClaim(ctx, execution.Lease, destinationUnknownCode))
	}
	if passed, err := w.dryRun(ctx, *execution, request); !passed {
		return err
	}

	request.Window, err = ScannedWindow(ctx, w.store.db, execution.Lease.BlockchainID)
	if errors.Is(err, ErrBlockhashUnscanned) {
		// The scanner's wait, its checkpoint's to name, never this lane's failure: no attempt spent.
		applog.L().Info("a payout waits for the scanner's next block to sign under", "lane", "solana",
			"network_id", execution.Lease.BlockchainID, "reason", err)
		return w.deferClaim(ctx, execution.Lease, "blockhash_unavailable")
	}
	if err != nil {
		return errors.Join(
			fmt.Errorf("read a Solana blockhash window: %w", err),
			w.deferClaim(ctx, execution.Lease, "blockhash_unavailable"))
	}

	prepared, err := w.store.PrepareSignedTransaction(ctx, execution.Lease, w.signer, request)
	if err != nil {
		if outbound.IsInsufficientBalance(err) {
			// A precondition, not a delivery: fail now rather than retry to the same answer.
			return w.store.FailUnsignedClaim(ctx, execution.Lease,
				"insufficient_balance", "insufficient confirmed balance for the payout")
		}
		if outbound.IsCheckpointUnavailable(err) {
			return errors.Join(err, w.deferClaim(ctx, execution.Lease, outbound.CheckpointUnavailableCode))
		}
		// Bytes this network already holds: the blockhash has not moved since they were signed. Wait, uncharged.
		if outbound.IsSameSignedBytes(err) {
			return w.deferClaim(ctx, execution.Lease, "blockhash_unavailable")
		}
		switch {
		case errors.Is(err, ErrTreasuryRentFloor):
			return errors.Join(err,
				w.store.lane.DeferUnsignedClaim(ctx, execution.Lease, outbound.NotNowRetryDelay, treasuryHeldBackCode))
		case errors.Is(err, ErrTreasuryTokensShort):
			return errors.Join(err,
				w.store.lane.DeferUnsignedClaim(ctx, execution.Lease, outbound.NotNowRetryDelay, fundsHeldBackCode))
		}
		return errors.Join(err, w.release(ctx, execution.Lease, "signing_failed"))
	}
	_, err = w.store.Broadcast(ctx, prepared, w.node.Send)
	return err
}

const (
	destinationUnusableCode = "destination_token_account_unusable"
	destinationUnknownCode  = "destination_token_account_unknown"
)

// What the treasury pays to open the token account at an address of others: nothing where it stands, else the whole
// minimum, never the shortfall read, since its owner can empty a prefunded address first.
func openingRent(ctx context.Context, node Node, execution Execution, treasury TreasuryBalance) (int64, error) {
	if execution.Mint == "" {
		return 0, nil
	}
	missing := false
	err := node.DestinationOwner(ctx, execution.DestinationAddress)
	if err == nil {
		_, missing, err = node.DestinationAccountRent(ctx, execution.DestinationAddress, execution.Mint)
	}
	if err != nil {
		return 0, fmt.Errorf("read the Solana destination token account: %w", err)
	}
	if !missing {
		return 0, nil
	}
	return int64(treasury.TokenAccountRentLamports), nil //nolint:gosec // G115: rentExempt held it to maxRentLamports
}

// A transfer the node would include and fail burns its fee for nothing, so it fails unsigned instead.
func (w *Worker) dryRun(ctx context.Context, execution Execution, request SigningRequest) (bool, error) {
	// Any blockhash: the node runs it under a fresh one.
	plan, err := transferPlan(execution, BlockhashWindow{Blockhash: solana.Hash{}.String()}, request)
	var wire []byte
	if err == nil {
		wire, err = UnsignedTransfer(plan)
	}
	if err != nil {
		return false, errors.Join(err, w.release(ctx, execution.Lease, "signing_failed"))
	}
	seen, clockErr := dbclock.Wall(w.store.db.WithContext(ctx))
	failure, err := w.node.Simulate(ctx, wire)
	if errors.Is(err, errNoDryRun) {
		applog.L().Warn("the Solana node will not run the dry run; the payout goes to the send unchecked", "error", err)
		return true, nil
	}
	if err != nil {
		return false, errors.Join(fmt.Errorf("simulate the Solana transfer: %w", err),
			w.deferClaim(ctx, execution.Lease, "rpc_estimate_failed"))
	}
	tokenTransfer := -1
	if plan.Mint != "" {
		// After the token account's creation, when the plan creates it.
		tokenTransfer = 0
		if plan.CreateDestinationAccount {
			tokenTransfer = 1
		}
	}
	switch judgeDryRun(failure, tokenTransfer) {
	case dryRunPasses:
		_, err := treasurycustody.LiftTransferRefusal(ctx, w.store.db, execution.Lease.BlockchainID,
			execution.Lease.ChainAssetID, seen)
		if err := cmp.Or(clockErr, err); err != nil {
			applog.L().Warn("the Solana asset's cleared refusal was not recorded; payouts continue", "error", err)
		}
		return true, nil
	case dryRunNotNow:
		return false, errors.Join(fmt.Errorf("Solana simulateTransaction answered %v; the payout waits", failure),
			w.store.lane.DeferUnsignedClaim(ctx, execution.Lease, outbound.NotNowRetryDelay, "rpc_estimate_failed"))
	case dryRunShortOfSOL:
		// A spend since the gate's reading: a wait for funds, as the gate names it.
		return false, w.store.lane.DeferUnsignedClaim(ctx, execution.Lease, outbound.NotNowRetryDelay, treasuryHeldBackCode)
	case dryRunShortOfTokens:
		return false, w.store.lane.DeferUnsignedClaim(ctx, execution.Lease, outbound.NotNowRetryDelay, fundsHeldBackCode)
	}
	answer, _ := json.Marshal(failure)
	code, message, err := treasurycustody.NodeRefusal(ctx, w.store.db, execution.Lease.WithdrawalID,
		execution.Lease.BlockchainID, execution.Lease.ChainAssetID, "Solana simulateTransaction answered "+string(answer))
	return false, errors.Join(err, w.store.FailUnsignedClaim(ctx, execution.Lease, code, message))
}

type dryRunAnswer int

const (
	dryRunPasses dryRunAnswer = iota
	dryRunNotNow
	dryRunShortOfSOL
	dryRunShortOfTokens
	dryRunRefuses
)

// TransactionErrors that say "not now": the cluster's limits, a blockhash it lost, an account in use.
var notNowFailures = map[string]bool{
	"BlockhashNotFound": true, "AccountInUse": true, "ClusterMaintenance": true, "TooManyAccountLocks": true,
	"WouldExceedMaxBlockCostLimit": true, "WouldExceedMaxAccountCostLimit": true, "WouldExceedMaxVoteCostLimit": true,
	"WouldExceedAccountDataBlockLimit": true, "WouldExceedAccountDataTotalLimit": true,
	"ProgramExecutionTemporarilyRestricted": true, "ResanitizationNeeded": true, "ProgramCacheHitMaxLimit": true,
}

// tokenTransfer is the SPL transfer's instruction, -1 for SOL. Everything not named here refuses the payout for good.
func judgeDryRun(failure any, tokenTransfer int) dryRunAnswer {
	switch failure := failure.(type) {
	case nil:
		return dryRunPasses
	case string:
		switch {
		case notNowFailures[failure]:
			return dryRunNotNow
		case failure == "InsufficientFundsForFee", failure == "AccountNotFound":
			return dryRunShortOfSOL
		}
	case map[string]any:
		// Custom error 1: ResultWithNegativeLamports in the system program, InsufficientFunds in the token program.
		if step, ok := failure["InstructionError"].([]any); ok && len(step) == 2 {
			if custom, _ := step[1].(map[string]any); fmt.Sprint(custom["Custom"]) == "1" {
				if fmt.Sprint(step[0]) == strconv.Itoa(tokenTransfer) {
					return dryRunShortOfTokens
				}
				return dryRunShortOfSOL
			}
		}
		// Account 0 is the fee payer, the treasury: below its rent floor.
		if shortOfRent(failure, 0) {
			return dryRunShortOfSOL
		}
		for kind := range failure {
			if notNowFailures[kind] {
				return dryRunNotNow
			}
		}
	}
	return dryRunRefuses
}

// Whether the transaction would leave this account of its list below the rent-exempt minimum.
func shortOfRent(failure any, account int) bool {
	kinds, _ := failure.(map[string]any)
	rent, ok := kinds["InsufficientFundsForRent"].(map[string]any)
	return ok && fmt.Sprint(rent["account_index"]) == strconv.Itoa(account)
}

// The treasury's account for every mint a due payout sends; a mint that will not parse is left out, so held back. A
// read the node does not answer leaves that mint's payouts waiting on it, never the others'.
func (w *Worker) treasuryTokens(ctx context.Context) (map[uuid.UUID]uint64, []uuid.UUID, error) {
	due, err := w.store.dueSPLAssets(ctx, w.config.NetworkIDs, false)
	if err != nil {
		return nil, nil, err
	}
	tokens := make(map[uuid.UUID]uint64, len(due))
	var unread []uuid.UUID
	for _, asset := range due {
		mint, err := chainsolana.NormalizeAddress(asset.Mint)
		if err != nil {
			continue
		}
		balance, err := w.node.TokenBalance(ctx, w.signer.Address(), mint)
		if err != nil {
			applog.L().Warn("the Solana treasury's token balance was not read; that mint's payouts wait",
				"mint", mint, "error", err)
			unread = append(unread, asset.ChainAssetID)
			continue
		}
		tokens[asset.ChainAssetID] = balance
	}
	return tokens, unread, nil
}

// A claim whose worker died before signing has no intent, so nothing below would find it.
func (w *Worker) RecoverExpired(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidWorker
	}
	return w.store.recover(ctx, w.config)
}

// Every kind of the network's withdrawals, whichever instance runs it; a landed hash is adopted before any timeout.
func (s *Store) recover(ctx context.Context, config WorkerConfig) error {
	stranded := s.lane.RequeueStrandedClaims(ctx, config.NetworkIDs)
	err := s.AdoptLanded(ctx, config.NetworkIDs)
	if err == nil || !errors.Is(err, ErrStillLive) {
		return errors.Join(stranded, err)
	}
	// Our own newest block stands for the cluster's height too: the node's figure would let it call a live send dead.
	ingested, err := s.scannedHorizon(ctx, config.NetworkIDs)
	if errors.Is(err, ErrStillLive) {
		// No usable watermark yet.
		return stranded
	}
	if err == nil {
		err = s.RecoverExpired(ctx, config.Owner, config.NetworkIDs, ingested.BlockHeight, ingested, config.RetryDelay)
	}
	if errors.Is(err, ErrStillLive) {
		return stranded
	}
	return errors.Join(stranded, err)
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

func (s *Store) FailUnsignedClaim(ctx context.Context, lease Lease, code, message string) error {
	if s == nil || s.lane == nil {
		return ErrInvalidStore
	}
	err := s.lane.FailUnsignedClaim(ctx, lease, code, message)
	if errors.Is(err, outbound.ErrClaimSigned) {
		return ErrStillLive
	}
	return err
}

// Refuses once an intent exists: a re-sign could take a fresh blockhash while the first is still includable.
func (s *Store) ReleaseClaim(
	ctx context.Context, lease Lease, retryDelay time.Duration, code string,
) error {
	if s == nil || s.lane == nil {
		return ErrInvalidStore
	}
	err := s.lane.ReleaseUnsignedClaim(ctx, lease, retryDelay, code)
	if errors.Is(err, outbound.ErrClaimSigned) {
		return ErrStillLive
	}
	return err
}
