package evmsweep

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"fiatless/internal/models"
	"fiatless/internal/solanaoutbound"

	"github.com/gagliardetto/solana-go"
	"github.com/google/uuid"
)

// ErrSolanaSweepBroadcastRefused reports a cluster that did not accept the
// bytes. It is deliberately an ERROR rather than a rejection: see
// broadcastSolanaSweep for why a Solana refusal is not proof of a non-send.
var ErrSolanaSweepBroadcastRefused = errors.New("Solana cluster refused the sweep broadcast")

// SolanaSweepBroadcaster is the one capability SolanaSweepRPC deliberately
// lacks, for the reason TronSweepBroadcaster's doc states once: keeping send on
// a separate interface stops an observation or planning path from broadcasting
// even by mistake. *solanaoutbound.NodeRPC satisfies both, which is fine: the
// split is at the call site, not at the implementation.
type SolanaSweepBroadcaster interface {
	Send(ctx context.Context, encoded string) (solanaoutbound.SendOutcome, string, error)
}

type SolanaSweepWorkerConfig struct {
	Owner            string
	LeaseDuration    time.Duration
	PlanningPageSize int
	NodeTimeout      time.Duration
	BroadcastTimeout time.Duration
}

// SolanaSweepWorker drives one Solana cluster through the whole consolidation
// lane. See TronSweepWorker for why it embeds chainSweepWorker rather than
// reusing TronSweepWorker or SweepWorker: SweepWorkerNode is stated in
// go-ethereum types, and there is no Solana value to put in any of them.
type SolanaSweepWorker struct {
	chainSweepWorker

	observation SolanaObservationNetwork
	planning    SolanaPlanningNetwork
	broadcaster SolanaSweepBroadcaster
}

func NewSolanaSweepWorker(
	store *Store,
	executions *ExecutionStore,
	observation SolanaObservationNetwork,
	planning SolanaPlanningNetwork,
	broadcaster SolanaSweepBroadcaster,
	config SolanaSweepWorkerConfig,
) (*SolanaSweepWorker, error) {
	if nilInterface(broadcaster) {
		return nil, ErrInvalidSweepWorker
	}
	// Both network views must name the same cluster. They are separate values
	// so each can be constructed where its own evidence lives, but a worker
	// that observed one cluster and planned against another would quote a fee
	// for a chain the transaction is never broadcast to.
	if observation.blockchainID == uuid.Nil ||
		observation.blockchainID != planning.blockchainID ||
		observation.reference != planning.reference ||
		observation.provider != planning.provider {
		return nil, ErrInvalidSweepWorker
	}
	if !validSolanaReservationNetwork(planning) {
		return nil, ErrInvalidSweepWorker
	}
	if executions == nil || nilInterface(executions.solanaResolver) {
		// The store decides which family it can sign for, and a store built for
		// another one would take leases here and refuse every signature -- a
		// lane that runs its whole schedule and consolidates nothing.
		return nil, ErrInvalidSweepWorker
	}
	worker := &SolanaSweepWorker{
		observation: observation, planning: planning, broadcaster: broadcaster,
	}
	inner, err := newChainSweepWorker(
		store, executions, SolanaProfile, observation.blockchainID, worker,
		WorkerConfig{
			Owner: config.Owner, LeaseDuration: config.LeaseDuration,
			PlanningPageSize: config.PlanningPageSize, NodeTimeout: config.NodeTimeout,
			BroadcastTimeout: config.BroadcastTimeout,
		},
	)
	if err != nil {
		return nil, err
	}
	worker.chainSweepWorker = *inner
	return worker, nil
}

func (w SolanaSweepWorker) String() string { return "<Solana sweep worker>" }

func (w SolanaSweepWorker) GoString() string { return w.String() }

// solanaSweepStandards are the two asset standards this lane can consolidate.
//
// Token-2022 is deliberately absent. Its transfer hooks and transfer fee mean
// the amount that ARRIVES is not the amount sent, and a consolidation plan is
// built from the amount it expects to move -- so it is refused by name in
// sweepableStandards rather than swept on an assumption.
var solanaSweepStandards = []models.AssetStandard{
	models.AssetStandardNative,
	models.AssetStandardSolanaSPL,
}

// Namespace, Standards, reserve, prepare and broadcast are SolanaSweepWorker's
// implementation of chainLane.

func (w *SolanaSweepWorker) Namespace() string { return SolanaProfile.Namespace }

func (w *SolanaSweepWorker) Standards() []models.AssetStandard { return solanaSweepStandards }

// reserve is Solana's ReserveNext body: observe the standard the item carries,
// then reserve the matching plan.
//
// The asset standard decides the whole path: which balance is read and which
// planner prices it. It comes from the session's chain asset rather than being
// inferred, because a SOL and an SPL consolidation of the same address are
// otherwise indistinguishable here.
func (w *SolanaSweepWorker) reserve(
	ctx context.Context, candidate sweepReservationCandidate,
) error {
	observationID, err := w.observeForStandard(ctx, candidate)
	if err != nil {
		return err
	}
	planningContext, cancelPlanning := context.WithTimeout(ctx, w.nodeTimeout)
	defer cancelPlanning()
	request := ReservePlanRequest{
		ItemID:           candidate.ItemID,
		ObservationID:    observationID,
		ReservationToken: solanaSweepReservationToken(candidate.ItemID),
		ReservedBy:       w.owner,
	}
	if candidate.Standard == models.AssetStandardNative {
		_, _, err = w.store.ReserveLatestSolanaNativePlan(planningContext, request, w.planning)
	} else {
		_, _, err = w.store.ReserveLatestSolanaSPLPlan(planningContext, request, w.planning)
	}
	return err
}

func (w *SolanaSweepWorker) prepare(
	ctx context.Context, lease PreparationLease,
) (*PreparedSweepAttempt, error) {
	return w.executions.PrepareSolanaSignedAttempt(ctx, lease, w.planning)
}

func (w *SolanaSweepWorker) broadcast(
	ctx context.Context, wire []byte, expectedHash string,
) (string, error) {
	return w.broadcastSolanaSweep(ctx, wire, expectedHash)
}

// broadcastSolanaSweep sends the exact persisted bytes.
//
// # Why anything but an accepted send is an ERROR
//
// BroadcastInitial records a returned error as AMBIGUOUS rather than rejected,
// and on this chain that is the honest classification for everything except a
// clean accept. A Solana preflight failure and a lost connection are
// indistinguishable from outside, and one of the shapes the cluster returns —
// "already processed" — means the transaction is ALREADY IN THE LEDGER. Treating
// a refusal as proof of a non-send would release the fee hold and re-plan the
// address while the first transfer was confirming. NodeRPC.Send already folds
// "already processed" into accepted for that exact reason.
//
// The reference returned is the hash from OUR OWN BYTES, never the node's echo
// converted blindly: the cluster answers in base58 and this deployment stores
// one spelling, 0x-hex. The node's answer is still used — it is compared, and a
// disagreement is a refusal, because a node that accepted different bytes than
// the ones we hold is a node whose answer we cannot settle against.
func (w *SolanaSweepWorker) broadcastSolanaSweep(
	ctx context.Context,
	wire []byte,
	expectedHash string,
) (string, error) {
	outcome, signature, err := w.broadcaster.Send(
		ctx, base64.StdEncoding.EncodeToString(wire),
	)
	if err != nil {
		return "", err
	}
	if outcome != solanaoutbound.SendAccepted {
		return "", fmt.Errorf("%w: %s", ErrSolanaSweepBroadcastRefused, outcome)
	}
	// An empty signature is the "already processed" arm: the cluster has the
	// transaction and did not re-report its id. Our own hash is the right answer
	// there, and it is the same hash the ledger carries.
	if signature == "" {
		return expectedHash, nil
	}
	decoded, err := solana.SignatureFromBase58(signature)
	if err != nil {
		return "", fmt.Errorf(
			"%w: the cluster returned an unreadable signature", ErrSolanaSweepBroadcastRefused,
		)
	}
	if reported := "0x" + hex.EncodeToString(decoded[:]); reported != expectedHash {
		return "", fmt.Errorf(
			"%w: the cluster accepted %s but this lane signed %s",
			ErrSolanaSweepBroadcastRefused, reported, expectedHash,
		)
	}
	return expectedHash, nil
}

// observeForStandard reads the balances this item's plan will be built from and
// returns the observation's id.
//
// Native and SPL write to different tables — evm_sweep_balance_observations and
// evm_sweep_erc20_balance_observations — so there is no shared return type to
// hand back, only the id the planner needs.
func (w *SolanaSweepWorker) observeForStandard(
	ctx context.Context,
	candidate sweepReservationCandidate,
) (uuid.UUID, error) {
	observationContext, cancel := context.WithTimeout(ctx, w.nodeTimeout)
	defer cancel()

	if candidate.Standard == models.AssetStandardNative {
		observation, _, err := w.store.ObserveSolanaNativeBalance(
			observationContext, candidate.ItemID, w.observation,
		)
		if err != nil {
			return uuid.Nil, err
		}
		if observation.ID == uuid.Nil {
			return uuid.Nil, ErrSolanaObservationNode
		}
		return observation.ID, nil
	}
	if candidate.Standard != models.AssetStandardSolanaSPL {
		// The selector already filters to these two, so reaching here means an
		// asset changed standard under a running session — Token-2022 being the
		// one that matters, since it is deliberately not consolidatable. Refusing
		// is the only safe answer: every downstream path assumes one of the two.
		return uuid.Nil, fmt.Errorf(
			"%w: a Solana sweep item carries the unsupported standard %q",
			ErrPolicyDrift, candidate.Standard,
		)
	}
	observation, _, err := w.store.ObserveSolanaSPLBalances(
		observationContext, candidate.ItemID, w.observation,
	)
	if err != nil {
		return uuid.Nil, err
	}
	if observation.ID == uuid.Nil {
		return uuid.Nil, ErrSolanaObservationNode
	}
	return observation.ID, nil
}

// solanaSweepReservationToken derives the idempotency key from the item, so two
// workers racing one item issue the SAME command and the loser replays the
// winner's reservation instead of being refused after spending its node calls.
func solanaSweepReservationToken(itemID uuid.UUID) uuid.UUID {
	return sweepReservationToken(itemID, "solana-sweep-reservation:1")
}
