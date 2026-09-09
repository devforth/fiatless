package runtime

import (
	"context"
	"fmt"
	"time"

	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/historybackfill"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Bounds shared by every bounded history lane composed here.
const (
	// HistoryCheckpointMaximumAge is how stale the canonical checkpoint may be
	// when a wallet activates; its history job is bounded at that checkpoint.
	HistoryCheckpointMaximumAge = 10 * time.Minute
	// HistoryEnrollmentLimit bounds how many pre-cutover wallets one history
	// cycle enrolls.
	HistoryEnrollmentLimit = 100
)

// History is a composed bounded history lane.
type History struct {
	Worker          *historybackfill.Worker
	Activation      *historybackfill.ActivationEnqueuer
	TaskTimeout     time.Duration
	EnrollmentLimit int
}

// Drain is one history cycle over this lane: enroll pre-cutover wallets, then
// import one page. HistoryTask schedules it against whichever lane the bundle
// currently holds.
func (h *History) Drain(ctx context.Context, db *gorm.DB, networks []uuid.UUID) error {
	return historybackfill.DrainWithEnrollment(
		ctx, db, h.Activation, h.Worker, networks, h.EnrollmentLimit)
}

// HistoryLane is the chain-specific half of a history lane: the adapter that
// walks one address, the plan wallet activation enqueues for it, and the
// worker bounds. ComposeHistory adds the tail every chain shares.
type HistoryLane struct {
	Adapter historybackfill.Adapter
	// Plan's streams must be keys the adapter serves: a job no adapter claims
	// leaves its wallet 'pending' forever with no error, so ComposeHistory
	// refuses the mismatch at startup.
	Plan   historybackfill.ActivationPlan
	Config historybackfill.Config
	// PageWriter wraps the canonical writer; nil takes historybackfill's
	// canonical page writer. Bitcoin's also tells the UTXO lane which blocks
	// it owes outpoints for, in the same transaction.
	PageWriter func(*canonical.Writer) (historybackfill.PageWriter, error)
}

// ComposeHistory builds registry, page writer, SQL store, worker, activation
// enqueuer and task timeout over one adapter. Every chain's lane is this
// composition; only the adapter and the plan differ.
func ComposeHistory(
	db *gorm.DB, label string, networkID uuid.UUID, lane HistoryLane,
) (*History, error) {
	registry, err := historybackfill.NewRegistry(lane.Adapter)
	if err != nil {
		return nil, fmt.Errorf("compose %s history registry: %w", label, err)
	}
	for _, stream := range lane.Plan.Streams {
		key := historybackfill.AdapterKey{
			BlockchainID: lane.Plan.BlockchainID, Provider: stream.Provider, Stream: stream.Stream,
		}
		if _, served := registry.Adapter(key); !served {
			return nil, fmt.Errorf(
				"%s history activation plan enqueues %s, which no adapter serves", label, key)
		}
	}
	// A second stateless canonical writer with the runtime's own address mode:
	// base58check and bech32 are case-significant, and two writers disagreeing
	// would credit different wallets.
	writer, err := canonical.NewWriter(
		db, canonical.WithAddressMode(networkID, canonical.AddressExact))
	if err != nil {
		return nil, fmt.Errorf("compose %s history writer: %w", label, err)
	}
	var pageWriter historybackfill.PageWriter
	if lane.PageWriter != nil {
		pageWriter, err = lane.PageWriter(writer)
	} else {
		pageWriter, err = historybackfill.NewCanonicalPageWriter(writer)
	}
	if err != nil {
		return nil, fmt.Errorf("compose %s history page writer: %w", label, err)
	}
	store, err := historybackfill.NewSQLStore(db, pageWriter)
	if err != nil {
		return nil, fmt.Errorf("compose %s history store: %w", label, err)
	}
	worker, err := historybackfill.NewWorker(store, registry, lane.Config)
	if err != nil {
		return nil, fmt.Errorf("compose %s history worker: %w", label, err)
	}
	activation, err := historybackfill.NewActivationEnqueuer(lane.Plan)
	if err != nil {
		return nil, fmt.Errorf("compose %s history activation plan: %w", label, err)
	}
	// The task deadline is the attempt timeout plus the budget for recording
	// its outcome.
	taskTimeout, err := lane.Config.ResolveTaskTimeout(0)
	if err != nil {
		return nil, fmt.Errorf("%s history task timeout: %w", label, err)
	}
	return &History{
		Worker: worker, Activation: activation, TaskTimeout: taskTimeout,
		EnrollmentLimit: HistoryEnrollmentLimit,
	}, nil
}
