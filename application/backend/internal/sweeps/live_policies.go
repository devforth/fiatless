package sweeps

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/applog"
	"fiatless/internal/ledger"
)

// What the planner and the executor read a lane's policies through: a fixed set, or one lane's live one.
type PolicySource interface{ Current() PolicySet }

func (set PolicySet) Current() PolicySet { return set }

// A network a lane sweeps, as its policy rows bind: ChainID on eip155, Reference elsewhere.
type PolicyNetwork struct {
	BlockchainID         uuid.UUID
	Namespace            string
	ChainID              int64
	Reference            string
	ReferenceMaxBlockGap int64
}

// One lane's policies and switches, read again each session tick: a policy set, changed or removed and a network
// turned off apply without a restart. The planner, the executor and the public API read this one holder.
type LivePolicies struct {
	db       *gorm.DB
	networks map[uuid.UUID]PolicyNetwork
	ids      []uuid.UUID
	// Writes what the read should find first: the lane's default policies.
	before func(context.Context) error
	state  atomic.Pointer[liveState]
}

type liveState struct {
	set PolicySet
	off map[uuid.UUID]bool
}

func NewLivePolicies(
	ctx context.Context, db *gorm.DB, networks []PolicyNetwork, before func(context.Context) error,
) (*LivePolicies, error) {
	if db == nil || len(networks) == 0 {
		return nil, errors.New("live sweep policies need a database and the lane's networks")
	}
	live := &LivePolicies{db: db, networks: map[uuid.UUID]PolicyNetwork{}, before: before}
	for _, network := range networks {
		// The binding every row of the network gets, refused before any row exists.
		binding := AssetPolicy{Namespace: network.Namespace, ChainID: network.ChainID, Reference: network.Reference}
		if network.Namespace == "" || network.BlockchainID == uuid.Nil {
			return nil, fmt.Errorf("live sweep policies: network %s needs its id and namespace", network.BlockchainID)
		}
		if err := binding.validateProtocol(); err != nil {
			return nil, fmt.Errorf("live sweep policies: network %s: %w", network.BlockchainID, err)
		}
		live.networks[network.BlockchainID] = network
		live.ids = append(live.ids, network.BlockchainID)
	}
	return live, live.Refresh(ctx)
}

func (l *LivePolicies) Current() PolicySet { return l.state.Load().set }

// The asset keys a network sweeps now: none while its auto sweep is off.
func (l *LivePolicies) AssetKeys(networkID uuid.UUID) []string {
	state, network := l.state.Load(), l.networks[networkID]
	if state.off[networkID] {
		return nil
	}
	if network.Namespace == EIP155Profile.Namespace {
		return state.set.EIP155AssetKeys(network.ChainID)
	}
	return state.set.AssetKeys(network.Namespace, network.Reference)
}

// A failed read keeps the last set and fails the tick; a failed write of the defaults is logged, never fatal.
func (l *LivePolicies) Refresh(ctx context.Context) error {
	if l.before != nil {
		if err := l.before(ctx); err != nil {
			applog.L().Error("could not write the default sweep policies; the next tick tries again",
				"network_ids", l.ids, "error", err)
		}
	}
	state, err := l.read(ctx)
	if err != nil {
		return err
	}
	l.state.Store(state)
	return nil
}

func (l *LivePolicies) read(ctx context.Context) (*liveState, error) {
	var rows []struct {
		BlockchainID uuid.UUID `gorm:"column:blockchain_id"`
		AssetKey     string    `gorm:"column:asset_key"`
		Minimum      string    `gorm:"column:minimum_sweep_amount"`
		Retain       string    `gorm:"column:retain_amount"`
	}
	if err := l.db.WithContext(ctx).Raw(`
		SELECT policy.blockchain_id, asset.asset_key,
		       policy.minimum_sweep_amount::text AS minimum_sweep_amount,
		       policy.retain_amount::text AS retain_amount
		  FROM chain_sweep_policies AS policy
		  JOIN chain_assets AS asset ON asset.id = policy.chain_asset_id AND asset.blockchain_id = policy.blockchain_id
		  -- What sweeps now: a row switched off, or a quarantined asset's, is kept and advertises nothing.
		  JOIN chain_asset_states AS state
		    ON state.chain_asset_id = policy.chain_asset_id AND state.blockchain_id = policy.blockchain_id
		 WHERE policy.blockchain_id IN ? AND policy.enabled AND state.state = 'active'
		 ORDER BY policy.blockchain_id, asset.asset_key
	`, l.ids).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("load sweep policies: %w", err)
	}
	policies := make([]AssetPolicy, 0, len(rows))
	for _, row := range rows {
		network := l.networks[row.BlockchainID]
		// numeric::text gives "1.0", which a policy refuses.
		minimum, minimumErr := ledger.ParseExactAmount(row.Minimum)
		retain, retainErr := ledger.ParseExactAmount(row.Retain)
		if err := errors.Join(minimumErr, retainErr); err != nil {
			return nil, fmt.Errorf("sweep policy for %s on %s is not an exact amount: %w",
				row.AssetKey, row.BlockchainID, err)
		}
		policy := AssetPolicy{
			Namespace: network.Namespace, ChainID: network.ChainID, AssetKey: row.AssetKey,
			MinimumSweepAmount: minimum.String(), RetainAmount: retain.String(),
			ObservationMaxAge: DefaultObservationMaxAge, ReferenceMaxBlockGap: network.ReferenceMaxBlockGap,
			ProviderQuoteMaxAge: DefaultProviderQuoteMaxAge,
		}
		if network.Namespace != EIP155Profile.Namespace {
			policy.Reference = network.Reference
		}
		policies = append(policies, policy)
	}
	set, err := NewPolicySet(policies)
	if err != nil {
		return nil, err
	}
	var off []uuid.UUID
	if err := l.db.WithContext(ctx).Raw(`
		SELECT blockchain_id FROM chain_sweep_switches WHERE blockchain_id IN ? AND NOT enabled`, l.ids).
		Scan(&off).Error; err != nil {
		return nil, fmt.Errorf("load the networks' auto sweep switches: %w", err)
	}
	state := &liveState{set: set, off: make(map[uuid.UUID]bool, len(off))}
	for _, id := range off {
		state.off[id] = true
	}
	return state, nil
}

// The lane's own source refreshes; a fixed set has nothing to read.
func RefreshPolicies(ctx context.Context, source PolicySource) error {
	if live, ok := source.(*LivePolicies); ok {
		return live.Refresh(ctx)
	}
	return nil
}

// True for a pass, aliased pass in the caller's query, that started less than its network's sweep interval ago: an
// asset with such a pass waits. A network with no interval keeps the lane's own tick.
func PaceHeld(pass string) string {
	return `EXISTS (
		       SELECT 1 FROM chain_sweep_switches AS pace
		        WHERE pace.blockchain_id = ` + pass + `.blockchain_id AND pace.interval_minutes IS NOT NULL
		          AND ` + pass + `.created_at > clock_timestamp() - make_interval(mins => pace.interval_minutes))`
}
