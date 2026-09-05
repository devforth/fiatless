// Package bitcoinoutbound is Bitcoin's durable withdrawal execution lane.
//
// The outpoint is Bitcoin's single-send rule: re-signing the same coins is
// safe, and a signed transaction never expires, so a signed reservation can
// only be consumed, never released, and there is no expiry sweep.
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

// rpcVerifyAlreadyInUTXOSet is Core's RPC_VERIFY_ALREADY_IN_UTXO_SET: the
// transaction is already mined, which is a success. There is no "already in
// mempool" arm: Core answers that case with the txid, not an error.
const rpcVerifyAlreadyInUTXOSet = -27

// SendOutcome is what a broadcast attempt established.
type SendOutcome = outbound.SendOutcome

const (
	// SendAccepted means a node acknowledged the transaction, or already had it.
	SendAccepted = outbound.SendAccepted
	// SendRejected means the node stated a refusal; only this permits a retry.
	SendRejected = outbound.SendRejected
	// SendAmbiguous means no answer came back; only observation settles it.
	SendAmbiguous = outbound.SendAmbiguous
)

// Caller is the slice of the node client this lane needs.
type Caller interface {
	Call(ctx context.Context, method string, params ...any) (json.RawMessage, error)
}

// NodeRPC broadcasts signed transactions over canonical ingestion's node client.
type NodeRPC struct {
	client Caller
}

func NewNodeRPC(client Caller) (*NodeRPC, error) {
	if client == nil {
		return nil, errors.New("bitcoin outbound node requires a client")
	}
	return &NodeRPC{client: client}, nil
}

// SendRaw broadcasts signed transaction bytes and classifies the answer.
// maxfeerate is pinned to 0 (Core's default is 0.10 BTC/kvB): the fee is
// already policy-bounded, and a second limit here would strand a signed
// transaction whose coins cannot be released.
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

// classifySendError: an error that is not an RPCError never reached a decision
// (timeout, reset, DNS) and is ambiguous; only the node's stated refusal rejects.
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
		// -26 (RPC_VERIFY_REJECTED): dust, min-relay-fee, mempool conflict, inputs spent.
		return SendRejected, "", err
	}
}

// normalizeNodeTxID converts Core's bare hex into the 0x-prefixed lowercase
// spelling bitcoin_transaction_intents_txid_check enforces: one identity per tx.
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
