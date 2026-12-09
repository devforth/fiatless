package app

import (
	"context"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/app/chains"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/repositories"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

type addressChain struct {
	scanned, issuing []uuid.UUID
}

func (c addressChain) Name() string                       { return "address-test" }
func (c addressChain) Config() any                        { return nil }
func (c addressChain) ApplyProcessMode(config.Mode) error { return nil }
func (c addressChain) BlockchainIDs() []uuid.UUID         { return c.scanned }
func (c addressChain) Init(chains.Deps) (bool, error)     { return true, nil }
func (c addressChain) DepositAddressSources() (map[uuid.UUID]repositories.DepositAddressSource, error) {
	sources := make(map[uuid.UUID]repositories.DepositAddressSource, len(c.issuing))
	for _, network := range c.issuing {
		sources[network] = repositories.DepositAddressSource{AddressType: "test_address",
			Create: func(context.Context, *gorm.DB, uuid.UUID) (string, error) { return "unused", nil }}
	}
	return sources, nil
}

// An address nothing scans would take payments nothing credits: the networks that issue are exactly the scanned ones.
func TestEveryScannedNetworkAndNoOtherIssuesDepositAddresses(t *testing.T) {
	scanned, unscanned := uuid.New(), uuid.New()
	sources, err := chains.CollectDepositAddressSources([]chains.Chain{addressChain{
		scanned: []uuid.UUID{scanned}, issuing: []uuid.UUID{scanned}}})
	if err != nil || len(sources) != 1 || sources[scanned].AddressType != "test_address" {
		t.Fatalf("the scanned network's sources = %v, %v", sources, err)
	}
	for name, chain := range map[string]addressChain{
		"an unscanned network issues":   {scanned: []uuid.UUID{scanned}, issuing: []uuid.UUID{scanned, unscanned}},
		"a scanned network issues none": {scanned: []uuid.UUID{scanned, unscanned}, issuing: []uuid.UUID{scanned}},
	} {
		if _, err := chains.CollectDepositAddressSources([]chains.Chain{chain}); err == nil ||
			!strings.Contains(err.Error(), "do not match runtime-enabled networks") {
			t.Fatalf("%s: %v, want the sets refused", name, err)
		}
	}
}

var (
	_ chains.Chain                  = addressChain{}
	_ chains.DepositAddressProvider = addressChain{}
)
