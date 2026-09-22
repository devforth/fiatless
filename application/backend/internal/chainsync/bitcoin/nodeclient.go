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

// Not pkg/blockchains/bitcoin/client: this one honours ctx, so a cancelled scan stops before its
// lease expires, and returns raw bytes so no BTC amount passes through float64.
type NodeClient struct {
	endpoint  string
	username  string
	password  string
	http      *http.Client
	requestID atomic.Int64
}

type NodeConfig struct {
	Endpoint string
	Username string
	Password string
	// A backstop for a dead socket, not a deadline: a verbosity-3 mainnet block is tens of MB.
	Timeout time.Duration
}

const defaultNodeTimeout = 2 * time.Minute

// Must stay below Core's -rpcservertimeout (30s default): Core closes the idle connection and
// net/http never retries a POST on it, so the read fails as a bare EOF.
const idleConnTimeout = 10 * time.Second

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

func (c *NodeClient) Block(
	ctx context.Context, hash string, verbosity int,
) (json.RawMessage, error) {
	return c.call(ctx, "getblock", hash, verbosity)
}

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
		Pruned      bool   `json:"pruned"`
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

// A decision the node returned, unlike a transport failure whose outcome is unknown. Never record
// an unknown send as rejected: a rejected withdrawal is re-signed over different coins.
type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *RPCError) Error() string {
	return fmt.Sprintf("Bitcoin node error %d: %s", e.Code, e.Message)
}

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

	// Parse the body before the status: Core returns JSON-RPC errors with HTTP 500.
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

type ChainInfo struct {
	Version int
	Pruned  bool
	// Prevouts come from undo data, which is pruned with the block.
	PruneHeight uint64
}

type ChainInfoRPC interface {
	ChainInfo(context.Context) (ChainInfo, error)
}

// 25.0.0: the first Core whose getblock verbosity 3 inlines prevouts.
const minimumCoreVersion = 250000

// Core omits prevout silently instead of erroring, so an unable node is refused at startup.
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
