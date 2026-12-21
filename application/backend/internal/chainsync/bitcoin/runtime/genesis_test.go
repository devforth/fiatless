package runtime

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// A node that answers its genesis hash alone.
type genesisNode struct {
	NodeRPC
	answer string
}

func (n genesisNode) BlockHash(context.Context, uint64) (string, error) { return n.answer, nil }

// Another network's genesis is named by its hash, and an answer that is no hash by what it is not: a proxy's page there
// can quote the request's keyed path.
func TestAGenesisAnswerThatIsNoHashNeverReachesTheError(t *testing.T) {
	mainnet := "000000000019d6689c085ae165831e934ff763ae46a2a6c172b3f1b60a8ce26f"
	for answer, named := range map[string]string{
		mainnet: "node genesis " + mainnet + " is not",
		"Cannot POST /v1/SECRETKEY " + strings.Repeat("x", 4096): "node genesis no 64-character hash is not",
		"Cannot POST /v1/SECRETKEY " + strings.Repeat("x", 38):   "node genesis no 64-character hash is not",
	} {
		err := node{rpc: genesisNode{answer: answer}, reference: SignetReference}.verifyGenesis(context.Background())
		if !errors.Is(err, ErrNetworkMismatch) || !strings.Contains(err.Error(), named) ||
			strings.Contains(err.Error(), "SECRETKEY") {
			t.Errorf("genesis %.40q read as %.200v, want %q", answer, err, named)
		}
	}
	if err := (node{rpc: genesisNode{answer: "00000008819873e925422c1ff0f99f7cc9bbb232af63a077a480a3633bee1ef6"},
		reference: SignetReference}).verifyGenesis(context.Background()); err != nil {
		t.Errorf("signet's genesis was refused: %v", err)
	}
}
