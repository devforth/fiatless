package chains

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/tokenmeta"
)

// Bounds the dial and the node's identity check; each Describe bounds its own reads.
const tokenReaderOpenTimeout = 30 * time.Second

var ErrNoTokenReader = errors.New("no token reader is configured for this network")

// The network's configured node, proven to serve that network; nothing is composed or written.
type tokenReaderOpener interface {
	openTokenReader(ctx context.Context, blockchainID uuid.UUID) (tokenmeta.Describer, func(), error)
}

// The CLI's token readers: each reads the node a server in this mode would, from the same environment.
func TokenReaders(mode config.Mode) func(context.Context, uuid.UUID) (tokenmeta.Describer, func(), error) {
	return func(ctx context.Context, blockchainID uuid.UUID) (tokenmeta.Describer, func(), error) {
		for _, chain := range All() {
			opener, ok := chain.(tokenReaderOpener)
			if !ok {
				continue
			}
			if err := chain.ApplyProcessMode(mode); err != nil {
				return nil, nil, err
			}
			if !slices.Contains(chain.BlockchainIDs(), blockchainID) {
				continue
			}
			if err := config.ReadSettings(ctx, chain.Config()); err != nil {
				return nil, nil, fmt.Errorf("read %s configuration: %w", chain.Name(), err)
			}
			ctx, cancel := context.WithTimeout(ctx, tokenReaderOpenTimeout)
			defer cancel()
			return opener.openTokenReader(ctx, blockchainID)
		}
		return nil, nil, fmt.Errorf("%w (%s): the CLI reads Ethereum, BSC, Tron and Solana tokens in %s mode "+
			"through ETHEREUM_NODE_URL, BSC_NODE_URL, TRON_NODE_ADDRESS and SOLANA_NODE_URL; "+
			"list another network's token from the console", ErrNoTokenReader, blockchainID, mode)
	}
}
