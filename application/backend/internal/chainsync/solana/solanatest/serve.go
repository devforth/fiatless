// Package solanatest serves typed test blocks as a node's JSON-RPC answer; production code never imports it.
package solanatest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	solanago "github.com/gagliardetto/solana-go"
	solanarpc "github.com/gagliardetto/solana-go/rpc"
	"github.com/gagliardetto/solana-go/rpc/jsonrpc"
)

type GetBlock func(context.Context, uint64, *solanarpc.GetBlockOpts) (*solanarpc.GetBlockResult, error)

// Serve answers a streamed getBlock from getBlock's typed answer, marshalled as a node would send it.
func Serve(
	ctx context.Context, method string, params []any,
	callback func(*http.Request, *http.Response) error, getBlock GetBlock,
) error {
	if method != "getBlock" || len(params) != 2 {
		return fmt.Errorf("solanatest serves getBlock only, asked %s %v", method, params)
	}
	slot, ok := params[0].(uint64)
	config, configured := params[1].(map[string]any)
	if !ok || !configured {
		return fmt.Errorf("solanatest: getBlock params %v", params)
	}
	opts := &solanarpc.GetBlockOpts{}
	opts.Encoding, _ = config["encoding"].(solanago.EncodingType)
	opts.Commitment, _ = config["commitment"].(solanarpc.CommitmentType)
	opts.TransactionDetails, _ = config["transactionDetails"].(solanarpc.TransactionDetailsType)
	if version, ok := config["maxSupportedTransactionVersion"].(uint64); ok {
		opts.MaxSupportedTransactionVersion = &version
	}
	if rewards, ok := config["rewards"].(bool); ok {
		opts.Rewards = &rewards
	}
	block, err := getBlock(ctx, slot, opts)
	answer := map[string]any{"jsonrpc": "2.0", "id": 1}
	var refusal *jsonrpc.RPCError
	switch {
	case errors.As(err, &refusal):
		answer["error"] = refusal
	case errors.Is(err, solanarpc.ErrNotConfirmed) || (err == nil && block == nil):
		answer["result"] = nil
	case err != nil:
		return err
	default:
		// Agave renders a read with transactions as one list, [] for a block of none, never null.
		if opts.TransactionDetails != solanarpc.TransactionDetailsNone && block.Transactions == nil {
			served := *block
			served.Transactions = []solanarpc.TransactionWithMeta{}
			block = &served
		}
		answer["result"] = block
	}
	body, err := json.Marshal(answer)
	if err != nil {
		return err
	}
	return Answer(ctx, bytes.NewReader(body), callback)
}

// Answer hands body to callback as a node's 200.
func Answer(ctx context.Context, body io.Reader, callback func(*http.Request, *http.Response) error) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://solana.invalid", nil)
	if err != nil {
		return err
	}
	return callback(request, &http.Response{
		StatusCode: http.StatusOK, Body: io.NopCloser(body), Request: request,
	})
}
