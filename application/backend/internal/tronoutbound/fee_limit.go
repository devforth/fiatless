package tronoutbound

import (
	"errors"
	"fmt"
	"math/big"
	"slices"
)

// A transfer simulation's energy_used, the part of it dynamic energy factors added, and whether any of it ran in
// another contract's context, which charges that contract's own factor.
type Energy struct {
	Used, Penalty int64
	Foreign       bool
}

// The chain parameters a Tron fee is priced from, read at the head.
type FeePrices struct {
	BandwidthPerByte int64
	EnergyPerUnit    int64
	// TRC-20 receipts create no account, so a top-up target is always unactivated.
	AccountCreationSun int64
	// The most a contract's dynamic energy factor can rise in one maintenance period, in 1/10000.
	EnergyIncreaseFactor int64
	// The highest a contract's dynamic energy factor can reach, in 1/10000.
	EnergyMaxFactor int64
}

// The TVM charges a storage write from zero 20,000 energy and a reset 5,000, before the dynamic energy factor.
const WriteFromZeroEnergy = int64(15_000)

var (
	errUnusableEnergy = errors.New("the Tron node's transfer simulation reports no usable energy")
	errUnusablePrices = errors.New("Tron energy prices are not usable")
)

var tenThousand = big.NewInt(10_000)

// In sun at today's price: TRC20FeeLimitEnergy's energy.
func TRC20FeeLimitSun(prices FeePrices, factor int64, own Energy, newHolder *Energy) (*big.Int, error) {
	energy, err := TRC20FeeLimitEnergy(prices, factor, own, newHolder)
	if err != nil {
		return nil, err
	}
	return energy.Mul(energy, big.NewInt(prices.EnergyPerUnit)), nil
}

// The dearer simulation, each opcode at the highest factor it can reach before the transfer expires (one maintenance
// period at most). factor is the token's own, read this period; a nil newHolder is a token that refused one.
func TRC20FeeLimitEnergy(prices FeePrices, factor int64, own Energy, newHolder *Energy) (*big.Int, error) {
	if prices.EnergyPerUnit <= 0 || prices.EnergyMaxFactor < 0 || prices.EnergyIncreaseFactor < 0 || factor < 0 {
		return nil, fmt.Errorf("%w: energy=%d max factor=%d increase factor=%d token factor=%d", errUnusablePrices,
			prices.EnergyPerUnit, prices.EnergyMaxFactor, prices.EnergyIncreaseFactor, factor)
	}
	energy, reach, err := own.ceiling(prices, factor)
	if err != nil {
		return nil, err
	}
	if newHolder != nil {
		held, _, err := newHolder.ceiling(prices, factor)
		if err != nil {
			return nil, err
		}
		energy = maxInt(energy, held)
	} else {
		// One more write from zero, at the factor the token's opcodes can reach.
		energy.Add(energy, scaledUp(big.NewInt(WriteFromZeroEnergy), reach))
	}
	// A call passes on at most 63/64 of the energy left, so the exact figure can starve a nested call.
	return energy.Add(energy, new(big.Int).Div(new(big.Int).Add(energy, big.NewInt(63)), big.NewInt(64))), nil
}

// The TVM floors each opcode's penalty, so energy_used times a rise can fall short; base at the factor reached cannot.
func (e Energy) ceiling(prices FeePrices, factor int64) (energy, reach *big.Int, err error) {
	if e.Used <= 0 || e.Penalty < 0 || e.Penalty >= e.Used {
		return nil, nil, errUnusableEnergy
	}
	base, read := big.NewInt(e.Used-e.Penalty), big.NewInt(factor)
	charged := new(big.Int).Mul(big.NewInt(e.Penalty), tenThousand)
	// All in the token's context at a read its penalty does not outrun: one period's rise at most (catchUpToCycle),
	// capped at the highest factor unless the token already stands above it.
	if !e.Foreign && charged.Cmp(new(big.Int).Mul(base, read)) <= 0 {
		rise := scaledUp(new(big.Int).Add(read, tenThousand), big.NewInt(prices.EnergyIncreaseFactor))
		reach = minInt(rise.Sub(rise, tenThousand), maxInt(read, big.NewInt(prices.EnergyMaxFactor)))
	} else {
		// Another contract's factor, or a stale read: the chain's highest, or what is charged now if above it.
		reach = maxInt(big.NewInt(prices.EnergyMaxFactor), charged.Quo(charged, base))
	}
	return maxInt(big.NewInt(e.Used), scaledUp(base, reach)), reach, nil
}

// value x (10000 + factor) / 10000, rounded up.
func scaledUp(value, factor *big.Int) *big.Int {
	scaled := new(big.Int).Mul(value, new(big.Int).Add(tenThousand, factor))
	return scaled.Div(scaled.Add(scaled, big.NewInt(9_999)), tenThousand)
}

func maxInt(left, right *big.Int) *big.Int {
	return slices.MaxFunc([]*big.Int{left, right}, (*big.Int).Cmp)
}

func minInt(left, right *big.Int) *big.Int {
	return slices.MinFunc([]*big.Int{left, right}, (*big.Int).Cmp)
}
