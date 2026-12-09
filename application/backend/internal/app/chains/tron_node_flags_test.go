package chains

import (
	"context"
	"strings"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	tronruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/tron/runtime"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/constants"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// java-tron answers no constant call without vm.supportConstant: every fee estimate and token read fails, so such a node
// is refused on every network.
func TestATronNodeWithoutConstantCallsIsRefusedOnEveryNetwork(t *testing.T) {
	t.Parallel()
	unanswered := grpc.UnaryInterceptor(func(
		ctx context.Context, request any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler,
	) (any, error) {
		if strings.HasSuffix(info.FullMethod, "/GetNodeInfo") {
			return nil, status.Error(codes.Unimplemented, "not served by this proxy")
		}
		return handler(ctx, request)
	})
	const off, unconfirmed = "runs with vm.supportConstant = false", "vm.supportConstant is unconfirmed"
	for name, node := range map[string]struct {
		start   func(t *testing.T, reference string) string
		refused string
		gap     string
	}{
		"supportConstant on": {start: func(t *testing.T, reference string) string {
			return startTronNode(t, reference, false)
		}},
		"supportConstant off": {start: func(t *testing.T, reference string) string {
			return startTronNode(t, reference, true)
		}, refused: off},
		// What cannot be read is named, never refused: a node silent at startup must still compose.
		"GetNodeInfo unanswered": {start: func(t *testing.T, reference string) string {
			return startTronNode(t, reference, false, unanswered)
		}, gap: unconfirmed},
	} {
		t.Run(name+" on mainnet", func(t *testing.T) {
			db := testutil.NewPostgresDB(t)
			seedBuiltinBindingNetworks(t, db)
			chain := loadTronChain(t, db, node.start(t, tronruntime.MainnetReference), nil, config.ModeMainnet)
			t.Cleanup(func() { _ = chain.Close() })
			seedSignerBinding(t, db, constants.GetTronBlockchainID(models.TronMainnet), chain)
			err := chain.Provision(context.Background())
			if node.refused != "" {
				if err == nil || !strings.Contains(err.Error(), node.refused) {
					t.Fatalf("mainnet Provision = %v, want a refusal naming %q", err, node.refused)
				}
				return
			}
			if err != nil {
				t.Fatalf("mainnet Provision = %v, want Tron composed", err)
			}
			requireGaps(t, chain, node.gap)
		})
		t.Run(name+" on testnet", func(t *testing.T) {
			db := testutil.NewPostgresDB(t)
			seedBuiltinBindingNetworks(t, db)
			chain, err := provisionTronChain(t, db, node.start(t, tronruntime.NileReference), nil)
			t.Cleanup(func() { _ = chain.Close() })
			if node.refused != "" {
				if err == nil || !strings.Contains(err.Error(), node.refused) {
					t.Fatalf("testnet Provision = %v, want a refusal naming %q", err, node.refused)
				}
				return
			}
			if err != nil {
				t.Fatalf("testnet Provision = %v, want Tron composed", err)
			}
			requireGaps(t, chain, node.gap)
		})
	}
}

func requireGaps(t *testing.T, chain *tronChain, want string) {
	t.Helper()
	gaps := strings.Join(CoverageGapReporter(chain).CoverageGaps(), "; ")
	if (want == "") != (gaps == "") || !strings.Contains(gaps, want) {
		t.Fatalf("coverage gaps = %q, want %q", gaps, want)
	}
}
