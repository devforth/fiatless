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

// solanaReferenceLength is the CAIP-30 truncation of the base58 genesis hash;
// the profile's ReferencePattern pins the same 32.
const solanaReferenceLength = 32

var (
	// ErrSolanaObservationNode reports a node that is not the expected network,
	// or that answered something a plan cannot be built from.
	ErrSolanaObservationNode = errors.New(
		"Solana sweep observation node identity is invalid",
	)
	// ErrSolanaBalanceBehindLedger reports the node's head balance below what
	// the canonical ledger already confirmed; see headBalanceIsConsistent.
	ErrSolanaBalanceBehindLedger = errors.New(
		"Solana node head balance is below the confirmed canonical balance",
	)
)

// SolanaSweepRPC is the read-only cluster surface the consolidation lane needs.
// It is not solanaoutbound.RPC because that interface can send, and an
// observation path must be structurally unable to broadcast. Every read is at
// head: the RPC serves no historical account state, so as on Tron the
// confirmed-effects balance stays authoritative and the node figure is a
// one-sided cross-check.
type SolanaSweepRPC interface {
	// NetworkReference is the cluster's CAIP-2 reference, the first 32
	// characters of its base58 genesis hash, read from the chain rather than
	// configured.
	NetworkReference(ctx context.Context) (string, error)
	// LamportBalanceAtHead reads native SOL, in lamports.
	LamportBalanceAtHead(ctx context.Context, address string) (*big.Int, error)
	// SPLBalanceAtHead reads one mint's balance held by one owner through the
	// derived associated token account; zero for an owner with no account.
	SPLBalanceAtHead(ctx context.Context, owner, mint string) (*big.Int, error)
	// TokenAccountRentLamports is what creating the owner's associated token
	// account for the mint costs, zero when it already exists and is usable.
	// The treasury pays it and owns the account created.
	TokenAccountRentLamports(ctx context.Context, owner, mint string) (int64, error)
	// BlockhashWindow reads the blockhash a signature commits to and the height
	// it stops being accepted at, from one call.
	BlockhashWindow(ctx context.Context) (solanaoutbound.BlockhashWindow, error)
	// BlockHeight is the cluster's current height, the only unit a blockhash
	// horizon can be compared against.
	BlockHeight(ctx context.Context) (uint64, error)
}

// solanaSweepClient is the slice of solana-go this adapter calls directly;
// *solanarpc.Client satisfies it.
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

// SolanaSweepNode adapts the cluster RPC to SolanaSweepRPC. Window, height and
// token-account inspection delegate to solanaoutbound.NodeRPC, which already
// refuses a Token-2022, wrong-mint, wrong-owner, uninitialised or frozen
// account. It is a field rather than embedded so Send does not leak onto this
// type.
type SolanaSweepNode struct {
	client     solanaSweepClient
	outbound   *solanaoutbound.NodeRPC
	commitment solanarpc.CommitmentType
}

// NewSolanaSweepNode wraps one cluster client. The commitment defaults to
// finalized, matching the withdrawal lane: a balance read at confirmed can
// describe a slot the cluster later drops.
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

// SolanaSweepRPCError is a log-safe boundary around node failures: no endpoint
// or response body reaches a log line.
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
	// Truncated, never padded: a short answer is not a 32-byte hash.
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
	// uint64 on the wire; the conversion is widening.
	return new(big.Int).SetUint64(balance.Value), nil
}

// SPLBalanceAtHead reads one mint's balance for one owner. The account is
// inspected first because the address is derived: rent > 0 means no account
// and therefore a truthful zero; rent = 0 means a usable account; an error
// means something at the address this lane must not touch (Token-2022, another
// mint or owner, frozen), and refusing beats planning a transfer the cluster
// rejects after a fee hold was taken.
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
	// The raw amount, never UiAmount: a float64 silently rounds a large u64.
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

// solanaSweepPublicKey parses an address that has passed the profile's shape
// check. The shape check is not redundant: base58 decodes the '1'-padded
// system constants too, and canonicalStoredAddress is what refuses those.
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
	// Round-tripped, because base58 has no checksum.
	if key.String() != address {
		return solana.PublicKey{}, fmt.Errorf(
			"Solana address %q did not round-trip", address,
		)
	}
	return key, nil
}

var _ SolanaSweepRPC = (*SolanaSweepNode)(nil)
