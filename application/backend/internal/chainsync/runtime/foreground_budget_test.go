package runtime_test

import (
	"context"
	"database/sql"
	"testing"
	"time"

	chainruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/runtime"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
)

// Block 2 holds count observations; the decoder makes each one transaction.
type weightedSource struct{ count int }

func (weightedSource) Heads(ctx context.Context) (scan.Heads, error) { return slowSource{}.Heads(ctx) }

func (weightedSource) Header(_ context.Context, position uint64) (scan.BlockHeader, error) {
	return slowBlock(position).Header(), nil
}

func (s weightedSource) Block(
	_ context.Context, position uint64, visit func(stubObservation) error,
) (scan.BlockHeader, error) {
	block := slowBlock(position)
	if position == 2 {
		block.Observations = make([]stubObservation, s.count)
	}
	return block.Replay(visit)
}

// One that names its own budget, as Solana's source does.
type budgetedSource struct {
	weightedSource
	budget int
}

func (s budgetedSource) ForegroundBudget() (int, string) { return s.budget, "stub_block_too_heavy" }

// Every transaction carries the same effects, so a block of any weight costs one slice.
type weightedDecoder struct{ events []scan.Event }

func newWeightedDecoder(events, effects int) weightedDecoder {
	shared := make([]scan.Effect, effects)
	decoder := weightedDecoder{events: make([]scan.Event, events)}
	for index := range decoder.events {
		decoder.events[index].Effects = shared
	}
	return decoder
}

func (d weightedDecoder) Decode(stubObservation) (scan.DecodedTransaction, error) {
	return scan.DecodedTransaction{Events: d.events}, nil
}

// The foreground budget's shared half: the runtime gives its scanner the foreground budget the source names, and the
// default, refused by the family's own code, to a source that names none.
func TestTheRuntimeReadsUnderTheSourcesForegroundBudgetOrTheDefault(t *testing.T) {
	// Small transactions against a named budget; past the default, transactions of 64 events of 1,024 effects.
	small, wide := newWeightedDecoder(2, 4), newWeightedDecoder(64, 1024)
	const smallWeight, wideWeight = 1 + 2*4, 1 + 64*1024
	for _, test := range []struct {
		name    string
		source  scan.Source[stubObservation]
		decoder weightedDecoder
		refusal string
	}{
		{"named, at it", budgetedSource{weightedSource{3}, 3 * smallWeight}, small, ""},
		{"named, one past it", budgetedSource{weightedSource{3}, 3*smallWeight - 1}, small, "stub_block_too_heavy"},
		{"unnamed, past the default", weightedSource{chainruntime.DefaultForegroundBudget/wideWeight + 1}, wide,
			"stub_node_response_too_large"},
	} {
		t.Run(test.name, func(t *testing.T) {
			bundle, db, blockchainID := composeSourced(t, test.source, test.decoder, time.Minute, 0, time.Minute, "")
			live := liveTask(t, bundle)
			for range 2 {
				ctx, cancel := context.WithTimeout(t.Context(), live.Timeout)
				err := live.Do(ctx)
				cancel()
				if (err != nil) != (test.refusal != "") {
					t.Fatalf("a run = %v, want refused %t", err, test.refusal != "")
				}
			}
			var lastError sql.NullString
			var next int64
			if err := db.Raw(`SELECT last_error, next_position FROM chain_sync_checkpoints WHERE blockchain_id = ?`,
				blockchainID).Row().Scan(&lastError, &next); err != nil {
				t.Fatal(err)
			}
			if test.refusal == "" {
				if next != 3 || lastError.Valid {
					t.Fatalf("next_position %d, last_error %v: want block 2 read whole", next, lastError)
				}
				return
			}
			if next != 2 || lastError.String != test.refusal {
				t.Fatalf("next_position %d, last_error %q: want block 2 refused as %s and never skipped", next,
					lastError.String, test.refusal)
			}
		})
	}
}
