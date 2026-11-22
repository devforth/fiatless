package evmsweep

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"strings"

	"fiatless/internal/tronoutbound"
	tronaddress "fiatless/pkg/blockchains/tron/address"
	trongrpc "fiatless/pkg/blockchains/tron/client/grpc"

	api_tronpb "fiatless/pkg/proto/tron/api"
	core_tronpb "fiatless/pkg/proto/tron/core"
)

// No block-hash parameter: Tron serves no historical state, so the node balance is only a head cross-check.
type TronSweepRPC interface {
	NetworkReference(context.Context) (string, error)
	AccountBalanceAtHead(context.Context, string) (*big.Int, error)
	TRC20BalanceAtHead(ctx context.Context, contract, holder string) (*big.Int, error)
	EstimateEnergyAtHead(ctx context.Context, owner, contract string, data []byte) (tronoutbound.Energy, error)
	// The token's dynamic energy factor this maintenance period, in 1/10000.
	EnergyFactorAtHead(ctx context.Context, contract string) (int64, error)
	// The node's head: only its height is read, to bound the scanner's lag; the scanner names the reference block.
	ReferenceBlockAtHead(context.Context) (tronoutbound.ReferenceBlock, error)
	FeePricesAtHead(context.Context) (TronFeePrices, error)
}

// The payout lane prices its fee limit from the same reading.
type TronFeePrices = tronoutbound.FeePrices

// Read-only on purpose: the outbound NodeRPC can broadcast, and observation must be unable to send.
type TronSweepNode struct {
	client *trongrpc.TronClient
}

func NewTronSweepNode(client *trongrpc.TronClient) (*TronSweepNode, error) {
	if client == nil {
		return nil, errors.New("Tron sweep node requires a gRPC client")
	}
	return &TronSweepNode{client: client}, nil
}

// Log-safe: Error() omits the cause so no node URL or response body reaches a log.
type TronSweepRPCError struct{ cause error }

func (e *TronSweepRPCError) Error() string { return "Tron sweep node RPC failed" }

func (e *TronSweepRPCError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

// The LAST four bytes of the genesis id: the first four are the block number, zero on every network.
// Must match internal/chainsync/tron/runtime, which provisions chain_runtime_identities.
func (node *TronSweepNode) NetworkReference(ctx context.Context) (string, error) {
	block, err := node.client.CanonicalBlockByNum(ctx, 0)
	if err != nil {
		return "", &TronSweepRPCError{cause: err}
	}
	if block == nil || len(block.Blockid) != 32 {
		return "", errors.New("Tron genesis block carries no usable block id")
	}
	return "0x" + hex.EncodeToString(block.Blockid[28:]), nil
}

// A missing account is zero, not an error: Tron creates accounts on first receipt.
func (node *TronSweepNode) AccountBalanceAtHead(
	ctx context.Context, address string,
) (*big.Int, error) {
	decoded, err := decodeTronSweepAddress(address)
	if err != nil {
		return nil, err
	}
	account, err := node.client.GetAccount(
		ctx, &core_tronpb.Account{Address: decoded.Bytes()},
	)
	if err != nil {
		return nil, &TronSweepRPCError{cause: err}
	}
	if account == nil || len(account.Address) == 0 {
		return new(big.Int), nil
	}
	if account.Balance < 0 {
		return nil, fmt.Errorf("Tron account balance is negative: %d", account.Balance)
	}
	return big.NewInt(account.Balance), nil
}

func (node *TronSweepNode) TRC20BalanceAtHead(
	ctx context.Context, contract, holder string,
) (*big.Int, error) {
	holderAddress, err := decodeTronSweepAddress(holder)
	if err != nil {
		return nil, err
	}
	data, err := tronBalanceOfCalldata(holderAddress)
	if err != nil {
		return nil, err
	}
	returned, err := node.constantCall(ctx, holder, contract, data)
	if err != nil {
		return nil, err
	}
	// Exactly one uint256: reading a prefix of anything else would invent a balance.
	if len(returned) != 32 {
		return nil, fmt.Errorf(
			"TRC-20 balanceOf returned %d bytes, want 32", len(returned),
		)
	}
	return new(big.Int).SetBytes(returned), nil
}

func (node *TronSweepNode) EstimateEnergyAtHead(
	ctx context.Context, owner, contract string, data []byte,
) (tronoutbound.Energy, error) {
	owned, err := decodeTronSweepAddress(owner)
	if err != nil {
		return tronoutbound.Energy{}, err
	}
	contracted, err := decodeTronSweepAddress(contract)
	if err != nil {
		return tronoutbound.Energy{}, err
	}
	extension, err := node.client.TriggerConstantContractContext(
		ctx, owned, contracted, hex.EncodeToString(data),
	)
	if err != nil {
		return tronoutbound.Energy{}, &TronSweepRPCError{cause: err}
	}
	// A revert is the token's refusal, read as the payout lane reads it.
	if err := tronoutbound.SimulationOutcome(extension); err != nil {
		return tronoutbound.Energy{}, err
	}
	// A frozen holder's transfer may return false and move nothing; Tron USDT's returns false and moves.
	if err := tronoutbound.VerifySimulatedTRC20Transfer(extension, owned, contracted, data); err != nil {
		return tronoutbound.Energy{}, err
	}
	// The node just ran the transfer: energy no transfer has is its answer, not the item's, as the payout lane reads it.
	if extension.EnergyUsed <= 0 || extension.EnergyPenalty < 0 || extension.EnergyPenalty >= extension.EnergyUsed {
		return tronoutbound.Energy{}, &TronSweepRPCError{cause: fmt.Errorf(
			"Tron energy estimate is not usable: used %d, penalty %d", extension.EnergyUsed, extension.EnergyPenalty,
		)}
	}
	return tronoutbound.SimulatedEnergy(extension, contracted), nil
}

// Read as the payout lane reads it; java-tron catches it up to this maintenance period before answering.
func (node *TronSweepNode) EnergyFactorAtHead(ctx context.Context, contract string) (int64, error) {
	token, err := decodeTronSweepAddress(contract)
	if err != nil {
		return 0, err
	}
	info, err := node.client.GetRawClient().GetContractInfo(ctx, &api_tronpb.BytesMessage{Value: token.Bytes()})
	if err != nil {
		return 0, &TronSweepRPCError{cause: err}
	}
	// The node just ran the token's transfer: no contract, or a negative factor, is its answer, not the item's.
	if info.GetSmartContract() == nil || info.GetContractState().GetEnergyFactor() < 0 {
		return 0, &TronSweepRPCError{cause: errors.New("the Tron node gives no usable energy factor for the token")}
	}
	return info.GetContractState().GetEnergyFactor(), nil
}

func (node *TronSweepNode) constantCall(
	ctx context.Context, owner, contract string, data []byte,
) ([]byte, error) {
	owned, err := decodeTronSweepAddress(owner)
	if err != nil {
		return nil, err
	}
	contracted, err := decodeTronSweepAddress(contract)
	if err != nil {
		return nil, err
	}
	extension, err := node.client.TriggerConstantContractContext(
		ctx, owned, contracted, hex.EncodeToString(data),
	)
	if err != nil {
		return nil, &TronSweepRPCError{cause: err}
	}
	if extension == nil {
		return nil, errors.New("Tron constant call returned no result")
	}
	if err := tronConstantCallOutcome(extension); err != nil {
		return nil, err
	}
	if len(extension.ConstantResult) != 1 {
		return nil, fmt.Errorf(
			"Tron constant call returned %d results, want 1",
			len(extension.ConstantResult),
		)
	}
	return extension.ConstantResult[0], nil
}

// A reverted constant-call still returns a ConstantResult; skipping this reads revert data as a balance.
// java-tron reports a revert with result true: the message and the transaction's FAILED ret carry it.
func tronConstantCallOutcome(extension *api_tronpb.TransactionExtention) error {
	if extension.Result == nil {
		return errors.New("Tron constant call carries no result status")
	}
	transaction := extension.Transaction
	if !extension.Result.Result || len(extension.Result.Message) > 0 ||
		(transaction != nil && len(transaction.Ret) > 0 &&
			transaction.Ret[0].Ret == core_tronpb.Transaction_Result_FAILED) {
		return fmt.Errorf(
			"Tron constant call failed: %s",
			strings.TrimSpace(string(extension.Result.Message)),
		)
	}
	return nil
}

// The ABI word takes the 20 bytes after the 0x41 prefix; all 21 would query another address.
func tronBalanceOfCalldata(holder *tronaddress.TronAddress) ([]byte, error) {
	raw := holder.Bytes()
	if len(raw) != 21 || raw[0] != 0x41 {
		return nil, fmt.Errorf(
			"Tron address is %d bytes with prefix %#x, want 21 bytes prefixed 0x41",
			len(raw), firstByte(raw),
		)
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

// The address package's Base58() skips the checksum; the round-trip catches a corrupted string.
func decodeTronSweepAddress(address string) (*tronaddress.TronAddress, error) {
	if !TronProfile.validAddress(address) {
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

// Read fresh every call, never cached: a cache would defeat the plan's quote-freshness window.
func (node *TronSweepNode) FeePricesAtHead(ctx context.Context) (TronFeePrices, error) {
	parameters, err := node.client.GetRawClient().GetChainParameters(
		ctx, &api_tronpb.EmptyMessage{},
	)
	if err != nil {
		return TronFeePrices{}, &TronSweepRPCError{cause: err}
	}
	if parameters == nil {
		return TronFeePrices{}, errors.New("Tron chain parameters response was empty")
	}
	var prices TronFeePrices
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
		return TronFeePrices{}, &TronSweepRPCError{cause: fmt.Errorf(
			"Tron fee prices are not usable: bandwidth=%d energy=%d",
			prices.BandwidthPerByte, prices.EnergyPerUnit,
		)}
	}
	// Account creation may be zero on a chain that does not charge it.
	if prices.AccountCreationSun < 0 {
		return TronFeePrices{}, fmt.Errorf(
			"Tron account creation fee is negative: %d", prices.AccountCreationSun,
		)
	}
	// Zero where the chain has no dynamic energy model.
	if prices.EnergyIncreaseFactor < 0 {
		return TronFeePrices{}, fmt.Errorf(
			"Tron dynamic energy increase factor is negative: %d", prices.EnergyIncreaseFactor,
		)
	}
	if prices.EnergyMaxFactor < 0 {
		return TronFeePrices{}, fmt.Errorf("Tron dynamic energy max factor is negative: %d", prices.EnergyMaxFactor)
	}
	// A factor left out reads zero, which would price no rise: under dynamic energy that is no answer.
	if dynamicEnergy != 0 && (prices.EnergyIncreaseFactor == 0 || prices.EnergyMaxFactor == 0) {
		return TronFeePrices{}, &TronSweepRPCError{cause: fmt.Errorf(
			"Tron dynamic energy is on but its factors are not usable: increase=%d max=%d",
			prices.EnergyIncreaseFactor, prices.EnergyMaxFactor,
		)}
	}
	return prices, nil
}

func (node *TronSweepNode) ReferenceBlockAtHead(
	ctx context.Context,
) (tronoutbound.ReferenceBlock, error) {
	block, err := node.client.CanonicalNowBlock(ctx)
	if err != nil {
		return tronoutbound.ReferenceBlock{}, &TronSweepRPCError{cause: err}
	}
	reference, err := tronoutbound.ReferenceBlockOf(block)
	if err != nil {
		return tronoutbound.ReferenceBlock{}, err
	}
	return reference, nil
}
