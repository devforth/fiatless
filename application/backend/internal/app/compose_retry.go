package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"fiatless/internal/app/chains"
	"fiatless/internal/applog"
)

// The cause RetryLeftOutChains cancels with: only startup composes a chain, so the process must restart.
var ErrRecompose = errors.New("a chain left out at startup composes now; restarting so startup composes it")

// Bounds each chain's composition at startup and in every attempt; a shorter startup bound would restart a slow chain forever.
var composeAttemptTimeout = 5 * time.Minute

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
			recompose(fmt.Errorf("%w: %s", ErrRecompose, strings.Join(recovered, ", ")))
			return
		}
		failures = latest
	}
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
