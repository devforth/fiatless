package client

import (
	"log"
	"log/slog"
	"net/http"

	"fiatless/pkg/httpclient"

	xrpl_models "fiatless/pkg/blockchains/xrpl/models"

	xrpl_rpc "github.com/Peersyst/xrpl-go/xrpl/rpc"
	xrpl_types "github.com/Peersyst/xrpl-go/xrpl/transaction/types"
)

type XRPLClient struct {
	*xrpl_rpc.Client
}

// xrpl-go v0.3.0's one warning, a node URL without TLS, prints the URL's path and query, where a provider key may sit.
type plaintextNodeWarning struct{}

func (plaintextNodeWarning) Write(p []byte) (int, error) {
	slog.Warn("XRPL_NODE_URL does not use TLS, so what its path, query or credentials carry travels in plaintext: " +
		"point it at an https:// URL and recreate the api")
	return len(p), nil
}

func NewXRPLClient(cfg *xrpl_rpc.Config, rps float64) *XRPLClient {
	xrpl_rpc.SetLogger(log.New(plaintextNodeWarning{}, "", 0))
	rlClient := &http.Client{Transport: httpclient.NewRateLimitedTransport(rps, nil), CheckRedirect: httpclient.RefuseRedirect}

	// NewClientConfig fills the fee and retry defaults Autofill relies on; a literal Config leaves them zero.
	rpcCfg, err := xrpl_rpc.NewClientConfig(cfg.URL, xrpl_rpc.WithHTTPClient(rlClient))
	if err != nil {
		rpcCfg = &xrpl_rpc.Config{URL: cfg.URL, HTTPClient: rlClient}
	}
	if cfg.Headers != nil {
		rpcCfg.Headers = cfg.Headers
	}

	return &XRPLClient{Client: xrpl_rpc.NewClient(rpcCfg)}
}

func (c *XRPLClient) GetBalance(address xrpl_types.Address) (*xrpl_models.XRPLWalletBalance, error) {
	balance, err := c.GetXrpBalance(address)
	if err != nil {
		return nil, err
	}
	return &xrpl_models.XRPLWalletBalance{Balance: balance}, nil
}
