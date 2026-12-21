package tron

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	chaintron "github.com/devforth/fiatless/application/backend/internal/chainsync/tron"
	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
)

// A block whose contract the source cannot read waits by name and spends no attempt, as the live scanner waits.
func TestAnUnreadableBlockWaitsWithoutSpendingAnAttempt(t *testing.T) {
	discovery := &stubDiscovery{trx: map[int][]int64{0: {900}}}
	blocks := &stubBlocks{err: &scan.ReadFailure{
		Reason: chaintron.ContractUnreadable, Err: errors.New("Tron block 900: protobuf-java refuses this encoding"),
	}}
	adapter, blockchainID := newTestAdapter(t, discovery, blocks, nil)

	page, err := adapter.FetchPage(context.Background(), testJob(t, blockchainID, 1000, nil))
	var safe *historybackfill.SafeError
	if !errors.As(err, &safe) || safe.Code != "history_tron_contract_unreadable" || !safe.BackPressure || page.Done {
		t.Fatalf("page %+v, err %v: want back-pressure history_tron_contract_unreadable", page, err)
	}

	blocks.err = errors.New("node unavailable")
	if _, err := adapter.FetchPage(context.Background(), testJob(t, blockchainID, 1000, nil)); errors.As(err, &safe) &&
		safe.BackPressure {
		t.Fatalf("an ordinary read failure waited without spending an attempt: %v", err)
	}
}

// The live scanner's waits on a cheap plan's reads, a plan's refusal, a block whose lists its root does not carry and an
// answer from another fork clear without the job: a history read reaching one waits by name, spending no attempt.
func TestANodeWaitOfTheLiveScannerSpendsNoHistoryAttempt(t *testing.T) {
	for code, err := range map[string]error{
		"history_tron_node_info_unlisted":     &scan.ReadFailure{Reason: chaintron.NodeInfoUnlisted, Err: errors.New("info")},
		"history_tron_node_list_unrooted":     &scan.ReadFailure{Reason: chaintron.NodeListUnrooted, Err: errors.New("root")},
		"history_tron_node_logs_behind":       &scan.ReadFailure{Reason: chaintron.NodeLogsBehind, Err: errors.New("behind")},
		"history_tron_node_logs_unmatched":    &scan.ReadFailure{Reason: chaintron.NodeLogsUnmatched, Err: errors.New("fork")},
		"history_tron_node_logs_too_many":     &scan.ReadFailure{Reason: chaintron.NodeLogsTooMany, Err: errors.New("many")},
		"history_tron_node_logs_unconfigured": &scan.ReadFailure{Reason: chaintron.NodeLogsUnconfigured, Err: errors.New("no url")},
		"history_tron_node_plan_limited":      &scan.ReadFailure{Reason: chaintron.NodePlanLimited, Err: errors.New("plan")},
		"history_tron_another_fork": fmt.Errorf("Tron block 900 is stamped 1 and its info for transaction 31 2: %w",
			chaintron.ErrAnotherFork),
	} {
		discovery := &stubDiscovery{trx: map[int][]int64{0: {900}}}
		adapter, blockchainID := newTestAdapter(t, discovery, &stubBlocks{err: err}, nil)
		page, fetchErr := adapter.FetchPage(context.Background(), testJob(t, blockchainID, 1000, nil))
		var safe *historybackfill.SafeError
		if !errors.As(fetchErr, &safe) || safe.Code != code || !safe.BackPressure || !errors.Is(fetchErr, err) ||
			page.Done {
			t.Errorf("page %+v, err %v: want back-pressure %s", page, fetchErr, code)
		}
	}
}
