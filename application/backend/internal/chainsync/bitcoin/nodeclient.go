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

// NodeClient is a direct JSON-RPC client for Bitcoin Core, written here rather
// than reused from pkg/blockchains/bitcoin/client for two reasons that both
// cost money on an ingestion path:
//
//  1. That client builds its own context.Background() for every call, so a
//     cancelled scan cannot abort an in-flight node read. The scanner's lease
//     would expire while a request it can no longer use is still running, and a
//     second replica would then claim and commit the same block.
//  2. It decodes into map[string]interface{}, which turns a BTC amount into a
//     float64 before this package ever sees it. 0.00012345 BTC has no exact
//     binary representation and the round trip loses satoshis — see satoshisOf,
//     which exists precisely so the decimal is shifted in base 10 instead.
//
// So this client takes the caller's context and hands back the node's bytes
// unread. Every monetary field is parsed exactly once, by the Source.
type NodeClient struct {
	endpoint  string
	username  string
	password  string
	http      *http.Client
	requestID atomic.Int64
}

// NodeConfig is the node connection. Credentials are Core's rpcuser/rpcpassword
// (or the user:password pair from its .cookie file); leaving both blank sends no
// Authorization header, which only a fronting proxy would accept.
type NodeConfig struct {
	Endpoint string
	Username string
	Password string
	// Timeout is a backstop against a socket that never answers, NOT the request
	// deadline: the caller's context is. It is generous because a verbosity-3
	// mainnet block is tens of megabytes of JSON.
	Timeout time.Duration
}

const defaultNodeTimeout = 2 * time.Minute

// maxNodeResponseBytes bounds one response. A verbosity-3 mainnet block runs to
// a few tens of megabytes, so this leaves an order of magnitude of headroom
// while keeping a broken endpoint from exhausting memory in a loop that runs
// every poll.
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
	return &NodeClient{
		endpoint: endpoint, username: config.Username, password: config.Password,
		http: &http.Client{Timeout: timeout},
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

// Block returns the node's bytes verbatim. Nothing between the socket and the
// Source's decimal parser is allowed to look at a value.
func (c *NodeClient) Block(
	ctx context.Context, hash string, verbosity int,
) (json.RawMessage, error) {
	return c.call(ctx, "getblock", hash, verbosity)
}

// ChainInfo reports what this node can actually serve, for the startup
// preflight below.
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
		// pruneheight is absent on an unpruned node, which decodes as 0 and is
		// only ever read when Pruned is true.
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

// RPCError is a JSON-RPC error the node itself returned, as opposed to a
// transport failure.
//
// The distinction is load-bearing for anything that SENDS. A transport failure
// leaves the outcome unknown — the transaction may well have been relayed — while
// an RPCError is the node stating a decision, and its Code says which decision.
// Collapsing the two would let an unknown send be recorded as a rejection, and a
// rejected withdrawal gets signed again over different coins.
type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *RPCError) Error() string {
	return fmt.Sprintf("Bitcoin node error %d: %s", e.Code, e.Message)
}

// Call issues one JSON-RPC method against the node.
//
// Exported so the outbound lane can broadcast over this same authenticated,
// size-bounded, context-honouring transport instead of growing a second client.
// Ingestion remains read-only by only ever calling the read methods above; the
// capability to send lives with the code that sends.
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

	// The body is parsed BEFORE the status code. Core answers a well-formed
	// JSON-RPC error with HTTP 500 — "Block height out of range" is a 500 — so
	// rejecting on status first would replace every actionable node message with
	// the string "500 Internal Server Error".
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

// ChainInfo is the startup-only capability report: everything needed to decide
// whether this node can serve `getblock … 3` over the range about to be scanned.
type ChainInfo struct {
	// Version is Core's CLIENT_VERSION, e.g. 250100 for 25.1.0.
	Version int
	Pruned  bool
	// PruneHeight is the lowest block still stored whole. Prevouts come from
	// block undo data, which is pruned along with the blocks themselves.
	PruneHeight uint64
}

// ChainInfoRPC is the node half the preflight reads. It is separate from RPC
// because the scanner never calls it: this is a startup question, asked once.
type ChainInfoRPC interface {
	ChainInfo(context.Context) (ChainInfo, error)
}

// minimumCoreVersion is 25.0.0, the first release whose `getblock … 3` inlines
// each input's prevout.
const minimumCoreVersion = 250000

// PreflightPrevouts refuses a node that cannot serve verbosity 3 over the range
// starting at fromPosition.
//
// Without this the failure is silent in the worst way: Core omits `prevout`
// rather than erroring when it cannot produce it, so every input decodes as
// unresolved, every debit is dropped and every fee is wrong. rpc_source.go
// catches that at ingestion time with ErrPrevoutUnavailable — this catches the
// same fault at startup, before a single block has been mis-ingested, which is
// why it deliberately wraps the same sentinel. One fault, one operator fix.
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
