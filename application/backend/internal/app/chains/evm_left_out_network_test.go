package chains

import (
	"errors"
	"fmt"
	"testing"

	"github.com/google/uuid"

	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/constants"
	"github.com/devforth/fiatless/application/backend/internal/models"
)

// Readiness names a scanned network no failure claims, so a network left out must claim its own id.
func TestALeftOutEVMNetworkClaimsItsOwnNetwork(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		mode    config.Mode
		chainID int64
		want    uuid.UUID
	}{
		{config.ModeTestnet, 11155111, constants.GetEthereumBlockchainID(models.EthereumTestnetSepolia)},
		{config.ModeTestnet, 97, constants.GetBSCBlockchainID(models.BSCTestnet)},
		{config.ModeMainnet, 1, constants.GetEthereumBlockchainID(models.EthereumMainnet)},
		{config.ModeMainnet, 56, constants.GetBSCBlockchainID(models.BSCMainnet)},
		{config.ModeTestnet, 80002, constants.DeriveBlockchainID("evm-80002")},
	} {
		chain := &evmChain{cfg: evmConfig{Mode: test.mode}}
		chain.reportLeftOut(test.chainID, errors.New("node refused"))
		failures := chain.NetworkFailures()
		var leftOut *NetworkLeftOut
		if len(failures) != 1 || !errors.As(failures[0], &leftOut) || leftOut.Network != test.want {
			t.Fatalf("%s eip155:%d left out %v, want it to claim %s", test.mode, test.chainID, failures, test.want)
		}
		if want := fmt.Sprintf("network eip155:%d: node refused", test.chainID); failures[0].Error() != want {
			t.Fatalf("reported %q, want %q", failures[0], want)
		}
	}
}
