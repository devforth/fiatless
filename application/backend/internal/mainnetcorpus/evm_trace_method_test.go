package mainnetcorpus

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	chainevm "github.com/devforth/fiatless/application/backend/internal/chainsync/evm"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
)

// The methods key a payment differently (Ethereum tx 0xfbc28470: callTracer :trace:0_0_1, trace_block :trace:0_0_0),
// so a restart reads the stored keys though both answer, and a node that lost the method waits by name.
func TestARestartKeysAContractPaymentAsTheNetworkFirstDid(t *testing.T) {
	for _, chain := range []string{"ethereum", "bsc"} {
		t.Run(chain, func(t *testing.T) {
			transfer := Subject(t, chain+".internal", func() (evmInternalTransfer, error) { return pickInternalTransfer(chain) })
			node := EVM(t, chain+"-traced")
			decoder := evmDecoder(t, chain)
			read := func(source *chainevm.RPCSource) (map[string][]string, string) {
				t.Helper()
				envelope, err := source.Block(context.Background(), transfer.Block)
				if err != nil {
					t.Fatalf("read block %d: %v", transfer.Block, err)
				}
				keys := map[string][]string{}
				for _, observation := range envelope.Observations {
					decoded, err := decoder.Decode(observation)
					if err != nil {
						t.Fatalf("%s does not decode: %v", observation.TxHash, err)
					}
					for _, event := range decoded.Events {
						if strings.Contains(event.EventKey, ":native:trace:") {
							keys[observation.TxHash] = append(keys[observation.TxHash], event.EventKey)
						}
					}
				}
				method, _ := envelope.Metadata[chainevm.TraceMethodKey].(string)
				return keys, method
			}
			mainnet := chainevm.RPCSourceConfig{RequireTraces: true}
			byMethod := map[string]map[string][]string{}
			for _, refused := range [][]string{nil, {"debug_traceBlockByNumber"}} {
				stored, method := read(evmSource(t, chain, withoutMethods{node, refused}, mainnet))
				byMethod[method] = stored
				pinned := mainnet
				pinned.TraceMethod = method
				restarted, again := read(evmSource(t, chain, node, pinned))
				if again != method || !reflect.DeepEqual(restarted, stored) {
					t.Fatalf("stored with %s, a restart answering both read with %s: keys %v, stored %v", method, again, restarted, stored)
				}
				_, err := evmSource(t, chain, withoutMethods{node, []string{method}}, pinned).Block(context.Background(), transfer.Block)
				var named *scan.ReadFailure
				if !errors.As(err, &named) || named.Reason != chainevm.NodeTraceRefused {
					t.Fatalf("a node that lost %s: %v, want the block to wait as %s", method, err, chainevm.NodeTraceRefused)
				}
			}
			if len(byMethod["debug_traceBlockByNumber"]) == 0 || len(byMethod["trace_block"]) == 0 {
				t.Fatalf("keys by method %v, want both methods to read the block's payments", byMethod)
			}
			if chain == "ethereum" && reflect.DeepEqual(byMethod["debug_traceBlockByNumber"], byMethod["trace_block"]) {
				t.Fatal("the recorded Ethereum block no longer keys any payment differently between the methods")
			}
		})
	}
}
