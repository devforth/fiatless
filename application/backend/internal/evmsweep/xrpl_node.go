package evmsweep

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	chainxrpl "fiatless/internal/chainsync/xrpl"
	"fiatless/internal/xrploutbound"
)

var (
	ErrXRPLObservationNode = errors.New(
		"XRPL sweep observation node identity is invalid",
	)
	ErrXRPLBalanceBehindLedger = errors.New(
		"XRPL node validated balance is below the confirmed canonical balance",
	)
	ErrXRPLReserveUnobserved = errors.New(
		"XRPL account reserve has not been observed",
	)
	ErrXRPLReserveGrew = errors.New(
		"XRPL account reserve grew after its sweep observation was recorded",
	)
)

// Reserve parameters come from server_state (integer drops), not server_info (float XRP).
type XRPLAccountReading struct {
	Sequence        uint32
	ValidatedLedger uint32
	// Gross, reserve included; the planner subtracts the reserve as retain.
	BalanceDrops int64
	OwnerCount   int64
	// Observed, never configured: they are amendable, and a stale low value spends into the reserve.
	ReserveBaseDrops      int64
	ReserveIncrementDrops int64
	Flags                 uint32
}

// Must match the database's generated reserve_drops column.
func (reading XRPLAccountReading) ReserveDrops() int64 {
	return reading.ReserveBaseDrops + reading.OwnerCount*reading.ReserveIncrementDrops
}

// A wrapped reserve product goes negative and would authorise sweeping below zero.
func (reading XRPLAccountReading) valid() error {
	if reading.Sequence == 0 || reading.ValidatedLedger == 0 {
		return fmt.Errorf(
			"%w: the XRPL node reported no sequence or no validated ledger",
			ErrXRPLObservationNode,
		)
	}
	if reading.BalanceDrops < 0 || reading.BalanceDrops > xrplTotalSupplyDrops {
		return fmt.Errorf(
			"%w: an XRPL balance of %d drops is outside the protocol's supply",
			ErrXRPLObservationNode, reading.BalanceDrops,
		)
	}
	if reading.OwnerCount < 0 || reading.OwnerCount > xrplMaxOwnerCount {
		return fmt.Errorf(
			"%w: an XRPL owner count of %d is not a uint32",
			ErrXRPLObservationNode, reading.OwnerCount,
		)
	}
	if reading.ReserveBaseDrops <= 0 || reading.ReserveIncrementDrops <= 0 {
		return fmt.Errorf(
			"%w: the XRPL node reported no validated-ledger reserve parameters",
			ErrXRPLReserveUnobserved,
		)
	}
	if reading.ReserveBaseDrops > xrplTotalSupplyDrops ||
		reading.ReserveIncrementDrops > xrplTotalSupplyDrops {
		return fmt.Errorf(
			"%w: XRPL reserve parameters of %d/%d drops are outside the protocol's supply",
			ErrXRPLObservationNode, reading.ReserveBaseDrops, reading.ReserveIncrementDrops,
		)
	}
	// Product first, then sum: checking ReserveDrops() afterwards would already have overflowed.
	if reading.OwnerCount != 0 &&
		reading.ReserveIncrementDrops > xrplTotalSupplyDrops/reading.OwnerCount {
		return fmt.Errorf(
			"%w: an XRPL reserve of %d objects at %d drops exceeds the protocol's supply",
			ErrXRPLObservationNode, reading.OwnerCount, reading.ReserveIncrementDrops,
		)
	}
	if reading.ReserveBaseDrops >
		xrplTotalSupplyDrops-reading.OwnerCount*reading.ReserveIncrementDrops {
		return fmt.Errorf(
			"%w: an XRPL account reserve exceeds the protocol's supply",
			ErrXRPLObservationNode,
		)
	}
	return nil
}

const (
	xrplTotalSupplyDrops = int64(100_000_000_000_000_000)
	xrplMaxOwnerCount    = int64(4_294_967_295)
	xrplMaxLedgerIndex   = int64(4_294_967_295)
)

// Read-only on purpose (xrploutbound.NodeRPC can submit); reads are at the validated ledger.
type XRPLSweepRPC interface {
	NetworkReference(ctx context.Context) (string, error)
	AccountAtValidatedLedger(ctx context.Context, address string) (XRPLAccountReading, error)
}

// Fields, not embedded, so Submit does not leak onto this read-only type.
// Identity goes through chainsync/xrpl: an old rippled omits network_id, and 0 is mainnet's id.
type XRPLSweepNode struct {
	network *chainxrpl.Source
	account *xrploutbound.NodeRPC
}

func NewXRPLSweepNode(
	network *chainxrpl.Source,
	account *xrploutbound.NodeRPC,
) (*XRPLSweepNode, error) {
	if network == nil || account == nil {
		return nil, errors.New(
			"XRPL sweep node requires a network identity source and an account source",
		)
	}
	return &XRPLSweepNode{network: network, account: account}, nil
}

// Log-safe: Error() omits the cause so no endpoint or response body reaches a log.
type XRPLSweepRPCError struct{ cause error }

func (e *XRPLSweepRPCError) Error() string { return "XRPL sweep node RPC failed" }

func (e *XRPLSweepRPCError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

func (node *XRPLSweepNode) NetworkReference(ctx context.Context) (string, error) {
	id, err := node.network.NetworkID(ctx)
	if err != nil {
		return "", &XRPLSweepRPCError{cause: err}
	}
	return strconv.FormatUint(uint64(id), 10), nil
}

func (node *XRPLSweepNode) AccountAtValidatedLedger(
	ctx context.Context, address string,
) (XRPLAccountReading, error) {
	if !XRPLProfile.canonicalStoredAddress(address) {
		return XRPLAccountReading{}, fmt.Errorf(
			"%w: %q is not a canonical XRPL address", ErrXRPLObservationNode, address,
		)
	}
	state, err := node.account.AccountState(ctx, address)
	if err != nil {
		return XRPLAccountReading{}, &XRPLSweepRPCError{cause: err}
	}
	reserve, err := node.account.NetworkReserve(ctx)
	if err != nil {
		return XRPLAccountReading{}, &XRPLSweepRPCError{cause: err}
	}
	reading := XRPLAccountReading{
		Sequence:              state.Sequence,
		ValidatedLedger:       state.ValidatedLedger,
		BalanceDrops:          state.BalanceDrops,
		OwnerCount:            state.OwnerCount,
		ReserveBaseDrops:      reserve.BaseDrops,
		ReserveIncrementDrops: reserve.IncrementDrops,
		Flags:                 state.Flags,
	}
	if err := reading.valid(); err != nil {
		return XRPLAccountReading{}, err
	}
	return reading, nil
}

var _ XRPLSweepRPC = (*XRPLSweepNode)(nil)
