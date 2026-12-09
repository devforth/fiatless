package server

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/devforth/fiatless/application/backend/internal/app"
	"github.com/devforth/fiatless/application/backend/internal/app/chains"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// Each network's lane, and whether its payouts spend only what that lane sweeps in.
type sweepingStubChain struct {
	stubChain
	payouts map[uuid.UUID]bool
}

func (c sweepingStubChain) SweepSessionOpeners() map[uuid.UUID]chains.SweepSessionOpener {
	openers := map[uuid.UUID]chains.SweepSessionOpener{}
	for network, payouts := range c.payouts {
		openers[network] = stubOpener(payouts)
	}
	return openers
}

type stubOpener bool

func (stubOpener) QueueSessionsNow(context.Context, uuid.UUID) error { return nil }
func (o stubOpener) PayoutsNeedAutoSweep() bool                      { return bool(o) }

// CONSOLE-24: the switch refuses to go off while payouts run, so only a network whose Auto sweep was off before they
// were turned on is named, in plain words, and traffic is not withheld.
func TestReadinessNamesPayoutsWithAutoSweepOff(t *testing.T) {
	ownerDB := testutil.NewPostgresDB(t)
	paying, depositsOnly := seedScannedNetwork(t, ownerDB, "Paying"), seedScannedNetwork(t, ownerDB, "Deposits only")
	mustSeed(t, ownerDB, `INSERT INTO chain_sweep_switches (blockchain_id, enabled, changed_by, change_reason)
		SELECT id, false, 'operator:test', 'fee spike' FROM blockchains WHERE id IN (?, ?)`, paying, depositsOnly)
	probe := newReadinessProbe(&app.App{
		Repositories: repositories.NewRepositories(openRuntimeDatabase(t, ownerDB)),
		Chains:       []chains.Chain{sweepingStubChain{payouts: map[uuid.UUID]bool{paying: true, depositsOnly: false}}},
	})
	const warning = "; payouts spend the treasury, so deposits must reach it: turn Auto sweep on for "
	if detail := checkDetail(probe(t.Context()), "money_lanes"); !strings.HasPrefix(detail, "ok: ") ||
		!strings.HasSuffix(detail, warning+"Paying") {
		t.Fatalf("money_lanes %q does not end with %q", detail, warning+"Paying")
	}
	mustSeed(t, ownerDB, `UPDATE chain_sweep_switches SET enabled = true`)
	if detail := checkDetail(probe(t.Context()), "money_lanes"); strings.Contains(detail, "Auto sweep") {
		t.Fatalf("money_lanes %q names Auto sweep while it is on", detail)
	}
}
