package client

import (
	"net/http"

	"fiatless/pkg/httpclient"

	xrpl_models "fiatless/pkg/blockchains/xrpl/models"

	xrpl_rpc "github.com/Peersyst/xrpl-go/xrpl/rpc"
	xrpl_types "github.com/Peersyst/xrpl-go/xrpl/transaction/types"
)

// XRPLClient wraps the xrpl-go RPC client and routes all HTTP traffic through a
// rate-limited transport. The embedded *xrpl_rpc.Client provides the query and
// submit helpers (GetXrpBalance, Autofill, SubmitTxBlobAndWait, ...).
type XRPLClient struct {
	*xrpl_rpc.Client
}

func NewXRPLClient(cfg *xrpl_rpc.Config, rps float64) *XRPLClient {
	rlClient := &http.Client{Transport: httpclient.NewRateLimitedTransport(rps, nil)}

	// Build the config via NewClientConfig so fee/retry defaults (feeCushion,
	// maxFeeXRP, ...) are populated — Autofill relies on them. A literal
	// &xrpl_rpc.Config{} would leave those unexported fields at zero.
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
