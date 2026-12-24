package chains

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"strings"

	"github.com/google/uuid"

	eth_client "github.com/devforth/fiatless/application/backend/internal/blockchains/ethereum/utils/client"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/evm/runtimeconfig"
	"github.com/devforth/fiatless/application/backend/internal/config"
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

// For reanchor and evm-untraceable-pass: the node a server in this mode reads and the operator's archive, both proven
// to serve the network's chain ID.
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
		if err := config.ReadSettings(ctx, chain.Config()); err != nil {
			return nil, nil, fmt.Errorf("read %s configuration: %w", chain.Name(), err)
		}
		spec, err := chain.spec(blockchainID)
		if err != nil {
			return nil, nil, err
		}
		if endpointHost(spec.nodeURL) == endpointHost(archiveURL) {
			return nil, nil, fmt.Errorf("-archive is on the host of %s, the node the scanner reads: give a second "+
				"endpoint on another host, an archive node, so the anchor and the proof do not rest on one node",
				spec.nodeSetting)
		}
		ctx, cancel := context.WithTimeout(ctx, tokenReaderOpenTimeout)
		defer cancel()
		configured, err := chain.dialNode(ctx, spec)
		if err != nil {
			return nil, nil, err
		}
		if err := nodeTransportGate(mode, "-archive or FIATLESS_ARCHIVE_URL", archiveURL); err != nil {
			configured.Close()
			return nil, nil, err
		}
		archive, err := eth_client.NewRestrictedEthereumClient(archiveURL, archiveRPS)
		if err != nil {
			configured.Close()
			return nil, nil, fmt.Errorf("-archive: %w", err)
		}
		if err := runtimeconfig.VerifyRPCChainID(ctx, archive, spec.chainID); err != nil {
			configured.Close()
			archive.Close()
			return nil, nil, fmt.Errorf("verify the -archive endpoint: %w", err)
		}
		return configured, archive, nil
	}
}
