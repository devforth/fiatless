package chains

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/google/uuid"

	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/chainsync/provisioning"
	chainsolana "fiatless/internal/chainsync/solana"
	solanaruntime "fiatless/internal/chainsync/solana/runtime"
	solanaruntimeassets "fiatless/internal/chainsync/solana/runtimeassets"
	"fiatless/internal/config"
	"fiatless/internal/constants"
	"fiatless/internal/evmsweep"
	"fiatless/internal/historybackfill"
	historysolana "fiatless/internal/historybackfill/solana"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/routes"
	solana_routes "fiatless/internal/routes/solana"
	"fiatless/internal/solanaoutbound"
	"fiatless/internal/tasks"
	"fiatless/internal/walletallocation"
	"fiatless/internal/wallets/solana"
	solana_client "fiatless/pkg/blockchains/solana/client"
	"fiatless/pkg/utils"
	"fiatless/pkg/wallet"
)

type solanaConfig struct {
	// Mode is injected from config.Config before any network-derived value is
	// read. It deliberately has no env tag: MODE has one process-wide owner.
	Mode       config.Mode
	Mnemonic   string `env:"SOLANA_WALLET_MNEMONIC"`
	Passphrase string `env:"SOLANA_WALLET_PASSPHRASE"`
	// NodeUrl has no static default: the right public endpoint depends on
	// MODE, so it is resolved per network in nodeURL().
	NodeUrl string  `env:"SOLANA_NODE_URL"`
	RPS     float64 `env:"SOLANA_RPS, default=10"`

	// Canonical Solana runtime (internal/chainsync/solana/runtime). Default ON:
	// it composes the live/confirmation/watchdog lane over the shared machinery
	// in chainsync/scan, and it is the only thing that ingests Solana, so a
	// deployment that switches it off records nothing and is refused.
	Canonical solanaruntime.Config

	// Outbound is the durable withdrawal execution lane
	// (internal/solanaoutbound). Default OFF, and only composed alongside the
	// canonical runtime — the lane's recovery step requires a fresh canonical
	// checkpoint before it will call a transaction dead, so without that runtime
	// no withdrawal could ever be retried.
	Outbound solanaoutbound.TaskConfig

	// Sweep is the durable Solana consolidation lane (internal/evmsweep, the
	// solana_* files). Deposit wallets are consolidated into the treasury, which
	// is what refills the balance the withdrawal lane spends from — without it a
	// Solana treasury is never topped up and payouts are bounded by whatever it
	// was funded with out of band. Default OFF, like every money path.
	Sweep evmsweep.SolanaSweepTaskConfig
	// SweepPoliciesJSON is the per-asset consolidation policy, in the same JSON
	// shape the EVM and Tron lanes use. It carries no namespace or reference
	// field: both are facts about this deployment's own mode, and an operator
	// who typed the wrong cluster reference would produce a policy that matches
	// nothing — and a lane that matches no policy does not fail, it just never
	// claims a session.
	SweepPoliciesJSON string `env:"SOLANA_SWEEP_POLICIES_JSON"`

	// History bounds the wallet backfill lane. It lives here rather than in
	// solanaruntime.Config because the adapter is composed by this module; the
	// values mirror Tron's, whose lane has the same shape and the same node.
	CheckpointMaximumAge   time.Duration `env:"SOLANA_CHECKPOINT_MAXIMUM_AGE, default=10m"`
	HistoryMaximumAttempts int           `env:"SOLANA_HISTORY_MAXIMUM_ATTEMPTS, default=10"`
	HistoryTaskTimeout     time.Duration `env:"SOLANA_HISTORY_TASK_TIMEOUT"`
	// ExistingWalletEnrollmentLimit bounds how many pre-cutover deposit wallets
	// one history cycle enrolls, so a large existing address book converges
	// gradually instead of freezing the lane behind one huge pass.
	ExistingWalletEnrollmentLimit int `env:"SOLANA_EXISTING_WALLET_ENROLLMENT_LIMIT, default=100"`
	// HistoryFloorSlot is the oldest slot whose BLOCKS this deployment's RPC must
	// still serve before a wallet may be called synchronized. The default of 0
	// demands a full archive, because a pruning RPC ends a wallet's history walk
	// with a short page that is indistinguishable from having no history left to
	// read. An operator running against a pruning endpoint raises it, and that
	// number is then an explicit statement of how far back this deployment's
	// imported history reaches.
	//
	// It bounds the block store only. getSignaturesForAddress reads a separate
	// per-address index whose floor no Solana RPC reports, so this setting cannot
	// prove that index covered the range either — see
	// historybackfill/solana.Adapter.verifyLedgerFloor.
	HistoryFloorSlot int64 `env:"SOLANA_HISTORY_FLOOR_SLOT, default=0"`
	// HistoryAddressIndexRetentionAttested is the operator's statement that their
	// RPC retains the per-address signature index far enough back to have answered
	// an imported wallet's whole walk.
	//
	// Only an IMPORTED wallet needs it. One this deployment allocated carries its
	// own activation floor, below which the chain is empty by construction. Left
	// false, imported wallets are refused rather than certified on a provider's
	// short page — which is the honest answer, but also a permanent one, so this
	// is the way out for an operator who can make the claim.
	HistoryAddressIndexRetentionAttested bool `env:"SOLANA_HISTORY_ADDRESS_INDEX_RETENTION_ATTESTED, default=false"`
	History                              historybackfill.Config
}

type solanaChain struct {
	cfg     solanaConfig
	manager *solana.WalletManager
	deps    Deps

	// bundle is the composed canonical runtime, non-nil only after a successful
	// Provision.
	bundle *solanaruntime.Bundle
	// withdrawalWorker is the outbound lane, non-nil only when it is switched on.
	withdrawalWorker *solanaoutbound.Worker
	// sweepWorker is the consolidation lane, non-nil only when it is switched on.
	sweepWorker *evmsweep.SolanaSweepWorker

	// sweepAssetKeys are the asset keys the composed policy names on this network.
	// The published sweep capability is ANDed with membership of this set, so a
	// gate opened on an asset no policy covers is not advertised while it waits
	// for the restart that refuses it.
	sweepAssetKeys []string

	// The bounded history lane. All three are assigned together in Provision,
	// after the canonical runtime has provisioned: the boundary a history job
	// freezes IS that runtime's checkpoint, so there is nothing to enqueue
	// against before it exists.
	historyWorker      *historybackfill.Worker
	historyHook        *historybackfill.ActivationEnqueuer
	historyNetworkID   uuid.UUID
	historyTaskTimeout time.Duration

	// assetRevision is the immutable allowlist revision every decoder this
	// process composed for Solana is pinned to. Published with the capability;
	// see pinAssetRevision.
	assetRevision int64
}

// Provision composes and provisions the canonical Solana runtime when
// SOLANA_CANONICAL_ENABLED is set. It runs after Init and before any worker
// starts, satisfying chains.Provisioner, and is idempotent.
//
// Fail-closed: a configured-but-unprovisionable runtime aborts startup rather
// than starting with no ingestion at all, which is indistinguishable from a
// chain that simply has no deposits.
func (c *solanaChain) Provision(ctx context.Context) error {
	if !c.cfg.Canonical.Enabled {
		return requireCanonical(
			"Solana", c.cfg.Canonical.Enabled, "SOLANA_CANONICAL_ENABLED")
	}
	config := c.cfg.Canonical
	if config.Owner == "" {
		config.Owner = "fiatless-solana"
	}
	signer, err := c.signerBinding()
	if err != nil {
		return err
	}
	// Read before the first loader composes. The live runtime, the history
	// decoder, the withdrawal lane and the consolidation lane all select their
	// assets between this read and the one at the end of Provision.
	revisionBefore, err := newestActivatedAllowlistRevision(
		ctx, c.deps.DB, constants.GetSolanaBlockchainID(c.network()))
	if err != nil {
		return err
	}
	bundle, err := solanaruntime.New(
		c.deps.DB, solana_client.NewRPC(c.nodeURL(), c.cfg.RPS), solanaruntime.Network{
			BlockchainID: constants.GetSolanaBlockchainID(c.network()),
			Reference:    c.canonicalReference(),
			Signer:       signer,
			// The sweep lane's claim queries require chain_asset_states.sweep_enabled,
			// and nothing else in this system writes that column. Deriving it from
			// the operator's own switch is what stops SOLANA_SWEEP_ENABLED=true
			// from starting a lane that consolidates nothing — and, in the other
			// direction, what stops a true here from advertising a capability with
			// no claimant: sessions opened for Solana assets, items enrolled, and
			// nothing ever reserving or signing them.
			SweepEnabled: c.cfg.Sweep.Enabled,
		}, config)
	if err != nil {
		return fmt.Errorf("compose canonical Solana runtime: %w", err)
	}
	if bundle == nil {
		return nil
	}
	if err := bundle.Provision(ctx); err != nil {
		return fmt.Errorf("provision canonical Solana runtime: %w", err)
	}
	c.bundle = bundle

	if err := c.composeHistory(ctx, bundle.NetworkID()); err != nil {
		return err
	}
	worker, err := c.buildWithdrawalWorker(bundle.NetworkID())
	if err != nil {
		return fmt.Errorf("compose Solana withdrawal worker: %w", err)
	}
	sweeper, err := c.buildSweepWorker(bundle.NetworkID())
	if err != nil {
		return fmt.Errorf("compose Solana consolidation worker: %w", err)
	}
	c.withdrawalWorker = worker
	c.sweepWorker = sweeper

	revisionAfter, err := newestActivatedAllowlistRevision(ctx, c.deps.DB, bundle.NetworkID())
	if err != nil {
		return err
	}
	pinned, err := pinAssetRevision("Solana", revisionBefore, revisionAfter)
	if err != nil {
		return err
	}
	c.assetRevision = pinned
	return nil
}

// buildSweepWorker composes the durable Solana consolidation lane. It returns
// (nil, nil) when SOLANA_SWEEP_ENABLED is unset, which is the default.
//
// # Mainnet is refused, and for a reason of its own
//
// Not the withdrawal lane's reason. This lane cannot double-pay: a Solana
// consolidation moves a deposit wallet's whole balance to the treasury, so a
// second one after an ambiguous send moves nothing the first did not. What it
// cannot yet do is RELEASE a fee hold for a consolidation that never lands.
// protect_evm_sweep_leg_execution's no-send proof reads
// tron_sweep_transaction_intents by name, so a Solana leg cannot reach
// `expired_unsent` at all — its hold stays active, which understates the
// project's available balance and shrinks what it may withdraw, permanently and
// silently. On a testnet that is an annoyance; on mainnet it is customer-visible
// accounting drift, so the lane stays off there until that trigger learns this
// family's proof. See docs/V1-DEFINITION-OF-DONE.md, U6.
//
// It is composed AFTER composeHistory deliberately. nextReservableSweepItem
// requires deposit.history_sync_status = 'completed', and the Solana history
// lane is the only writer of that value — a consolidation lane composed without
// it would claim nothing, forever, while reporting success on every tick.
func (c *solanaChain) buildSweepWorker(
	networkID uuid.UUID,
) (*evmsweep.SolanaSweepWorker, error) {
	reference := c.canonicalReference()
	policies, enabled, err := resolveSolanaSweepPolicies(
		c.cfg.Sweep, c.cfg.SweepPoliciesJSON, reference,
	)
	if err != nil {
		return nil, fmt.Errorf("resolve Solana consolidation configuration: %w", err)
	}
	if !enabled {
		return nil, nil
	}
	if c.cfg.Mode == config.ModeMainnet {
		return nil, errors.New(
			"SOLANA_SWEEP_ENABLED=true is refused on mainnet: a consolidation that " +
				"never lands cannot release its fee hold, because " +
				"protect_evm_sweep_leg_execution's no-send proof still reads only the " +
				"Tron sidecar, so the hold stays active and permanently understates " +
				"the project's available balance; mainnet Solana consolidates once " +
				"the expired-unsent item in G5 of docs/V1-DEFINITION-OF-DONE.md lands")
	}
	if c.manager == nil {
		return nil, errors.New("Solana consolidation requires an initialized wallet manager")
	}
	// The lane's own claim query requires an active asset with sweep_enabled.
	// Provisioning sets that from SOLANA_SWEEP_ENABLED, so this normally passes —
	// it catches the asset being quarantined afterwards, which would otherwise
	// turn the lane silent rather than stopping it.
	if err := assertSweepableAssets(
		c.deps.DB, networkID, "Solana", "SOLANA_SWEEP_ENABLED"); err != nil {
		return nil, err
	}
	// And the converse: every asset that CARRIES the capability must be one this
	// process can plan. Without this an operator's `enable-asset -sweep` on a token
	// SOLANA_SWEEP_POLICIES_JSON does not name is permanent and silent — the planner
	// resolves no policy for it and skips it, while the merchant API advertises
	// consolidation for it. Ran on EVM only until this landed.
	if err := refuseUnpolicedSweepAssets(
		c.deps.DB, networkID, "Solana", "SOLANA_SWEEP_POLICIES_JSON",
		policies.AssetKeys(evmsweep.SolanaProfile.Namespace, reference),
	); err != nil {
		return nil, err
	}
	// Kept for PublicAssetCapabilities: the same set the guard just checked the
	// database against is what may be advertised.
	c.sweepAssetKeys = policies.AssetKeys(evmsweep.SolanaProfile.Namespace, reference)
	// The history lane is the second precondition, and it is checked on the
	// composed lane rather than on a config flag: composeHistory has already run
	// by the time this is called, and a nil worker here means no wallet will ever
	// leave history_sync_status = 'pending'.
	if c.historyWorker == nil || c.historyHook == nil {
		return nil, errors.New(
			"Solana consolidation requires the wallet-history lane: every deposit " +
				"wallet stays at history_sync_status = 'pending' without it, and the " +
				"sweep claim query requires 'completed', so the lane would claim " +
				"nothing and report success")
	}

	sweepConfig := c.cfg.Sweep
	if sweepConfig.Owner == "" {
		sweepConfig.Owner = "fiatless-solana-sweep"
	}
	// Its own client, not the scanner's: a balance read queued behind a backlog
	// of slot reads is a plan quoted against a stale observation, and this lane's
	// freshness window is minutes.
	rpcClient := solana_client.NewRPC(c.nodeURL(), c.cfg.RPS)
	outbound, err := solanaoutbound.NewNodeRPC(rpcClient, "")
	if err != nil {
		return nil, err
	}
	node, err := evmsweep.NewSolanaSweepNode(rpcClient, outbound, "")
	if err != nil {
		return nil, err
	}
	observation, err := evmsweep.NewSolanaObservationNetwork(
		networkID, reference, solanaSweepProviderID, node,
	)
	if err != nil {
		return nil, err
	}
	// The fee policy digest is DERIVED from the base fee inside
	// NewSolanaPlanningNetwork, never configured beside it. A configured digest
	// would stay constant while the price it claims to describe changed, and
	// plans quoted under both would claim to share a policy.
	planning, err := evmsweep.NewSolanaPlanningNetwork(
		networkID, reference, solanaSweepProviderID, node,
		sweepConfig.LamportsPerSignature,
	)
	if err != nil {
		return nil, err
	}
	store, err := evmsweep.NewStore(c.deps.DB, policies)
	if err != nil {
		return nil, err
	}
	resolver, err := newSolanaSweepSourceSignerResolver(
		networkID, wallet.NewSLIP10Ed25519KeyGenerator(c.cfg.Mnemonic, c.cfg.Passphrase),
	)
	if err != nil {
		return nil, err
	}
	executions, err := evmsweep.NewSolanaExecutionStore(c.deps.DB, policies, resolver)
	if err != nil {
		return nil, err
	}
	// The broadcaster is a SEPARATE argument from the node above, and
	// deliberately so: SolanaSweepNode cannot broadcast by construction, which is
	// what stops an observation or fee-quote path from moving money by mistake.
	// Both happen to be backed by the same client here; the split is at the call
	// site, where it can be checked.
	return evmsweep.NewSolanaSweepWorker(
		store, executions, observation, planning, outbound,
		sweepConfig.WorkerConfig(),
	)
}

// composeHistory builds the bounded wallet-history lane.
//
// It runs after the canonical runtime has provisioned, and it must: the adapter
// needs a decoder pinned to the activated allowlist revision, and on a fresh
// deployment that revision does not exist until provisioning seeds it. The
// decoder is loaded from that same revision through the same loader the live
// scanner uses, so history and live parse identically rather than by agreement.
//
// There is no "off" path. Every other chain's history lane can be composed away
// by leaving an explorer credential unset; this one talks only to the node the
// scanner already talks to, so a Solana deployment that provisions canonically
// always has one. That matters because the absence is invisible: without this
// lane every deposit wallet stays at history_sync_status = 'pending' forever and
// any future consolidation lane silently claims nothing.
//
// # The retention attestation is refused on mainnet
//
// SOLANA_HISTORY_ADDRESS_INDEX_RETENTION_ATTESTED lets an imported wallet's walk
// be certified on the operator's say-so rather than a per-wallet floor — see
// historybackfill/solana.Adapter.requireTrustworthyFloor. verifyLedgerFloor,
// which still runs on every such walk's terminal page, says in its own doc
// comment what that attestation does NOT establish: "the residual risk is a
// wallet marked 'completed' whose oldest deposits were never indexed" by the
// node that answered. On testnet that is an acceptable operator judgment call,
// and the only way an imported wallet is ever certified there. On mainnet a
// wallet wrongly marked complete becomes sweepable — 'completed' is the status
// every sweep query requires — while carrying deposits nothing ever enumerated,
// which is customer money. So this checks first, before this function does
// anything else, the same way this module refuses SOLANA_SWEEP_ENABLED and
// SOLANA_OUTBOUND_ENABLED on mainnet. See G1 in docs/V1-DEFINITION-OF-DONE.md.
func (c *solanaChain) composeHistory(ctx context.Context, networkID uuid.UUID) error {
	if c.cfg.HistoryAddressIndexRetentionAttested && c.cfg.Mode == config.ModeMainnet {
		return errors.New(
			"SOLANA_HISTORY_ADDRESS_INDEX_RETENTION_ATTESTED=true is refused on mainnet: " +
				"it certifies an imported wallet's history from the operator's attestation " +
				"instead of a per-wallet floor, and verifyLedgerFloor cannot prove " +
				"getSignaturesForAddress enumerated the whole range -- its own doc comment " +
				"concedes the residual risk is a wallet marked 'completed' whose oldest " +
				"deposits were never indexed, and 'completed' is the status every sweep " +
				"query requires; mainnet Solana history always demands a provable floor, " +
				"see G1 in docs/V1-DEFINITION-OF-DONE.md")
	}
	snapshot, err := solanaruntimeassets.Load(ctx, c.deps.DB, networkID)
	if err != nil {
		return fmt.Errorf("load canonical Solana assets for history: %w", err)
	}
	decoder, err := snapshot.Decoder()
	if err != nil {
		return fmt.Errorf("compose Solana history decoder: %w", err)
	}
	// Its own client, not the scanner's: a bounded backfill sharing a rate
	// limiter with a live scanner lets either starve the other, and the scanner
	// falling behind is what makes deposits late.
	rpcClient := solana_client.NewRPC(c.nodeURL(), c.cfg.RPS)
	discovery, err := historysolana.NewNodeDiscovery(rpcClient)
	if err != nil {
		return fmt.Errorf("compose Solana history discovery: %w", err)
	}
	// The zero config leaves the source at the `finalized` commitment, matching
	// the runtime's own source. History that read at `confirmed` could import a
	// transaction the cluster later drops, and nothing re-checks an import.
	source, err := chainsolana.NewRPCSource(rpcClient, chainsolana.RPCSourceConfig{})
	if err != nil {
		return fmt.Errorf("compose Solana history block source: %w", err)
	}
	assets, err := historysolana.NewSQLAssetLoader(c.deps.DB)
	if err != nil {
		return fmt.Errorf("compose Solana history asset loader: %w", err)
	}
	adapter, err := historysolana.NewAdapter(
		networkID, discovery, source, decoder, assets,
		historysolana.Config{
			FloorSlot:                     c.cfg.HistoryFloorSlot,
			AddressIndexRetentionAttested: c.cfg.HistoryAddressIndexRetentionAttested,
		})
	if err != nil {
		return fmt.Errorf("compose Solana history adapter: %w", err)
	}
	registry, err := historybackfill.NewRegistry(adapter)
	if err != nil {
		return fmt.Errorf("compose Solana history registry: %w", err)
	}
	// AddressExact must match the runtime writer's mode for this network. Solana
	// addresses are case-sensitive base58, so folding would let two distinct
	// addresses collide onto one balance — and the two writers disagreeing about
	// it would make history and live credit different wallets.
	writer, err := canonical.NewWriter(
		c.deps.DB, canonical.WithAddressMode(networkID, canonical.AddressExact))
	if err != nil {
		return fmt.Errorf("compose Solana history canonical writer: %w", err)
	}
	pageWriter, err := historybackfill.NewCanonicalPageWriter(writer)
	if err != nil {
		return fmt.Errorf("compose Solana history page writer: %w", err)
	}
	store, err := historybackfill.NewSQLStore(c.deps.DB, pageWriter)
	if err != nil {
		return fmt.Errorf("compose Solana history store: %w", err)
	}
	worker, err := historybackfill.NewWorker(store, registry, c.cfg.History)
	if err != nil {
		return fmt.Errorf("compose Solana history worker: %w", err)
	}
	hook, err := historybackfill.NewActivationEnqueuer(historysolana.ActivationPlan(
		networkID, c.cfg.CheckpointMaximumAge, c.cfg.HistoryMaximumAttempts))
	if err != nil {
		return fmt.Errorf("compose Solana history activation plan: %w", err)
	}
	// One rule for all five families: a task deadline that cannot outlast an
	// attempt plus the budget for recording its outcome is refused here, at
	// Provision, rather than clamped every cycle at runtime.
	taskTimeout, err := c.cfg.History.ResolveTaskTimeout(c.cfg.HistoryTaskTimeout)
	if err != nil {
		return fmt.Errorf("compose Solana history task timeout: %w", err)
	}
	c.historyWorker, c.historyHook, c.historyNetworkID = worker, hook, networkID
	c.historyTaskTimeout = taskTimeout
	return nil
}

// ActivationHook freezes H and enqueues an H-bounded history job inside the
// wallet-allocation transaction, satisfying chains.ActivationHookProvider.
func (c *solanaChain) ActivationHook() walletallocation.ActivationHook {
	if c.bundle == nil || c.historyHook == nil {
		return nil
	}
	return c.historyHook
}

// historyTask is the bounded import loop. Nil when no history lane exists, so a
// deployment without one schedules nothing rather than polling an empty queue.
//
// It enrolls pre-cutover wallets as well as draining pages. Without that half,
// only wallets allocated after this runtime was switched on ever reach
// history_sync_status = 'completed', and every address that already existed is
// silently excluded from consolidation for the life of the deployment.
//
// The gate is the composed lane rather than the bundle: composeHistory runs only
// after the bundle provisions, so the two are equivalent in production, and
// naming the lane lets a test drive this exact closure without inventing a
// bundle — which would prove nothing about whether the lane is reachable.
func (c *solanaChain) historyTask() *tasks.Task {
	if c.historyWorker == nil || c.historyHook == nil || c.historyNetworkID == uuid.Nil {
		return nil
	}
	cycle := c.historyWorker.Config().PollPeriod
	networks := []uuid.UUID{c.historyNetworkID}
	return &tasks.Task{
		Name:       "canonical-solana-history-" + c.historyNetworkID.String(),
		Timeout:    c.historyTaskTimeout,
		CycleDelay: &cycle,
		Do: func(ctx context.Context) error {
			return historybackfill.DrainWithEnrollment(
				ctx, c.deps.DB, c.historyHook, c.historyWorker,
				networks, c.enrollmentLimit())
		},
	}
}

// enrollmentLimit keeps the zero value usable: the env default only applies when
// the process loaded configuration, and a directly constructed chain must not
// silently enroll nothing.
func (c *solanaChain) enrollmentLimit() int {
	if c.cfg.ExistingWalletEnrollmentLimit > 0 {
		return c.cfg.ExistingWalletEnrollmentLimit
	}
	return 100
}

// buildWithdrawalWorker binds the treasury key and the cluster's send call to
// the durable outbound state machine. It returns (nil, nil) when Solana
// withdrawals are switched off, which is the default.
//
// Mainnet is refused OUTRIGHT while the lane's A0 defects stand (see
// docs/V1-DEFINITION-OF-DONE.md): ambiguous-send recovery gates on scanner
// wall-clock freshness rather than the intent's blockhash horizon, which is a
// double-pay path, and no consolidation lane funds the treasury the lane
// spends from. Deposit-only mainnet is allowed — leaving coins where they
// landed costs the operator, never the customer. The refusal is removed in
// the same commit that completes Solana's A0/A3 work.
func (c *solanaChain) buildWithdrawalWorker(networkID uuid.UUID) (*solanaoutbound.Worker, error) {
	if !c.cfg.Outbound.Enabled {
		return nil, nil
	}
	if c.cfg.Mode == config.ModeMainnet {
		return nil, errors.New(
			"SOLANA_OUTBOUND_ENABLED=true is refused on mainnet: ambiguous-send " +
				"recovery can double-pay (wall-clock freshness instead of a blockhash-horizon " +
				"absence proof) and no consolidation lane funds the treasury; mainnet Solana " +
				"runs deposit-only until the A0/A3 items in docs/V1-DEFINITION-OF-DONE.md land")
	}
	if c.manager == nil {
		return nil, errors.New("Solana withdrawals require an initialized wallet manager")
	}
	store, err := solanaoutbound.NewStore(c.deps.DB)
	if err != nil {
		return nil, err
	}
	mainWallet, err := c.manager.GetMainWallet()
	if err != nil {
		return nil, fmt.Errorf("load Solana treasury wallet: %w", err)
	}
	signer, err := solanaoutbound.NewKeySigner(mainWallet.GetPrivateKey())
	if err != nil {
		return nil, err
	}
	// The signer derived its address from the key, the manager from the path.
	// Base58 is case significant and compared exactly downstream, so a
	// divergence here would fail the chain_signer_bindings check at signing
	// time rather than at startup.
	if address := mainWallet.GetAddress().String(); signer.Address() != address {
		return nil, fmt.Errorf(
			"Solana treasury signer holds %s but the wallet manager derived %s",
			signer.Address(), address)
	}
	// Its own client, not the scanner's: a send queued behind a backlog of slot
	// reads is a transaction whose blockhash expires in the queue, and this
	// chain's window is about a minute.
	node, err := solanaoutbound.NewNodeRPC(solana_client.NewRPC(c.nodeURL(), c.cfg.RPS), "")
	if err != nil {
		return nil, err
	}
	owner := c.cfg.Outbound.Owner
	if owner == "" {
		owner = "fiatless-solana-outbound"
	}
	return solanaoutbound.NewWorker(store, node, signer, solanaoutbound.WorkerConfig{
		Owner: owner, NetworkIDs: []uuid.UUID{networkID},
		LeaseDuration: c.cfg.Outbound.LeaseDuration,
		FeeLamports:   c.cfg.Outbound.FeeLamports,
		RetryDelay:    c.cfg.Outbound.RetryDelay,
		ProviderID:    "solana-jsonrpc",
	})
}

// canonicalReference is the CAIP-2 reference for this cluster: the first 32
// characters of its genesis hash. The runtime verifies it against the node
// before provisioning, so a devnet endpoint configured as mainnet is refused
// rather than recorded as an immutable mainnet identity over devnet blocks.
func (c *solanaChain) canonicalReference() string {
	if c.network() == models.SolanaMainnet {
		return solanaruntime.MainnetReference
	}
	return solanaruntime.DevnetReference
}

func (c *solanaChain) Name() string { return "Solana" }

func (c *solanaChain) Config() any { return &c.cfg }

func (c *solanaChain) ApplyProcessMode(mode config.Mode) error {
	return applyProcessMode(&c.cfg.Mode, mode, c.Name())
}

func (c *solanaChain) BlockchainIDs() []uuid.UUID {
	return []uuid.UUID{constants.GetSolanaBlockchainID(c.network())}
}

func (c *solanaChain) Init(d Deps) (bool, error) {
	if err := c.ApplyProcessMode(d.Mode); err != nil {
		return false, err
	}
	if c.cfg.Mnemonic == "" {
		return false, nil
	}
	c.deps = d

	nodeURL := c.nodeURL()
	keyGen := wallet.NewSLIP10Ed25519KeyGenerator(c.cfg.Mnemonic, c.cfg.Passphrase)
	rpcClient := solana_client.NewRPC(nodeURL, c.cfg.RPS)
	client := solana_client.NewSolana(rpcClient)

	c.manager = solana.NewWalletManager(keyGen, client, d.Repos, c.network())
	if err := c.manager.Init(); err != nil {
		return false, fmt.Errorf("initialize solana wallet manager: %w", err)
	}
	return true, nil
}

func (c *solanaChain) RegisterRoutes(router *routes.Router) {
	solana_routes.NewHandler(c.manager, c.deps.Repos, c.network()).Register(router)
}

func (c *solanaChain) DepositWalletAllocators() ([]*walletallocation.ManagerAllocator, error) {
	networkID := constants.GetSolanaBlockchainID(c.network())
	allocator, err := walletallocation.NewManagerAllocator(
		networkID,
		"solana_base58",
		func(ctx context.Context, id uuid.UUID) (string, error) {
			wallet, err := c.manager.CreateWalletWithID(ctx, id)
			if err != nil {
				return "", err
			}
			return wallet.GetAddress().String(), nil
		},
	)
	if err != nil {
		return nil, err
	}
	return []*walletallocation.ManagerAllocator{allocator}, nil
}

func (c *solanaChain) Tasks() []tasks.Task {
	// Canonical mode owns ingestion end to end, and nothing else ingests Solana.
	// A bundle that exists but has not provisioned contributes NO tasks rather
	// than a partial schedule; startup refuses that state (requireCanonical)
	// instead of letting a chain run with no ingestion and look healthy.
	if c.bundle == nil {
		return nil
	}
	out := c.bundle.Tasks()
	if c.withdrawalWorker != nil {
		out = append(out, c.withdrawalWorker.Tasks(c.cfg.Outbound)...)
	}
	if c.sweepWorker != nil {
		out = append(out, c.sweepWorker.Tasks(c.cfg.Sweep)...)
	}
	if history := c.historyTask(); history != nil {
		out = append(out, *history)
	}
	return out
}

// ValidateTasks proves that canonical mode owns Solana's schedule exactly: no
// unexpected loop scheduled beside the canonical ones, and none of them
// missing. A missing loop is the silent stall — the lane reports healthy and
// ingests nothing.
func (c *solanaChain) ValidateTasks(provided []tasks.Task) error {
	if !c.cfg.Canonical.Enabled {
		return nil
	}
	if c.bundle == nil {
		return errors.New("canonical Solana runtime is not provisioned")
	}
	expected := canonicalScannerTasks("solana", c.bundle.NetworkID().String())
	if history := c.historyTask(); history != nil {
		expected = append(expected, history.Name)
	}
	if c.withdrawalWorker != nil {
		expected = append(expected, c.withdrawalWorker.TaskNames(c.cfg.Outbound)...)
	}
	if c.sweepWorker != nil {
		expected = append(expected, c.sweepWorker.TaskNames(c.cfg.Sweep)...)
	}
	return validateCanonicalTaskCoverage("Solana", provided, expected)
}

func (c *solanaChain) network() models.SolanaNetwork {
	if c.cfg.Mode == config.ModeMainnet {
		return models.SolanaMainnet
	}
	return models.SolanaDevnet
}

// nodeURL returns the configured RPC URL, or the public endpoint for the
// active network when unset — mainnet-beta on mainnet, devnet on testnet.
func (c *solanaChain) nodeURL() string {
	if c.cfg.NodeUrl != "" {
		return c.cfg.NodeUrl
	}
	if c.network() == models.SolanaMainnet {
		return "https://api.mainnet-beta.solana.com"
	}
	return "https://api.devnet.solana.com"
}

// PublicAssetCapabilities reports what THIS process composed for Solana, which
// is the only thing the public API may admit money for.
//
// It reads composed values, never configuration. On mainnet
// SOLANA_OUTBOUND_ENABLED=true refuses the worker outright (A0 containment), so
// mainnet Solana advertises deposit-only and says so truthfully rather than
// queueing payouts no lane can claim.
//
// Sweeping reports the COMPOSED worker, not SOLANA_SWEEP_ENABLED. The two can
// disagree — mainnet refuses the lane outright, and so does a deployment whose
// assets are quarantined or whose history lane is absent — and the flag would
// then advertise a treasury that nothing refills.
//
// Token-2022 appears in neither entry. It is deliberately not consolidatable:
// its transfer hooks and transfer fee mean the amount that arrives is not the
// amount sent, and a consolidation plan is built from the amount it expects to
// move.
func (c *solanaChain) PublicAssetCapabilities() []repositories.RuntimeAssetCapability {
	if c.bundle == nil {
		return nil
	}
	networkID := constants.GetSolanaBlockchainID(c.network())
	return []repositories.RuntimeAssetCapability{
		{
			NetworkID:         networkID,
			Standard:          models.AssetStandardNative,
			AllowlistRevision: c.assetRevision,
			DepositEnabled:    true,
			WithdrawalEnabled: c.withdrawalWorker != nil,
			SweepEnabled:      c.sweepWorker != nil,
			SweepAssetKeys:    c.sweepAssetKeys,
		},
		{
			NetworkID:         networkID,
			Standard:          models.AssetStandardSolanaSPL,
			AllowlistRevision: c.assetRevision,
			SweepEnabled:      c.sweepWorker != nil,
			SweepAssetKeys:    c.sweepAssetKeys,
			// # Why an SPL DEPOSIT is not advertised
			//
			// An SPL balance lives in an associated token account, which must
			// exist and be rent-funded before the mint's tokens can be
			// transferred to it. Nothing in this process creates one for a
			// deposit wallet: allocation derives the owner address and stops. A
			// transfer to a wallet with no ATA for the mint fails at the
			// cluster, so advertising the deposit promises an address that is
			// guaranteed to reject the payment. The activation path is G5's work
			// in docs/V1-DEFINITION-OF-DONE.md; until it exists the honest
			// answer is that this replica takes no SPL deposits.
			DepositEnabled: false,
			// The same worker signs both standards, so a composed lane can pay
			// out an SPL token exactly as it pays out SOL. Leaving this at its
			// zero value made the whole SPL withdrawal path unreachable:
			// admission ANDs this capability with the database flag, and
			// CreateQueuedWithdrawal is the only writer of withdrawals rows, so
			// no SPL withdrawal could ever be created however the operator
			// configured the chain.
			WithdrawalEnabled: c.withdrawalWorker != nil,
		},
	}
}

var (
	_ PublicAssetCapabilityProvider = (*solanaChain)(nil)
	_ ActivationHookProvider        = (*solanaChain)(nil)
)

// signerBinding describes the custody identity this deployment signs Solana
// with. Solana derives ed25519 keys, but the PATH is still BIP-44 shaped, which
// is what the scheme records.
func (c *solanaChain) signerBinding() (*provisioning.SignerBinding, error) {
	if c.manager == nil {
		return nil, errors.New("Solana custody binding requires an initialized wallet manager")
	}
	mainWallet, err := c.manager.GetMainWallet()
	if err != nil {
		return nil, fmt.Errorf("derive the Solana treasury address: %w", err)
	}
	return &provisioning.SignerBinding{
		Profile:            localSignerProfile,
		DerivationScheme:   "bip44",
		CoinType:           utils.SolanaCoinType,
		MainAddress:        mainWallet.GetAddress().String(),
		MainDerivationPath: c.manager.MainDerivationPath(),
		Mainnet:            c.cfg.Mode == config.ModeMainnet,
		ChangeReason:       "initial Solana custody binding",
	}, nil
}

// ── The consolidation lane's configuration and custody boundary ────────────
//
// Both live in this file rather than in siblings of tron_sweep_config.go and
// tron_sweep_source_signer.go, and the shape is deliberately the same as
// Tron's — the differences below are the ones the chain forces, not stylistic
// ones.

const (
	maximumSolanaSweepLeaseDuration    = 5 * time.Minute
	maximumSolanaSweepScheduleDuration = 24 * time.Hour
	maximumSolanaSweepPageSize         = 1000

	// solanaSweepProviderID labels every observation, quote and broadcast this
	// lane records. It is distinct from the withdrawal lane's "solana-jsonrpc"
	// so an audit can tell which lane produced a row even though both talk to
	// the same cluster through the same client.
	solanaSweepProviderID = "solana-sweep-jsonrpc"

	// solanaSweepSignerKeyReferenceLabel and solanaSweepTreasuryKeyReferenceLabel
	// distinguish the deposit-wallet AUTHORITY from the treasury FEE PAYER in
	// the recorded reference. Both keys sign every Solana consolidation, so a
	// single label would leave an audit unable to say which one a row describes.
	solanaSweepSignerKeyReferenceLabel   = "solana-sweep-source"
	solanaSweepTreasuryKeyReferenceLabel = "solana-sweep-treasury"
	// solanaSweepSignerKeyVersion names the derivation contract, not the key. It
	// changes only if the way an address is derived from a key changes.
	solanaSweepSignerKeyVersion = "solana-address-v1"
)

// solanaSweepPolicyConfig is the per-asset policy entry for
// SOLANA_SWEEP_POLICIES_JSON. It carries no namespace or reference: see the
// SweepPoliciesJSON field comment for why those are the deployment's to supply.
type solanaSweepPolicyConfig struct {
	AssetKey             string                   `json:"asset_key"`
	MinimumSweepAmount   string                   `json:"minimum_sweep_amount"`
	RetainAmount         string                   `json:"retain_amount"`
	ObservationMaxAge    evmSweepDurationOverride `json:"observation_max_age"`
	ReferenceMaxBlockGap *int64                   `json:"reference_max_block_gap"`
	ProviderQuoteMaxAge  evmSweepDurationOverride `json:"provider_quote_max_age"`
}

// resolveSolanaSweepPolicies validates the consolidation configuration and
// returns the policy set, plus whether consolidation is actually on.
func resolveSolanaSweepPolicies(
	config evmsweep.SolanaSweepTaskConfig,
	policiesJSON string,
	reference string,
) (evmsweep.PolicySet, bool, error) {
	entries, err := parseSolanaSweepPolicies(policiesJSON)
	if err != nil {
		return evmsweep.PolicySet{}, false, err
	}
	if !config.Enabled {
		// A policy present with the switch off is a configuration mistake worth
		// naming: the operator believes consolidation is configured and it is not.
		if len(entries) != 0 {
			return evmsweep.PolicySet{}, false, errors.New(
				"Solana sweep policies require SOLANA_SWEEP_ENABLED=true",
			)
		}
		set, err := evmsweep.NewPolicySet(nil)
		return set, false, err
	}
	if config.LeaseDuration.Microseconds() <= 0 ||
		config.LeaseDuration > maximumSolanaSweepLeaseDuration {
		return evmsweep.PolicySet{}, false, fmt.Errorf(
			"Solana sweep lease duration must be positive and no greater than %s",
			maximumSolanaSweepLeaseDuration,
		)
	}
	if config.PlanningPageSize <= 0 || config.PlanningPageSize > maximumSolanaSweepPageSize {
		return evmsweep.PolicySet{}, false, fmt.Errorf(
			"Solana sweep planning page size must be between 1 and %d",
			maximumSolanaSweepPageSize,
		)
	}
	if config.NodeTimeout.Microseconds() <= 0 ||
		config.BroadcastTimeout.Microseconds() <= 0 {
		return evmsweep.PolicySet{}, false, errors.New(
			"Solana sweep node and broadcast timeouts must both be positive",
		)
	}
	if config.NodeTimeout >= config.LeaseDuration ||
		config.BroadcastTimeout >= config.LeaseDuration {
		return evmsweep.PolicySet{}, false, errors.New(
			"Solana sweep node and broadcast timeouts must each be shorter than the lease",
		)
	}
	// The broadcast holds the sweep session row FOR UPDATE while it sends, and a
	// concurrent reservation for a different item of the same session waits on
	// that row inside its own node budget. Requiring the broadcast budget to fit
	// inside the reservation budget makes that wait survivable; it does not make
	// the two concurrent. The same coupling is documented at length in
	// tron_sweep_config.go, and the fix (narrowing that lock) is shared work.
	if config.BroadcastTimeout >= config.NodeTimeout {
		return evmsweep.PolicySet{}, false, fmt.Errorf(
			"Solana sweep broadcast timeout (%s) must be shorter than the node timeout "+
				"(%s): a broadcast holds the sweep session row while it sends, and a "+
				"concurrent reservation waits on that row within its own node budget",
			config.BroadcastTimeout, config.NodeTimeout,
		)
	}
	// The base fee, validated here as well as in NewSolanaPlanningNetwork. This
	// is the reading an operator can act on: a startup failure naming the
	// setting, rather than one naming a fee ceiling.
	if config.LamportsPerSignature <= 0 {
		return evmsweep.PolicySet{}, false, errors.New(
			"SOLANA_SWEEP_LAMPORTS_PER_SIGNATURE must be positive: a zero base fee " +
				"would quote a consolidation as costing nothing",
		)
	}
	if err := validateSolanaSweepIntervals(config); err != nil {
		return evmsweep.PolicySet{}, false, err
	}
	if err := validateSolanaSweepFreshness(
		config.ObservationMaxAge, config.ReferenceMaxBlockGap, config.ProviderQuoteMaxAge,
	); err != nil {
		return evmsweep.PolicySet{}, false, err
	}
	if len(entries) == 0 {
		return evmsweep.PolicySet{}, false, errors.New(
			"enabled Solana sweep requires at least one asset policy",
		)
	}

	policies := make([]evmsweep.AssetPolicy, 0, len(entries))
	for _, entry := range entries {
		if err := entry.validateExplicitFreshness(); err != nil {
			return evmsweep.PolicySet{}, false, err
		}
		policy := evmsweep.AssetPolicy{
			// Namespace and Reference identify the cluster; ChainID stays zero,
			// which is what the schema's chain-identity pairing requires off
			// EIP-155. Setting it to anything would make the policy unmatchable and
			// the lane silently idle.
			Namespace:            "solana",
			Reference:            reference,
			AssetKey:             entry.AssetKey,
			MinimumSweepAmount:   entry.MinimumSweepAmount,
			RetainAmount:         entry.RetainAmount,
			ObservationMaxAge:    config.ObservationMaxAge,
			ReferenceMaxBlockGap: config.ReferenceMaxBlockGap,
			ProviderQuoteMaxAge:  config.ProviderQuoteMaxAge,
		}
		if entry.ObservationMaxAge.set {
			policy.ObservationMaxAge = entry.ObservationMaxAge.value
		}
		if entry.ReferenceMaxBlockGap != nil {
			policy.ReferenceMaxBlockGap = *entry.ReferenceMaxBlockGap
		}
		if entry.ProviderQuoteMaxAge.set {
			policy.ProviderQuoteMaxAge = entry.ProviderQuoteMaxAge.value
		}
		policies = append(policies, policy)
	}
	set, err := evmsweep.NewPolicySet(policies)
	if err != nil {
		return evmsweep.PolicySet{}, false, err
	}
	return set, true, nil
}

func validateSolanaSweepIntervals(config evmsweep.SolanaSweepTaskConfig) error {
	for _, interval := range []struct {
		name  string
		value time.Duration
	}{
		{"SOLANA_SWEEP_SESSION_POLL_INTERVAL", config.SessionPollInterval},
		{"SOLANA_SWEEP_PLANNING_POLL_INTERVAL", config.PlanningPollInterval},
		{"SOLANA_SWEEP_RESERVE_POLL_INTERVAL", config.ReservePollInterval},
		{"SOLANA_SWEEP_BROADCAST_POLL_INTERVAL", config.BroadcastPollInterval},
		{"SOLANA_SWEEP_SETTLEMENT_POLL_INTERVAL", config.SettlementPollInterval},
		{"SOLANA_SWEEP_RECOVERY_POLL_INTERVAL", config.RecoveryPollInterval},
	} {
		if interval.value.Microseconds() <= 0 ||
			interval.value > maximumSolanaSweepScheduleDuration {
			return fmt.Errorf(
				"%s must be positive and no greater than %s",
				interval.name, maximumSolanaSweepScheduleDuration,
			)
		}
	}
	return nil
}

func validateSolanaSweepFreshness(
	observationMaxAge time.Duration,
	referenceMaxBlockGap int64,
	providerQuoteMaxAge time.Duration,
) error {
	if observationMaxAge < evmsweep.MinimumObservationMaxAge ||
		observationMaxAge > evmsweep.MaximumObservationMaxAge {
		return fmt.Errorf(
			"Solana sweep observation maximum age must be between %s and %s",
			evmsweep.MinimumObservationMaxAge, evmsweep.MaximumObservationMaxAge,
		)
	}
	// The gap is counted in the canonical scanner's own POSITION, which on this
	// chain is a SLOT rather than a block height — slots advance on a skipped
	// leader and block heights do not — so the usable range here sits at the
	// upper end of the shared bounds.
	if referenceMaxBlockGap < evmsweep.MinimumReferenceMaxBlockGap ||
		referenceMaxBlockGap > evmsweep.MaximumReferenceMaxBlockGap {
		return fmt.Errorf(
			"Solana sweep reference maximum block gap must be between %d and %d",
			evmsweep.MinimumReferenceMaxBlockGap, evmsweep.MaximumReferenceMaxBlockGap,
		)
	}
	if providerQuoteMaxAge < evmsweep.MinimumProviderQuoteMaxAge ||
		providerQuoteMaxAge > evmsweep.MaximumProviderQuoteMaxAge {
		return fmt.Errorf(
			"Solana sweep provider quote maximum age must be between %s and %s",
			evmsweep.MinimumProviderQuoteMaxAge, evmsweep.MaximumProviderQuoteMaxAge,
		)
	}
	// A quote may not outlive the observation it was taken against, or a plan
	// would pin a fee ceiling derived from a block the observation itself already
	// considers too old to trust.
	if providerQuoteMaxAge > observationMaxAge {
		return errors.New(
			"Solana sweep provider quote maximum age must not exceed observation maximum age",
		)
	}
	return nil
}

func (entry solanaSweepPolicyConfig) validateExplicitFreshness() error {
	if entry.ObservationMaxAge.set && entry.ObservationMaxAge.value == 0 {
		return errors.New("Solana sweep observation maximum age override must not be zero")
	}
	if entry.ReferenceMaxBlockGap != nil && *entry.ReferenceMaxBlockGap == 0 {
		return errors.New("Solana sweep reference maximum block gap override must not be zero")
	}
	if entry.ProviderQuoteMaxAge.set && entry.ProviderQuoteMaxAge.value == 0 {
		return errors.New("Solana sweep provider quote maximum age override must not be zero")
	}
	return nil
}

// parseSolanaSweepPolicies decodes strictly: unknown fields, duplicate members
// and trailing data are all refused.
//
// Strictness is what makes a typo a startup failure instead of a silent default.
// A misspelled "retain_amount" that decoded to the zero value would consolidate
// an address to nothing, and nothing about the resulting plan would look wrong.
func parseSolanaSweepPolicies(raw string) ([]solanaSweepPolicyConfig, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	if err := rejectDuplicateEVMOutboundJSONMembers(raw); err != nil {
		return nil, errors.New(strings.ReplaceAll(err.Error(), "EVM_OUTBOUND", "SOLANA_SWEEP"))
	}
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	var entries []solanaSweepPolicyConfig
	if err := decoder.Decode(&entries); err != nil {
		return nil, fmt.Errorf("decode SOLANA_SWEEP_POLICIES_JSON: %w", err)
	}
	if entries == nil {
		return nil, errors.New("SOLANA_SWEEP_POLICIES_JSON must be an array")
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return nil, errors.New("SOLANA_SWEEP_POLICIES_JSON has trailing data")
		}
		return nil, fmt.Errorf("decode trailing SOLANA_SWEEP_POLICIES_JSON data: %w", err)
	}
	return entries, nil
}

// solanaEd25519KeyGenerator is the slice of the wallet package this resolver
// needs. It is an interface so a test can drive the resolver without a mnemonic,
// and narrow so nothing else about key generation leaks into this boundary.
type solanaEd25519KeyGenerator interface {
	CreateEd25519PrivateKey(
		coinType uint32, account uint32, chain uint32, addressIndex uint32,
	) (ed25519.PrivateKey, error)
}

// registrySolanaSweepSourceSignerResolver derives the key for one Solana
// consolidation identity and returns it wrapped, never raw.
//
// It serves BOTH roles. A Solana consolidation is signed twice — the treasury as
// fee payer and the deposit wallet as authority — and both identities come
// through here, distinguished by SourceSignerIdentity.Role. What makes that safe
// is the check every call makes regardless of role: the DERIVED address must
// equal the address the identity carries, and the identity's address was written
// by the sweep item and the wallet row respectively.
type registrySolanaSweepSourceSignerResolver struct {
	blockchainID uuid.UUID
	keyGenerator solanaEd25519KeyGenerator
}

func newSolanaSweepSourceSignerResolver(
	blockchainID uuid.UUID,
	keyGenerator solanaEd25519KeyGenerator,
) (evmsweep.SolanaSourceSignerResolver, error) {
	if blockchainID == uuid.Nil {
		return nil, errors.New("Solana sweep source signer requires a blockchain ID")
	}
	if nilEVMSweepResolverDependency(keyGenerator) {
		return nil, errors.New("Solana sweep source signer requires a key generator")
	}
	return &registrySolanaSweepSourceSignerResolver{
		blockchainID: blockchainID, keyGenerator: keyGenerator,
	}, nil
}

// ResolveSolanaSourceSigner derives the key and proves it owns the recorded
// address before returning it.
//
// The order matters. The identity is validated first, then the key derived, then
// the DERIVED address compared against the one the identity recorded. Deriving
// first and trusting the result would mean a wallet index that had been
// re-pointed produced a valid signer for the wrong address — and because the
// consolidation builder takes both accounts from the SIGNERS rather than from
// the request, nothing downstream would notice.
func (resolver *registrySolanaSweepSourceSignerResolver) ResolveSolanaSourceSigner(
	ctx context.Context,
	identity evmsweep.SourceSignerIdentity,
) (evmsweep.ResolvedSolanaSourceSigner, error) {
	if ctx == nil {
		return evmsweep.ResolvedSolanaSourceSigner{}, errors.New("context is required")
	}
	if err := ctx.Err(); err != nil {
		return evmsweep.ResolvedSolanaSourceSigner{}, err
	}
	if !resolver.validIdentity(identity) {
		return evmsweep.ResolvedSolanaSourceSigner{}, evmsweep.ErrSourceSignerMismatch
	}

	privateKey, derivationErr := resolver.keyGenerator.CreateEd25519PrivateKey(
		utils.SolanaCoinType, 0, 0, identity.WalletIndex,
	)
	if err := ctx.Err(); err != nil {
		return evmsweep.ResolvedSolanaSourceSigner{}, err
	}
	if derivationErr != nil || len(privateKey) != ed25519.PrivateKeySize {
		return evmsweep.ResolvedSolanaSourceSigner{}, evmsweep.ErrSourceSignerMismatch
	}
	// NewKeySigner derives the address from the key and fails if it cannot, which
	// is why Address() below has no error channel to check.
	signer, err := solanaoutbound.NewKeySigner(&privateKey)
	if err != nil {
		return evmsweep.ResolvedSolanaSourceSigner{}, evmsweep.ErrSourceSignerMismatch
	}
	// Compared EXACTLY. Base58 is case-significant, so a folded comparison here
	// would accept an address that is not this key's.
	if signer.Address() != identity.SourceAddress {
		return evmsweep.ResolvedSolanaSourceSigner{}, evmsweep.ErrSourceSignerMismatch
	}

	label := solanaSweepSignerKeyReferenceLabel
	if identity.Role == evmsweep.SignerRoleTreasury {
		label = solanaSweepTreasuryKeyReferenceLabel
	}
	// The reference records WHICH key without revealing it, and must be lowercase
	// throughout. Every component is a UUID or a number, so no base58 address
	// (and therefore no significant case) enters it.
	//
	// There is no chain-id component, unlike the EVM reference: Solana has none,
	// and writing a zero would read as "chain zero" rather than "not applicable".
	reference := fmt.Sprintf(
		"local://%s/%s/%s/%s/%s/%s/%d/%d",
		label,
		identity.BlockchainID,
		identity.ProjectID,
		identity.DepositWalletID,
		identity.WalletMetaID,
		identity.WalletID,
		utils.SolanaCoinType,
		identity.WalletIndex,
	)
	resolved, err := evmsweep.NewResolvedSolanaSourceSigner(
		signer, reference, solanaSweepSignerKeyVersion,
	)
	if err != nil {
		return evmsweep.ResolvedSolanaSourceSigner{}, evmsweep.ErrSourceSignerMismatch
	}
	return resolved, nil
}

// validIdentity re-checks every field the resolver is entitled to check.
//
// The EIP-155 chain id must be ZERO. A non-zero value would mean the identity
// was built for an account-model chain, and returning a Solana key for it would
// sign bytes no EVM node accepts — or worse, pass an ed25519 key into a signing
// path where the chain id is a real replay fence.
func (resolver *registrySolanaSweepSourceSignerResolver) validIdentity(
	identity evmsweep.SourceSignerIdentity,
) bool {
	return resolver != nil &&
		!nilEVMSweepResolverDependency(resolver.keyGenerator) &&
		validEVMSweepSignerRole(identity.Role) &&
		// The treasury is the main wallet, which is index 0 by construction.
		(identity.Role != evmsweep.SignerRoleTreasury || identity.WalletIndex == 0) &&
		identity.ProjectID != uuid.Nil &&
		identity.BlockchainID != uuid.Nil &&
		identity.BlockchainID == resolver.blockchainID &&
		identity.EVMSweepItemID != uuid.Nil &&
		identity.DepositWalletID != uuid.Nil &&
		identity.WalletID != uuid.Nil &&
		identity.WalletMetaID != uuid.Nil &&
		identity.EIP155ChainID == 0 &&
		identity.CoinType == utils.SolanaCoinType &&
		identity.WalletIndex < firstHardenedBIP32Index &&
		identity.SourceAddress != "" &&
		identity.DerivationPath != ""
}
