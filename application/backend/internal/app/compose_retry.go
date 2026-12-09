package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/devforth/fiatless/application/backend/internal/app/chains"
	"github.com/devforth/fiatless/application/backend/internal/applog"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/models"
)

// The cause RetryLeftOutChains cancels with: only startup composes a chain, so the process must restart.
var ErrRecompose = errors.New("a chain left out at startup composes now; restarting so startup composes it")

// Bounds each chain's composition at startup and in every attempt; a shorter startup bound would restart a slow chain forever.
var composeAttemptTimeout = 5 * time.Minute

// A start that leaves a chain out composes a fresh copy once more after this, before any lane runs: a node that refused
// one start's burst of reads then costs no restart.
var composeStartRetryDelay = 10 * time.Second

// Each later restart a late composition asks for waits twice the one before it, from restartSpacing up to
// restartCeiling; after restartMemory with none, the next goes at once. Kept in the audit trail, per host.
var restartSpacing, restartCeiling, restartMemory = time.Minute, time.Hour, 3 * time.Hour

const recomposeRestartAction = "api.recompose_restart"

// What readiness reports for the chains and networks left out.
type Waiting struct {
	Failures []ChainFailure
	// Zero while nothing is retried.
	NextAttempt time.Time
	Backoff     time.Duration
	Attempts    int
}

type retryState struct {
	mu     sync.Mutex
	latest *Waiting
}

func (a *App) LeftOut() Waiting {
	a.retry.mu.Lock()
	defer a.retry.mu.Unlock()
	if a.retry.latest == nil {
		return Waiting{Failures: slices.Clone(a.ChainFailures)}
	}
	waiting := *a.retry.latest
	waiting.Failures = slices.Clone(waiting.Failures)
	return waiting
}

// Composes fresh copies of what startup left out until one composes more, then cancels with ErrRecompose.
func (a *App) RetryLeftOutChains(
	ctx context.Context, first, ceiling time.Duration, recompose context.CancelCauseFunc,
) {
	names := a.leftOutChains()
	if len(names) == 0 {
		return
	}
	failures := slices.Clone(a.ChainFailures)
	for attempts, backoff := 0, first; ; attempts, backoff = attempts+1, min(2*backoff, ceiling) {
		next := time.Now().Add(backoff)
		a.publish(Waiting{Failures: failures, NextAttempt: next, Backoff: backoff, Attempts: attempts})
		for _, failure := range failures {
			if slices.Contains(names, failure.Chain) {
				applog.L().Warn("chain waiting to compose; the process continues without it",
					"chain", failure.Chain, "error", failure.Err,
					"next_attempt", next.UTC().Format(time.RFC3339), "attempts", attempts)
			}
		}
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		recovered, latest := a.composeAgain(ctx, names)
		if len(recovered) > 0 {
			if a.awaitRestartTurn(ctx, recovered) {
				recompose(fmt.Errorf("%w: %s", ErrRecompose, strings.Join(recovered, ", ")))
			}
			return
		}
		failures = latest
	}
}

// Waits out this host's restart backoff and records the restart; false when the process stops first. A record it cannot
// read or write restarts at once, as before the backoff.
func (a *App) awaitRestartTurn(ctx context.Context, recovered []string) bool {
	if a.Repositories == nil || a.Repositories.DB == nil {
		return true
	}
	host, err := os.Hostname()
	if err != nil || host == "" {
		host = "unknown-host"
	}
	db := a.Repositories.DB.WithContext(ctx)
	var earlier []struct {
		Restart int64   `gorm:"column:restart"`
		Age     float64 `gorm:"column:age"`
	}
	// Database time on both sides: a process's clock never measures another's record.
	if err := db.Raw(`
		SELECT COALESCE((after_state->>'restart')::bigint, 0) AS restart,
		       extract(epoch FROM clock_timestamp() - occurred_at)::float8 AS age
		  FROM audit_events WHERE action = ? AND actor_id = ? ORDER BY occurred_at DESC LIMIT 1`,
		recomposeRestartAction, host).Scan(&earlier).Error; err != nil {
		applog.L().Error("the restart backoff is unreadable; restarting at once", "error", err)
		return true
	}
	restart, age := int64(1), restartMemory
	if len(earlier) == 1 {
		age = time.Duration(earlier[0].Age * float64(time.Second))
	}
	if age < restartMemory {
		restart = earlier[0].Restart + 1
		// Doubled up to the ceiling, never past it: a shift by the restart count overflows after a day of them.
		wait := restartSpacing
		for doubled := int64(2); doubled < restart && wait < restartCeiling; doubled++ {
			wait *= 2
		}
		if wait = min(wait, restartCeiling) - age; wait > 0 {
			applog.L().Warn("a chain left out at startup composes now; restarting once this host's restart backoff "+
				"passes", "chains", strings.Join(recovered, ", "), "restart", restart, "wait", wait.String())
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return false
			case <-timer.C:
			}
		}
	}
	after, _ := json.Marshal(map[string]any{"restart": restart, "chains": recovered})
	if err := db.Exec(`
		INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, after_state, occurred_at)
		VALUES (?, ?, ?, ?, 'process', ?, ?::jsonb, clock_timestamp())`,
		uuid.New(), models.AuditActorTypeSystem, host, recomposeRestartAction, host, string(after)).Error; err != nil {
		applog.L().Error("the restart is not recorded, so the next one may not wait", "error", err)
	}
	return true
}

// One more attempt, on a fresh copy, at a chain a start left out in whole or in part; the better of the two is kept.
func (a *App) composeAtStart(ctx context.Context, chain chains.Chain) (chains.Chain, []chains.Chain, []ChainFailure, error) {
	started := time.Now()
	composed, failures, err := a.composeBounded(ctx, chain)
	// An attempt as long as one read's bound met a node that does not answer: a second would wait as long again.
	if err != nil || len(failures) == 0 || time.Since(started) >= scan.ProvisionReadTimeout {
		return chain, composed, failures, err
	}
	applog.L().Warn("a chain left out at startup is composed once more before the lanes start",
		"chain", chain.Name(), "in", composeStartRetryDelay.String())
	timer := time.NewTimer(composeStartRetryDelay)
	select {
	case <-ctx.Done():
		timer.Stop()
		return chain, composed, failures, nil
	case <-timer.C:
	}
	all := chains.All()
	fresh := all[slices.IndexFunc(all, func(c chains.Chain) bool { return c.Name() == chain.Name() })]
	again, left, err := a.composeBounded(ctx, fresh)
	if err != nil {
		return nil, nil, nil, err
	}
	if len(again) >= len(composed) && len(left) < len(failures) {
		for _, discarded := range composed {
			closeChain(discarded)
		}
		return fresh, again, left, nil
	}
	for _, discarded := range again {
		closeChain(discarded)
	}
	return chain, composed, failures, nil
}

// The chains startup left out in whole or in part; the dynamic EVM catalog is no chain and is not retried.
func (a *App) leftOutChains() []string {
	var names []string
	for _, chain := range chains.All() {
		if countFailures(a.ChainFailures, chain.Name()) > 0 {
			names = append(names, chain.Name())
		}
	}
	return names
}

// One attempt on fresh copies: those that compose more than startup did, and every failure still left.
func (a *App) composeAgain(ctx context.Context, names []string) ([]string, []ChainFailure) {
	left := slices.DeleteFunc(slices.Clone(a.ChainFailures), func(failure ChainFailure) bool {
		return slices.Contains(names, failure.Chain)
	})
	var recovered []string
	for _, chain := range chains.All() {
		name := chain.Name()
		if !slices.Contains(names, name) {
			continue
		}
		composed, failures := a.composeCopy(ctx, chain)
		left = append(left, failures...)
		// A chain startup composed in part is recovered only by leaving out less of it.
		if composed && (!slices.ContainsFunc(a.Chains, func(c chains.Chain) bool { return c.Name() == name }) ||
			len(failures) < countFailures(a.ChainFailures, name)) {
			recovered = append(recovered, name)
		}
	}
	return recovered, left
}

// A copy runs nothing, so one that composed is closed too; the restart composes its own.
func (a *App) composeCopy(ctx context.Context, chain chains.Chain) (bool, []ChainFailure) {
	composed, failures, err := a.composeBounded(ctx, chain)
	if err != nil {
		// Unreachable: startup applied the same mode to every chain.
		return false, []ChainFailure{{Chain: chain.Name(), Err: err}}
	}
	if len(composed) == 1 {
		closeChain(chain)
	}
	return len(composed) == 1, failures
}

// Each chain has its own bound, so a node that never answers holds back no other chain.
func (a *App) composeBounded(
	ctx context.Context, chain chains.Chain,
) (composed []chains.Chain, failures []ChainFailure, err error) {
	ctx, cancel := context.WithTimeout(ctx, composeAttemptTimeout)
	defer cancel()
	// The retry runs beside the lanes, with no recover above it: a panic leaves the chain out, as an error does.
	defer func() {
		if recovered := recover(); recovered != nil {
			closeChain(chain)
			composed, err = nil, nil
			failures = []ChainFailure{leaveOut(chain.Name(), fmt.Errorf("composing panicked: %v", recovered))}
		}
	}()
	return composeChains(ctx, a.chainDeps(ctx), []chains.Chain{chain})
}

func (a *App) publish(waiting Waiting) {
	a.retry.mu.Lock()
	defer a.retry.mu.Unlock()
	a.retry.latest = &waiting
}

func countFailures(failures []ChainFailure, chain string) int {
	count := 0
	for _, failure := range failures {
		if failure.Chain == chain {
			count++
		}
	}
	return count
}
