package solana

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"

	solanago "github.com/gagliardetto/solana-go"
	solanarpc "github.com/gagliardetto/solana-go/rpc"
)

// SignatureIndex is the slice of the Solana RPC this adapter's discovery
// needs; *rpc.Client satisfies it.
type SignatureIndex interface {
	GetSignaturesForAddressWithOpts(
		ctx context.Context,
		account solanago.PublicKey,
		opts *solanarpc.GetSignaturesForAddressOpts,
	) ([]*solanarpc.TransactionSignature, error)
	// GetFirstAvailableBlock is the floor of the BLOCK store, the RPC's only
	// retention statement; the per-address index has none.
	GetFirstAvailableBlock(ctx context.Context) (uint64, error)
}

var _ SignatureIndex = (*solanarpc.Client)(nil)

// NodeDiscovery answers "which slots has this address appeared in", and
// returns slot numbers only: the block read supplies everything else.
type NodeDiscovery struct {
	client SignatureIndex
}

func NewNodeDiscovery(client SignatureIndex) (*NodeDiscovery, error) {
	if client == nil {
		return nil, errors.New("Solana history discovery requires a node RPC client")
	}
	return &NodeDiscovery{client: client}, nil
}

// SlotsForAddress returns the slots of one page of an address's history,
// newest first, and where the next page resumes. The commitment is finalized:
// a history import is never re-checked.
func (d *NodeDiscovery) SlotsForAddress(
	ctx context.Context, address, before string, limit int,
) (DiscoveryPage, error) {
	if d == nil || d.client == nil {
		return DiscoveryPage{}, errors.New("Solana history discovery is not composed")
	}
	if strings.TrimSpace(address) == "" {
		return DiscoveryPage{}, errors.New("Solana history discovery requires an address")
	}
	if limit <= 0 {
		return DiscoveryPage{}, errors.New("Solana history discovery requires a positive page size")
	}
	account, err := solanago.PublicKeyFromBase58(address)
	if err != nil {
		return DiscoveryPage{}, fmt.Errorf("Solana history discovery address %q: %w", address, err)
	}
	options := &solanarpc.GetSignaturesForAddressOpts{
		Limit:      &limit,
		Commitment: solanarpc.CommitmentFinalized,
	}
	if strings.TrimSpace(before) != "" {
		resume, resumeErr := solanago.SignatureFromBase58(before)
		if resumeErr != nil {
			return DiscoveryPage{}, fmt.Errorf(
				"Solana history cursor signature %q: %w", before, resumeErr)
		}
		options.Before = resume
	}

	entries, err := d.client.GetSignaturesForAddressWithOpts(ctx, account, options)
	if err != nil {
		return DiscoveryPage{}, err
	}
	page := DiscoveryPage{Slots: make([]int64, 0, len(entries))}
	for _, entry := range entries {
		if entry == nil || entry.Signature.IsZero() {
			// A zero signature cannot become the resume point.
			return DiscoveryPage{}, fmt.Errorf(
				"Solana node listed an empty signature for %s", address)
		}
		if entry.Slot > math.MaxInt64 {
			return DiscoveryPage{}, fmt.Errorf(
				"Solana node reported slot %d for %s, which exceeds the persistence range",
				entry.Slot, address)
		}
		page.Slots = append(page.Slots, int64(entry.Slot))
		// Newest first: the last entry is the oldest and is the resume point.
		page.Next = entry.Signature.String()
	}
	page.Exhausted = len(entries) < limit
	return page, nil
}

// FirstAvailableSlot is the oldest slot whose BLOCK this node still holds. It
// says nothing about how far back the node indexed transactions by address.
func (d *NodeDiscovery) FirstAvailableSlot(ctx context.Context) (int64, error) {
	if d == nil || d.client == nil {
		return 0, errors.New("Solana history discovery is not composed")
	}
	first, err := d.client.GetFirstAvailableBlock(ctx)
	if err != nil {
		return 0, err
	}
	if first > math.MaxInt64 {
		return 0, fmt.Errorf(
			"Solana node reported first available block %d, which exceeds the slot range", first)
	}
	return int64(first), nil
}

// associatedTokenAccount is where one mint's balance lives for one owner,
// derived from (owner, mint).
func associatedTokenAccount(owner, mint string) (string, error) {
	ownerKey, err := solanago.PublicKeyFromBase58(owner)
	if err != nil {
		return "", fmt.Errorf("unusable token account owner %q: %w", owner, err)
	}
	mintKey, err := solanago.PublicKeyFromBase58(mint)
	if err != nil {
		return "", fmt.Errorf("unusable mint %q: %w", mint, err)
	}
	address, _, err := solanago.FindAssociatedTokenAddress(ownerKey, mintKey)
	if err != nil {
		return "", fmt.Errorf("derive the associated token account: %w", err)
	}
	return address.String(), nil
}

var _ Discovery = (*NodeDiscovery)(nil)
