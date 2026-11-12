package client

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	xrpl_rpc "github.com/Peersyst/xrpl-go/xrpl/rpc"
)

// xrpl-go warns of a node URL without TLS by printing it, path and query included, where a provider's key may sit:
// the warning stands, the URL never reaches the log.
func TestAPlaintextNodeURLIsWarnedOfWithoutItsPathOrQuery(t *testing.T) {
	var logged bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	for url, warned := range map[string]bool{
		"http://203.0.113.7:5005/zz25key?token=zz25secret": true,
		"https://203.0.113.7/zz25key?token=zz25secret":     false,
	} {
		logged.Reset()
		NewXRPLClient(&xrpl_rpc.Config{URL: url}, 1)
		if strings.Contains(logged.String(), "zz25") {
			t.Errorf("%s: the log shows the URL's path or query: %s", url, logged.String())
		}
		if got := strings.Contains(logged.String(), "XRPL_NODE_URL does not use TLS"); got != warned {
			t.Errorf("%s: warned %t, want %t: %s", url, got, warned, logged.String())
		}
	}
}
