package tronoutbound

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"strings"

	tronaddress "github.com/devforth/fiatless/application/backend/internal/blockchains/tron/address"
	trongrpc "github.com/devforth/fiatless/application/backend/internal/blockchains/tron/client/grpc"
	api "github.com/devforth/fiatless/application/backend/internal/proto/tron/api"
	core "github.com/devforth/fiatless/application/backend/internal/proto/tron/core"
)

// Read-only on purpose: NodeRPC can broadcast, and a balance read or a fee quote must be unable to send. The payout
// lane reads its treasury through it, the sweep planner its deposits. No block-hash parameter: Tron serves no
// historical state.
type ReadNode struct {
	client *trongrpc.TronClient
}

func NewReadNode(client *trongrpc.TronClient) (*ReadNode, error) {
	if client == nil {
		return nil, errors.New("a Tron read node requires a gRPC client")
	}
	return &ReadNode{client: client}, nil
}

// Log-safe: Error() omits the cause so no node URL or response body reaches a log.
type ReadError struct{ Cause error }

func (e *ReadError) Error() string { return "Tron node read failed" }

func (e *ReadError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// The LAST four bytes of the genesis id: the first four are the block number, zero on every network.
// Must match internal/chainsync/tron/runtime, which provisions chain_runtime_identities.
func (node *ReadNode) NetworkReference(ctx context.Context) (string, error) {
	block, err := node.client.CanonicalBlockByNum(ctx, 0)
	if err != nil {
		return "", &ReadError{Cause: err}
	}
	if block == nil || len(block.Blockid) != 32 {
		return "", errors.New("Tron genesis block carries no usable block id")
	}
	return "0x" + hex.EncodeToString(block.Blockid[28:]), nil
}

// A missing account is zero, not an error: Tron creates accounts on first receipt.
func (node *ReadNode) AccountBalanceAtHead(ctx context.Context, address string) (*big.Int, error) {
	decoded, err := decodeReadAddress(address)
	if err != nil {
		return nil, err
	}
	account, err := node.client.GetAccount(ctx, &core.Account{Address: decoded.Bytes()})
	if err != nil {
		return nil, &ReadError{Cause: err}
	}
	if account == nil || len(account.Address) == 0 {
		return new(big.Int), nil
	}
	if account.Balance < 0 {
		return nil, fmt.Errorf("Tron account balance is negative: %d", account.Balance)
	}
	return big.NewInt(account.Balance), nil
}

func (node *ReadNode) TRC20BalanceAtHead(ctx context.Context, contract, holder string) (*big.Int, error) {
	holderAddress, err := decodeReadAddress(holder)
	if err != nil {
		return nil, err
	}
	data, err := balanceOfCalldata(holderAddress)
	if err != nil {
		return nil, err
	}
	returned, err := node.constantCall(ctx, holder, contract, data)
	if err != nil {
		return nil, err
	}
	// Exactly one uint256: reading a prefix of anything else would invent a balance.
	if len(returned) != 32 {
		return nil, fmt.Errorf("TRC-20 balanceOf returned %d bytes, want 32", len(returned))
	}
	return new(big.Int).SetBytes(returned), nil
}

func (node *ReadNode) EstimateEnergyAtHead(ctx context.Context, owner, contract string, data []byte) (Energy, error) {
	owned, err := decodeReadAddress(owner)
	if err != nil {
		return Energy{}, err
	}
	contracted, err := decodeReadAddress(contract)
	if err != nil {
		return Energy{}, err
	}
	extension, err := node.client.TriggerConstantContractContext(ctx, owned, contracted, hex.EncodeToString(data))
	if err != nil {
		return Energy{}, &ReadError{Cause: err}
	}
	// A revert is the token's refusal, read as the payout lane reads it.
	if err := SimulationOutcome(extension); err != nil {
		return Energy{}, err
	}
	// A frozen holder's transfer may return false and move nothing; Tron USDT's returns false and moves.
	if err := VerifySimulatedTRC20Transfer(extension, owned, contracted, data); err != nil {
		return Energy{}, err
	}
	// The node just ran the transfer: energy no transfer has is its answer, not the item's, as the payout lane reads it.
	if extension.EnergyUsed <= 0 || extension.EnergyPenalty < 0 || extension.EnergyPenalty >= extension.EnergyUsed {
		return Energy{}, &ReadError{Cause: fmt.Errorf(
			"Tron energy estimate is not usable: used %d, penalty %d", extension.EnergyUsed, extension.EnergyPenalty)}
	}
	return SimulatedEnergy(extension, contracted), nil
}

// Read as the payout lane reads it; java-tron catches it up to this maintenance period before answering.
func (node *ReadNode) EnergyFactorAtHead(ctx context.Context, contract string) (int64, error) {
	token, err := decodeReadAddress(contract)
	if err != nil {
		return 0, err
	}
	info, err := node.client.GetRawClient().GetContractInfo(ctx, &api.BytesMessage{Value: token.Bytes()})
	if err != nil {
		return 0, &ReadError{Cause: err}
	}
	// The node just ran the token's transfer: no contract, or a negative factor, is its answer, not the item's.
	if info.GetSmartContract() == nil || info.GetContractState().GetEnergyFactor() < 0 {
		return 0, &ReadError{Cause: errors.New("the Tron node gives no usable energy factor for the token")}
	}
	return info.GetContractState().GetEnergyFactor(), nil
}

func (node *ReadNode) constantCall(ctx context.Context, owner, contract string, data []byte) ([]byte, error) {
	owned, err := decodeReadAddress(owner)
	if err != nil {
		return nil, err
	}
	contracted, err := decodeReadAddress(contract)
	if err != nil {
		return nil, err
	}
	extension, err := node.client.TriggerConstantContractContext(ctx, owned, contracted, hex.EncodeToString(data))
	if err != nil {
		return nil, &ReadError{Cause: err}
	}
	if extension == nil {
		return nil, errors.New("Tron constant call returned no result")
	}
	if err := constantCallOutcome(extension); err != nil {
		return nil, err
	}
	if len(extension.ConstantResult) != 1 {
		return nil, fmt.Errorf("Tron constant call returned %d results, want 1", len(extension.ConstantResult))
	}
	return extension.ConstantResult[0], nil
}

// A reverted constant-call still returns a ConstantResult; skipping this reads revert data as a balance.
// java-tron reports a revert with result true: the message and the transaction's FAILED ret carry it.
func constantCallOutcome(extension *api.TransactionExtention) error {
	if extension.Result == nil {
		return errors.New("Tron constant call carries no result status")
	}
	transaction := extension.Transaction
	if !extension.Result.Result || len(extension.Result.Message) > 0 ||
		(transaction != nil && len(transaction.Ret) > 0 && transaction.Ret[0].Ret == core.Transaction_Result_FAILED) {
		return fmt.Errorf("Tron constant call failed: %s", strings.TrimSpace(string(extension.Result.Message)))
	}
	return nil
}

// The ABI word takes the 20 bytes after the 0x41 prefix; all 21 would query another address.
func balanceOfCalldata(holder *tronaddress.TronAddress) ([]byte, error) {
	raw := holder.Bytes()
	if len(raw) != 21 || raw[0] != 0x41 {
		return nil, fmt.Errorf("Tron address is %d bytes with prefix %#x, want 21 bytes prefixed 0x41",
			len(raw), firstByte(raw))
	}
	data := make([]byte, 0, 4+32)
	data = append(data, 0x70, 0xa0, 0x82, 0x31) // balanceOf(address)
	data = append(data, make([]byte, 12)...)
	return append(data, raw[1:]...), nil
}

func firstByte(raw []byte) byte {
	if len(raw) == 0 {
		return 0
	}
	return raw[0]
}

var canonicalAddress = regexp.MustCompile(`^T[1-9A-HJ-NP-Za-km-z]{33}$`)

// The address package's Base58() skips the checksum; the round-trip catches a corrupted string.
func decodeReadAddress(address string) (*tronaddress.TronAddress, error) {
	if !canonicalAddress.MatchString(address) {
		return nil, fmt.Errorf("%q is not a canonical Tron address", address)
	}
	decoded, err := tronaddress.NewTronAddressFromBase58(address)
	if err != nil {
		return nil, fmt.Errorf("decode Tron address: %w", err)
	}
	if decoded == nil || decoded.String() != address {
		return nil, fmt.Errorf("Tron address %q did not round-trip", address)
	}
	return decoded, nil
}

// Read fresh every call, never cached: a cache would serve a price the head no longer charges.
func (node *ReadNode) FeePricesAtHead(ctx context.Context) (FeePrices, error) {
	parameters, err := node.client.GetRawClient().GetChainParameters(ctx, &api.EmptyMessage{})
	if err != nil {
		return FeePrices{}, &ReadError{Cause: err}
	}
	if parameters == nil {
		return FeePrices{}, errors.New("Tron chain parameters response was empty")
	}
	var prices FeePrices
	var dynamicEnergy int64
	for _, parameter := range parameters.ChainParameter {
		switch parameter.Key {
		case "getAllowDynamicEnergy":
			dynamicEnergy = parameter.Value
		case "getTransactionFee":
			prices.BandwidthPerByte = parameter.Value
		case "getEnergyFee":
			prices.EnergyPerUnit = parameter.Value
		case "getCreateNewAccountFeeInSystemContract":
			prices.AccountCreationSun = parameter.Value
		case "getDynamicEnergyIncreaseFactor":
			prices.EnergyIncreaseFactor = parameter.Value
		case "getDynamicEnergyMaxFactor":
			prices.EnergyMaxFactor = parameter.Value
		}
	}
	// A missing key yields zero, and a zero price is a zero ceiling: a missing estimate is the node's, not the item's.
	if prices.BandwidthPerByte <= 0 || prices.EnergyPerUnit <= 0 {
		return FeePrices{}, &ReadError{Cause: fmt.Errorf(
			"Tron fee prices are not usable: bandwidth=%d energy=%d", prices.BandwidthPerByte, prices.EnergyPerUnit)}
	}
	// Account creation may be zero on a chain that does not charge it.
	if prices.AccountCreationSun < 0 {
		return FeePrices{}, fmt.Errorf("Tron account creation fee is negative: %d", prices.AccountCreationSun)
	}
	// Zero where the chain has no dynamic energy model.
	if prices.EnergyIncreaseFactor < 0 {
		return FeePrices{}, fmt.Errorf("Tron dynamic energy increase factor is negative: %d", prices.EnergyIncreaseFactor)
	}
	if prices.EnergyMaxFactor < 0 {
		return FeePrices{}, fmt.Errorf("Tron dynamic energy max factor is negative: %d", prices.EnergyMaxFactor)
	}
	// A factor left out reads zero, which would price no rise: under dynamic energy that is no answer.
	if dynamicEnergy != 0 && (prices.EnergyIncreaseFactor == 0 || prices.EnergyMaxFactor == 0) {
		return FeePrices{}, &ReadError{Cause: fmt.Errorf(
			"Tron dynamic energy is on but its factors are not usable: increase=%d max=%d",
			prices.EnergyIncreaseFactor, prices.EnergyMaxFactor)}
	}
	return prices, nil
}

func (node *ReadNode) ReferenceBlockAtHead(ctx context.Context) (ReferenceBlock, error) {
	block, err := node.client.CanonicalNowBlock(ctx)
	if err != nil {
		return ReferenceBlock{}, &ReadError{Cause: err}
	}
	return ReferenceBlockOf(block)
}
