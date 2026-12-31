package sweeps

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/applog"
	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/quarantine"
	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"
	"github.com/devforth/fiatless/application/backend/internal/treasurycustody"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const (
	// A pass reads its wallets in pages: the next starts after this one's last.
	plannerPage = 500
	// Holds a still wallet's balance verdict and a failed sweep's wallet.
	defaultQuietPeriod = time.Hour
	// A week of quiet periods: the longest a balance verdict holds a long-still wallet.
	longestHold      = 168
	sweepMaxAttempts = 20
	topUpMaxAttempts = 10
	// Live gas top-ups per network: each takes the treasury's lane for a confirmation window.
	maxLiveTopUps = 8
	// historybackfill.UsedBeforeCode: the freshness probe found the address used before Fiatless.
	usedBeforeCode = "history_address_used_before"
)

// Why a wallet's asset queued nothing, as Sweep now answers it.
const (
	ReasonBelowMinimum  = "below_minimum"
	ReasonUsedBefore    = "used_before_fiatless"
	ReasonNotCheckedYet = "not_checked_yet"
	// A payment at the address waits for the shop's answer (HOLD_PAYMENTS).
	ReasonPaymentWaits    = "payment_waits"
	ReasonInFlight        = "in_flight"
	ReasonSetAside        = "set_aside"
	ReasonTokenRefused    = "token_refused"
	ReasonTreasuryRefuses = "treasury_refuses"
	ReasonFeeAboveCap     = "fee_above_cap"
	ReasonFeePayerShort   = "fee_payer_short"
	// The node, the scanner, the ledger's native funds or a failed sweep's quiet period: a later pass asks again.
	ReasonWaiting = "waiting"
)

var ErrUnplannedNetwork = errors.New("the sweep planner does not plan this network")

// What a pass queued, and why the rest of its wallets queued nothing: a reason and how many wallet assets it names.
type Outcome struct {
	Queued  []uuid.UUID
	Reasons map[string]int
}

// Writes its networks' sweep and gas top-up rows: at each network's interval, or on Sweep now, every enrolled wallet's
// asset is priced by its family off the database, then queued or answered in a transaction of its own.
type Planner struct {
	db *gorm.DB
	// Asked before each pass: it writes the networks' default policies and reads what they sweep now.
	refresh  func(context.Context) error
	families map[uuid.UUID]Family
	ids      []uuid.UUID
	owner    string
	quiet    time.Duration
}

type PlannerOption func(*Planner)

// The quiet period of the stillness backoff; tests shorten it.
func WithQuietPeriod(period time.Duration) PlannerOption {
	return func(p *Planner) {
		if period > 0 {
			p.quiet = period
		}
	}
}

func NewPlanner(
	db *gorm.DB, refresh func(context.Context) error, owner string, families map[uuid.UUID]Family,
	options ...PlannerOption,
) (*Planner, error) {
	owner = strings.TrimSpace(owner)
	if db == nil || refresh == nil || owner == "" || len(owner) > 255 || len(families) == 0 {
		return nil, errors.New("a sweep planner needs a database, its policies' refresh, an owner and its networks' " +
			"families")
	}
	p := &Planner{db: db, refresh: refresh, families: families, owner: owner, quiet: defaultQuietPeriod}
	for id, family := range families {
		if id == uuid.Nil || family == nil {
			return nil, errors.New("a sweep planner network needs its id and family")
		}
		p.ids = append(p.ids, id)
	}
	for _, option := range options {
		option(p)
	}
	return p, nil
}

// One pass of every network whose auto sweep is on and whose interval has passed; one network's failure never stops
// the others.
func (p *Planner) Tick(ctx context.Context) error {
	if err := p.refresh(ctx); err != nil {
		return err
	}
	var failed []error
	for _, id := range p.ids {
		if _, err := p.pass(ctx, id, false); err != nil {
			failed = append(failed, fmt.Errorf("plan the sweeps of network %s: %w", id, err))
		}
	}
	return errors.Join(failed...)
}

// Sweep now: a pass past the network's switch and interval, never past the fresh gate, answering why it queued nothing.
func (p *Planner) RunNow(ctx context.Context, networkID uuid.UUID) (Outcome, error) {
	if _, ok := p.families[networkID]; !ok {
		return Outcome{}, ErrUnplannedNetwork
	}
	if err := p.refresh(ctx); err != nil {
		return Outcome{}, err
	}
	return p.pass(ctx, networkID, true)
}

type plannedNetwork struct {
	ID             uuid.UUID
	Treasury       string
	NativeID       uuid.UUID
	NativeDecimals int
	profile        ProtocolProfile
}

type plannedBlock struct {
	Position int64  `gorm:"column:position"`
	Hash     string `gorm:"column:block_hash"`
}

type plannedAsset struct {
	ID       uuid.UUID            `gorm:"column:id"`
	Standard models.AssetStandard `gorm:"column:standard"`
	Decimals int                  `gorm:"column:decimals"`
	Token    string               `gorm:"column:token"`
	// When a refusal of the treasury's own transfer was recorded, if one is.
	RefusedAt *time.Time `gorm:"column:refused_at"`
	// The policy row's amounts in display units, canonical once read; the write checks the row still holds them.
	Minimum         string `gorm:"column:minimum_sweep_amount"`
	Retain          string `gorm:"column:retain_amount"`
	minimum, retain *big.Int
}

func (p *Planner) pass(ctx context.Context, networkID uuid.UUID, manual bool) (outcome Outcome, err error) {
	outcome = Outcome{Reasons: map[string]int{}}
	if err := p.reapToppedUpSweeps(ctx, networkID); err != nil {
		return outcome, err
	}
	// A held payment's own failure stops neither the others nor the sweeps.
	var returns []error
	defer func() { err = errors.Join(append(returns, err)...) }()
	returns = append(returns, p.followReturns(ctx, networkID))
	network, found, err := p.network(ctx, networkID)
	if err != nil || !found {
		return outcome, err
	}
	block, found, err := p.reference(ctx, network)
	if err != nil {
		return outcome, err
	}
	if !found {
		applog.L().Info("sweep planning waits for the scanner; the next pass plans", "network_id", networkID)
		outcome.Reasons[ReasonWaiting]++
		return outcome, nil
	}
	ctx = identifyOncePerPass(ctx)
	budget, err := p.planReturns(ctx, network, block)
	returns = append(returns, err)
	if due, err := p.due(ctx, networkID, manual); err != nil || !due {
		return outcome, err
	}
	assets, err := p.assets(ctx, network)
	if err != nil {
		return outcome, err
	}
	if budget == nil {
		if budget, err = p.budget(ctx, networkID); err != nil {
			return outcome, err
		}
	}
	for _, asset := range assets {
		if err := p.planAsset(ctx, &outcome, network, asset, block, budget, manual); err != nil {
			return outcome, err
		}
	}
	// Named, so a pass that queued nothing never reads as an idle lane.
	if len(outcome.Queued) > 0 || len(outcome.Reasons) > 0 {
		applog.L().Info("a sweep pass ran", "network_id", networkID, "manual", manual, "queued", len(outcome.Queued),
			"reasons", outcome.Reasons)
	}
	return outcome, nil
}

// A queued sweep whose gas top-up failed, or spent its attempts, can never pay its fee: it ends unsigned and uncharged.
// One whose top-up ended because the deposit already held the gas goes on.
func (p *Planner) reapToppedUpSweeps(ctx context.Context, networkID uuid.UUID) error {
	if err := p.db.WithContext(ctx).Exec(`
		WITH db_time AS MATERIALIZED (SELECT clock_timestamp() AS now)
		UPDATE withdrawals AS sweep
		   SET status = 'failed', failure_code = 'gas_top_up_failed',
		       failure_message = 'the gas top-up this sweep waited on failed',
		       next_attempt_at = NULL, completed_at = db_time.now, updated_at = db_time.now
		  FROM db_time
		 WHERE sweep.blockchain_id = ? AND sweep.kind = 'sweep' AND sweep.status = 'queued'
		   AND EXISTS (SELECT 1 FROM withdrawals AS top_up
		                WHERE top_up.id = sweep.after_withdrawal_id AND top_up.status = 'failed'
		                  AND top_up.failure_code IS DISTINCT FROM ?)`,
		networkID, outbound.GasAlreadyThereCode).Error; err != nil {
		return fmt.Errorf("end the sweeps whose gas top-up failed: %w", err)
	}
	return nil
}

func (p *Planner) network(ctx context.Context, networkID uuid.UUID) (plannedNetwork, bool, error) {
	var row struct {
		Namespace      string    `gorm:"column:namespace"`
		Treasury       string    `gorm:"column:treasury"`
		NativeID       uuid.UUID `gorm:"column:native_id"`
		NativeDecimals *int      `gorm:"column:native_decimals"`
	}
	result := p.db.WithContext(ctx).Raw(`
		SELECT runtime.namespace, signer.main_address AS treasury,
		       native.id AS native_id, native.decimals AS native_decimals
		  FROM chain_runtime_identities AS runtime
		  JOIN chain_signer_bindings AS signer ON signer.blockchain_id = runtime.blockchain_id
		  JOIN chain_assets AS native ON native.blockchain_id = runtime.blockchain_id AND native.standard = 'native'
		 WHERE runtime.blockchain_id = ?`, networkID).Scan(&row)
	if result.Error != nil {
		return plannedNetwork{}, false, fmt.Errorf("read the network a sweep pass plans: %w", result.Error)
	}
	profile, err := ProfileFor(row.Namespace)
	if result.RowsAffected != 1 || err != nil || row.NativeDecimals == nil || strings.TrimSpace(row.Treasury) == "" ||
		profile.SameAddress(row.Treasury, profile.BurnAddress) {
		applog.L().Warn("no sweep pass: the network has no bound treasury, native asset or sweepable family",
			"network_id", networkID)
		return plannedNetwork{}, false, nil
	}
	return plannedNetwork{ID: networkID, Treasury: row.Treasury, NativeID: row.NativeID,
		NativeDecimals: *row.NativeDecimals, profile: profile}, true, nil
}

// The canonical block the policy confirms, under a healthy scanner: balances are read at it, never ahead of it.
func (p *Planner) reference(ctx context.Context, network plannedNetwork) (plannedBlock, bool, error) {
	var block plannedBlock
	result := p.db.WithContext(ctx).Raw(`
		SELECT block.position, block.block_hash
		  FROM chain_sync_checkpoints AS checkpoint
		  JOIN confirmation_policy_heads AS head ON head.blockchain_id = checkpoint.blockchain_id
		  JOIN confirmation_policies AS policy
		    ON policy.id = head.policy_id AND policy.version = head.policy_version
		   AND policy.blockchain_id = head.blockchain_id
		  JOIN chain_blocks AS block
		    ON block.blockchain_id = checkpoint.blockchain_id AND block.status = 'canonical'
		   AND block.position = checkpoint.next_position - policy.required_confirmation_count
		 WHERE checkpoint.blockchain_id = ? AND checkpoint.stream = ? AND `+sqlfrag.HealthyCheckpoint+`
		   AND policy.required_confirmation_count > 0`,
		network.ID, network.profile.CheckpointStream).Scan(&block)
	if result.Error != nil {
		return plannedBlock{}, false, fmt.Errorf("read the block a sweep pass reads balances at: %w", result.Error)
	}
	return block, result.RowsAffected == 1 && strings.TrimSpace(block.Hash) != "", nil
}

// Whether auto sweep runs the network now: on, and its interval, if any, past since the last pass, which this claims
// for every replica. Sweep now passes either.
func (p *Planner) due(ctx context.Context, networkID uuid.UUID, manual bool) (bool, error) {
	var switches []struct {
		Enabled  bool   `gorm:"column:enabled"`
		Interval *int64 `gorm:"column:interval_minutes"`
	}
	if err := p.db.WithContext(ctx).Raw(`
		SELECT enabled, interval_minutes FROM chain_sweep_switches WHERE blockchain_id = ?`, networkID).
		Scan(&switches).Error; err != nil {
		return false, fmt.Errorf("read the network's auto sweep switch: %w", err)
	}
	// No row reads as on, at the lane's own tick.
	if len(switches) == 0 {
		return true, nil
	}
	if !manual && !switches[0].Enabled {
		return false, nil
	}
	if switches[0].Interval == nil {
		return true, nil
	}
	claimed := p.db.WithContext(ctx).Exec(`
		WITH db_time AS MATERIALIZED (SELECT clock_timestamp() AS now)
		UPDATE chain_sweep_switches AS pace SET last_pass_at = db_time.now
		  FROM db_time
		 WHERE pace.blockchain_id = ? AND pace.interval_minutes IS NOT NULL
		   AND (? OR pace.last_pass_at IS NULL
		        OR pace.last_pass_at <= db_time.now - make_interval(mins => pace.interval_minutes))`,
		networkID, manual)
	if claimed.Error != nil {
		return false, fmt.Errorf("claim the network's sweep pass: %w", claimed.Error)
	}
	return claimed.RowsAffected == 1, nil
}

// The network's sweepable assets with a policy, tokens before native: a token's top-up lands at an address
// whose native sweep would otherwise have emptied it first, and a planned token sweep holds that address's native.
// A row that cannot be read costs its own asset the pass, never the others.
func (p *Planner) assets(ctx context.Context, network plannedNetwork) ([]plannedAsset, error) {
	var assets []plannedAsset
	if err := p.db.WithContext(ctx).Raw(`
		SELECT asset.id, asset.standard, asset.decimals,
		       COALESCE(asset.identity ->> 'contract_address', asset.identity ->> 'mint', '') AS token,
		       (SELECT refusal.refused_at FROM treasury_transfer_refusals AS refusal
		         WHERE refusal.blockchain_id = asset.blockchain_id AND refusal.chain_asset_id = asset.id) AS refused_at,
		       policy.minimum_sweep_amount::text AS minimum_sweep_amount, policy.retain_amount::text AS retain_amount
		  FROM chain_assets AS asset
		  JOIN chain_sweep_policies AS policy
		    ON policy.chain_asset_id = asset.id AND policy.blockchain_id = asset.blockchain_id AND policy.enabled
		 WHERE asset.blockchain_id = ? AND asset.standard IN ?
		   AND asset.amount_model = 'atomic_integer' AND asset.decimals IS NOT NULL
		   AND asset.state = 'active'
		 ORDER BY asset.standard = 'native', asset.id`,
		network.ID, SweepableStandards()).Scan(&assets).Error; err != nil {
		return nil, fmt.Errorf("read the network's sweepable assets: %w", err)
	}
	planned := assets[:0]
	for _, asset := range assets {
		if (asset.Standard == models.AssetStandardNative) != (asset.Token == "") {
			continue
		}
		if err := asset.readPolicy(network.profile.Namespace); err != nil {
			applog.L().Warn("an asset's sweep policy cannot be read, so it is not swept; set its amounts again",
				"network_id", network.ID, "asset_id", asset.ID, "error", err)
			continue
		}
		planned = append(planned, asset)
	}
	return planned, nil
}

// numeric::text gives "1.0": the amounts are made canonical first.
func (asset *plannedAsset) readPolicy(namespace string) (err error) {
	if asset.Minimum, asset.Retain, err = ValidateEnteredPolicy(namespace, asset.Standard, &asset.Decimals,
		asset.Minimum, asset.Retain); err != nil {
		return err
	}
	if asset.minimum, err = PolicyAmountAtomic(asset.Minimum, asset.Decimals); err != nil {
		return err
	}
	asset.retain, err = PolicyAmountAtomic(asset.Retain, asset.Decimals)
	return err
}

// What one pass may still commit on a network: the native account's room for fees and top-ups, and how many more gas
// top-ups may be live, since each holds the treasury's lane until it confirms.
type passBudget struct {
	native *big.Int
	topUps int64
}

func (p *Planner) budget(ctx context.Context, networkID uuid.UUID) (*passBudget, error) {
	native, err := p.holdable(ctx, networkID)
	if err != nil {
		return nil, err
	}
	var live int64
	if err := p.db.WithContext(ctx).Raw(`
		SELECT count(*) FROM withdrawals
		 WHERE blockchain_id = ? AND kind = 'gas_top_up' AND status IN ('queued', 'signing', 'broadcast', 'confirming')`,
		networkID).Scan(&live).Error; err != nil {
		return nil, fmt.Errorf("count the network's live gas top-ups: %w", err)
	}
	return &passBudget{native: native, topUps: maxLiveTopUps - live}, nil
}

// What a transfer commits: every leg's fee and the top-up together. It fits whole or nothing is queued: a row the
// ledger cannot hold would only wait.
func (budget *passBudget) fits(plan Plan) (need *big.Int, topUp, fits bool) {
	need = new(big.Int).Set(plan.MaxFee)
	for _, leg := range plan.Legs {
		if leg.Kind == LegGasTopUp {
			need.Add(need, leg.Value)
			topUp = true
		}
	}
	return need, topUp, need.Cmp(budget.native) <= 0 && (!topUp || budget.topUps > 0)
}

func (budget *passBudget) spend(need *big.Int, topUp bool) {
	budget.native.Sub(budget.native, need)
	if topUp {
		budget.topUps--
	}
}

// What the ledger's native account can still hold, atomic: every plan's fees and top-up come out of it.
func (p *Planner) holdable(ctx context.Context, networkID uuid.UUID) (*big.Int, error) {
	var raw *string
	if err := p.db.WithContext(ctx).Raw(`
		SELECT trunc(holdable.atomic)::text FROM (`+sqlfrag.NativeHoldable("account.blockchain_id = ?")+`) AS holdable`,
		networkID).Scan(&raw).Error; err != nil {
		return nil, fmt.Errorf("read what the ledger's native account can hold: %w", err)
	}
	budget, ok := new(big.Int), true
	if raw != nil {
		budget, ok = new(big.Int).SetString(*raw, 10)
	}
	if !ok {
		return nil, fmt.Errorf("the ledger's native account holds %q, not an amount", *raw)
	}
	return budget, nil
}

type enrolled struct {
	DepositWalletID uuid.UUID `gorm:"column:deposit_wallet_id"`
	Address         string    `gorm:"column:address"`
	HeldBy          *string   `gorm:"column:held_by"`
	Confirmed       *string   `gorm:"column:confirmed"`
	// The balance leaves out a credit the late pass has still to post.
	Late bool `gorm:"column:late"`
	// The coin a token's transfer may burn there (confirmedCoin).
	Coin *string `gorm:"column:coin"`
}

func (p *Planner) planAsset(
	ctx context.Context, outcome *Outcome, network plannedNetwork, asset plannedAsset, block plannedBlock,
	budget *passBudget, manual bool,
) error {
	holding := Holding{Treasury: network.Treasury, Destination: network.Treasury, BlockHash: block.Hash, BlockPosition: block.Position,
		Minimum: asset.minimum, Retain: asset.retain, Token: asset.Token, TokenDecimals: asset.Decimals}
	if asset.Token != "" {
		refused, err := p.treasuryRefuses(ctx, network, asset, holding)
		var node *NodeError
		switch {
		case errors.As(err, &node):
			applog.L().Warn("a token's sweeps wait: the node did not answer the treasury's probe",
				"network_id", network.ID, "asset_id", asset.ID, "error", err)
			outcome.Reasons[ReasonWaiting]++
			return nil
		case err != nil:
			return err
		case refused:
			applog.L().Warn("a token's sweeps wait: it refuses the treasury's own transfer",
				"network_id", network.ID, "asset_id", asset.ID)
			outcome.Reasons[ReasonTreasuryRefuses]++
			return nil
		}
	}
	family, err := p.feePayer(ctx, network, asset, holding)
	var node *NodeError
	switch {
	case errors.Is(err, ErrTreasuryAccountUnusable):
		applog.L().Warn("a token's sweeps wait: the treasury's own account for it cannot receive it",
			"network_id", network.ID, "asset_id", asset.ID, "error", err)
		outcome.Reasons[ReasonTreasuryRefuses]++
		return nil
	case errors.As(err, &node):
		applog.L().Warn("an asset's sweeps wait: the node did not answer the fee payer's read",
			"network_id", network.ID, "asset_id", asset.ID, "error", err)
		outcome.Reasons[ReasonWaiting]++
		return nil
	case err != nil:
		return err
	}
	after := uuid.Nil
	for {
		page, err := p.enrol(ctx, network, asset, block, after, manual)
		if err != nil {
			return err
		}
		for _, wallet := range page {
			if wallet.HeldBy != nil {
				outcome.Reasons[heldReason(*wallet.HeldBy)]++
				continue
			}
			stop, err := p.planWallet(ctx, outcome, family, network, asset, holding, wallet, budget)
			if err != nil || stop {
				return err
			}
		}
		if len(page) < plannerPage {
			return nil
		}
		after = page[len(page)-1].DepositWalletID
		// shortcut: a pass cut by its deadline leaves the rest to the next due pass; resume by cursor if that waits long.
		if err := ctx.Err(); err != nil {
			return err
		}
	}
}

// Whether the token refuses the treasury, as the family's own probe of the treasury answers now: it records a refusal,
// and lifts the one it read once the treasury's transfer passes again, never one recorded since. A family with no probe
// keeps what the payout lane recorded.
func (p *Planner) treasuryRefuses(
	ctx context.Context, network plannedNetwork, asset plannedAsset, holding Holding,
) (bool, error) {
	recorded := asset.RefusedAt != nil
	prober, ok := p.families[network.ID].(TreasuryProber)
	if !ok {
		return recorded, nil
	}
	refused, err := prober.RefusesTheTreasury(ctx, holding)
	switch {
	case err != nil:
		return false, err
	case refused && !recorded:
		return true, treasurycustody.RecordTransferRefusal(ctx, p.db, network.ID, asset.ID)
	case !refused && recorded:
		lifted, err := treasurycustody.LiftTransferRefusal(ctx, p.db, network.ID, asset.ID, *asset.RefusedAt)
		if lifted {
			applog.L().Info("the token accepts the treasury's own transfer again: its sweeps resume",
				"network_id", network.ID, "asset_id", asset.ID)
		}
		return !lifted, err
	}
	return refused, nil
}

// The network's family, or one answering fee_payer_short for every wallet while the treasury cannot pay the asset's
// next sweep fee (FeePayerProber): its wallets are written that verdict, never priced.
func (p *Planner) feePayer(ctx context.Context, network plannedNetwork, asset plannedAsset, holding Holding) (
	Family, error,
) {
	family := p.families[network.ID]
	prober, ok := family.(FeePayerProber)
	if !ok {
		return family, nil
	}
	short, err := prober.FeePayerShort(ctx, p.db, holding)
	if err != nil || !short {
		return family, err
	}
	applog.L().Warn("an asset's sweeps wait: the treasury, every sweep's fee payer, cannot pay one more above its "+
		"rent-exempt minimum; send it SOL and Count it on the console's Home page", "network_id", network.ID,
		"asset_id", asset.ID)
	return answers(VerdictFeePayerShort), nil
}

// A family that answers one verdict for every wallet, reading nothing.
type answers Verdict

func (verdict answers) Price(context.Context, Candidate) (Plan, error) {
	return Plan{Verdict: Verdict(verdict), Amount: new(big.Int), MaxFee: new(big.Int)}, nil
}

func heldReason(held string) string {
	switch Verdict(held) {
	case VerdictZeroBalance, VerdictBelowThreshold:
		return ReasonBelowMinimum
	case VerdictTokenRefused:
		return ReasonTokenRefused
	case VerdictTreasuryRefuses:
		return ReasonTreasuryRefuses
	case VerdictFeeAboveCap:
		return ReasonFeeAboveCap
	case VerdictFeePayerShort:
		return ReasonFeePayerShort
	}
	return held
}

// Prices one wallet's asset and writes its rows or verdict; stop is true once the node stopped answering or the network's
// fee is over its limit.
func (p *Planner) planWallet(
	ctx context.Context, outcome *Outcome, family Family, network plannedNetwork, asset plannedAsset, holding Holding,
	wallet enrolled, budget *passBudget,
) (stop bool, err error) {
	holding.Source = wallet.Address
	candidate := Candidate{Holding: holding, Native: asset.Token == ""}
	candidate.Confirmed, err = confirmedAtomic(wallet.Confirmed, asset.Decimals)
	if err == nil {
		candidate.Coin, err = network.coinAtomic(wallet.Coin)
	}
	var plan Plan
	if err == nil {
		plan, err = family.Price(ctx, candidate)
	}
	var node *NodeError
	switch {
	case errors.Is(err, ErrNetworkFeeOverLimit):
		outcome.Reasons[ReasonFeeAboveCap]++
		applog.L().Warn("sweep planning waits for the network's fee to fall; the next pass plans", "network_id", network.ID,
			"asset_id", asset.ID, "error", err)
		return true, nil
	case errors.As(err, &node):
		outcome.Reasons[ReasonWaiting]++
		if errors.Is(err, ErrBehindLedger) {
			return false, nil
		}
		applog.L().Warn("sweep planning waits for the node; the next pass plans", "network_id", network.ID,
			"asset_id", asset.ID, "error", err)
		return true, nil
	case quarantine.Transient(err):
		return false, err
	case err != nil:
		outcome.Reasons[ReasonWaiting]++
		return false, p.setAside(ctx, network.ID, asset.ID, wallet.DepositWalletID, err)
	}
	// No verdict on a balance with money still to come: it would hold the wallet for up to a week after.
	if wallet.Late && (plan.Verdict == VerdictZeroBalance || plan.Verdict == VerdictBelowThreshold) {
		outcome.Reasons[ReasonWaiting]++
		return false, nil
	}
	queued, reason, err := p.write(ctx, network, asset, wallet, plan, budget)
	if quarantine.Transient(err) {
		return false, err
	}
	// A refused row is the moment's (a wallet or asset just changed) or the network's: one wallet never wedges a pass.
	if err != nil {
		applog.L().Warn("a wallet's sweep rows were refused; the next pass plans it again", "network_id", network.ID,
			"asset_id", asset.ID, "deposit_wallet_id", wallet.DepositWalletID, "failure_code",
			quarantine.Code("sweep_rows_refused", err))
		reason = ReasonWaiting
	}
	if reason == ReasonTokenRefused {
		applog.L().Warn("a token refuses a deposit wallet's transfer, as an issuer's freeze does: its sweeps of the "+
			"token wait", "network_id", network.ID, "asset_id", asset.ID, "deposit_wallet_id", wallet.DepositWalletID,
			"address", wallet.Address)
	}
	outcome.Queued = append(outcome.Queued, queued...)
	if reason != "" {
		outcome.Reasons[reason]++
	}
	return false, nil
}

// The ledger's balance of a wallet's asset, as the enrolment summed it in display units.
func confirmedAtomic(raw *string, decimals int) (*big.Int, error) {
	if raw == nil {
		return nil, ErrBalanceProjection
	}
	amount, err := ledger.ParseExactAmount(*raw)
	if err != nil || amount.Cmp(ledger.ExactAmount{}) < 0 {
		return nil, ErrBalanceProjection
	}
	atomic, err := amount.AtomicUnits(uint32(decimals)) //nolint:gosec // G115: chain_assets holds 0..255
	if err != nil || atomic.BitLen() > 256 {
		return nil, ErrBalanceProjection
	}
	return atomic, nil
}

func (network plannedNetwork) coinAtomic(coin *string) (*big.Int, error) {
	if coin == nil {
		return nil, nil
	}
	return confirmedAtomic(coin, network.NativeDecimals)
}

var ErrBalanceProjection = errors.New("a deposit wallet's confirmed balance is negative or finer than its asset")

// A failure of the wallet's own counts toward setting its asset aside for an operator (quarantine.Threshold in a row).
func (p *Planner) setAside(ctx context.Context, networkID, assetID, walletID uuid.UUID, cause error) error {
	code := planningCode(cause)
	applog.L().Warn("a wallet's sweep could not be planned", "network_id", networkID, "asset_id", assetID,
		"deposit_wallet_id", walletID, "failure_code", code)
	return quarantine.Fail(p.db.WithContext(ctx), quarantine.Item{
		Lane: quarantine.SweepItem, ID: walletID, BlockchainID: networkID, ChainAssetID: &assetID,
	}, code)
}

func planningCode(cause error) string {
	switch {
	case errors.Is(cause, ErrBalanceProjection):
		return "balance_projection_invalid"
	case errors.Is(cause, ErrUnsupportedSweepAccount):
		return "source_or_treasury_holds_code"
	case errors.Is(cause, ErrUnsupportedERC20TransferReturn):
		return "token_transfer_return_unsupported"
	case errors.Is(cause, ErrDestinationRefuses):
		return treasurycustody.NodeRefusesTransfer
	}
	return "sweep_planning_refused"
}

var (
	errPolicyMoved = errors.New("the sweep policy changed while its wallet was priced")
	errInFlight    = errors.New("another pass queued this address first")
)

// Under the policy row, held FOR SHARE until it commits: the rows a plan needs, all or none, or its verdict.
func (p *Planner) write(
	ctx context.Context, network plannedNetwork, asset plannedAsset, wallet enrolled, plan Plan, budget *passBudget,
) ([]uuid.UUID, string, error) {
	var need *big.Int
	var topUp bool
	if plan.Verdict == VerdictTransfer {
		var fits bool
		if need, topUp, fits = budget.fits(plan); !fits {
			return nil, ReasonWaiting, nil
		}
	}
	var queued []uuid.UUID
	err := p.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var held []struct {
			Minimum string `gorm:"column:minimum_sweep_amount"`
			Retain  string `gorm:"column:retain_amount"`
		}
		if err := tx.Raw(`
			SELECT minimum_sweep_amount::text AS minimum_sweep_amount, retain_amount::text AS retain_amount
			  FROM chain_sweep_policies WHERE chain_asset_id = ? AND blockchain_id = ? AND enabled
			   FOR SHARE`, asset.ID, network.ID).Scan(&held).Error; err != nil {
			return fmt.Errorf("hold the sweep policy: %w", err)
		}
		if len(held) != 1 || !samePolicyAmount(held[0].Minimum, asset.Minimum) ||
			!samePolicyAmount(held[0].Retain, asset.Retain) {
			return errPolicyMoved
		}
		if plan.Verdict == VerdictTransfer {
			ids, err := p.queue(tx, network, asset, wallet, plan, receiver{address: network.Treasury})
			if err != nil {
				return err
			}
			queued = ids
		} else if err := outbound.RecordSweepVerdict(tx, wallet.DepositWalletID, asset.ID,
			string(plan.Verdict)); err != nil {
			return fmt.Errorf("record the sweep verdict: %w", err)
		}
		return quarantine.Clear(tx, quarantine.SweepItem, &asset.ID, wallet.DepositWalletID)
	})
	switch {
	case errors.Is(err, errPolicyMoved):
		return nil, ReasonWaiting, nil
	case errors.Is(err, errInFlight):
		return nil, ReasonInFlight, nil
	case err != nil:
		return nil, "", err
	}
	if plan.Verdict == VerdictTransfer {
		budget.spend(need, topUp)
		return queued, "", nil
	}
	return nil, heldReason(string(plan.Verdict)), nil
}

func samePolicyAmount(stored, policy string) bool {
	amount, err := ledger.ParseExactAmount(stored)
	return err == nil && amount.String() == policy
}

// Whom a row pays: the treasury, a source that needs gas, or for a held payment the address and tag the shop named.
type receiver struct {
	address string
	tag     *int64
	hold    *uuid.UUID
}

// The gas top-up first, as its sweep names it; a conflict on either ends the pair, so no top-up commits alone.
func (p *Planner) queue(
	tx *gorm.DB, network plannedNetwork, asset plannedAsset, wallet enrolled, plan Plan, to receiver,
) ([]uuid.UUID, error) {
	if len(plan.Legs) == 0 || plan.Amount == nil {
		return nil, errors.New("a sweep plan to transfer names no leg")
	}
	var queued []uuid.UUID
	var after *uuid.UUID
	transfer := plan.Legs[len(plan.Legs)-1]
	for _, leg := range plan.Legs[:len(plan.Legs)-1] {
		if leg.Kind != LegGasTopUp {
			return nil, fmt.Errorf("a sweep plan's leading leg is a %s, not a gas top-up", leg.Kind)
		}
		id, err := p.insert(tx, network.ID, network.NativeID, models.WithdrawalKindGasTopUp, leg.Value,
			network.NativeDecimals, receiver{address: wallet.Address}, nil, nil, nil, topUpMaxAttempts)
		if err != nil {
			return nil, err
		}
		after = &id
		queued = append(queued, id)
	}
	id, err := p.insert(tx, network.ID, asset.ID, models.WithdrawalKindSweep, plan.Amount, asset.Decimals,
		to, &wallet, transfer.MaxFee, after, sweepMaxAttempts)
	if err != nil {
		return nil, err
	}
	return append(queued, id), nil
}

// One queued row; a row a live one at the address already holds is errInFlight.
func (p *Planner) insert(
	tx *gorm.DB, networkID, assetID uuid.UUID, kind models.WithdrawalKind, atomic *big.Int, decimals int,
	to receiver, source *enrolled, maxFee *big.Int, after *uuid.UUID, attempts int,
) (uuid.UUID, error) {
	amount, err := ledger.ExactAmountFromAtomic(atomic, uint32(decimals)) //nolint:gosec // G115: chain_assets holds 0..255
	if err != nil || atomic.Sign() <= 0 {
		return uuid.Nil, fmt.Errorf("a %s of %s atomic units at %d decimals is not an amount", kind, atomic, decimals)
	}
	var sourceWallet *uuid.UUID
	var sourceAddress, fee *string
	if source != nil {
		sourceWallet, sourceAddress = &source.DepositWalletID, &source.Address
	}
	if maxFee != nil {
		ceiling := maxFee.String()
		fee = &ceiling
	}
	id := uuid.New()
	result := tx.Exec(`
		WITH db_time AS MATERIALIZED (SELECT clock_timestamp() AS now)
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id, kind, source_wallet_id, source_address,
			max_fee_atomic, after_withdrawal_id, amount, destination_type, destination_address, destination_tag,
			payment_hold_id, fee_policy, status, next_attempt_at, max_attempts, requested_by, created_at, updated_at)
		SELECT ?, asset.blockchain_id, asset.id, ?, ?, ?, ?::numeric, ?,
		       ?::numeric, 'address', ?, ?, ?, 'normal', 'queued', db_time.now, ?, ?, db_time.now, db_time.now
		  FROM db_time, chain_assets AS asset
		 WHERE asset.id = ? AND asset.blockchain_id = ?
		ON CONFLICT DO NOTHING`,
		id, string(kind), sourceWallet, sourceAddress, fee, after, amount.String(), to.address, to.tag, to.hold,
		attempts, p.owner, assetID, networkID)
	if result.Error != nil {
		return uuid.Nil, fmt.Errorf("queue a %s: %w", kind, result.Error)
	}
	if result.RowsAffected != 1 {
		return uuid.Nil, errInFlight
	}
	return id, nil
}
