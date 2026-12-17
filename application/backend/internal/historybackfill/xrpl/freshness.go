package xrpl

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	"github.com/devforth/fiatless/application/backend/internal/httpclient"
)

// ledger is "validated" or a ledger index; false means the account did not exist in that ledger.
type AccountLedgers interface {
	AccountExists(ctx context.Context, account string, ledger any) (bool, error)
}

// Fresh: no account now, or none in the floor ledger. A first payment creates the account after the floor, so the
// floor ledger is asked, not today's; a node that no longer holds it cannot certify.
type Freshness struct {
	node AccountLedgers
}

var _ historybackfill.FreshnessProbe = (*Freshness)(nil)

func NewFreshness(node AccountLedgers) (*Freshness, error) {
	if node == nil {
		return nil, errors.New("XRPL freshness probe requires the node")
	}
	return &Freshness{node: node}, nil
}

func (f *Freshness) Fresh(ctx context.Context, address string, floor int64) error {
	exists, err := f.node.AccountExists(ctx, address, "validated")
	if err != nil {
		return historybackfill.ProbeUnavailable(ctx, "history_xrpl", err)
	}
	if !exists {
		return nil
	}
	existed, err := f.node.AccountExists(ctx, address, floor)
	if err != nil {
		return historybackfill.ProbeUnavailable(ctx, "history_xrpl", fmt.Errorf("ledger %d: %w", floor, err))
	}
	if !existed {
		return nil
	}
	return historybackfill.UsedBefore(fmt.Errorf("the XRPL account %s existed in ledger %d", address, floor))
}

func (d *NodeDiscovery) AccountExists(ctx context.Context, account string, ledger any) (bool, error) {
	if d == nil || d.client == nil {
		return false, errors.New("XRPL node is not composed")
	}
	if strings.TrimSpace(account) == "" {
		return false, errors.New("XRPL account_info requires an account")
	}
	var result struct {
		Status      string `json:"status"`
		Error       string `json:"error"`
		Validated   bool   `json:"validated"`
		AccountData *struct {
			Account string `json:"Account"`
		} `json:"account_data"`
	}
	if err := d.call(ctx, "account_info", map[string]any{"account": account, "ledger_index": ledger},
		func(stream *httpclient.JSONStream) error { return stream.Decode(&result) }); err != nil {
		return false, err
	}
	switch {
	// Answered only once the asked ledger was found, as the other readers take it.
	case result.Error == "actNotFound":
		return false, nil
	case result.Error != "" || result.Status == "error":
		// The code alone: lgrNotFound names a ledger the node no longer holds.
		return false, fmt.Errorf("XRPL node refused account_info: %q", result.Error)
	case !result.Validated:
		return false, errors.New("XRPL account_info did not answer from a validated ledger")
	case result.AccountData == nil || result.AccountData.Account != account:
		return false, fmt.Errorf("XRPL account_info answered for another account than %s", account)
	}
	return true, nil
}
