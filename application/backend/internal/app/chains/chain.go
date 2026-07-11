// Package chains turns each supported blockchain into a self-contained module.
//
// A Chain owns its own configuration schema (env tags live on a struct it
// returns from Config), its wiring (Init builds and initializes the wallet
// manager(s)), and — through the optional RouteProvider/TaskProvider interfaces
// — its HTTP routes and background tasks. The composition root (internal/app)
// only loops over All(), processes each chain's config, and probes those
// optional capabilities; it never names a concrete chain type.
//
// Adding a new chain is therefore a single new file plus one entry in All():
// nothing in app, the router or the task scheduler needs to change.
package chains

import (
	"github.com/go-co-op/gocron/v2"
	"github.com/google/uuid"
	"github.com/gorilla/mux"

	"fiatless/internal/repositories"
	"fiatless/internal/tasks"
)

// Deps carries the process-wide services a chain needs to wire itself up. It is
// passed to Init and stashed by the chain so the optional RouteProvider/
// TaskProvider methods can reuse it after construction.
type Deps struct {
	Repos       *repositories.Repositories
	Scheduler   gocron.Scheduler
	TaskFactory *tasks.TaskFactory
}

// Chain is one supported blockchain. Implementations are constructed zero-valued
// by All(); the orchestrator fills their config via Config()+envconfig before
// calling Init.
type Chain interface {
	// Name identifies the chain in logs and error messages.
	Name() string

	// Config returns a pointer to this chain's env-tagged config struct. The
	// orchestrator runs envconfig.Process on it before calling Init, so the
	// chain never imports the config-loading mechanism itself.
	Config() any

	// BlockchainIDs returns the static, config-derived blockchain IDs this chain
	// manages (EVM reports both Ethereum and BSC). It is valid after Config has
	// been processed, even for a disabled chain, and feeds the cross-chain token
	// filter — so the set matches regardless of which chains are enabled.
	BlockchainIDs() []uuid.UUID

	// Init builds and initializes the chain's wallet manager(s) from the
	// processed config. It reports whether the chain is enabled (configured): a
	// disabled chain returns (false, nil) and is skipped for routes and tasks.
	// An error is returned only for a genuine wiring failure.
	Init(Deps) (enabled bool, err error)
}

// RouteProvider is implemented by chains that mount HTTP routes. The router
// probes for it via a type assertion, so a chain without routes simply omits
// the method.
type RouteProvider interface {
	RegisterRoutes(*mux.Router)
}

// TaskProvider is implemented by chains that contribute background tasks. The
// scheduler probes for it via a type assertion, so a chain without tasks simply
// omits the method.
type TaskProvider interface {
	Tasks() []tasks.Task
}

// All returns one zero-valued instance of every supported chain, in the order
// they are wired and mounted. This is the single registration point: adding a
// chain means adding its constructor here.
func All() []Chain {
	return []Chain{
		&evmChain{},
		&tronChain{},
		&solanaChain{},
		&xrplChain{},
		&bitcoinChain{},
	}
}
