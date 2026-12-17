package chains

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"slices"
	"strings"

	"github.com/google/uuid"
	"gorm.io/gorm"

	eth_client "github.com/devforth/fiatless/application/backend/internal/blockchains/ethereum/utils/client"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/evm/runtimeconfig"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
)

// The door reads one call at a time; this keeps a keyless archive endpoint from refusing it.
const archiveRPS = 10

// The host alone: another scheme, port, path or key on a provider's host is the same node. Names are compared, not
// resolved, so two names of one machine (localhost, 127.0.0.1) pass.
func endpointHost(raw string) string {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Hostname() == "" {
		return strings.TrimSpace(raw)
	}
	host := strings.TrimSuffix(strings.ToLower(parsed.Hostname()), ".")
	if ip := net.ParseIP(host); ip != nil {
		return ip.String()
	}
	return host
}

// For reanchor and evm-untraceable-pass: the node a server in this mode reads (a console-added network's from its row
// and node profile, as composition does) and the operator's archive, both proven to serve the network's chain ID.
func ReanchorNodes(cfg *config.Config, db *gorm.DB) func(context.Context, uuid.UUID, string) (
	*eth_client.EthereumClient, *eth_client.EthereumClient, error,
) {
	return func(ctx context.Context, blockchainID uuid.UUID, archiveURL string) (
		*eth_client.EthereumClient, *eth_client.EthereumClient, error,
	) {
		// A struct filter drops a zero ID, so the row lookup would match any console-added network.
		if blockchainID == uuid.Nil {
			return nil, nil, errors.New("no network given: name it with -network")
		}
		chain := &evmChain{}
		if err := chain.ApplyProcessMode(cfg.Mode); err != nil {
			return nil, nil, err
		}
		var setting, nodeURL string
		dial := func(ctx context.Context) (*eth_client.EthereumClient, int64, error) {
			return chain.dialBuiltinNode(ctx, blockchainID)
		}
		if slices.Contains(chain.BlockchainIDs(), blockchainID) {
			if err := config.ReadSettings(ctx, chain.Config()); err != nil {
				return nil, nil, fmt.Errorf("read %s configuration: %w", chain.Name(), err)
			}
			setting, nodeURL, _, _ = chain.builtinNode(blockchainID)
		} else {
			spec, err := chain.dynamicNode(ctx, db, cfg.DynamicEVM, blockchainID)
			if err != nil {
				return nil, nil, err
			}
			setting, nodeURL = fmt.Sprintf("the rpc_url_env of node profile %q", spec.nodeProfile), spec.rpcURL
			dial = func(ctx context.Context) (*eth_client.EthereumClient, int64, error) {
				node, err := eth_client.NewRestrictedEthereumClient(spec.rpcURL, spec.rps, spec.allowPrivate)
				if err != nil {
					return nil, 0, fmt.Errorf("%s: %w", setting, err)
				}
				if err := runtimeconfig.VerifyRPCChainID(ctx, node, spec.chainID); err != nil {
					node.Close()
					return nil, 0, fmt.Errorf("verify the node at %s: %w", setting, err)
				}
				return node, spec.chainID, nil
			}
		}
		if endpointHost(nodeURL) == endpointHost(archiveURL) {
			return nil, nil, fmt.Errorf("-archive is on the host of %s, the node the scanner reads: give a second "+
				"endpoint on another host, an archive node, so the anchor and the proof do not rest on one node",
				setting)
		}
		ctx, cancel := context.WithTimeout(ctx, tokenReaderOpenTimeout)
		defer cancel()
		configured, chainID, err := dial(ctx)
		if err != nil {
			return nil, nil, err
		}
		if err := nodeTransportGate(cfg.Mode, "-archive or FIATLESS_ARCHIVE_URL", archiveURL); err != nil {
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

// A console-added network's node as composition resolves it: its active row's metadata and the profile catalog.
func (c *evmChain) dynamicNode(
	ctx context.Context, db *gorm.DB, catalog config.DynamicEVMConfig, blockchainID uuid.UUID,
) (dynamicEVMRuntime, error) {
	rows, err := repositories.NewSQLBlockchainRepository(db).GetActiveBlockchains(ctx,
		&models.Blockchain{ID: blockchainID, Network: "EVM"})
	if err != nil {
		return dynamicEVMRuntime{}, fmt.Errorf("read network %s: %w", blockchainID, err)
	}
	if len(rows) != 1 {
		return dynamicEVMRuntime{}, fmt.Errorf("network %s is not an EVM network a %s process scans: the door "+
			"reads the configured node of Ethereum (ETHEREUM_NODE_URL), of BSC (BSC_NODE_URL) or of an active "+
			"network added from the console (its node profile)", blockchainID, c.cfg.Mode)
	}
	profiles, err := runtimeconfig.ParseDynamicProfileCatalog(catalog.SignerProfilesJSON, catalog.NodeProfilesJSON,
		catalog.AllowPrivateEndpoints)
	var spec dynamicEVMRuntime
	if err == nil {
		spec, err = c.decodeDynamicEVMSpec(rows[0], profiles)
	}
	if err != nil {
		return dynamicEVMRuntime{}, fmt.Errorf("network %s does not compose in this process, so the door reads "+
			"no node of it; run the door with the api's environment: %w", blockchainID, err)
	}
	// The door signs nothing.
	spec.signer = resolvedDynamicSigner{}
	return spec, nil
}
