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
