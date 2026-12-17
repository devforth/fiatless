package tronoutbound

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"

	tronaddress "github.com/devforth/fiatless/application/backend/internal/blockchains/tron/address"
	trongrpc "github.com/devforth/fiatless/application/backend/internal/blockchains/tron/client/grpc"
	chaintron "github.com/devforth/fiatless/application/backend/internal/chainsync/tron"
	api "github.com/devforth/fiatless/application/backend/internal/proto/tron/api"
	core "github.com/devforth/fiatless/application/backend/internal/proto/tron/core"

	"github.com/ethereum/go-ethereum/common"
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

// The token refuses the transfer: its simulation reverted, or neither returned true nor logged the transfer.
var ErrTransferRefused = errors.New("the token refuses the transfer")

// A revert is ErrTransferRefused, and so is any return but true that no Transfer log of the amount backs.
func (n *NodeRPC) SimulateTRC20Transfer(ctx context.Context, owner, contract string, data []byte) (Energy, error) {
	if n == nil || n.client == nil {
		return Energy{}, errors.New("Tron node client is not connected")
	}
	from, err := tronaddress.NewTronAddressFromBase58(owner)
	if err != nil {
		return Energy{}, fmt.Errorf("decode the simulated sender: %w", err)
	}
	token, err := tronaddress.NewTronAddressFromBase58(contract)
	if err != nil {
		return Energy{}, fmt.Errorf("decode the simulated token: %w", err)
	}
	extension, err := n.client.TriggerConstantContractContext(ctx, from, token, hex.EncodeToString(data))
	if err != nil {
		return Energy{}, fmt.Errorf("simulate the TRC-20 transfer: %w", err)
	}
	if err := SimulationOutcome(extension); err != nil {
		return Energy{}, err
	}
	if err := VerifySimulatedTRC20Transfer(extension, from, token, data); err != nil {
		return Energy{}, err
	}
	return SimulatedEnergy(extension, token), nil
}

// A delegate call runs in the token's own context, so at its factor; any other call runs at its callee's.
func SimulatedEnergy(extension *api.TransactionExtention, token *tronaddress.TronAddress) Energy {
	foreign := slices.ContainsFunc(extension.GetInternalTransactions(), func(call *core.InternalTransaction) bool {
		to := call.GetTransferToAddress()
		return len(to) < 20 || !bytes.Equal(to[len(to)-20:], token.Bytes()[1:])
	})
	return Energy{Used: extension.GetEnergyUsed(), Penalty: extension.GetEnergyPenalty(), Foreign: foreign}
}

// In 1/10000; java-tron catches it up to this maintenance period before answering.
func (n *NodeRPC) EnergyFactor(ctx context.Context, contract string) (int64, error) {
	if n == nil || n.client == nil {
		return 0, errors.New("Tron node client is not connected")
	}
	token, err := tronaddress.NewTronAddressFromBase58(contract)
	if err != nil {
		return 0, fmt.Errorf("decode the token: %w", err)
	}
	info, err := n.client.GetRawClient().GetContractInfo(ctx, &api.BytesMessage{Value: token.Bytes()})
	if err != nil {
		return 0, fmt.Errorf("read the token's energy factor: %w", err)
	}
	if info.GetSmartContract() == nil {
		return 0, errors.New("the Tron node holds no contract at the token's address")
	}
	return info.GetContractState().GetEnergyFactor(), nil
}

var (
	trc20TransferTopic = common.FromHex(chaintron.TRC20TransferTopic)
	abiTrue            = common.LeftPadBytes([]byte{1}, 32)
)

// Tron USDT returns false when it moves its tokens, so only ABI true passes without the calldata's Transfer logged.
func VerifySimulatedTRC20Transfer(
	extension *api.TransactionExtention, owner, token *tronaddress.TronAddress, data []byte,
) error {
	results := extension.GetConstantResult()
	if len(results) > 0 && bytes.Equal(results[0], abiTrue) {
		return nil
	}
	if trc20TransferLogged(extension.GetLogs(), owner.Bytes(), token.Bytes(), data) {
		return nil
	}
	return fmt.Errorf("%w: it neither returns true nor logs its Transfer of the amount", ErrTransferRefused)
}

func trc20TransferLogged(logs []*core.TransactionInfo_Log, owner, token, data []byte) bool {
	if len(data) != 68 {
		return false
	}
	// java-tron logs the bare 20-byte address; the topics are the calldata's own words.
	want := [][]byte{trc20TransferTopic, append(make([]byte, 12), owner[1:]...), data[4:36]}
	for _, log := range logs {
		if bytes.Equal(log.GetAddress(), token[1:]) && slices.EqualFunc(log.GetTopics(), want, bytes.Equal) &&
			bytes.Equal(log.GetData(), data[36:]) {
			return true
		}
	}
	return false
}

// java-tron reports a revert with result true; its message and the transaction's FAILED ret carry it.
func SimulationOutcome(extension *api.TransactionExtention) error {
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
