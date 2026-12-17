package chains

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/applog"
	"github.com/devforth/fiatless/application/backend/internal/blockchains/tron/client/credits"
	"github.com/devforth/fiatless/application/backend/internal/blockchains/tron/client/jsonrpc"
	"github.com/devforth/fiatless/application/backend/internal/chainids"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	tronapi "github.com/devforth/fiatless/application/backend/internal/proto/tron/api"
	"github.com/devforth/fiatless/application/backend/internal/tasks"
)

// Tron reads in full where the node's plan serves a block's transaction infos and cheaply where it
// refuses them for their cost, with no setting; the console warns while it is cheap.
const (
	tronHTTPSetting = "TRON_NODE_HTTP_URL"
	// The docs site's section on the two modes, which /readyz and the console point at.
	tronPlansDoc = "https://devforth.github.io/fiatless/operate/connect/tron#small-plans"
	// How often a replica reads the stored mode and a console door's request to check the plan.
	tronPlanPoll = 15 * time.Second
)

// TronGrid's JSON-RPC beside its gRPC hosts; another provider's is TRON_NODE_HTTP_URL.
func (c *tronChain) nodeHTTPURL() string {
	if c.cfg.NodeHTTPURL != "" {
		return strings.TrimSpace(c.cfg.NodeHTTPURL)
	}
	host, _, err := net.SplitHostPort(c.nodeAddress())
	if err != nil {
		host = c.nodeAddress()
	}
	switch strings.ToLower(host) {
	case "grpc.trongrid.io":
		return "https://api.trongrid.io/jsonrpc"
	case "grpc.nile.trongrid.io":
		return "https://nile.trongrid.io/jsonrpc"
	case "grpc.shasta.trongrid.io":
		return "https://api.shasta.trongrid.io/jsonrpc"
	}
	return ""
}

// The JSON-RPC client cheap reads take token transfers from; nil when no address is known. The key rides on it as on
// gRPC, so plain http never carries one.
func (c *tronChain) composeLogs() (*jsonrpc.Client, error) {
	address := c.nodeHTTPURL()
	if address == "" {
		return nil, nil
	}
	if err := nodeURLGate(c.cfg.Mode, tronHTTPSetting, address); err != nil {
		return nil, err
	}
	if parsed, err := url.Parse(address); err == nil && parsed.Scheme != "https" && c.cfg.NodeAPIKey != "" {
		return nil, errors.New("TRON_API_KEY is set and TRON_NODE_HTTP_URL is not https://: the key is sent with " +
			"every JSON-RPC call and plain http puts it on the wire in cleartext; set an https:// URL, or clear " +
			"TRON_API_KEY if the node needs no credential, and recreate the api with the new environment")
	}
	return jsonrpc.NewClient(address, c.cfg.NodeAPIKeyHeader, c.cfg.NodeAPIKey, c.pacer), nil
}

// A refusal that settles the plan switches every client of the account to cheap reads at once, and the row tells the
// other replicas and the console.
func (c *tronChain) refused(method string, refusal credits.Refusal) {
	reason, limit := "per_second_limit", refusal.Limit
	if refusal.Daily {
		// A spent day names no second: the limit kept is the last one known, or the free plan's.
		reason = "daily_credits"
		_, limit = c.pacer.Plan()
	}
	c.pacer.SetPlan(true, limit)
	_, limit = c.pacer.Plan()
	// Every call of a suspended or spent account is refused alike: the mode is written and told once.
	mode := storedReadMode{CreditsPerSecond: limit, Reason: reason}
	if recorded, _ := c.recorded.Load().(storedReadMode); recorded == mode {
		return
	}
	applog.L().Warn("the Tron node's plan refused full reads: Tron reads in cheap mode", "call", method,
		"credits_per_second", limit, "reason", reason, "docs", tronPlansDoc)
	if c.deps.DB == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), scan.ProvisionReadTimeout)
	defer cancel()
	if err := c.deps.DB.WithContext(ctx).Exec(`
		INSERT INTO node_read_modes (blockchain_id, credits_per_second, reason) VALUES (?, ?, ?)
		ON CONFLICT (blockchain_id) DO UPDATE SET credits_per_second = EXCLUDED.credits_per_second,
		       reason = EXCLUDED.reason`,
		chainids.GetTronBlockchainID(c.network()), limit, reason).Error; err != nil {
		applog.L().Error("record Tron's cheap mode", "error", err)
		return
	}
	c.recorded.Store(mode)
}

// What node_read_modes holds for the network; the zero value is full reads.
type storedReadMode struct {
	CreditsPerSecond int        `gorm:"column:credits_per_second"`
	Reason           string     `gorm:"column:reason"`
	CheckRequestedAt *time.Time `gorm:"column:check_requested_at"`
}

// The stored mode: nil reads in full. What it holds is what refused need not write again.
func (c *tronChain) storedReadMode(ctx context.Context) (*storedReadMode, error) {
	stored, err := c.readStoredMode(ctx)
	if err == nil {
		recorded := storedReadMode{}
		if stored != nil {
			recorded = storedReadMode{CreditsPerSecond: stored.CreditsPerSecond, Reason: stored.Reason}
		}
		c.recorded.Store(recorded)
	}
	return stored, err
}

func (c *tronChain) readStoredMode(ctx context.Context) (*storedReadMode, error) {
	var rows []storedReadMode
	if err := c.deps.DB.WithContext(ctx).Raw(`
		SELECT credits_per_second, reason, check_requested_at FROM node_read_modes WHERE blockchain_id = ?`,
		chainids.GetTronBlockchainID(c.network())).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("read Tron's read mode: %w", err)
	}
	if len(rows) == 0 {
		return nil, nil
	}
	return &rows[0], nil
}

// A payout or sweep of the network between signing and its block: a refused check would stop its broadcast too.
func (c *tronChain) payoutBeingSent(ctx context.Context) (bool, error) {
	var sending bool
	err := c.deps.DB.WithContext(ctx).Raw(`
		SELECT EXISTS (SELECT 1 FROM withdrawals WHERE blockchain_id = ? AND status IN ('signing', 'broadcast'))`,
		chainids.GetTronBlockchainID(c.network())).Row().Scan(&sending)
	return sending, err
}

// checkPlan asks the node for one recent block's transaction infos, the call cheap mode exists to avoid. Served, Tron
// reads in full; refused for its cost, the pacer has already switched it cheap; any other answer changes nothing.
// Both calls are probes: a stored limit never refuses the check that can clear it.
func (c *tronChain) checkPlan(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(credits.Probe(ctx), scan.ProvisionReadTimeout)
	defer cancel()
	head, err := c.node.GetNowBlock(ctx)
	if err != nil {
		return fmt.Errorf("read the Tron head to check the node's plan: %w", err)
	}
	if _, err := c.grpcClient.GetRawClient().GetTransactionInfoByBlockNum(ctx,
		&tronapi.NumberMessage{Num: head.GetBlockHeader().GetRawData().GetNumber()}); err != nil {
		refusal, ok := credits.ParseRefusal(err)
		if ok && refusal.SettlesCheap(credits.BlockInfosCredits) {
			return nil
		}
		if ok && refusal.Limit > 0 && refusal.Limit < credits.CheapFloor {
			return fmt.Errorf("the Tron node's plan names a limit of %d credits a second, below the %d Tron needs to "+
				"read even cheaply, so it is not believed and the mode stays: point TRON_NODE_ADDRESS at a plan or node "+
				"that serves more, see %s: %w", refusal.Limit, credits.CheapFloor, tronPlansDoc, err)
		}
		return fmt.Errorf("check the Tron node's plan: %w", err)
	}
	if cheap, _ := c.pacer.Plan(); cheap {
		applog.L().Info("the Tron node's plan serves full reads again: Tron reads in full")
	}
	c.pacer.SetPlan(false, 0)
	if err := c.deps.DB.WithContext(ctx).Exec(`DELETE FROM node_read_modes WHERE blockchain_id = ?`,
		chainids.GetTronBlockchainID(c.network())).Error; err != nil {
		return err
	}
	c.recorded.Store(storedReadMode{})
	return nil
}

// At start: the stored mode, then one check of the plan unless a payout is being sent.
func (c *tronChain) settlePlan(ctx context.Context) error {
	stored, err := c.storedReadMode(ctx)
	if err != nil {
		return err
	}
	if stored != nil {
		c.pacer.SetPlan(true, stored.CreditsPerSecond)
	}
	sending, err := c.payoutBeingSent(ctx)
	if err != nil {
		return fmt.Errorf("read whether a Tron payout is being sent: %w", err)
	}
	if !sending {
		if err := c.checkPlan(ctx); err != nil {
			applog.L().Warn("the Tron node's plan was not checked at start; Tron keeps its last mode", "error", err)
		}
	}
	cheap, limit := c.pacer.Plan()
	if cheap && c.logs == nil {
		return fmt.Errorf("the Tron node's plan refuses a block's transaction infos (%d credits a second), so Tron "+
			"must read cheaply, which takes token transfers from the node's JSON-RPC, and no JSON-RPC address is known "+
			"for TRON_NODE_ADDRESS: set %s to the provider's JSON-RPC URL and recreate the api with the new "+
			"environment, or point TRON_NODE_ADDRESS at a node or plan that serves full reads", limit, tronHTTPSetting)
	}
	if cheap {
		applog.L().Warn("Tron reads in cheap mode", "credits_per_second", limit, "docs", tronPlansDoc)
		return nil
	}
	applog.L().Info("Tron reads in full mode")
	return nil
}

// Every replica follows the stored mode; a console door's request is checked by the one that claims it, once no
// payout is being sent.
func (c *tronChain) planTask(networkID string) tasks.Task {
	delay := tronPlanPoll
	return tasks.Task{Name: "tron-read-mode-" + networkID, Timeout: 2 * scan.ProvisionReadTimeout, CycleDelay: &delay,
		Optional: true, Do: c.syncPlan}
}

func (c *tronChain) syncPlan(ctx context.Context) error {
	stored, err := c.storedReadMode(ctx)
	if err != nil {
		return err
	}
	if stored == nil {
		c.pacer.SetPlan(false, 0)
		return nil
	}
	c.pacer.SetPlan(true, stored.CreditsPerSecond)
	if stored.CheckRequestedAt == nil {
		return nil
	}
	if sending, err := c.payoutBeingSent(ctx); err != nil || sending {
		return err
	}
	claimed := c.deps.DB.WithContext(ctx).Exec(`
		UPDATE node_read_modes SET check_requested_at = NULL, check_requested_by = NULL
		 WHERE blockchain_id = ? AND check_requested_at = ?`,
		chainids.GetTronBlockchainID(c.network()), *stored.CheckRequestedAt)
	if claimed.Error != nil || claimed.RowsAffected != 1 {
		return claimed.Error
	}
	return c.checkPlan(ctx)
}

// /readyz's words for cheap mode; none in full.
func (c *tronChain) planGap() string {
	cheap, limit := c.pacer.Plan()
	if !cheap {
		return ""
	}
	return fmt.Sprintf("Tron reads in cheap mode: the node's plan allows %d credits a second, below one block's "+
		"transaction infos, so TRX a contract sends a customer address is not credited by itself and opens a deposit "+
		"gap, and deposits show up to a minute later; see %s", limit, tronPlansDoc)
}

// Payouts and sweeps draw on the credits deposits leave them.
func reserveCredits(list []tasks.Task) []tasks.Task {
	for index := range list {
		do := list[index].Do
		list[index].Do = func(ctx context.Context) error { return do(credits.Reserve(ctx)) }
	}
	return list
}
