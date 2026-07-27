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

// TronSweepRPC is the read-only Tron node surface the sweep lane needs.
//
// # Why this is not NativeBalanceRPC with different types
//
// The EVM observation binds a balance to an exact canonical block hash --
// BalanceAtCanonicalHash -- and that binding is the whole basis of
// evm_sweep_balance_observations: the confirmed-effects balance and the node
// balance are comparable because both are read at the same hash.
//
// TRON NODES SERVE NO HISTORICAL STATE. There is no balanceAt(hash) and no
// archive equivalent in the wallet API; GetAccount answers for the head. So the
// EVM model cannot be transplanted, and pretending otherwise -- by passing a
// block hash that the node ignores -- would produce an observation row claiming a
// hash binding it does not have. That row is immutable evidence a plan is built
// on, so a false binding there is permanent.
//
// The model that is actually true for Tron:
//
//   - confirmed_effects_balance_atomic stays authoritative. We compute it from
//     our own chain_effects at the confirmed block, so it IS bound to a hash --
//     just by us rather than by the node.
//   - node_balance_atomic becomes a ONE-SIDED cross-check at head. Because the
//     address lane mutex means nothing else spends from a deposit address, the
//     head balance can only be greater than or equal to the confirmed balance:
//     later deposits may have arrived, but nothing can have left. A head balance
//     BELOW the confirmed balance means the node is behind, on a fork, or funds
//     left by a path we do not control -- and planning must refuse.
//   - the plan amount is computed from the confirmed-effects balance, never from
//     the node balance. That is already true on the EVM path; here it is load
//     bearing rather than merely tidy.
type TronSweepRPC interface {
	// NetworkReference identifies the node, and is this family's answer to
	// eth_chainId. Tron has no chain id; its CAIP-2 reference is the first four
	// bytes of the genesis block's hash, which is a stronger identity check than
	// a chain id because it distinguishes forks that chose the same id.
	NetworkReference(context.Context) (string, error)
	// AccountBalanceAtHead reads TRX in SUN. See the type comment for why there
	// is no hash parameter: adding one would be a lie the schema then records.
	AccountBalanceAtHead(context.Context, string) (*big.Int, error)
	// TRC20BalanceAtHead reads a TRC-20 balance via a constant-call.
	TRC20BalanceAtHead(ctx context.Context, contract, holder string) (*big.Int, error)
	// AccountResourceAtHead reads the free and staked bandwidth and energy an
	// address currently has. Tron charges a transaction against these first and
	// burns TRX only for the shortfall, so a fee estimate that ignored them
	// would over-reserve on every sweep from a staked address.
	AccountResourceAtHead(context.Context, string) (TronAccountResource, error)
	// EstimateEnergyAtHead runs a constant-call to price a TRC-20 transfer.
	EstimateEnergyAtHead(ctx context.Context, owner, contract string, data []byte) (int64, error)
	// ReferenceBlockAtHead reads the block a signature will commit to. Tron
	// rejects a transaction whose reference block is not on the node's chain, so
	// this is what binds signed bytes to a fork -- Tron's answer to a chain id
	// inside the transaction itself.
	ReferenceBlockAtHead(context.Context) (tronoutbound.ReferenceBlock, error)
	// FeePricesAtHead reads the governance-settable prices a fee ceiling is
	// computed from. They are NOT constants: Tron changes both by on-chain
	// proposal, and `getEnergyFee` in particular has moved by more than an order
	// of magnitude. A hardcoded price would under-reserve after a raise, and the
	// sweep would spend TRX outside its own fee hold.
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
	// AccountCreationSun is `getCreateNewAccountFeeInSystemContract`: SUN burned
	// by the SENDER when a transfer targets an address the account store does not
	// yet hold.
	//
	// It is on this struct because a sweep gas top-up pays it in exactly the case
	// the top-up exists for. A deposit address with a native shortfall is, by
	// definition, one that has never received TRX -- TRC-20 receipts write
	// contract storage and do not create a Tron account -- so it is unactivated,
	// and the treasury's transfer to it is charged this on top of bandwidth. The
	// shipped withdrawal path prices it (pkg/blockchains/tron/utils/withdraw.go);
	// the sweep planner did not, and under-quoted its own top-up by roughly 1 TRX.
	AccountCreationSun int64
}

// TronAccountResource is what an address can spend before it burns TRX.
type TronAccountResource struct {
	// FreeBandwidth is the daily free allowance still unspent.
	FreeBandwidth int64
	// StakedBandwidth is bandwidth from frozen TRX still unspent.
	StakedBandwidth int64
	// StakedEnergy is energy from frozen TRX still unspent.
	StakedEnergy int64
}

// AvailableBandwidth is the total bandwidth spendable without burning TRX.
func (resource TronAccountResource) AvailableBandwidth() int64 {
	total := resource.FreeBandwidth + resource.StakedBandwidth
	// Both come from a node and are int64 on the wire. A negative or overflowed
	// sum must read as "no free resource" rather than as a huge allowance, since
	// a huge allowance would price the sweep's fee at zero.
	if total < 0 || resource.FreeBandwidth < 0 || resource.StakedBandwidth < 0 {
		return 0
	}
	return total
}

// AvailableEnergy is energy spendable without burning TRX.
func (resource TronAccountResource) AvailableEnergy() int64 {
	if resource.StakedEnergy < 0 {
		return 0
	}
	return resource.StakedEnergy
}

// TronSweepNode adapts the Tron gRPC client to TronSweepRPC.
//
// It is deliberately a distinct type from the outbound lane's NodeRPC. Both wrap
// the same client, but the outbound one can broadcast and this one cannot: a
// balance observation must be structurally unable to send, so that no future edit
// can make an observation path spend money.
type TronSweepNode struct {
	client *trongrpc.TronClient
}

func NewTronSweepNode(client *trongrpc.TronClient) (*TronSweepNode, error) {
	if client == nil {
		return nil, errors.New("Tron sweep node requires a gRPC client")
	}
	return &TronSweepNode{client: client}, nil
}

// TronSweepRPCError is a log-safe boundary around node failures, matching
// NativeObservationRPCError. A node error must never carry a node URL or a
// response body into a log line.
type TronSweepRPCError struct{ cause error }

func (e *TronSweepRPCError) Error() string { return "Tron sweep node RPC failed" }

func (e *TronSweepRPCError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

// NetworkReference derives the CAIP-2 reference from the genesis block.
//
// This is the identity check that replaces comparing eth_chainId. It is read from
// the chain rather than configured, because the point of an identity check is to
// catch a node that is not the network the deployment thinks it is -- and a
// configured value cannot catch that.
func (node *TronSweepNode) NetworkReference(ctx context.Context) (string, error) {
	block, err := node.client.CanonicalBlockByNum(ctx, 0)
	if err != nil {
		return "", &TronSweepRPCError{cause: err}
	}
	if block == nil || len(block.Blockid) < 4 {
		return "", errors.New("Tron genesis block carries no usable block id")
	}
	return "0x" + hex.EncodeToString(block.Blockid[:4]), nil
}

// AccountBalanceAtHead reads the TRX balance in SUN.
//
// A missing account is zero, not an error. Tron creates an account lazily on
// first receipt, so an address that has never been funded genuinely has no
// account row -- and treating that as a failure would stall planning for every
// deposit address that has not yet been paid.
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

// AccountResourceAtHead reads the spendable bandwidth and energy.
func (node *TronSweepNode) AccountResourceAtHead(
	ctx context.Context, address string,
) (TronAccountResource, error) {
	decoded, err := decodeTronSweepAddress(address)
	if err != nil {
		return TronAccountResource{}, err
	}
	resource, err := node.client.GetAccountResource(
		ctx, &core_tronpb.Account{Address: decoded.Bytes()},
	)
	if err != nil {
		return TronAccountResource{}, &TronSweepRPCError{cause: err}
	}
	if resource == nil {
		return TronAccountResource{}, nil
	}
	// The node reports limits and used amounts separately. What a fee estimate
	// needs is the remainder, and it must floor at zero: `used` can exceed
	// `limit` momentarily after a stake change, and a negative remainder would
	// read as a credit.
	return TronAccountResource{
		FreeBandwidth: nonNegativeRemainder(
			resource.FreeNetLimit, resource.FreeNetUsed),
		StakedBandwidth: nonNegativeRemainder(
			resource.NetLimit, resource.NetUsed),
		StakedEnergy: nonNegativeRemainder(
			resource.EnergyLimit, resource.EnergyUsed),
	}, nil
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
	extension, err := tronContractCall(ctx, func() (*api_tronpb.TransactionExtention, error) {
		return node.client.TriggerContract(
			owned, contracted, hex.EncodeToString(data), 0, 0, 0,
		)
	})
	if err != nil {
		return 0, &TronSweepRPCError{cause: err}
	}
	if extension == nil {
		return 0, errors.New("Tron energy estimate returned no result")
	}
	if err := tronConstantCallOutcome(extension); err != nil {
		return 0, err
	}
	// The ABI RETURN VALUE, not just the VM outcome.
	//
	// tronConstantCallOutcome only proves the call did not revert. A TRC-20
	// transfer is allowed to report failure by returning false instead, and
	// several widely held tokens do exactly that -- notably on a frozen or
	// blacklisted holder, which is precisely the case a sweep must not fund. A
	// plan built on that estimate would take a fee hold, top the address up from
	// the treasury, and broadcast a transfer that moves nothing.
	//
	// This method exists solely to price a TRC-20 transfer, so the check belongs
	// here rather than in the shared constant-call helper, whose other caller is
	// balanceOf and returns a uint256.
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
	extension, err := tronContractCall(ctx, func() (*api_tronpb.TransactionExtention, error) {
		return node.client.TriggerContract(
			owned, contracted, hex.EncodeToString(data), 0, 0, 0,
		)
	})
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

// tronConstantCallOutcome refuses a call the node reported as failed.
//
// A reverted constant-call still returns a Result and a ConstantResult, so
// skipping this check would read revert data as a balance. That is the shape of
// bug that reads as a plausible number rather than as an error.
// requireTronTRC20True decodes the single ABI word a TRC-20 transfer returns.
//
// An empty result is ACCEPTED: some long-lived tokens (USDT among them) declare
// transfer as returning nothing, and refusing those would make the most common
// asset on this chain unsweepable. What is refused is an explicit false, which
// is a token telling us the transfer will not move anything.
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

// tronBalanceOfCalldata encodes balanceOf(address).
//
// The selector is the same as ERC-20's, because TRC-20 is the same ABI. The
// address encoding is NOT the same: a Tron address is 21 bytes with a 0x41
// prefix, and the ABI word is the trailing 20 bytes. Encoding all 21 would shift
// the word by one byte and query a different address entirely -- which would
// return a plausible zero rather than an error.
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

// decodeTronSweepAddress parses a base58check address and re-checks its shape.
//
// The re-check is not redundant with the parse: Base58() in the address package
// does not verify the checksum, so a corrupted string can decode to a
// well-formed-looking address. Comparing the round-tripped form against the input
// is what catches that.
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

func nonNegativeRemainder(limit, used int64) int64 {
	if limit <= 0 || used < 0 || used >= limit {
		return 0
	}
	return limit - used
}

// FeePricesAtHead reads both prices fresh on every call.
//
// It deliberately does NOT reuse pkg/blockchains/tron/client/grpc/utils.ChainParams,
// which caches the whole parameter set after one InitChainParams and never
// refreshes it. A cache is fine for a withdrawal that prices itself once and
// sends immediately; it is wrong here. A sweep plan pins a fee CEILING into an
// immutable row and the planning policy has an explicit quote-freshness window,
// so a cache underneath that window would silently defeat it -- the plan would
// look freshly quoted while carrying a price from process start.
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
	// Both must be present and positive. A missing key yields zero, and a zero
	// price would compute a fee ceiling of zero -- so the plan would reserve
	// nothing, the transaction would burn TRX the hold never covered, and the
	// conservation CHECK would refuse the plan at best or the sweep would spend
	// outside its reservation at worst. Refusing to quote is the safe answer.
	if prices.BandwidthPerByte <= 0 || prices.EnergyPerUnit <= 0 {
		return TronFeePrices{}, fmt.Errorf(
			"Tron fee prices are not usable: bandwidth=%d energy=%d",
			prices.BandwidthPerByte, prices.EnergyPerUnit,
		)
	}
	// Account creation may legitimately be zero on a chain that does not charge
	// it, but never negative.
	if prices.AccountCreationSun < 0 {
		return TronFeePrices{}, fmt.Errorf(
			"Tron account creation fee is negative: %d", prices.AccountCreationSun,
		)
	}
	return prices, nil
}

// ReferenceBlockAtHead reads the node's current block and validates it through
// the withdrawal lane's own validator.
//
// tronoutbound.ReferenceBlockOf is reused rather than reimplemented: it checks a
// 32-byte block id and a non-negative height, and those two facts are what make
// the reference a usable fork binding. A second copy would be a second place for
// them to drift.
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

// tronContractCall runs a TriggerContract round trip under the CALLER'S deadline.
//
// TronClient.TriggerContract takes no context: it builds its own 30-second
// timeout internally. Every caller here accepts a ctx and, before this, dropped
// it -- so a sweep configured with a 20s node budget would sit in the call for
// the full 30s, and when it returned, the enclosing context was already dead.
// Everything after it then failed on a cancelled context, including the
// transaction that inserts the fee reservation, and the failure named the
// context rather than the node.
//
// The goroutine is not leaked: the channel is buffered, so the send always
// completes even after the caller has gone. The call itself cannot be aborted --
// that would need a context-aware client -- so this bounds how long the CALLER
// waits, not how long the node is given.
func tronContractCall(
	ctx context.Context,
	call func() (*api_tronpb.TransactionExtention, error),
) (*api_tronpb.TransactionExtention, error) {
	type outcome struct {
		extension *api_tronpb.TransactionExtention
		err       error
	}
	done := make(chan outcome, 1)
	go func() {
		extension, err := call()
		done <- outcome{extension: extension, err: err}
	}()
	select {
	case <-ctx.Done():
		return nil, &TronSweepRPCError{cause: ctx.Err()}
	case result := <-done:
		return result.extension, result.err
	}
}
