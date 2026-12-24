// Package solana judges whether a deposit address was used before its wallet existed. No Solana history is walked: no RPC
// says where its address index stops.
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

// The RPC's own ceiling on getSignaturesForAddress.
const maximumPageSize = 1000

// Next is the OLDEST signature on the page: before means "start below".
type DiscoveryPage struct {
	Slots     []int64
	Next      string
	Exhausted bool
}

type Discovery interface {
	SlotsForAddress(ctx context.Context, address, before string, limit int) (DiscoveryPage, error)
}

type SignatureIndex interface {
	GetSignaturesForAddressWithOpts(
		ctx context.Context,
		account solanago.PublicKey,
		opts *solanarpc.GetSignaturesForAddressOpts,
	) ([]*solanarpc.TransactionSignature, error)
}

var _ SignatureIndex = (*solanarpc.Client)(nil)

type NodeDiscovery struct {
	client SignatureIndex
}

func NewNodeDiscovery(client SignatureIndex) (*NodeDiscovery, error) {
	if client == nil {
		return nil, errors.New("Solana history discovery requires a node RPC client")
	}
	return &NodeDiscovery{client: client}, nil
}

// Newest first; finalized commitment because a verdict is never re-checked.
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

var _ Discovery = (*NodeDiscovery)(nil)
