package runtime_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	evmruntime "fiatless/internal/chainsync/evm/runtime"
	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
)

// Answers eth_getCode for the GasPriceOracle predeploy; an empty code answers as a failing node.
type predeployNode struct {
	*fakeNode
	code string
}

func (n predeployNode) CallContext(_ context.Context, result any, method string, _ ...any) error {
	if method != "eth_getCode" {
		return fmt.Errorf("unexpected %s", method)
	}
	if n.code == "" {
		return errors.New("502 bad gateway")
	}
	return json.Unmarshal([]byte(`"`+n.code+`"`), result)
}

func TestTheRuntimeAsksEachNodeWhetherItIsOPStack(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	rollup := seedRuntimeNetwork(t, db, uuid.New(), 8453, models.ConfirmationPolicyModeCount)
	rollup.network.Node = predeployNode{fakeNode: rollup.node, code: "0x6080"}
	layerOne := seedRuntimeNetwork(t, db, uuid.New(), 1, models.ConfirmationPolicyModeCount)
	layerOne.network.Node = predeployNode{fakeNode: layerOne.node, code: "0x"}

	bundle, err := evmruntime.NewBundle(context.Background(), db,
		[]evmruntime.Network{rollup.network, layerOne.network}, testRuntimeConfig())
	if err != nil {
		t.Fatalf("compose canonical EVM runtime: %v", err)
	}
	want := map[uuid.UUID]bool{rollup.network.BlockchainID: true}
	if got := bundle.OPStackNetworks(); !reflect.DeepEqual(got, want) {
		t.Fatalf("OP-stack networks = %v, want only the one whose predeploy has code: %v", got, want)
	}

	unanswered := seedRuntimeNetwork(t, db, uuid.New(), 10, models.ConfirmationPolicyModeCount)
	unanswered.network.Node = predeployNode{fakeNode: unanswered.node}
	_, err = evmruntime.NewBundle(context.Background(), db,
		[]evmruntime.Network{unanswered.network}, testRuntimeConfig())
	if err == nil || !strings.Contains(err.Error(), "OP-stack check") || !strings.Contains(err.Error(), "502") {
		t.Fatalf("an unanswered check = %v, want the network refused rather than guessed", err)
	}
	requirePinnedOn(t, err, unanswered.network.BlockchainID)
}
