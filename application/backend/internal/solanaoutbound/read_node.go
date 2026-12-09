package solanaoutbound

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"regexp"

	"github.com/devforth/fiatless/application/backend/internal/treasuryreaders"
	"github.com/devforth/fiatless/application/backend/internal/withdrawaldestination"

	"github.com/gagliardetto/solana-go"
	solanarpc "github.com/gagliardetto/solana-go/rpc"
)

// CAIP-30 truncation of the base58 genesis hash; must match the sweep profile's ReferencePattern.
const readReferenceLength = 32

// The sweep profile's stored address: base58 also decodes the '1'-padded system constants, which are shorter.
var readAddress = regexp.MustCompile(`^[1-9A-HJ-NP-Za-km-z]{35,44}$`)

// Read-only on purpose (NodeRPC can send): the sweep planner reads its deposits through it. At finalized: a balance
// read at confirmed can describe a slot the cluster later drops.
type ReadNode struct {
	client   *solanarpc.Client
	outbound *NodeRPC
}

func NewReadNode(client *solanarpc.Client, outbound *NodeRPC) (*ReadNode, error) {
	if client == nil || outbound == nil {
		return nil, errors.New("a Solana read node requires a cluster client")
	}
	return &ReadNode{client: client, outbound: outbound}, nil
}

// Log-safe: Error() omits the cause so no endpoint or response body reaches a log.
type ReadError struct{ Cause error }

func (e *ReadError) Error() string { return "Solana node read failed" }

func (e *ReadError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

func (node *ReadNode) NetworkReference(ctx context.Context) (string, error) {
	hash, err := node.client.GetGenesisHash(ctx)
	if err != nil {
		return "", &ReadError{Cause: err}
	}
	encoded := hash.String()
	if len(encoded) < readReferenceLength {
		return "", fmt.Errorf("Solana genesis hash is %d characters, want at least %d", len(encoded), readReferenceLength)
	}
	return encoded[:readReferenceLength], nil
}

func (node *ReadNode) LamportBalanceAtHead(ctx context.Context, address string) (*big.Int, error) {
	account, err := readPublicKey(address)
	if err != nil {
		return nil, err
	}
	balance, err := node.client.GetBalance(ctx, account, solanarpc.CommitmentFinalized)
	if err != nil {
		return nil, &ReadError{Cause: err}
	}
	if balance == nil {
		return nil, errors.New("Solana node returned no balance")
	}
	return new(big.Int).SetUint64(balance.Value), nil
}

// A missing account, or an address only funded with lamports, is a true zero; an error is one the planner must not
// read as a balance.
func (node *ReadNode) SPLBalanceAtHead(ctx context.Context, owner, mint string) (*big.Int, error) {
	_, missing, err := node.outbound.DestinationAccountRent(ctx, owner, mint)
	if err != nil {
		return nil, readAccountError(err)
	}
	if missing {
		return new(big.Int), nil
	}
	derived, err := AssociatedTokenAccount(owner, mint)
	if err != nil {
		return nil, err
	}
	account, err := readPublicKey(derived)
	if err != nil {
		return nil, err
	}
	balance, err := node.client.GetTokenAccountBalance(ctx, account, solanarpc.CommitmentFinalized)
	if err != nil {
		return nil, &ReadError{Cause: err}
	}
	if balance == nil || balance.Value == nil {
		return nil, errors.New("Solana node returned no token account balance")
	}
	// The raw amount, never UiAmount: a float64 silently rounds a large u64. Its length first, a u64's 20 digits: a
	// node's digit string parses in time that grows faster than its length.
	raw := balance.Value.Amount
	amount, ok := new(big.Int), len(raw) <= len("18446744073709551615")
	if ok {
		_, ok = amount.SetString(raw, 10)
	}
	if !ok || amount.Sign() < 0 {
		return nil, fmt.Errorf("Solana token account balance %q (%d bytes) is not a non-negative u64",
			raw[:min(len(raw), 24)], len(raw))
	}
	return amount, nil
}

// The custody readers' sum, at finalized: every account the node lists for owner and mint, frozen ones too.
func (node *ReadNode) SPLBalanceHeld(ctx context.Context, owner, mint string) (*big.Int, error) {
	ownerKey, err := readPublicKey(owner)
	if err != nil {
		return nil, err
	}
	_, held, err := treasuryreaders.SolanaBalance(ctx, node.client, ownerKey, mint)
	if err != nil {
		return nil, &ReadError{Cause: err}
	}
	return held, nil
}

func (node *ReadNode) TokenAccountRentLamports(ctx context.Context, owner, mint string) (int64, error) {
	rent, _, err := node.outbound.DestinationAccountRent(ctx, owner, mint)
	return rent, readAccountError(err)
}

func (node *ReadNode) Treasury(ctx context.Context, address string) (TreasuryBalance, error) {
	balance, err := node.outbound.Treasury(ctx, address)
	if err != nil {
		return TreasuryBalance{}, &ReadError{Cause: err}
	}
	return balance, nil
}

// An account the node read and refused (frozen, foreign) is the wallet's; any other failure is the node's.
func readAccountError(err error) error {
	if err == nil || errors.Is(err, ErrDestinationAccountUnusable) {
		return err
	}
	return &ReadError{Cause: err}
}

func readPublicKey(address string) (solana.PublicKey, error) {
	if !readAddress.MatchString(address) || address == withdrawaldestination.SolanaIncinerator {
		return solana.PublicKey{}, fmt.Errorf("%q is not a canonical Solana address", address)
	}
	key, err := solana.PublicKeyFromBase58(address)
	if err != nil {
		return solana.PublicKey{}, fmt.Errorf("decode Solana address: %w", err)
	}
	// Round-tripped, because base58 has no checksum.
	if key.String() != address {
		return solana.PublicKey{}, fmt.Errorf("Solana address %q did not round-trip", address)
	}
	return key, nil
}
