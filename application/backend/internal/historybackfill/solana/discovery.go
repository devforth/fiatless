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

// SignatureIndex is the slice of the Solana RPC this adapter's discovery needs.
// Narrowing it keeps the tests free of HTTP without a mock framework;
// *rpc.Client satisfies it directly, so a signature drift in solana-go breaks
// the build rather than the wiring.
type SignatureIndex interface {
	GetSignaturesForAddressWithOpts(
		ctx context.Context,
		account solanago.PublicKey,
		opts *solanarpc.GetSignaturesForAddressOpts,
	) ([]*solanarpc.TransactionSignature, error)
	// GetFirstAvailableBlock is how far back this node's BLOCK STORE goes. It is
	// the only retention statement the RPC makes about anything; the per-address
	// signature index below has no equivalent, and nothing here should be read as
	// evidence about it (see Adapter.verifyLedgerFloor).
	GetFirstAvailableBlock(ctx context.Context) (uint64, error)
}

var _ SignatureIndex = (*solanarpc.Client)(nil)

// NodeDiscovery answers "which slots has this address appeared in".
//
// It deliberately returns slot NUMBERS and nothing else. Everything the
// signature index says about a transaction — its error, its block time, its
// index within the block — is discarded, because the block read supplies all of
// it as part of the same envelope the live scanner decodes. Carrying these
// values forward would create a second opinion about the same transaction that
// nothing reconciles.
type NodeDiscovery struct {
	client SignatureIndex
}

func NewNodeDiscovery(client SignatureIndex) (*NodeDiscovery, error) {
	if client == nil {
		return nil, errors.New("Solana history discovery requires a node RPC client")
	}
	return &NodeDiscovery{client: client}, nil
}

// SlotsForAddress returns the slots of one page of an address's history, newest
// first, and where the next page resumes.
//
// The commitment is FINALIZED, not confirmed: a history import is not
// conditional on a later re-check, so a transaction that was merely confirmed
// and then dropped would leave a credit with no chain behind it.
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
			// A zero signature cannot become the resume point, and a page that
			// ended on one would leave `before` unset — the walk would re-read the
			// head of the index until the attempt budget ran out.
			return DiscoveryPage{}, fmt.Errorf(
				"Solana node listed an empty signature for %s", address)
		}
		if entry.Slot > math.MaxInt64 {
			return DiscoveryPage{}, fmt.Errorf(
				"Solana node reported slot %d for %s, which exceeds the persistence range",
				entry.Slot, address)
		}
		page.Slots = append(page.Slots, int64(entry.Slot))
		// Newest first, so the LAST entry of the page is its oldest and is where
		// the next page resumes.
		page.Next = entry.Signature.String()
	}
	// Judged on a SHORT page rather than on any total the node might report: a
	// short page is a statement about the rows actually returned, and being wrong
	// in the "not exhausted yet" direction costs one more empty request, which
	// the next call resolves.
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

// associatedTokenAccount is where one mint's balance lives for one owner. It is
// DERIVED, never chosen: the same (owner, mint) always yields the same address,
// on the cluster and here.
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
