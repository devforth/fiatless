package client

import (
	"context"
	"errors"
	"github.com/devforth/fiatless/application/backend/internal/httpclient"
	"net/http"
	"net/url"
	"strings"

	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
)

type EthereumClient struct {
	rpcClient *rpc.Client
	ethClient *ethclient.Client
	// go-ethereum's Close does nothing over HTTP, so Close drops the keep-alive connections here.
	transport *http.Transport
	// The client go-ethereum was handed, for calls read as they arrive.
	http *http.Client
}

// Error() never shows the endpoint: provider URLs often carry credentials.
type RPCTransportError struct {
	cause error
}

var ErrInvalidRestrictedRPCEndpoint = errors.New("ethereum restricted RPC endpoint is invalid")

// What errors print for the node: the real URL may carry a provider key, and a plausible-looking one reads as wrong.
const withheldEndpoint = "http://node-url-withheld.invalid"

type RPCRuntimeTransportError struct {
	cause error
}

func (e *RPCRuntimeTransportError) Error() string {
	return "ethereum restricted RPC request failed"
}

func (e *RPCRuntimeTransportError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

type restrictedRPCStatusError struct {
	statusCode int
}

func (e *restrictedRPCStatusError) Error() string {
	return "ethereum restricted RPC returned a non-success HTTP status"
}

// The status without endpoint or body, so a caller can tell a refused method (403/404/405) from a failed request.
func (e *restrictedRPCStatusError) HTTPStatusCode() int {
	return e.statusCode
}

// go-ethereum only sees a placeholder URL; the real endpoint lives here, below net/http's error formatting.
type restrictedRPCEndpointTransport struct {
	endpoint *url.URL
	base     http.RoundTripper
	// MaxAnswerBytes; a test lowers it.
	maxAnswer int64
}

func (t *restrictedRPCEndpointTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t == nil || t.endpoint == nil || t.base == nil || req == nil {
		return nil, &RPCRuntimeTransportError{cause: ErrInvalidRestrictedRPCEndpoint}
	}
	request := req.Clone(req.Context())
	endpoint := *t.endpoint
	request.URL = &endpoint
	request.Host = endpoint.Host
	response, err := t.base.RoundTrip(request)
	if err != nil {
		return nil, &RPCRuntimeTransportError{cause: err}
	}
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		if response.Body != nil {
			_ = response.Body.Close()
		}
		if response.StatusCode >= http.StatusMultipleChoices && response.StatusCode < http.StatusBadRequest {
			return nil, &RPCRuntimeTransportError{cause: httpclient.ErrRedirectRefused}
		}
		return nil, &RPCRuntimeTransportError{cause: &restrictedRPCStatusError{statusCode: response.StatusCode}}
	}
	if !httpclient.Streamed(req.Context()) {
		response.Body = httpclient.Ceiling(response.Body, t.maxAnswer)
	}
	return response, nil
}

// go-ethereum holds a block whole, read before any check. Its receipts are streamed under the same ceiling: at a 120M gas
// limit, all of them the cheapest logs, they run to some 120 MB. Only a call marked Unbudgeted (the traces) never meets
// it.
const MaxAnswerBytes = 256 << 20

func (e *RPCTransportError) Error() string { return "ethereum RPC transport initialization failed" }
func (e *RPCTransportError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

// HTTP only: a WebSocket dialer would bypass the transport that keeps the URL out of every error.
func NewRestrictedEthereumClient(rawURL string, rps float64) (*EthereumClient, error) {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || parsed.Host == "" || parsed.User != nil || parsed.Fragment != "" ||
		(parsed.Scheme != "http" && parsed.Scheme != "https") {
		return nil, &RPCTransportError{cause: ErrInvalidRestrictedRPCEndpoint}
	}
	restrictedTransport := httpclient.NewRestrictedTransport(true)
	rateTransport := httpclient.NewRateLimitedTransport(rps, restrictedTransport)
	httpClient := &http.Client{
		Transport: &restrictedRPCEndpointTransport{
			endpoint:  parsed,
			base:      rateTransport,
			maxAnswer: MaxAnswerBytes,
		},
		CheckRedirect: httpclient.RefuseRedirect,
	}
	// Only restrictedRPCEndpointTransport holds the real URL, so outer errors format this inert placeholder.
	rpcClient, err := rpc.DialOptions(
		context.Background(), withheldEndpoint, rpc.WithHTTPClient(httpClient),
	)
	if err != nil {
		return nil, &RPCTransportError{cause: err}
	}
	return &EthereumClient{
		rpcClient: rpcClient,
		ethClient: ethclient.NewClient(rpcClient),
		transport: restrictedTransport,
		http:      httpClient,
	}, nil
}

func (c *EthereumClient) BlockNumber(ctx context.Context) (uint64, error) {
	return c.ethClient.BlockNumber(ctx)
}

func (c *EthereumClient) Client() *ethclient.Client {
	return c.ethClient
}

func (c *EthereumClient) Close() {
	if c.rpcClient != nil {
		c.rpcClient.Close()
	}
	if c.transport != nil {
		c.transport.CloseIdleConnections()
	}
}
