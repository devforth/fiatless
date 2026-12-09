package runtime

import (
	"context"
	"fmt"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	"github.com/devforth/fiatless/application/backend/internal/historybackfill"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const (
	HistoryCheckpointMaximumAge = 10 * time.Minute
	HistoryEnrollmentLimit      = 100
)

type History struct {
	Worker          *historybackfill.Worker
	Enrollment      *historybackfill.EnrollmentEnqueuer
	TaskTimeout     time.Duration
	EnrollmentLimit int
}

func (h *History) Drain(ctx context.Context, db *gorm.DB, networks []uuid.UUID) error {
	return historybackfill.DrainWithEnrollment(
		ctx, db, h.Enrollment, h.Worker, networks, h.EnrollmentLimit)
}

type HistoryLane struct {
	// nil walks no main wallet: the plan then carries the deposit wallets' freshness probe alone.
	Adapter historybackfill.Adapter
	// Streams must be ones the adapter serves: an unclaimed job leaves its wallet 'pending' forever.
	Plan       historybackfill.EnrollmentPlan
	Config     historybackfill.Config
	PageWriter func(*canonical.Writer) (historybackfill.PageWriter, error)
}

func ComposeHistory(
	db *gorm.DB, label string, networkID uuid.UUID, lane HistoryLane,
) (*History, error) {
	var adapters []historybackfill.Adapter
	if lane.Adapter != nil {
		adapters = append(adapters, lane.Adapter)
	}
	registry, err := historybackfill.NewRegistry(adapters...)
	if err != nil {
		return nil, fmt.Errorf("compose %s history registry: %w", label, err)
	}
	for _, stream := range lane.Plan.Streams {
		key := historybackfill.AdapterKey{
			BlockchainID: lane.Plan.BlockchainID, Provider: stream.Provider, Stream: stream.Stream,
		}
		if _, served := registry.Adapter(key); !served {
			return nil, fmt.Errorf(
				"%s history enrollment plan enqueues %s, which no adapter serves", label, key)
		}
	}
	// Same address mode as the runtime's writer: two writers disagreeing would credit different wallets.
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
	enrollment, err := historybackfill.NewEnrollmentEnqueuer(lane.Plan)
	if err != nil {
		return nil, fmt.Errorf("compose %s history enrollment plan: %w", label, err)
	}
	taskTimeout, err := lane.Config.ResolveTaskTimeout(0)
	if err != nil {
		return nil, fmt.Errorf("%s history task timeout: %w", label, err)
	}
	return &History{
		Worker: worker, Enrollment: enrollment, TaskTimeout: taskTimeout,
		EnrollmentLimit: HistoryEnrollmentLimit,
	}, nil
}
