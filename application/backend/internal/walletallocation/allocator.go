package walletallocation

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/google/uuid"
)

// ManagerCreateFunc is the narrow adapter around a chain manager's
// CreateWalletWithID method. It returns only the canonical address; routing
// tags are handled separately because derived-account XRPL mode has none.
type ManagerCreateFunc func(context.Context, uuid.UUID) (string, error)

// ManagerAllocator performs the chain-specific deterministic derivation and
// persistence. It uses Job.ID as the wallet row ID and recovers that row on
// retry rather than allocating another address.
type ManagerAllocator struct {
	networkID   uuid.UUID
	addressType string
	create      ManagerCreateFunc
	routingTag  func(Job) (*int64, error)
}

func NewManagerAllocator(networkID uuid.UUID, addressType string, create ManagerCreateFunc) (*ManagerAllocator, error) {
	addressType = strings.TrimSpace(addressType)
	if networkID == uuid.Nil || addressType == "" || create == nil {
		return nil, errors.New("wallet manager allocator requires network, address type, and create function")
	}
	return &ManagerAllocator{networkID: networkID, addressType: addressType, create: create}, nil
}

func (a *ManagerAllocator) NetworkID() uuid.UUID { return a.networkID }

func (a *ManagerAllocator) AddressType() string { return a.addressType }

func (a *ManagerAllocator) Allocate(ctx context.Context, job Job) (Allocation, error) {
	if job.BlockchainID != a.networkID {
		return Allocation{}, &SafeError{
			Code: "wallet_network_mismatch", PublicMessage: "Wallet allocation is not available for this network.",
			Retryable: false,
		}
	}
	if job.RequestedAddressType != a.addressType {
		return Allocation{}, &SafeError{
			Code: "address_type_unavailable", PublicMessage: "The requested address type is not available for this network.",
			Retryable: false,
		}
	}
	address, err := a.create(ctx, job.ID)
	if err != nil {
		return Allocation{}, err
	}
	address = strings.TrimSpace(address)
	if address == "" {
		return Allocation{}, fmt.Errorf("%w: manager returned an empty address", ErrInvalidAllocation)
	}
	var routingTag *int64
	if a.routingTag != nil {
		routingTag, err = a.routingTag(job)
		if err != nil {
			return Allocation{}, err
		}
	}
	return Allocation{
		WalletID: job.ID, Address: address, ActualAddressType: a.addressType, RoutingTag: routingTag,
	}, nil
}

// Registry is immutable after startup and is keyed by canonical blockchain
// UUID, including every dynamic EVM network initialized at runtime.
type Registry struct {
	allocators map[uuid.UUID]*ManagerAllocator
	types      map[uuid.UUID]string
}

func NewRegistry(allocators ...*ManagerAllocator) (*Registry, error) {
	r := &Registry{
		allocators: make(map[uuid.UUID]*ManagerAllocator, len(allocators)),
		types:      make(map[uuid.UUID]string, len(allocators)),
	}
	for _, allocator := range allocators {
		if allocator == nil {
			return nil, errors.New("wallet allocator registry contains nil allocator")
		}
		if _, exists := r.allocators[allocator.NetworkID()]; exists {
			return nil, fmt.Errorf("duplicate wallet allocator for network %s", allocator.NetworkID())
		}
		r.allocators[allocator.NetworkID()] = allocator
		r.types[allocator.NetworkID()] = allocator.AddressType()
	}
	return r, nil
}

func (r *Registry) Allocator(networkID uuid.UUID) (*ManagerAllocator, bool) {
	if r == nil {
		return nil, false
	}
	allocator, ok := r.allocators[networkID]
	return allocator, ok
}

func (r *Registry) NetworkIDs() []uuid.UUID {
	if r == nil {
		return nil
	}
	ids := make([]uuid.UUID, 0, len(r.allocators))
	for id := range r.allocators {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i].String() < ids[j].String() })
	return ids
}

// AddressTypes returns an immutable snapshot for API command validation. The
// returned map is a copy so router/repository code cannot mutate the worker's
// allocator registry after startup.
func (r *Registry) AddressTypes() map[uuid.UUID]string {
	if r == nil {
		return map[uuid.UUID]string{}
	}
	types := make(map[uuid.UUID]string, len(r.types))
	for networkID, addressType := range r.types {
		types[networkID] = addressType
	}
	return types
}
