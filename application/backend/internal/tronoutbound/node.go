package tronoutbound

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	tronaddress "fiatless/pkg/blockchains/tron/address"
	trongrpc "fiatless/pkg/blockchains/tron/client/grpc"
	api "fiatless/pkg/proto/tron/api"
	core "fiatless/pkg/proto/tron/core"

	"google.golang.org/protobuf/proto"
)

type NodeRPC struct {
	client *trongrpc.TronClient
}

func NewNodeRPC(client *trongrpc.TronClient) *NodeRPC {
	return &NodeRPC{client: client}
}

func (n *NodeRPC) NowBlock(ctx context.Context) (*api.BlockExtention, error) {
	if n == nil || n.client == nil {
		return nil, errors.New("Tron node client is not connected")
	}
	return n.client.CanonicalNowBlock(ctx)
}

// The token refuses the transfer: its simulation reverted.
var ErrTransferRefused = errors.New("the token refuses the transfer")

// A revert is ErrTransferRefused; an explicit false is not, since Tron USDT's transfer returns false and moves the tokens.
func (n *NodeRPC) SimulateTRC20Transfer(ctx context.Context, owner, contract string, data []byte) error {
	if n == nil || n.client == nil {
		return errors.New("Tron node client is not connected")
	}
	from, err := tronaddress.NewTronAddressFromBase58(owner)
	if err != nil {
		return fmt.Errorf("decode the simulated sender: %w", err)
	}
	token, err := tronaddress.NewTronAddressFromBase58(contract)
	if err != nil {
		return fmt.Errorf("decode the simulated token: %w", err)
	}
	extension, err := n.client.TriggerConstantContractContext(ctx, from, token, hex.EncodeToString(data))
	if err != nil {
		return fmt.Errorf("simulate the TRC-20 transfer: %w", err)
	}
	return simulationOutcome(extension)
}

// java-tron reports a revert with result true; its message and the transaction's FAILED ret carry it.
func simulationOutcome(extension *api.TransactionExtention) error {
	if extension == nil || extension.Result == nil || !extension.Result.Result {
		return errors.New("the Tron node did not run the transfer simulation")
	}
	failed := extension.Transaction != nil && len(extension.Transaction.Ret) > 0 &&
		extension.Transaction.Ret[0].Ret == core.Transaction_Result_FAILED
	if failed || len(extension.Result.Message) > 0 {
		return fmt.Errorf("%w: %s", ErrTransferRefused, strings.TrimSpace(string(extension.Result.Message)))
	}
	return nil
}

// A transport error is not a rejection: the request may have reached a node.
func (n *NodeRPC) BroadcastRaw(
	ctx context.Context,
	wire []byte,
) (bool, string, error) {
	if n == nil || n.client == nil {
		return false, "", errors.New("Tron node client is not connected")
	}
	if len(wire) == 0 {
		return false, "", errors.New("refusing to broadcast empty Tron bytes")
	}
	var transaction core.Transaction
	if err := proto.Unmarshal(wire, &transaction); err != nil {
		return false, "", fmt.Errorf("decode persisted Tron bytes: %w", err)
	}
	if len(transaction.Signature) == 0 {
		return false, "", errors.New("refusing to broadcast an unsigned Tron transaction")
	}

	result, err := n.client.BroadcastTransaction(ctx, &transaction)
	if err != nil {
		return false, "", fmt.Errorf("broadcast Tron transaction: %w", err)
	}
	if result == nil {
		return false, "", errors.New("Tron node returned no broadcast result")
	}
	if result.Result {
		return true, result.Code.String(), nil
	}
	// A definite refusal; only the node's code is kept, never its message.
	return false, result.Code.String(), nil
}
