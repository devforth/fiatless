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

// TronSweepRPC is the read-only Tron node surface the sweep lane needs. It is
// not NativeBalanceRPC with different types: EVM binds a balance to a canonical
// block hash, and Tron nodes serve no historical state, so a hash parameter
// would be a binding the schema then records falsely. Instead
// confirmed_effects_balance_atomic stays authoritative (hash-bound by our own
// chain_effects), node_balance_atomic is a one-sided cross-check at head, and
// the plan amount never comes from the node balance.
type TronSweepRPC interface {
	// NetworkReference is this family's answer to eth_chainId: the CAIP-2
	// reference, the first four bytes of the genesis block's hash.
	NetworkReference(context.Context) (string, error)
	// AccountBalanceAtHead reads TRX in SUN at head.
	AccountBalanceAtHead(context.Context, string) (*big.Int, error)
	// TRC20BalanceAtHead reads a TRC-20 balance via a constant-call.
	TRC20BalanceAtHead(ctx context.Context, contract, holder string) (*big.Int, error)
	// EstimateEnergyAtHead runs a constant-call to price a TRC-20 transfer.
	EstimateEnergyAtHead(ctx context.Context, owner, contract string, data []byte) (int64, error)
	// ReferenceBlockAtHead reads the block a signature commits to; Tron rejects
	// a transaction whose reference block is not on its chain, so this is the
	// fork binding.
	ReferenceBlockAtHead(context.Context) (tronoutbound.ReferenceBlock, error)
	// FeePricesAtHead reads the governance-settable prices. They change by
	// on-chain proposal, and a hardcoded price would under-reserve after a raise.
	FeePricesAtHead(context.Context) (TronFeePrices, error)
}

// TronFeePrices is what the chain currently charges, in SUN.
type TronFeePrices struct {
	// BandwidthPerByte is `getTransactionFee`: SUN burned per byte of a
	// transaction when the sender has insufficient free or staked bandwidth.
	BandwidthPerByte int64
	// EnergyPerUnit is `getEnergyFee`: SUN burned per unit of energy beyond what
	// the sender has staked.
	EnergyPerUnit int64
	// AccountCreationSun is `getCreateNewAccountFeeInSystemContract`: SUN the
	// sender burns when the destination is not in the account store. A sweep
	// gas top-up pays it in exactly the case it exists for: an address with a
	// native shortfall has never received TRX (TRC-20 receipts create no
	// account), so it is unactivated.
	AccountCreationSun int64
}

// TronSweepNode adapts the Tron gRPC client to TronSweepRPC. It is distinct
// from the outbound lane's NodeRPC because that one can broadcast and an
// observation path must be structurally unable to send.
type TronSweepNode struct {
	client *trongrpc.TronClient
}

func NewTronSweepNode(client *trongrpc.TronClient) (*TronSweepNode, error) {
	if client == nil {
		return nil, errors.New("Tron sweep node requires a gRPC client")
	}
	return &TronSweepNode{client: client}, nil
}

// TronSweepRPCError is a log-safe boundary around node failures: no node URL or
// response body reaches a log line.
type TronSweepRPCError struct{ cause error }

func (e *TronSweepRPCError) Error() string { return "Tron sweep node RPC failed" }

func (e *TronSweepRPCError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

// NetworkReference derives the CAIP-2 reference from the genesis block, read
// from the chain rather than configured so a node on the wrong network is caught.
//
// THE LAST FOUR BYTES, not the first. A Tron block id is
// <4-byte big-endian block number><28 bytes of header hash>, so the FIRST four
// bytes of block 0 are 00000000 on every Tron network there is. This read the
// first four until 2026-09-13 and therefore answered "0x00000000" always, which
// matches no runtime identity: every Tron balance observation failed with
// "Tron sweep observation node identity is invalid", the sweep lane planned an
// item and could never reserve it, and no Tron sweep has ever completed.
//
// The authority is internal/chainsync/tron/runtime, whose own constants are
// derived this way -- "Tron's published network identifiers (the last four
// bytes of each genesis block id)" -- and whose verifyGenesis slices
// Blockid[28:]. Those constants (Nile 0xcd8690dc) are what provisioning writes
// into chain_runtime_identities, which is the value compared here, so the two
// derivations have to agree by construction.
//
// The length test is exact for the same reason: a short id sliced from the
// wrong end yields a plausible-looking string rather than an error.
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

// AccountBalanceAtHead reads the TRX balance in SUN. A missing account is zero,
// not an error: Tron creates an account on first receipt.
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

// TRC20BalanceAtHead reads a token balance through a constant-call.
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
	// A TRC-20 balanceOf returns one uint256. Anything else is a contract that
	// is not a TRC-20, and reading a prefix of it would invent a balance.
	if len(returned) != 32 {
		return nil, fmt.Errorf(
			"TRC-20 balanceOf returned %d bytes, want 32", len(returned),
		)
	}
	return new(big.Int).SetBytes(returned), nil
}

// EstimateEnergyAtHead prices a call by running it as a constant-call.
func (node *TronSweepNode) EstimateEnergyAtHead(
	ctx context.Context, owner, contract string, data []byte,
) (int64, error) {
	owned, err := decodeTronSweepAddress(owner)
	if err != nil {
		return 0, err
	}
	contracted, err := decodeTronSweepAddress(contract)
	if err != nil {
		return 0, err
	}
	extension, err := node.client.TriggerConstantContractContext(
		ctx, owned, contracted, hex.EncodeToString(data),
	)
	if err != nil {
		return 0, &TronSweepRPCError{cause: err}
	}
	if extension == nil {
		return 0, errors.New("Tron energy estimate returned no result")
	}
	if err := tronConstantCallOutcome(extension); err != nil {
		return 0, err
	}
	// The ABI return value, not just the VM outcome: a TRC-20 transfer may
	// report failure by returning false (a frozen or blacklisted holder, which
	// a sweep must not fund), and a plan built on that estimate would top the
	// address up and broadcast a transfer that moves nothing.
	if err := requireTronTRC20True(extension.ConstantResult); err != nil {
		return 0, err
	}
	if extension.EnergyUsed <= 0 {
		return 0, fmt.Errorf(
			"Tron energy estimate is not positive: %d", extension.EnergyUsed,
		)
	}
	return extension.EnergyUsed, nil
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

// requireTronTRC20True decodes the single ABI word a TRC-20 transfer returns.
// An empty result is accepted (USDT declares transfer as returning nothing);
// an explicit false is refused.
func requireTronTRC20True(constantResult [][]byte) error {
	if len(constantResult) == 0 || len(constantResult[0]) == 0 {
		return nil
	}
	word := constantResult[0]
	if len(word) != 32 {
		return fmt.Errorf(
			"Tron TRC-20 transfer returned a %d-byte word, want 32", len(word),
		)
	}
	for _, b := range word {
		if b != 0 {
			return nil
		}
	}
	return errors.New("Tron TRC-20 transfer would return false")
}

// tronConstantCallOutcome refuses a call the node reported as failed. A reverted
// constant-call still returns a ConstantResult, so skipping this reads revert
// data as a balance.
func tronConstantCallOutcome(extension *api_tronpb.TransactionExtention) error {
	if extension.Result == nil {
		return errors.New("Tron constant call carries no result status")
	}
	if !extension.Result.Result {
		return fmt.Errorf(
			"Tron constant call failed: %s",
			strings.TrimSpace(string(extension.Result.Message)),
		)
	}
	return nil
}

// tronBalanceOfCalldata encodes balanceOf(address). Same selector as ERC-20;
// the ABI word is the trailing 20 bytes of the 21-byte 0x41-prefixed address,
// and encoding all 21 would query a different address and read a plausible zero.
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

// decodeTronSweepAddress parses a base58check address and re-checks its shape:
// the address package's Base58() does not verify the checksum, so the
// round-trip is what catches a corrupted string.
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

// FeePricesAtHead reads both prices fresh on every call, straight from
// GetChainParameters. Nothing here may cache them: a sweep pins a ceiling into
// an immutable row under an explicit quote-freshness window, and a cache
// underneath would defeat the window while the row still claimed the quote was
// fresh.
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
	for _, parameter := range parameters.ChainParameter {
		switch parameter.Key {
		case "getTransactionFee":
			prices.BandwidthPerByte = parameter.Value
		case "getEnergyFee":
			prices.EnergyPerUnit = parameter.Value
		case "getCreateNewAccountFeeInSystemContract":
			prices.AccountCreationSun = parameter.Value
		}
	}
	// A missing key yields zero, and a zero price is a zero ceiling.
	if prices.BandwidthPerByte <= 0 || prices.EnergyPerUnit <= 0 {
		return TronFeePrices{}, fmt.Errorf(
			"Tron fee prices are not usable: bandwidth=%d energy=%d",
			prices.BandwidthPerByte, prices.EnergyPerUnit,
		)
	}
	// Account creation may be zero on a chain that does not charge it.
	if prices.AccountCreationSun < 0 {
		return TronFeePrices{}, fmt.Errorf(
			"Tron account creation fee is negative: %d", prices.AccountCreationSun,
		)
	}
	return prices, nil
}

// ReferenceBlockAtHead reads the node's current block through
// tronoutbound.ReferenceBlockOf, which checks the 32-byte id and the height.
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
