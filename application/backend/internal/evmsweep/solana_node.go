package evmsweep

import (
	"context"
	"errors"
	"fmt"
	"math/big"

	"fiatless/internal/solanaoutbound"

	"github.com/gagliardetto/solana-go"
	solanarpc "github.com/gagliardetto/solana-go/rpc"
)

// solanaReferenceLength is how many characters of the genesis hash a CAIP-2
// reference carries. CAIP-30 truncates the base58 genesis hash to 32; the
// profile's ReferencePattern pins the same number, and the two must agree or
// every identity check compares a prefix against a full hash and refuses.
const solanaReferenceLength = 32

var (
	// ErrSolanaObservationNode reports a node that is not the network this
	// deployment expects, or that answered something a plan cannot be built
	// from. It is the Solana twin of ErrTronObservationNode.
	ErrSolanaObservationNode = errors.New(
		"Solana sweep observation node identity is invalid",
	)
	// ErrSolanaBalanceBehindLedger reports the one-sided cross-check failing:
	// the node's head balance is BELOW what our own canonical ledger already
	// confirmed. See solanaHeadBalanceIsConsistent for why that is never benign.
	ErrSolanaBalanceBehindLedger = errors.New(
		"Solana node head balance is below the confirmed canonical balance",
	)
)

// SolanaSweepRPC is the read-only cluster surface the consolidation lane needs.
//
// # Why this is not solanaoutbound.RPC
//
// That interface can SEND. A balance observation and a fee quote must be
// structurally unable to broadcast, so that no later edit can make an
// observation path spend money — the same split TronSweepRPC makes against the
// withdrawal lane's NodeRPC, and for the same reason.
//
// # Why every read is at HEAD
//
// Solana serves no historical account state through the RPC this deployment
// uses: there is no getBalance(at: blockhash). So the model is Tron's, not
// EVM's — confirmed_effects_balance_atomic stays authoritative and hash-bound by
// US, and the node figure is a one-sided cross-check at head.
type SolanaSweepRPC interface {
	// NetworkReference is this cluster's CAIP-2 reference: the first 32
	// characters of its base58 genesis hash. It is Solana's answer to
	// eth_chainId, and it is read from the chain rather than configured, because
	// the point of an identity check is to catch a node that is not the network
	// the deployment believes it is.
	NetworkReference(ctx context.Context) (string, error)
	// LamportBalanceAtHead reads native SOL, in lamports.
	LamportBalanceAtHead(ctx context.Context, address string) (*big.Int, error)
	// SPLBalanceAtHead reads one mint's balance held by one OWNER, through the
	// associated token account derived from the pair. It answers zero for an
	// owner with no token account, which is an ordinary state and not a fault.
	SPLBalanceAtHead(ctx context.Context, owner, mint string) (*big.Int, error)
	// TokenAccountRentLamports is what creating one owner's associated token
	// account for one mint will cost, and ZERO when that account already exists
	// AND is usable. It is a third reservation purpose beside the fee — migration
	// 62 made account_rent first-class in the reorg model — and it is paid by the
	// treasury, which is both the payer and the owner of the account created.
	TokenAccountRentLamports(ctx context.Context, owner, mint string) (int64, error)
	// BlockhashWindow reads the recent blockhash a signature commits to together
	// with the height it stops being accepted at. Both come from one call so the
	// two cannot describe different moments.
	BlockhashWindow(ctx context.Context) (solanaoutbound.BlockhashWindow, error)
	// BlockHeight is the cluster's current height. It is the evidence the
	// expired-unsent exit needs: a blockhash horizon is stated in BLOCK HEIGHT,
	// and no clock and no slot number can be converted into one.
	BlockHeight(ctx context.Context) (uint64, error)
}

// solanaSweepClient is the slice of solana-go this adapter calls directly.
// *solanarpc.Client satisfies it, so a signature drift breaks the build rather
// than the wiring.
type solanaSweepClient interface {
	GetGenesisHash(ctx context.Context) (solana.Hash, error)
	GetBalance(
		ctx context.Context, account solana.PublicKey, commitment solanarpc.CommitmentType,
	) (*solanarpc.GetBalanceResult, error)
	GetTokenAccountBalance(
		ctx context.Context, account solana.PublicKey, commitment solanarpc.CommitmentType,
	) (*solanarpc.GetTokenAccountBalanceResult, error)
}

var _ solanaSweepClient = (*solanarpc.Client)(nil)

// SolanaSweepNode adapts the cluster RPC to SolanaSweepRPC.
//
// The window, the height and the token-account inspection are DELEGATED to
// solanaoutbound.NodeRPC rather than reimplemented. That type already refuses a
// Token-2022 account, an account holding a different mint, one owned by someone
// else, an uninitialised one and a frozen one — every way a derived address can
// be occupied by something this lane must not transfer into. A second
// implementation of that judgement is a second place for it to be wrong, and the
// direction it would be wrong in is "funded an account nobody holds".
//
// It is held as a field rather than embedded so that Send does not leak onto
// this type: an observation path that COULD broadcast is one edit away from one
// that does.
type SolanaSweepNode struct {
	client     solanaSweepClient
	outbound   *solanaoutbound.NodeRPC
	commitment solanarpc.CommitmentType
}

// NewSolanaSweepNode wraps one cluster client.
//
// The commitment defaults to `finalized`, matching the withdrawal lane and the
// canonical scanner. A balance read at `confirmed` can describe a slot the
// cluster later drops, and a plan is immutable evidence built on that number.
func NewSolanaSweepNode(
	client solanaSweepClient,
	outbound *solanaoutbound.NodeRPC,
	commitment solanarpc.CommitmentType,
) (*SolanaSweepNode, error) {
	if nilInterface(client) || outbound == nil {
		return nil, errors.New("Solana sweep node requires a cluster client")
	}
	if commitment == "" {
		commitment = solanarpc.CommitmentFinalized
	}
	return &SolanaSweepNode{client: client, outbound: outbound, commitment: commitment}, nil
}

// SolanaSweepRPCError is a log-safe boundary around node failures, matching
// TronSweepRPCError. A node error must never carry an endpoint or a response
// body into a log line.
type SolanaSweepRPCError struct{ cause error }

func (e *SolanaSweepRPCError) Error() string { return "Solana sweep node RPC failed" }

func (e *SolanaSweepRPCError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

// NetworkReference derives the CAIP-2 reference from the genesis hash.
func (node *SolanaSweepNode) NetworkReference(ctx context.Context) (string, error) {
	hash, err := node.client.GetGenesisHash(ctx)
	if err != nil {
		return "", &SolanaSweepRPCError{cause: err}
	}
	encoded := hash.String()
	// Truncated, never padded. A short answer means the node returned something
	// that is not a 32-byte hash, and slicing it would produce a reference that
	// happens to match nothing rather than an error naming the node.
	if len(encoded) < solanaReferenceLength {
		return "", fmt.Errorf(
			"Solana genesis hash is %d characters, want at least %d",
			len(encoded), solanaReferenceLength,
		)
	}
	return encoded[:solanaReferenceLength], nil
}

// LamportBalanceAtHead reads native SOL.
func (node *SolanaSweepNode) LamportBalanceAtHead(
	ctx context.Context, address string,
) (*big.Int, error) {
	account, err := solanaSweepPublicKey(address)
	if err != nil {
		return nil, err
	}
	balance, err := node.client.GetBalance(ctx, account, node.commitment)
	if err != nil {
		return nil, &SolanaSweepRPCError{cause: err}
	}
	if balance == nil {
		return nil, errors.New("Solana node returned no balance")
	}
	// A lamport balance is a uint64 on the wire and this system carries atomic
	// amounts as arbitrary-precision integers, so the conversion is widening and
	// cannot lose the top bit — which is exactly the int64 ceiling U6 records as
	// a defect elsewhere.
	return new(big.Int).SetUint64(balance.Value), nil
}

// SPLBalanceAtHead reads one mint's balance for one owner.
//
// # Why the account is inspected before the balance is read
//
// The address is DERIVED, so finding something at it proves only that the
// address is occupied. TokenAccountRentLamports is what decides whether what
// lives there is this owner's original-SPL account for this mint, and it reports
// a POSITIVE rent exactly when nothing lives there at all. So:
//
//   - rent > 0  — the owner has no token account, and therefore no balance. Zero
//     is the truthful answer and not an error; a deposit wallet that was never
//     paid this token is the ordinary case.
//   - rent = 0  — the account exists and is usable, so its balance is meaningful.
//   - error     — something is at the address that this lane must not touch
//     (Token-2022, a different mint, a different owner, frozen). Refusing is the
//     only safe answer: reading the balance anyway would plan a transfer the
//     cluster refuses, after a fee hold was taken.
func (node *SolanaSweepNode) SPLBalanceAtHead(
	ctx context.Context, owner, mint string,
) (*big.Int, error) {
	rent, err := node.outbound.DestinationAccountRent(ctx, owner, mint)
	if err != nil {
		return nil, err
	}
	if rent > 0 {
		return new(big.Int), nil
	}
	derived, err := solanaoutbound.AssociatedTokenAccount(owner, mint)
	if err != nil {
		return nil, err
	}
	account, err := solanaSweepPublicKey(derived)
	if err != nil {
		return nil, err
	}
	balance, err := node.client.GetTokenAccountBalance(ctx, account, node.commitment)
	if err != nil {
		return nil, &SolanaSweepRPCError{cause: err}
	}
	if balance == nil || balance.Value == nil {
		return nil, errors.New("Solana node returned no token account balance")
	}
	// The RAW amount, never the UI amount. `UiAmount` is a float64 the node
	// computed by dividing by the mint's scale, and a float cannot represent
	// every u64 — a large balance read that way is silently rounded, and the plan
	// would sweep a different number from the one on chain.
	amount, ok := new(big.Int).SetString(balance.Value.Amount, 10)
	if !ok || amount.Sign() < 0 {
		return nil, fmt.Errorf(
			"Solana token account balance %q is not a non-negative integer",
			balance.Value.Amount,
		)
	}
	return amount, nil
}

// TokenAccountRentLamports is the rent-exempt minimum for one owner's
// associated token account, and zero when it already exists and is usable.
func (node *SolanaSweepNode) TokenAccountRentLamports(
	ctx context.Context, owner, mint string,
) (int64, error) {
	return node.outbound.DestinationAccountRent(ctx, owner, mint)
}

// BlockhashWindow reads the blockhash a signature will commit to and its
// horizon.
func (node *SolanaSweepNode) BlockhashWindow(
	ctx context.Context,
) (solanaoutbound.BlockhashWindow, error) {
	return node.outbound.Window(ctx)
}

// BlockHeight is the cluster's current block height.
func (node *SolanaSweepNode) BlockHeight(ctx context.Context) (uint64, error) {
	return node.outbound.BlockHeight(ctx)
}

// solanaSweepPublicKey parses an address that has already passed the profile's
// shape check.
//
// The shape check is not redundant with the parse: base58 decodes many strings
// this system must never treat as an account — the '1'-padded system constants
// among them — and SolanaProfile.canonicalStoredAddress is what refuses those.
// Parsing without it would hand a burn address to a transfer instruction.
func solanaSweepPublicKey(address string) (solana.PublicKey, error) {
	if !SolanaProfile.canonicalStoredAddress(address) {
		return solana.PublicKey{}, fmt.Errorf(
			"%q is not a canonical Solana address", address,
		)
	}
	key, err := solana.PublicKeyFromBase58(address)
	if err != nil {
		return solana.PublicKey{}, fmt.Errorf("decode Solana address: %w", err)
	}
	// Round-tripped, because base58 has no checksum: a corrupted string can
	// decode to a well-formed-looking key, and comparing the re-encoded form
	// against the input is what catches that.
	if key.String() != address {
		return solana.PublicKey{}, fmt.Errorf(
			"Solana address %q did not round-trip", address,
		)
	}
	return key, nil
}

var _ SolanaSweepRPC = (*SolanaSweepNode)(nil)

// solanaHeadBalanceIsConsistent reports whether a head balance can legitimately
// coexist with a confirmed canonical balance.
//
// It is the same one-sided rule tronHeadBalanceIsConsistent states, and it is
// written separately rather than shared so the reasoning travels with the chain
// it applies to: the address lane mutex means nothing but this lane spends from
// a deposit address, so the head balance may only be at or above the confirmed
// one — later deposits may have arrived, nothing can have left.
//
// A nil confirmed balance is inconsistent, not "zero". Zero is a real balance
// the ledger can confirm; nil means it was never computed.
func solanaHeadBalanceIsConsistent(head, confirmed *big.Int) bool {
	if head == nil || confirmed == nil {
		return false
	}
	if head.Sign() < 0 || confirmed.Sign() < 0 {
		return false
	}
	return head.Cmp(confirmed) >= 0
}
