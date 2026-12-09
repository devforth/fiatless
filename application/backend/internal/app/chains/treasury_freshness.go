package chains

import (
	"context"
	"fmt"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/google/uuid"

	"github.com/devforth/fiatless/application/backend/internal/applog"
	"github.com/devforth/fiatless/application/backend/internal/constants"
	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	historybitcoin "github.com/devforth/fiatless/application/backend/internal/historybackfill/bitcoin"
	historytron "github.com/devforth/fiatless/application/backend/internal/historybackfill/tron"
)

// How one network reads its bound treasury's past on chain, as of a floor: the family's own freshness probe, the
// one its customer addresses are judged by (EVM: nonce and code; Tron, XRPL, Solana and Bitcoin: prior activity).
type TreasuryFreshnessProbe struct {
	BlockchainID uuid.UUID
	Probe        historybackfill.FreshnessProbe
}

type treasuryFreshnessReporter interface {
	treasuryFreshness() []TreasuryFreshnessProbe
}

// Every composed network's probe. A halted network has none: its bound treasury is another seed's.
func CollectTreasuryFreshness(enabled []Chain) []TreasuryFreshnessProbe {
	var probes []TreasuryFreshnessProbe
	for _, chain := range enabled {
		if reporter, ok := chain.(treasuryFreshnessReporter); ok {
			probes = append(probes, reporter.treasuryFreshness()...)
		}
	}
	return probes
}

// The probe, or none with why in the log: a warning that cannot be read never stops a network.
func freshnessOf(name string, network uuid.UUID, probe historybackfill.FreshnessProbe, err error) []TreasuryFreshnessProbe {
	if err != nil {
		applog.L().Warn("the treasury's past cannot be read", "chain", name, "blockchain_id", network.String(),
			"reason", err.Error())
		return nil
	}
	return []TreasuryFreshnessProbe{{BlockchainID: network, Probe: probe}}
}

func (c *tronChain) treasuryFreshness() []TreasuryFreshnessProbe {
	if c.halt != nil || c.grpcClient == nil || c.node == nil {
		return nil
	}
	probe, err := historytron.NewFreshness(c.grpcClient, c.node)
	return freshnessOf(c.Name(), constants.GetTronBlockchainID(c.network()), probe, err)
}

func (c *xrplChain) treasuryFreshness() []TreasuryFreshnessProbe {
	if c.halt != nil || c.bundle == nil {
		return nil
	}
	probe, err := c.freshness()
	return freshnessOf(c.Name(), constants.GetXRPLBlockchainID(c.network()), probe, err)
}

func (c *solanaChain) treasuryFreshness() []TreasuryFreshnessProbe {
	if c.halt != nil || c.bundle == nil {
		return nil
	}
	probe, err := c.freshness()
	return freshnessOf(c.Name(), constants.GetSolanaBlockchainID(c.network()), probe, err)
}

func (c *bitcoinChain) treasuryFreshness() []TreasuryFreshnessProbe {
	if c.halt != nil || c.readNode == nil || c.esplora == nil {
		return nil
	}
	probe, err := historybitcoin.NewFreshness(c.esplora, c.readNode)
	return freshnessOf(c.Name(), constants.GetBitcoinBlockchainID(c.network()), probe, err)
}

func (c *evmChain) treasuryFreshness() []TreasuryFreshnessProbe {
	if c.bundle == nil || !c.bundle.Ready() {
		return nil
	}
	var probes []TreasuryFreshnessProbe
	for chainID, manager := range c.registry.GetEVMManagers() {
		network, node := manager.GetBlockchainID(), c.canonicalRPC[chainID]
		if _, halted := c.halts[network]; halted || node == nil {
			continue
		}
		probes = append(probes, TreasuryFreshnessProbe{BlockchainID: network, Probe: EVMFreshness{Node: node}})
	}
	return probes
}

type evmAccountState interface {
	CallContext(ctx context.Context, result any, method string, args ...any) error
}

// An EVM treasury is used once it has sent a transaction or holds code (EIP-7702 delegation included), as of the
// floor. Neither shows a permit signed off chain: that only a seed nobody else held rules out.
type EVMFreshness struct {
	Node evmAccountState
}

func (f EVMFreshness) Fresh(ctx context.Context, address string, floor int64) error {
	if floor < 0 {
		return historybackfill.PermanentFailure("history_evm_untrusted_floor", fmt.Errorf("floor %d", floor))
	}
	// shortcut: a node that pruned the floor's state never answers, so no warning lands; read an archive node if one stalls.
	block := hexutil.EncodeUint64(uint64(floor))
	var nonce hexutil.Uint64
	if err := f.Node.CallContext(ctx, &nonce, "eth_getTransactionCount", address, block); err != nil {
		return historybackfill.ProbeUnavailable(ctx, "history_evm", err)
	}
	if nonce > 0 {
		return historybackfill.UsedBefore(fmt.Errorf("%s had sent %d transaction(s) by block %d", address, nonce, floor))
	}
	var code hexutil.Bytes
	if err := f.Node.CallContext(ctx, &code, "eth_getCode", address, block); err != nil {
		return historybackfill.ProbeUnavailable(ctx, "history_evm", err)
	}
	if len(code) > 0 {
		return historybackfill.UsedBefore(fmt.Errorf("%s held code at block %d", address, floor))
	}
	return nil
}
