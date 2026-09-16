package bitcoin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

// NodeClient is a direct JSON-RPC client for Bitcoin Core. Unlike
// pkg/blockchains/bitcoin/client it honours the caller's context (a cancelled
// scan must abort its node read before the lease expires) and hands back the
// node's bytes unread, so no BTC amount passes through float64.
type NodeClient struct {
	endpoint  string
	username  string
	password  string
	http      *http.Client
	requestID atomic.Int64
}

// NodeConfig is the node connection. Credentials are Core's
// rpcuser/rpcpassword or its .cookie pair; blank sends no Authorization header.
type NodeConfig struct {
	Endpoint string
	Username string
	Password string
	// Timeout is a backstop against a socket that never answers, not the
	// request deadline; a verbosity-3 mainnet block is tens of megabytes.
	Timeout time.Duration
}

const defaultNodeTimeout = 2 * time.Minute

// idleConnTimeout is how long a keep-alive connection to the node may sit
// unused in the pool. It must stay BELOW Bitcoin Core's own
// `-rpcservertimeout` (30 seconds by default), because Core closes an idle
// connection when that expires and net/http will not retry the POST that lands
// on it: a POST is replayable only with an Idempotency-Key, so the read failure
// reaches the caller as a bare EOF. Left to http.DefaultTransport's 90 seconds,
// with the scanner polling every 30, that collision produced 9 to 24 spurious
// "node failure" errors an hour on signet — each one marking the checkpoint
// scanner_stale and gating the sweep off until the next clean cycle.
//
// Ten seconds keeps pooling where it pays (the back-to-back reads inside one
// drain) and drops the connection between polls, where it only rots.
const idleConnTimeout = 10 * time.Second

// maxNodeResponseBytes bounds one response, an order of magnitude above a
// verbosity-3 mainnet block.
const maxNodeResponseBytes = 512 << 20

func NewNodeClient(config NodeConfig) (*NodeClient, error) {
	endpoint := strings.TrimSpace(config.Endpoint)
	if endpoint == "" {
		return nil, errors.New("Bitcoin node endpoint is required")
	}
	timeout := config.Timeout
	if timeout <= 0 {
		timeout = defaultNodeTimeout
	}
	// Cloned from the standard transport so the dialer, proxy and TLS defaults
	// are the ordinary ones; only the idle lifetime differs.
	transport, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return nil, errors.New("http.DefaultTransport is not an *http.Transport")
	}
	transport = transport.Clone()
	transport.IdleConnTimeout = idleConnTimeout
	return &NodeClient{
		endpoint: endpoint, username: config.Username, password: config.Password,
		http: &http.Client{Timeout: timeout, Transport: transport},
	}, nil
}

var (
	_ RPC          = (*NodeClient)(nil)
	_ ChainInfoRPC = (*NodeClient)(nil)
)

func (c *NodeClient) BlockCount(ctx context.Context) (uint64, error) {
	raw, err := c.call(ctx, "getblockcount")
	if err != nil {
		return 0, err
	}
	var count uint64
	if err := json.Unmarshal(raw, &count); err != nil {
		return 0, fmt.Errorf("decode getblockcount result: %w", err)
	}
	return count, nil
}

func (c *NodeClient) BlockHash(ctx context.Context, position uint64) (string, error) {
	raw, err := c.call(ctx, "getblockhash", position)
	if err != nil {
		return "", err
	}
	var hash string
	if err := json.Unmarshal(raw, &hash); err != nil {
		return "", fmt.Errorf("decode getblockhash result: %w", err)
	}
	return hash, nil
}

// Block returns the node's bytes verbatim; only the Source parses a value.
func (c *NodeClient) Block(
	ctx context.Context, hash string, verbosity int,
) (json.RawMessage, error) {
	return c.call(ctx, "getblock", hash, verbosity)
}

// ChainInfo reports what this node can serve, for PreflightPrevouts.
func (c *NodeClient) ChainInfo(ctx context.Context) (ChainInfo, error) {
	rawNetwork, err := c.call(ctx, "getnetworkinfo")
	if err != nil {
		return ChainInfo{}, err
	}
	var network struct {
		Version int `json:"version"`
	}
	if err := json.Unmarshal(rawNetwork, &network); err != nil {
		return ChainInfo{}, fmt.Errorf("decode getnetworkinfo result: %w", err)
	}
	rawChain, err := c.call(ctx, "getblockchaininfo")
	if err != nil {
		return ChainInfo{}, err
	}
	var chain struct {
		Pruned bool `json:"pruned"`
		// pruneheight is absent on an unpruned node; read only when Pruned.
		PruneHeight uint64 `json:"pruneheight"`
	}
	if err := json.Unmarshal(rawChain, &chain); err != nil {
		return ChainInfo{}, fmt.Errorf("decode getblockchaininfo result: %w", err)
	}
	return ChainInfo{
		Version: network.Version, Pruned: chain.Pruned, PruneHeight: chain.PruneHeight,
	}, nil
}

type nodeRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int64  `json:"id"`
	Method  string `json:"method"`
	Params  []any  `json:"params"`
}

type nodeResponse struct {
	Result json.RawMessage `json:"result"`
	Error  *RPCError       `json:"error"`
}

// RPCError is a decision the node itself returned, as opposed to a transport
// failure whose outcome is unknown. A sender must never record an unknown send
// as a rejection: a rejected withdrawal is signed again over different coins.
type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *RPCError) Error() string {
	return fmt.Sprintf("Bitcoin node error %d: %s", e.Code, e.Message)
}

// Call issues one JSON-RPC method against the node. Exported so the outbound
// lane can broadcast over the same transport.
func (c *NodeClient) Call(
	ctx context.Context, method string, params ...any,
) (json.RawMessage, error) {
	return c.call(ctx, method, params...)
}

func (c *NodeClient) call(
	ctx context.Context, method string, params ...any,
) (json.RawMessage, error) {
	if params == nil {
		params = []any{}
	}
	body, err := json.Marshal(nodeRequest{
		JSONRPC: "1.0", ID: c.requestID.Add(1), Method: method, Params: params,
	})
	if err != nil {
		return nil, fmt.Errorf("encode %s request: %w", method, err)
	}
	request, err := http.NewRequestWithContext(
		ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("build %s request: %w", method, err)
	}
	request.Header.Set("Content-Type", "application/json")
	if c.username != "" || c.password != "" {
		request.SetBasicAuth(c.username, c.password)
	}
	response, err := c.http.Do(request)
	if err != nil {
		return nil, fmt.Errorf("call %s: %w", method, err)
	}
	defer func() { _ = response.Body.Close() }()

	payload, err := io.ReadAll(io.LimitReader(response.Body, maxNodeResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("read %s response: %w", method, err)
	}
	if len(payload) == maxNodeResponseBytes {
		return nil, fmt.Errorf("%s response exceeds %d bytes", method, maxNodeResponseBytes)
	}

	// The body is parsed before the status code: Core answers a JSON-RPC error
	// with HTTP 500, and the message is the actionable part.
	var decoded nodeResponse
	if unmarshalErr := json.Unmarshal(payload, &decoded); unmarshalErr == nil {
		if decoded.Error != nil {
			return nil, fmt.Errorf("call %s: %w", method, decoded.Error)
		}
		if response.StatusCode == http.StatusOK {
			if len(decoded.Result) == 0 {
				return nil, fmt.Errorf("call %s: node returned no result", method)
			}
			return decoded.Result, nil
		}
	}
	return nil, fmt.Errorf("call %s: node returned HTTP %s", method, response.Status)
}

// ChainInfo is the startup capability report: can this node serve
// `getblock ... 3` over the range about to be scanned.
type ChainInfo struct {
	// Version is Core's CLIENT_VERSION, e.g. 250100 for 25.1.0.
	Version int
	Pruned  bool
	// PruneHeight is the lowest block still stored whole; prevouts come from
	// undo data, which is pruned with the block.
	PruneHeight uint64
}

// ChainInfoRPC is the node half the preflight reads; the scanner never calls it.
type ChainInfoRPC interface {
	ChainInfo(context.Context) (ChainInfo, error)
}

// minimumCoreVersion is 25.0.0, the first release whose `getblock ... 3`
// inlines each input's prevout.
const minimumCoreVersion = 250000

// PreflightPrevouts refuses a node that cannot serve verbosity 3 over the range
// starting at fromPosition. Core omits `prevout` silently rather than erroring,
// so this catches at startup the fault ErrPrevoutUnavailable would otherwise
// report per block; it wraps the same sentinel.
func PreflightPrevouts(ctx context.Context, rpc ChainInfoRPC, fromPosition uint64) error {
	if rpc == nil {
		return errors.New("Bitcoin prevout preflight requires a node")
	}
	info, err := rpc.ChainInfo(ctx)
	if err != nil {
		return fmt.Errorf("read Bitcoin node capabilities: %w", err)
	}
	if info.Version < minimumCoreVersion {
		return fmt.Errorf(
			"%w: node reports version %d, want at least %d (Bitcoin Core 25.0)",
			ErrPrevoutUnavailable, info.Version, minimumCoreVersion)
	}
	if info.Pruned && info.PruneHeight > fromPosition {
		return fmt.Errorf(
			"%w: node is pruned to block %d but scanning resumes at %d",
			ErrPrevoutUnavailable, info.PruneHeight, fromPosition)
	}
	return nil
}
