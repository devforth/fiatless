package client

import (
	"fmt"
	"net/http"

	"fiatless/pkg/httpclient"

	xrpl_models "fiatless/pkg/blockchains/xrpl/models"

	"github.com/Peersyst/xrpl-go/xrpl/currency"
	xrpl_rpc "github.com/Peersyst/xrpl-go/xrpl/rpc"
	"github.com/Peersyst/xrpl-go/xrpl/transaction"
	xrpl_types "github.com/Peersyst/xrpl-go/xrpl/transaction/types"
	xrpl_wallet "github.com/Peersyst/xrpl-go/xrpl/wallet"
	"github.com/shopspring/decimal"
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

// Withdraw builds, signs and submits a native XRP Payment from the given wallet
// to toAddress. amount is expressed in XRP and converted to drops.
func (c *XRPLClient) Withdraw(w *xrpl_wallet.Wallet, toAddress xrpl_types.Address, amount decimal.Decimal) (xrpl_models.XRPLWithdrawResponse, error) {
	drops, err := currency.XrpToDrops(amount.String())
	if err != nil {
		return xrpl_models.XRPLWithdrawResponse{}, fmt.Errorf("invalid XRP amount %q: %w", amount.String(), err)
	}

	payment := transaction.FlatTransaction{
		"TransactionType": "Payment",
		"Account":         w.ClassicAddress.String(),
		"Destination":     toAddress.String(),
		"Amount":          drops,
	}

	if err := c.Autofill(&payment); err != nil {
		return xrpl_models.XRPLWithdrawResponse{}, fmt.Errorf("failed to autofill payment: %w", err)
	}

	blob, _, err := w.Sign(payment)
	if err != nil {
		return xrpl_models.XRPLWithdrawResponse{}, fmt.Errorf("failed to sign payment: %w", err)
	}

	res, err := c.SubmitTxBlobAndWait(blob, false)
	if err != nil {
		return xrpl_models.XRPLWithdrawResponse{}, fmt.Errorf("failed to submit payment: %w", err)
	}

	return xrpl_models.XRPLWithdrawResponse{TransactionID: res.Hash.String()}, nil
}
