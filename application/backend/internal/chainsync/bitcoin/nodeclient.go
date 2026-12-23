package bitcoin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/httpclient"
)

// It honours ctx, so a cancelled scan stops before its lease expires, and returns raw bytes so no BTC amount
// passes through float64.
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
	// How long a call may receive nothing: a backstop for a dead socket, not a deadline. A read that keeps
	// arriving runs to the caller's own: a protocol-maximum block at verbosity 3 answers in some 1 GB.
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
	transport := httpclient.NewTransport()
	transport.IdleConnTimeout = idleConnTimeout
	return &NodeClient{
		endpoint: endpoint, username: config.Username, password: config.Password,
		http: &http.Client{Transport: httpclient.StallTransport{Base: transport, Idle: timeout}},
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

// Core answers result before error; a block's result is read as it arrives, never whole.
func (c *NodeClient) StreamBlock(ctx context.Context, hash string, read func(*httpclient.JSONStream) error) error {
	response, err := c.post(ctx, "getblock", hash, blockVerbosity)
	if err != nil {
		return err
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		// Core returns JSON-RPC errors with HTTP 500: read the small body as call does.
		_, err := c.decodeAnswer("getblock", response)
		return err
	}
	stream := httpclient.NewJSONStream(response.Body, maxElementBytes)
	var refusal *RPCError
	served := false
	if err := stream.Open('{'); err != nil {
		return fmt.Errorf("read getblock response: %w", err)
	}
	err = stream.Fields(func(key string) error {
		switch key {
		case "result":
			token, err := stream.Token()
			if err != nil || token == nil {
				return err
			}
			if token != json.Delim('{') {
				return fmt.Errorf("getblock answered a %T, not a block", token)
			}
			served = true
			return read(stream)
		case "error":
			return stream.Decode(&refusal)
		}
		return stream.Skip()
	})
	switch {
	case err != nil:
		return fmt.Errorf("read getblock response: %w", err)
	case refusal != nil:
		return fmt.Errorf("call getblock: %w", refusal)
	case !served:
		return errors.New("call getblock: node returned no result")
	}
	return nil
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

// Longer than any reason Core gives with its detail.
const maxReasonBytes = 512

var pathWord = regexp.MustCompile(`\S*/\S*`)

// Reason is a node's own text as it is stored and logged, so bounded: Core puts its reason first. A word with a slash
// is left out: a proxy's text there can quote the request's keyed path, and Core's only one is a fee rate's unit.
func Reason(text string) string {
	if len(text) > maxReasonBytes {
		text = strings.ToValidUTF8(text[:maxReasonBytes], "") + "… (truncated)"
	}
	return pathWord.ReplaceAllString(text, "…")
}

func (e *RPCError) Error() string {
	return fmt.Sprintf("Bitcoin node error %d: %s", e.Code, Reason(e.Message))
}

func (c *NodeClient) Call(
	ctx context.Context, method string, params ...any,
) (json.RawMessage, error) {
	return c.call(ctx, method, params...)
}

func (c *NodeClient) call(
	ctx context.Context, method string, params ...any,
) (json.RawMessage, error) {
	response, err := c.post(ctx, method, params...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = response.Body.Close() }()
	return c.decodeAnswer(method, response)
}

func (c *NodeClient) post(ctx context.Context, method string, params ...any) (*http.Response, error) {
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
	response, err := httpclient.Do(c.http, request)
	if err != nil {
		return nil, fmt.Errorf("call %s: %w", method, err)
	}
	return response, nil
}

func (c *NodeClient) decodeAnswer(method string, response *http.Response) (json.RawMessage, error) {
	payload, err := httpclient.ReadBody(response.Body, maxNodeResponseBytes)
	if err != nil {
		return nil, fmt.Errorf("read %s response: %w", method, err)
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
	// The code alone, here and in the other clients: the status text is the node's, as long as it likes.
	return nil, fmt.Errorf("call %s: node returned HTTP %d", method, response.StatusCode)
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
