// Package bitcoinoutbound is Bitcoin's durable withdrawal execution lane.
//
// # How Bitcoin's single-send rule differs from the other chains
//
// EVM prevents a double send with a nonce, and Tron with a reference block plus
// an expiration baked into the signed bytes. Bitcoin uses neither, because the
// OUTPOINT is its nonce and the chain itself enforces it: two transactions
// spending the same outpoint are mutually exclusive, one confirms and the other
// is invalid forever.
//
// That makes re-signing the SAME coins safe — a fee bump, a retry after a lost
// broadcast — in a way it is not on Tron. It also means the opposite: a signed
// Bitcoin transaction NEVER EXPIRES. Its bytes stay valid for as long as its
// inputs are unspent, so there is no time-based proof of no-send anywhere in this
// lane, and no counterpart to Tron's expiry sweep. A reservation whose
// transaction was signed can only be CONSUMED, never released; migration 42
// enforces that rather than leaving it to be remembered.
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

// The one JSON-RPC error code from sendrawtransaction that is not a refusal.
//
// rpcVerifyAlreadyInUTXOSet is Core's RPC_VERIFY_ALREADY_IN_UTXO_SET: an output
// of this txid already exists in the UTXO set, so the transaction is already
// mined. That is a SUCCESS, not a failure — the money moved. Reading it as a
// rejection would release the holds and sign a second payment for an obligation
// already met.
//
// There is deliberately no arm for "already in the mempool". Core does not
// report that as an error at all: BroadcastTransaction finds the txid in the
// mempool, skips resubmission and re-announces, and sendrawtransaction returns
// the txid like any other accepted send. A code invented for that case would
// only ever match rejections that mean something else.
const rpcVerifyAlreadyInUTXOSet = -27

// SendOutcome is what a broadcast attempt established.
type SendOutcome = outbound.SendOutcome

const (
	// SendAccepted means a node acknowledged the transaction, or told us it
	// already had it.
	SendAccepted = outbound.SendAccepted
	// SendRejected means the node stated a decision to refuse. Only this permits
	// the withdrawal to be retried.
	SendRejected = outbound.SendRejected
	// SendAmbiguous means the outcome is unknown: the request failed before an
	// answer came back, so the transaction may or may not be propagating.
	//
	// It is deliberately NOT resolved here. On Bitcoin an unknown send can only
	// be settled by observation — the transaction appearing on chain, or its
	// inputs being spent by something else — because nothing about it expires.
	SendAmbiguous = outbound.SendAmbiguous
)

// Caller is the slice of the node client this lane needs.
type Caller interface {
	Call(ctx context.Context, method string, params ...any) (json.RawMessage, error)
}

// NodeRPC broadcasts signed transactions.
//
// It wraps the same client canonical ingestion reads through, so there is one
// authenticated, size-bounded, context-honouring transport rather than two.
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
//
// # Why maxfeerate is pinned to 0
//
// Core's sendrawtransaction refuses a transaction whose fee rate exceeds
// maxfeerate, which defaults to 0.10 BTC/kvB. Passing 0 disables that check.
// That is correct HERE and only here: this lane already priced the fee against a
// policy with an explicit ceiling that REFUSES rather than clamps, and the fee is
// recorded in the intent with a CHECK tying it to the transaction's size. Leaving
// Core's own limit in play would add a second, invisible policy that rejects a
// send the deployment already approved — and a rejection at this point strands a
// signed transaction whose coins cannot be released.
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
		// The node accepted it — we simply could not read the id it echoed back.
		// Reporting that as anything but accepted would be a lie about money.
		return SendAccepted, "", fmt.Errorf(
			"bitcoin node accepted the transaction but returned an unreadable id: %w", unmarshalErr)
	}
	return SendAccepted, normalizeNodeTxID(txid), nil
}

// classifySendError decides whether the node refused, already had it, or never
// answered.
//
// An error that is NOT an RPCError never reached a decision — a timeout, a reset
// connection, a DNS failure. The transaction may be propagating right now, so it
// is ambiguous. Only the node's own stated refusal is a rejection.
func classifySendError(err error) (SendOutcome, string, error) {
	var rpcError *chainbitcoin.RPCError
	if !errors.As(err, &rpcError) {
		return SendAmbiguous, "", err
	}
	switch rpcError.Code {
	case rpcVerifyAlreadyInUTXOSet:
		// The send already happened and confirmed. Treating this as a failure is
		// the expensive mistake: it would release the holds on coins a live
		// transaction is spending and let a second payment be signed against them.
		return SendAccepted, "", nil
	default:
		// -26 (RPC_VERIFY_REJECTED, "rejected by network rules") lands here, and
		// it must. It is the code Core returns for dust, for min-relay-fee-not-met,
		// for txn-mempool-conflict when a fee bump cannot replace the transaction
		// already sitting in the mempool, and for bad-txns-inputs-missingorspent.
		// Calling any of those accepted would mark the withdrawal broadcast under
		// a txid that can never confirm, and nothing would ever look at it again.
		return SendRejected, "", err
	}
}

// normalizeNodeTxID converts Core's bare hex into this deployment's one spelling.
//
// Every chain here stores hashes 0x-prefixed and lowercase, and migration 42's
// CHECK enforces it. Recording the node's bare form would let one transaction
// exist under two identities, and the settlement lane would never match the
// broadcast to its own ingested transaction.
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
