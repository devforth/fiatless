// Package bitcoinoutbound is Bitcoin's withdrawal and consolidation lane; a signed withdrawal reservation is only
// consumed, never released.
package bitcoinoutbound

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	chainbitcoin "fiatless/internal/chainsync/bitcoin"
	"fiatless/internal/outbound"
)

// Core's RPC_VERIFY_ALREADY_IN_UTXO_SET: already mined, a success.
// "Already in mempool" returns the txid, not an error, so it has no code here.
const rpcVerifyAlreadyInUTXOSet = -27

// Core's RPC_IN_WARMUP: a node still starting refuses every call, whatever the bytes.
const rpcInWarmup = -28

// Refusals of the request itself (an unknown method, a parameter of the wrong value or type): the node will not run it.
var requestRefusals = map[int]bool{-32601: true, -8: true, -3: true}

// Refusals of the bytes: undecodable, or against the network's rules. Any other error is the node's own trouble.
var bytesRefusals = map[int]bool{-22: true, -26: true}

type SendOutcome = outbound.SendOutcome

const (
	SendAccepted  = outbound.SendAccepted
	SendRejected  = outbound.SendRejected
	SendAmbiguous = outbound.SendAmbiguous
)

type Caller interface {
	Call(ctx context.Context, method string, params ...any) (json.RawMessage, error)
}

type NodeRPC struct {
	client Caller
}

func NewNodeRPC(client Caller) (*NodeRPC, error) {
	if client == nil {
		return nil, errors.New("bitcoin outbound node requires a client")
	}
	return &NodeRPC{client: client}, nil
}

// maxfeerate 0 disables Core's own cap: the fee is policy-bounded, and a second limit would strand signed coins.
func (n *NodeRPC) SendRaw(ctx context.Context, wire []byte) (SendOutcome, string, error) {
	if n == nil || n.client == nil {
		return SendAmbiguous, "", errors.New("bitcoin outbound node is not initialized")
	}
	if len(wire) == 0 {
		return SendRejected, "", errors.New("refusing to broadcast empty transaction bytes")
	}
	raw, err := n.client.Call(ctx, "sendrawtransaction", hex.EncodeToString(wire), 0)
	if err != nil {
		return classifySendError(err)
	}
	var txid string
	if unmarshalErr := json.Unmarshal(raw, &txid); unmarshalErr != nil {
		// The node accepted it; only the echoed id was unreadable.
		return SendAccepted, "", fmt.Errorf(
			"bitcoin node accepted the transaction but returned an unreadable id: %w", unmarshalErr)
	}
	return SendAccepted, normalizeNodeTxID(txid), nil
}

// Core's mempool check of signed bytes, which it never relays: "" if it would take them, else its reason.
func (n *NodeRPC) TestMempoolAccept(ctx context.Context, wire []byte) (string, error) {
	if n == nil || n.client == nil {
		return "", errors.New("bitcoin outbound node is not initialized")
	}
	// maxfeerate 0, as for the send.
	raw, err := n.client.Call(ctx, "testmempoolaccept", []string{hex.EncodeToString(wire)}, 0)
	if err != nil {
		return "", err
	}
	var results []struct {
		Allowed bool   `json:"allowed"`
		Reason  string `json:"reject-reason"`
	}
	if err := json.Unmarshal(raw, &results); err != nil || len(results) != 1 {
		return "", fmt.Errorf("bitcoin testmempoolaccept answered %d unreadable result(s): %v", len(results), err)
	}
	switch {
	case results[0].Allowed:
		return "", nil
	case results[0].Reason == "":
		return "refused without a reason", nil
	}
	return results[0].Reason, nil
}

// What a payout's send records; only codeNodeRejected, or no answer to a version its claim signed, spends the attempt.
const (
	codeNodeRejected       = "node_rejected"
	codeSendOutcomeUnknown = "send_outcome_unknown"
	// Core's "min relay fee not met", "mempool min fee not met", and "insufficient fee" for a cheap replacement.
	codeFeeBelowNodeFloor = "fee_below_node_floor"
)

// A refusal over the node's own state or fee floor says nothing about the bytes.
func refusalCode(err error) string {
	var refusal *chainbitcoin.RPCError
	var later notNow
	switch {
	case errors.As(err, &later):
		return later.code
	case errors.As(err, &refusal) && refusal.Code == rpcInWarmup:
		return sweepNodeNotReady
	case err != nil && (strings.Contains(err.Error(), "fee not met") || strings.Contains(err.Error(), "insufficient fee")):
		return codeFeeBelowNodeFloor
	}
	return codeNodeRejected
}

// Only an RPCError is the node's decision; anything else (timeout, reset, DNS) is ambiguous.
func classifySendError(err error) (SendOutcome, string, error) {
	var rpcError *chainbitcoin.RPCError
	if !errors.As(err, &rpcError) {
		return SendAmbiguous, "", err
	}
	switch rpcError.Code {
	case rpcVerifyAlreadyInUTXOSet:
		// Already mined; a failure here would release holds a live transaction spends.
		return SendAccepted, "", nil
	default:
		return SendRejected, "", err
	}
}

// bitcoin_transaction_intents_txid_check requires 0x-prefixed lowercase; Core returns bare hex.
func normalizeNodeTxID(txID string) string {
	trimmed := strings.ToLower(strings.TrimSpace(txID))
	if trimmed == "" {
		return ""
	}
	if strings.HasPrefix(trimmed, "0x") {
		return trimmed
	}
	return "0x" + trimmed
}
