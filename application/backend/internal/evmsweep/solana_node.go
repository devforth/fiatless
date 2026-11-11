package evmsweep

import (
	"context"
	"errors"
	"fmt"
	"math/big"

	"fiatless/internal/solanaoutbound"
	"fiatless/internal/treasuryreaders"

	"github.com/gagliardetto/solana-go"
	solanarpc "github.com/gagliardetto/solana-go/rpc"
)

// CAIP-30 truncation of the base58 genesis hash; must match the profile's ReferencePattern.
const solanaReferenceLength = 32

var (
	ErrSolanaObservationNode = errors.New(
		"Solana sweep observation node identity is invalid",
	)
	ErrSolanaBalanceBehindLedger = errors.New(
		"Solana node head balance is below the confirmed canonical balance",
	)
)

// Read-only on purpose (not solanaoutbound.RPC, which can send): observation must be unable to broadcast.
type SolanaSweepRPC interface {
	NetworkReference(ctx context.Context) (string, error)
	LamportBalanceAtHead(ctx context.Context, address string) (*big.Int, error)
	SPLBalanceAtHead(ctx context.Context, owner, mint string) (*big.Int, error)
	// Every token account owner holds of mint, as ingestion credits it; the sweep moves the associated one only.
	SPLBalanceHeld(ctx context.Context, owner, mint string) (*big.Int, error)
	TokenAccountRentLamports(ctx context.Context, owner, mint string) (int64, error)
	// The fee payer's lamports and its rent-exempt minimum.
	Treasury(ctx context.Context, address string) (solanaoutbound.TreasuryBalance, error)
	BlockhashWindow(ctx context.Context) (solanaoutbound.BlockhashWindow, error)
	// Block height, not slot: the only unit a blockhash horizon compares against.
	BlockHeight(ctx context.Context) (uint64, error)
}

// Fields, not embedded, so outbound's Send does not leak onto this read-only type.
type SolanaSweepNode struct {
	client     *solanarpc.Client
	outbound   *solanaoutbound.NodeRPC
	commitment solanarpc.CommitmentType
}

// Defaults to finalized: a balance read at confirmed can describe a slot the cluster later drops.
func NewSolanaSweepNode(
	client *solanarpc.Client,
	outbound *solanaoutbound.NodeRPC,
	commitment solanarpc.CommitmentType,
) (*SolanaSweepNode, error) {
	if client == nil || outbound == nil {
		return nil, errors.New("Solana sweep node requires a cluster client")
	}
	if commitment == "" {
		commitment = solanarpc.CommitmentFinalized
	}
	return &SolanaSweepNode{client: client, outbound: outbound, commitment: commitment}, nil
}

// Log-safe: Error() omits the cause so no endpoint or response body reaches a log.
type SolanaSweepRPCError struct{ cause error }

func (e *SolanaSweepRPCError) Error() string { return "Solana sweep node RPC failed" }

func (e *SolanaSweepRPCError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

func (node *SolanaSweepNode) NetworkReference(ctx context.Context) (string, error) {
	hash, err := node.client.GetGenesisHash(ctx)
	if err != nil {
		return "", &SolanaSweepRPCError{cause: err}
	}
	encoded := hash.String()
	if len(encoded) < solanaReferenceLength {
		return "", fmt.Errorf(
			"Solana genesis hash is %d characters, want at least %d",
			len(encoded), solanaReferenceLength,
		)
	}
	return encoded[:solanaReferenceLength], nil
}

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
	return new(big.Int).SetUint64(balance.Value), nil
}

// A missing account, or an address only funded with lamports, is a true zero; an error is one this lane must not touch.
func (node *SolanaSweepNode) SPLBalanceAtHead(
	ctx context.Context, owner, mint string,
) (*big.Int, error) {
	_, missing, err := node.outbound.DestinationAccountRent(ctx, owner, mint)
	if err != nil {
		return nil, solanaAccountReadError(err)
	}
	if missing {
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

// The custody readers' sum, at finalized: every account the node lists for owner and mint, frozen ones too.
func (node *SolanaSweepNode) SPLBalanceHeld(
	ctx context.Context, owner, mint string,
) (*big.Int, error) {
	ownerKey, err := solanaSweepPublicKey(owner)
	if err != nil {
		return nil, err
	}
	_, held, err := treasuryreaders.SolanaBalance(ctx, node.client, ownerKey, mint)
	if err != nil {
		return nil, &SolanaSweepRPCError{cause: err}
	}
	return held, nil
}

func (node *SolanaSweepNode) TokenAccountRentLamports(
	ctx context.Context, owner, mint string,
) (int64, error) {
	rent, _, err := node.outbound.DestinationAccountRent(ctx, owner, mint)
	return rent, solanaAccountReadError(err)
}

func (node *SolanaSweepNode) Treasury(
	ctx context.Context, address string,
) (solanaoutbound.TreasuryBalance, error) {
	balance, err := node.outbound.Treasury(ctx, address)
	if err != nil {
		return solanaoutbound.TreasuryBalance{}, &SolanaSweepRPCError{cause: err}
	}
	return balance, nil
}

// An account the node read and refused (frozen, foreign) is the item's fault; any other failure is the node's.
func solanaAccountReadError(err error) error {
	if err == nil || errors.Is(err, solanaoutbound.ErrDestinationAccountUnusable) {
		return err
	}
	return &SolanaSweepRPCError{cause: err}
}

func (node *SolanaSweepNode) BlockhashWindow(
	ctx context.Context,
) (solanaoutbound.BlockhashWindow, error) {
	return node.outbound.Window(ctx)
}

func (node *SolanaSweepNode) BlockHeight(ctx context.Context) (uint64, error) {
	return node.outbound.BlockHeight(ctx)
}

// The shape check is not redundant: base58 also decodes the '1'-padded system constants.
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
