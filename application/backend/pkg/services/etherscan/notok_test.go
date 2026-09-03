package etherscan

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// TestNotOKResultDecodeFailureIsNotDropped covers every NOTOK envelope path.
// The result is usually a human-readable string; when the provider sends
// something else, the decode failure used to be discarded with `_ =`, leaving
// an error that named neither the provider status nor why the detail was
// missing.
func TestNotOKResultDecodeFailureIsNotDropped(t *testing.T) {
	malformed := func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"status":"0","message":"NOTOK-fixture","result":{"unexpected":true}}`)
	}
	client, _ := newTestClient(t, malformed)
	ctx := context.Background()
	wallet := "0x" + strings.Repeat("11", 20)

	calls := map[string]func() error{
		"account list": func() error {
			_, err := client.ListTokenTransfers(ctx, 1, wallet, "", 0, 0, 0, 0)
			return err
		},
		"proxy block": func() error {
			_, err := client.GetBlockByNumber(ctx, 1, 7)
			return err
		},
		"getLogs": func() error {
			_, err := client.ListERC20TransferLogs(ctx, 1, wallet, wallet, true, 1, 2, 1, 10)
			return err
		},
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			err := call()
			if err == nil {
				t.Fatal("a NOTOK envelope must fail")
			}
			text := err.Error()
			if !strings.Contains(text, "NOTOK-fixture") {
				t.Fatalf("error lost the provider status: %v", err)
			}
			if !strings.Contains(text, "cannot unmarshal object") {
				t.Fatalf("error dropped the decode failure: %v", err)
			}
		})
	}
}
