package chains

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/sethvargo/go-envconfig"

	"fiatless/internal/chainsync/evm/runtimeconfig"
	"fiatless/internal/config"
	eth_client "fiatless/pkg/blockchains/ethereum/utils/client"
)

// The door reads one call at a time; this keeps a keyless archive endpoint from refusing it.
const archiveRPS = 10

// For reanchor: the configured node a server in this mode reads, and the archive endpoint the operator names,
// both proven to serve the network's chain ID. Ethereum and BSC only, as for the token readers.
func ReanchorNodes(mode config.Mode) func(context.Context, uuid.UUID, string) (
	*eth_client.EthereumClient, *eth_client.EthereumClient, error,
) {
	return func(ctx context.Context, blockchainID uuid.UUID, archiveURL string) (
		*eth_client.EthereumClient, *eth_client.EthereumClient, error,
	) {
		chain := &evmChain{}
		if err := chain.ApplyProcessMode(mode); err != nil {
			return nil, nil, err
		}
		if !slices.Contains(chain.BlockchainIDs(), blockchainID) {
			return nil, nil, fmt.Errorf("network %s is not the Ethereum or BSC network of a %s process; reanchor "+
				"reads only their configured nodes, ETHEREUM_NODE_URL and BSC_NODE_URL", blockchainID, mode)
		}
		if err := envconfig.Process(ctx, chain.Config()); err != nil {
			return nil, nil, fmt.Errorf("read %s configuration: %w", chain.Name(), err)
		}
		setting, nodeURL, _, _ := chain.builtinNode(blockchainID)
		if strings.TrimSpace(nodeURL) == strings.TrimSpace(archiveURL) {
			return nil, nil, fmt.Errorf("-archive is %s, the node the scanner reads: give a second endpoint, an "+
				"archive node, so the anchor and the proof do not rest on one node", setting)
		}
		ctx, cancel := context.WithTimeout(ctx, tokenReaderOpenTimeout)
		defer cancel()
		configured, chainID, err := chain.dialBuiltinNode(ctx, blockchainID)
		if err != nil {
			return nil, nil, err
		}
		if err := evmNodeTransportGate(mode, "-archive", archiveURL); err != nil {
			configured.Close()
			return nil, nil, err
		}
		archive, err := eth_client.NewRestrictedEthereumClient(archiveURL, archiveRPS, true)
		if err != nil {
			configured.Close()
			return nil, nil, fmt.Errorf("-archive: %w", err)
		}
		if err := runtimeconfig.VerifyRPCChainID(ctx, archive, chainID); err != nil {
			configured.Close()
			archive.Close()
			return nil, nil, fmt.Errorf("verify the -archive endpoint: %w", err)
		}
		return configured, archive, nil
	}
}
